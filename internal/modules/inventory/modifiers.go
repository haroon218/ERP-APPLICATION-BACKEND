package inventory

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Menu modifiers (R1, ADR-0038): choice groups with options, attached to items. Options are never
// deleted (sale lines point at them); leaving one out of a save switches it off.

// ModifierOption is one choice of a group.
type ModifierOption struct {
	ID       uuid.UUID   `json:"id"`
	Name     string      `json:"name"`
	Sort     int         `json:"sort"`
	Price    dec.Decimal `json:"price"`
	ItemID   uuid.UUID   `json:"item_id"` // zero: price or instruction only
	ItemName string      `json:"item_name"`
	Qty      dec.Decimal `json:"qty"`
	IsActive bool        `json:"is_active"`
}

// ModifierGroup is a choice group: a variation (min 1, max 1), add-ons (min 0, max n) or a deal slot.
type ModifierGroup struct {
	ID         uuid.UUID        `json:"id"`
	Name       string           `json:"name"`
	Kind       string           `json:"kind"` // choice (menu choices) or slot (a deal's part, ADR-0039)
	MinChoices int              `json:"min_choices"`
	MaxChoices int              `json:"max_choices"` // 0 = any number
	IsActive   bool             `json:"is_active"`
	Options    []ModifierOption `json:"options"`
	ItemIDs    []uuid.UUID      `json:"item_ids"`
	ItemNames  []string         `json:"item_names"` // same order as item_ids
}

// OptionInput is an option in a group save; ID empty adds one.
type OptionInput struct {
	ID       uuid.UUID   `json:"id"`
	Name     string      `json:"name"`
	Price    dec.Decimal `json:"price"`
	ItemID   uuid.UUID   `json:"item_id"`
	Qty      dec.Decimal `json:"qty"`
	IsActive *bool       `json:"is_active"`
}

// GroupInput creates or replaces a group with its options (in order).
type GroupInput struct {
	Name       string        `json:"name"`
	MinChoices int           `json:"min_choices"`
	MaxChoices int           `json:"max_choices"`
	IsActive   *bool         `json:"is_active"`
	Options    []OptionInput `json:"options"`
}

// Menu is what a register needs to ask for choices: the active groups and which items use them.
type Menu struct {
	Groups []ModifierGroup        `json:"groups"`
	Items  map[string][]uuid.UUID `json:"items"` // item id → group ids in order
	Deals  map[string]DealWindow  `json:"deals"` // deal item id → when it may be sold
}

func companyOf(ctx context.Context) (uuid.UUID, error) {
	id, ok := tenancy.From(ctx)
	if !ok || id.CompanyID == uuid.Nil {
		return uuid.Nil, tenancy.ErrNoIdentity
	}
	return id.CompanyID, nil
}

// SaveModifierGroup creates (groupID Nil) or replaces a group and its options.
func (s *Service) SaveModifierGroup(ctx context.Context, groupID uuid.UUID, in GroupInput) (ModifierGroup, error) {
	var out ModifierGroup
	companyID, err := companyOf(ctx)
	if err != nil {
		return out, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return out, apperr.Validation("name_required", "give the group a name")
	}
	if in.MinChoices < 0 || in.MaxChoices < 0 || (in.MaxChoices > 0 && in.MaxChoices < in.MinChoices) {
		return out, apperr.Validation("bad_choices", "the most choices cannot be less than the least")
	}
	active := 0
	for i, o := range in.Options {
		if strings.TrimSpace(o.Name) == "" {
			return out, apperr.Validation("option_name_required", "option %d needs a name", i+1)
		}
		if o.Price.IsNegative() {
			return out, apperr.Validation("bad_price", "option %d: the price cannot be negative", i+1)
		}
		if o.IsActive == nil || *o.IsActive {
			active++
		}
	}
	if active < in.MinChoices {
		return out, apperr.Validation("too_few_options", "the group needs at least %d options to choose from", in.MinChoices)
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, _ := tenancy.From(ctx)
		isActive := in.IsActive == nil || *in.IsActive
		if groupID == uuid.Nil {
			groupID = ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO inventory.modifier_groups (id, tenant_id, company_id, name, min_choices, max_choices, is_active)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`, groupID, tid.TenantID, companyID, in.Name, in.MinChoices, in.MaxChoices, isActive); err != nil {
				return dupName(err)
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE inventory.modifier_groups SET name = $3, min_choices = $4, max_choices = $5, is_active = $6, updated_at = now()
				WHERE id = $1 AND company_id = $2 AND kind = 'choice'`, groupID, companyID, in.Name, in.MinChoices, in.MaxChoices, isActive)
			if err != nil {
				return dupName(err)
			}
			if tag.RowsAffected() == 0 {
				return apperr.NotFound("modifier group")
			}
		}
		keep := []uuid.UUID{}
		for i, o := range in.Options {
			qty := o.Qty
			if !qty.IsPositive() {
				qty = dec.I(1)
			}
			if o.ItemID != uuid.Nil {
				var ok bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.items WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`, o.ItemID, companyID).Scan(&ok); err != nil {
					return err
				}
				if !ok {
					return apperr.Validation("item_not_found", "option %d: the item does not exist", i+1)
				}
			}
			on := o.IsActive == nil || *o.IsActive
			id := o.ID
			if id == uuid.Nil {
				id = ids.New()
				if _, err := tx.Exec(ctx, `INSERT INTO inventory.modifier_options (id, tenant_id, group_id, name, sort, price, item_id, qty, is_active)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, tid.TenantID, groupID, strings.TrimSpace(o.Name), i, dec.Money(o.Price), nullID(o.ItemID), qty, on); err != nil {
					return err
				}
			} else {
				tag, err := tx.Exec(ctx, `UPDATE inventory.modifier_options SET name = $3, sort = $4, price = $5, item_id = $6, qty = $7, is_active = $8
					WHERE id = $1 AND group_id = $2`, id, groupID, strings.TrimSpace(o.Name), i, dec.Money(o.Price), nullID(o.ItemID), qty, on)
				if err != nil {
					return err
				}
				if tag.RowsAffected() == 0 {
					return apperr.Validation("option_not_found", "option %d is not in this group", i+1)
				}
			}
			keep = append(keep, id)
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.modifier_options SET is_active = false WHERE group_id = $1 AND NOT (id = ANY($2))`, groupID, keep); err != nil {
			return err
		}
		groups, err := loadGroups(ctx, tx, companyID, true, groupID, "")
		if err != nil {
			return err
		}
		out = groups[0]
		return nil
	})
	return out, err
}

func dupName(err error) error {
	if err != nil && (strings.Contains(err.Error(), "modifier_groups_choice_name_ux") || strings.Contains(err.Error(), "modifier_groups_slot_name_ux")) {
		return apperr.Conflict("duplicate_name", "a group with this name already exists")
	}
	return err
}

func nullID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

// SetModifierItems sets which items ask for the group's choices (replaces the list).
func (s *Service) SetModifierItems(ctx context.Context, groupID uuid.UUID, itemIDs []uuid.UUID) error {
	companyID, err := companyOf(ctx)
	if err != nil {
		return err
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, _ := tenancy.From(ctx)
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.modifier_groups WHERE id = $1 AND company_id = $2 AND kind = 'choice')`, groupID, companyID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.NotFound("modifier group")
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.items WHERE id = ANY($1) AND company_id = $2 AND deleted_at IS NULL`, itemIDs, companyID).Scan(&n); err != nil {
			return err
		}
		if n != len(uniq(itemIDs)) {
			return apperr.Validation("item_not_found", "an item does not exist")
		}
		if _, err := tx.Exec(ctx, `DELETE FROM inventory.item_modifier_groups WHERE group_id = $1`, groupID); err != nil {
			return err
		}
		for _, it := range uniq(itemIDs) {
			if _, err := tx.Exec(ctx, `INSERT INTO inventory.item_modifier_groups (tenant_id, item_id, group_id, sort)
				VALUES ($1, $2, $3, coalesce((SELECT max(sort) + 1 FROM inventory.item_modifier_groups WHERE item_id = $2), 0))`, tid.TenantID, it, groupID); err != nil {
				return err
			}
		}
		return nil
	})
}

func uniq(in []uuid.UUID) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	out := []uuid.UUID{}
	for _, id := range in {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// ListModifierGroups returns the company's groups (active only unless all), with options and items.
func (s *Service) ListModifierGroups(ctx context.Context, all bool) ([]ModifierGroup, error) {
	companyID, err := companyOf(ctx)
	if err != nil {
		return nil, err
	}
	var out []ModifierGroup
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		out, err = loadGroups(ctx, tx, companyID, all, uuid.Nil, "choice")
		return err
	})
	return out, err
}

// GetMenu returns the active groups with their active options and the item → groups map, for registers.
func (s *Service) GetMenu(ctx context.Context) (Menu, error) {
	out := Menu{Groups: []ModifierGroup{}, Items: map[string][]uuid.UUID{}, Deals: map[string]DealWindow{}}
	companyID, err := companyOf(ctx)
	if err != nil {
		return out, err
	}
	var groups []ModifierGroup
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if groups, err = loadGroups(ctx, tx, companyID, false, uuid.Nil, ""); err != nil {
			return err
		}
		out.Deals, err = dealWindows(ctx, tx, companyID)
		return err
	})
	if err != nil {
		return out, err
	}
	for _, g := range groups {
		opts := []ModifierOption{}
		for _, o := range g.Options {
			if o.IsActive {
				opts = append(opts, o)
			}
		}
		g.Options = opts
		out.Groups = append(out.Groups, g)
	}
	if len(groups) == 0 {
		return out, nil
	}
	// Each item's groups in the order they were attached (Size before Toppings).
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT l.item_id, l.group_id FROM inventory.item_modifier_groups l
			JOIN inventory.modifier_groups g ON g.id = l.group_id
			JOIN inventory.items i ON i.id = l.item_id
			WHERE g.company_id = $1 AND g.is_active AND i.deleted_at IS NULL
			ORDER BY l.item_id, l.sort, g.name`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it, gid uuid.UUID
			if err := rows.Scan(&it, &gid); err != nil {
				return err
			}
			out.Items[it.String()] = append(out.Items[it.String()], gid)
		}
		return rows.Err()
	})
	return out, err
}

// loadGroups reads groups with options and items; kind "" = both kinds.
func loadGroups(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, all bool, only uuid.UUID, kind string) ([]ModifierGroup, error) {
	rows, err := tx.Query(ctx, `
		SELECT g.id, g.name, g.kind, g.min_choices, g.max_choices, g.is_active
		FROM inventory.modifier_groups g
		WHERE g.company_id = $1 AND ($2 OR g.is_active) AND ($3::uuid IS NULL OR g.id = $3) AND ($4 = '' OR g.kind = $4)
		ORDER BY g.name`, companyID, all || only != uuid.Nil, nullID(only), kind)
	if err != nil {
		return nil, err
	}
	groups, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ModifierGroup, error) {
		var g ModifierGroup
		err := r.Scan(&g.ID, &g.Name, &g.Kind, &g.MinChoices, &g.MaxChoices, &g.IsActive)
		g.Options, g.ItemIDs, g.ItemNames = []ModifierOption{}, []uuid.UUID{}, []string{}
		return g, err
	})
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		if only != uuid.Nil {
			return nil, apperr.NotFound("modifier group")
		}
		return []ModifierGroup{}, nil
	}
	idx := map[uuid.UUID]int{}
	gids := make([]uuid.UUID, len(groups))
	for i, g := range groups {
		idx[g.ID], gids[i] = i, g.ID
	}
	orows, err := tx.Query(ctx, `
		SELECT o.group_id, o.id, o.name, o.sort, o.price, coalesce(o.item_id, '00000000-0000-0000-0000-000000000000'), coalesce(i.name, ''), o.qty, o.is_active
		FROM inventory.modifier_options o LEFT JOIN inventory.items i ON i.id = o.item_id
		WHERE o.group_id = ANY($1) ORDER BY o.group_id, o.sort`, gids)
	if err != nil {
		return nil, err
	}
	defer orows.Close()
	for orows.Next() {
		var gid uuid.UUID
		var o ModifierOption
		if err := orows.Scan(&gid, &o.ID, &o.Name, &o.Sort, &o.Price, &o.ItemID, &o.ItemName, &o.Qty, &o.IsActive); err != nil {
			return nil, err
		}
		g := &groups[idx[gid]]
		g.Options = append(g.Options, o)
	}
	if err := orows.Err(); err != nil {
		return nil, err
	}
	irows, err := tx.Query(ctx, `
		SELECT l.group_id, l.item_id, i.name FROM inventory.item_modifier_groups l JOIN inventory.items i ON i.id = l.item_id
		WHERE l.group_id = ANY($1) AND i.deleted_at IS NULL ORDER BY i.name, l.item_id`, gids)
	if err != nil {
		return nil, err
	}
	defer irows.Close()
	for irows.Next() {
		var gid, it uuid.UUID
		var name string
		if err := irows.Scan(&gid, &it, &name); err != nil {
			return nil, err
		}
		g := &groups[idx[gid]]
		g.ItemIDs = append(g.ItemIDs, it)
		g.ItemNames = append(g.ItemNames, name)
	}
	return groups, irows.Err()
}

// ChosenOption is a modifier option resolved for a sale line.
type ChosenOption struct {
	ID      uuid.UUID
	GroupID uuid.UUID
	Name    string
	Price   dec.Decimal
	ItemID  uuid.UUID
	Qty     dec.Decimal
	// Slot: the option is a part of a deal (sold at 0; its price is an upgrade on the deal).
	Slot bool
}

// ResolveModifiers checks the options chosen on one unit of item against the item's groups (each
// required group answered, no group over its limit, every option belonging to a group of the item)
// and returns them in the groups' order.
func ResolveModifiers(ctx context.Context, tx pgx.Tx, itemID uuid.UUID, itemName string, chosen []uuid.UUID) ([]ChosenOption, error) {
	rows, err := tx.Query(ctx, `
		SELECT g.id, g.name, g.min_choices, g.max_choices, g.kind = 'slot'
		FROM inventory.item_modifier_groups l JOIN inventory.modifier_groups g ON g.id = l.group_id
		WHERE l.item_id = $1 AND g.is_active ORDER BY l.sort`, itemID)
	if err != nil {
		return nil, err
	}
	type grp struct {
		id       uuid.UUID
		name     string
		min, max int
		slot     bool
	}
	groups, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grp, error) {
		var g grp
		return g, r.Scan(&g.id, &g.name, &g.min, &g.max, &g.slot)
	})
	if err != nil {
		return nil, err
	}
	picked := map[uuid.UUID]ChosenOption{}
	if len(chosen) > 0 {
		orows, err := tx.Query(ctx, `
			SELECT o.id, o.group_id, o.name, o.price, coalesce(o.item_id, '00000000-0000-0000-0000-000000000000'), o.qty
			FROM inventory.modifier_options o WHERE o.id = ANY($1) AND o.is_active`, chosen)
		if err != nil {
			return nil, err
		}
		opts, err := pgx.CollectRows(orows, func(r pgx.CollectableRow) (ChosenOption, error) {
			var o ChosenOption
			return o, r.Scan(&o.ID, &o.GroupID, &o.Name, &o.Price, &o.ItemID, &o.Qty)
		})
		if err != nil {
			return nil, err
		}
		for _, o := range opts {
			picked[o.ID] = o
		}
	}
	count := map[uuid.UUID]int{}
	for _, id := range chosen {
		o, ok := picked[id]
		if !ok {
			return nil, apperr.Validation("bad_modifier", "%s: a chosen option does not exist or is switched off", itemName)
		}
		count[o.GroupID]++
	}
	out := []ChosenOption{}
	known := map[uuid.UUID]bool{}
	for _, g := range groups {
		known[g.id] = true
		n := count[g.id]
		if n < g.min {
			return nil, apperr.Validation("choice_required", "%s: choose %s", itemName, g.name)
		}
		if g.max > 0 && n > g.max {
			return nil, apperr.Validation("too_many_choices", "%s: at most %d for %s", itemName, g.max, g.name)
		}
		for _, id := range chosen {
			if o := picked[id]; o.GroupID == g.id {
				o.Slot = g.slot
				out = append(out, o)
			}
		}
	}
	for _, id := range chosen {
		if !known[picked[id].GroupID] {
			return nil, apperr.Validation("bad_modifier", "%s: %s is not a choice for this item", itemName, picked[id].Name)
		}
	}
	return out, nil
}
