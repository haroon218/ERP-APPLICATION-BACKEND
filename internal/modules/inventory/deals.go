package inventory

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Deals (R2, ADR-0039): a deal is a non-stock (service) item with a fixed price and slots. A slot is a
// group of kind "slot" that belongs to the deal: pick exactly N of its parts (the same part may be picked
// more than once). Each part chosen is sold as a zero-price child line, so stock and cost leave per part;
// an upgrade charge on a part is added to the deal's price.

// DealWindow says when a deal may be sold. Days are bits, Monday = 1 … Sunday = 64 (127 = every day);
// times are "HH:MM" in the company's time zone (from after to runs past midnight); dates are YYYY-MM-DD.
type DealWindow struct {
	Days      int    `json:"days"`
	FromTime  string `json:"from_time"`
	ToTime    string `json:"to_time"`
	ValidFrom string `json:"valid_from"`
	ValidTo   string `json:"valid_to"`
	IsActive  bool   `json:"is_active"`
}

// DealPart is one item a slot offers.
type DealPart struct {
	ID        uuid.UUID   `json:"id"` // the option id the till sends
	ItemID    uuid.UUID   `json:"item_id"`
	ItemName  string      `json:"item_name"`
	Qty       dec.Decimal `json:"qty"`
	Upgrade   dec.Decimal `json:"upgrade"`
	ListPrice dec.Decimal `json:"list_price"`
}

// DealSlot is "any 1 drink" or "2 pizzas from the list".
type DealSlot struct {
	ID    uuid.UUID  `json:"id"`
	Name  string     `json:"name"`
	Pick  int        `json:"pick"`
	Parts []DealPart `json:"parts"`
}

// Deal is a deal with its slots and window.
type Deal struct {
	ItemID uuid.UUID   `json:"item_id"`
	Code   string      `json:"code"`
	Name   string      `json:"name"`
	Price  dec.Decimal `json:"price"`
	Window DealWindow  `json:"window"`
	Slots  []DealSlot  `json:"slots"`
	// ListValue is what the cheapest picks would cost bought one by one: the saving the deal offers.
	ListValue dec.Decimal `json:"list_value"`
}

// DealPartInput is a part as the screen sends it (ID set to keep an existing part).
type DealPartInput struct {
	ID      uuid.UUID   `json:"id"`
	ItemID  uuid.UUID   `json:"item_id"`
	Qty     dec.Decimal `json:"qty"`
	Upgrade dec.Decimal `json:"upgrade"`
}

// DealSlotInput is a slot as the screen sends it.
type DealSlotInput struct {
	ID    uuid.UUID       `json:"id"`
	Name  string          `json:"name"`
	Pick  int             `json:"pick"`
	Parts []DealPartInput `json:"parts"`
}

// DealInput creates or changes a deal.
type DealInput struct {
	Code   string          `json:"code"`
	Name   string          `json:"name"`
	Price  dec.Decimal     `json:"price"`
	Window DealWindow      `json:"window"`
	Slots  []DealSlotInput `json:"slots"`
}

func checkDealInput(in *DealInput) error {
	in.Name, in.Code = strings.TrimSpace(in.Name), strings.TrimSpace(in.Code)
	if in.Name == "" {
		return apperr.Validation("name_required", "give the deal a name")
	}
	if in.Price.IsNegative() {
		return apperr.Validation("bad_price", "the deal price cannot be negative")
	}
	w := &in.Window
	if w.Days == 0 {
		w.Days = 127
	}
	if w.Days < 1 || w.Days > 127 {
		return apperr.Validation("bad_days", "days must be a set of weekdays")
	}
	w.FromTime, w.ToTime = strings.TrimSpace(w.FromTime), strings.TrimSpace(w.ToTime)
	if (w.FromTime == "") != (w.ToTime == "") {
		return apperr.Validation("bad_time", "give both a start and an end time, or neither")
	}
	for _, t := range []string{w.FromTime, w.ToTime} {
		if _, err := time.Parse("15:04", t); t != "" && err != nil {
			return apperr.Validation("bad_time", "times are HH:MM, for example 12:00")
		}
	}
	if w.FromTime != "" && w.FromTime == w.ToTime {
		return apperr.Validation("bad_time", "the start and end time are the same")
	}
	var from, to time.Time
	for i, d := range []string{w.ValidFrom, w.ValidTo} {
		if d == "" {
			continue
		}
		t, err := time.Parse("2006-01-02", d)
		if err != nil {
			return apperr.Validation("bad_date", "dates are YYYY-MM-DD")
		}
		if i == 0 {
			from = t
		} else {
			to = t
		}
	}
	if !from.IsZero() && !to.IsZero() && to.Before(from) {
		return apperr.Validation("bad_date", "the last day is before the first day")
	}
	if len(in.Slots) == 0 {
		return apperr.Validation("slots_required", "a deal needs at least one part, for example 1 burger and 1 drink")
	}
	names := map[string]bool{}
	for i := range in.Slots {
		sl := &in.Slots[i]
		sl.Name = strings.TrimSpace(sl.Name)
		if sl.Name == "" {
			return apperr.Validation("slot_name_required", "part %d needs a name, for example Drink", i+1)
		}
		if names[strings.ToLower(sl.Name)] {
			return apperr.Validation("duplicate_slot", "two parts are called %s", sl.Name)
		}
		names[strings.ToLower(sl.Name)] = true
		if sl.Pick < 1 || sl.Pick > 20 {
			return apperr.Validation("bad_pick", "%s: pick 1 to 20", sl.Name)
		}
		if len(sl.Parts) == 0 {
			return apperr.Validation("parts_required", "%s: add at least one item to choose from", sl.Name)
		}
		seen := map[uuid.UUID]bool{}
		for j, p := range sl.Parts {
			if p.ItemID == uuid.Nil {
				return apperr.Validation("item_required", "%s: choice %d needs an item", sl.Name, j+1)
			}
			if seen[p.ItemID] {
				return apperr.Validation("duplicate_part", "%s: an item is listed twice", sl.Name)
			}
			seen[p.ItemID] = true
			if p.Upgrade.IsNegative() {
				return apperr.Validation("bad_price", "%s: an upgrade charge cannot be negative", sl.Name)
			}
			if p.Qty.IsNegative() {
				return apperr.Validation("bad_qty", "%s: the quantity cannot be negative", sl.Name)
			}
		}
	}
	return nil
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// SaveDeal creates a deal (itemID = Nil: a new service item) or changes one.
func (s *Service) SaveDeal(ctx context.Context, itemID uuid.UUID, in DealInput) (Deal, error) {
	var out Deal
	companyID, err := companyOf(ctx)
	if err != nil {
		return out, err
	}
	if err := checkDealInput(&in); err != nil {
		return out, err
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, _ := tenancy.From(ctx)
		w := in.Window
		if itemID == uuid.Nil {
			it, err := CreateItemTx(ctx, tx, ItemInput{CompanyID: companyID, Code: in.Code, Name: in.Name, SalePrice: dec.Money(in.Price), ItemType: "service"})
			if err != nil {
				return err
			}
			itemID = it.ID
			if _, err := tx.Exec(ctx, `INSERT INTO inventory.deals (item_id, tenant_id, company_id, days, from_time, to_time, valid_from, valid_to, is_active)
				VALUES ($1, $2, $3, $4, $5::time, $6::time, $7::date, $8::date, $9)`,
				itemID, tid.TenantID, companyID, w.Days, nullText(w.FromTime), nullText(w.ToTime), nullText(w.ValidFrom), nullText(w.ValidTo), w.IsActive); err != nil {
				return err
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE inventory.deals SET days = $3, from_time = $4::time, to_time = $5::time, valid_from = $6::date, valid_to = $7::date,
				is_active = $8, updated_at = now() WHERE item_id = $1 AND company_id = $2`,
				itemID, companyID, w.Days, nullText(w.FromTime), nullText(w.ToTime), nullText(w.ValidFrom), nullText(w.ValidTo), w.IsActive)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return apperr.NotFound("deal")
			}
			if _, err := tx.Exec(ctx, `UPDATE inventory.items SET name = $2, sale_price = $3, version = version + 1, updated_at = now() WHERE id = $1`,
				itemID, in.Name, dec.Money(in.Price)); err != nil {
				return err
			}
		}
		// Parts must be live items of the company and not deals themselves.
		partIDs := []uuid.UUID{}
		for _, sl := range in.Slots {
			for _, p := range sl.Parts {
				partIDs = append(partIDs, p.ItemID)
			}
		}
		names := map[uuid.UUID]string{}
		rows, err := tx.Query(ctx, `
			SELECT i.id, i.name, EXISTS (SELECT 1 FROM inventory.deals d WHERE d.item_id = i.id)
			FROM inventory.items i WHERE i.id = ANY($1) AND i.company_id = $2 AND i.deleted_at IS NULL`, uniq(partIDs), companyID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id uuid.UUID
			var name string
			var isDeal bool
			if err := rows.Scan(&id, &name, &isDeal); err != nil {
				rows.Close()
				return err
			}
			if isDeal {
				rows.Close()
				return apperr.Validation("deal_in_deal", "%s is a deal: a deal cannot be a part of another deal", name)
			}
			names[id] = name
		}
		rows.Close()
		for _, id := range partIDs {
			if _, ok := names[id]; !ok {
				return apperr.Validation("item_not_found", "a part's item does not exist")
			}
		}

		// Slots: keep the ones sent (by id), add new ones, switch off the rest.
		existing := map[uuid.UUID]bool{}
		grows, err := tx.Query(ctx, `SELECT id FROM inventory.modifier_groups WHERE deal_item_id = $1`, itemID)
		if err != nil {
			return err
		}
		for grows.Next() {
			var id uuid.UUID
			if err := grows.Scan(&id); err != nil {
				grows.Close()
				return err
			}
			existing[id] = true
		}
		grows.Close()
		// Names are unique per deal: park the old names first so slots can swap names in one save.
		if _, err := tx.Exec(ctx, `UPDATE inventory.modifier_groups SET name = id::text WHERE deal_item_id = $1`, itemID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM inventory.item_modifier_groups WHERE item_id = $1 AND group_id IN (SELECT id FROM inventory.modifier_groups WHERE deal_item_id = $1)`, itemID); err != nil {
			return err
		}
		keepGroups := []uuid.UUID{}
		for si, sl := range in.Slots {
			gid := sl.ID
			if gid != uuid.Nil && existing[gid] {
				if _, err := tx.Exec(ctx, `UPDATE inventory.modifier_groups SET name = $2, min_choices = $3, max_choices = $3, is_active = true, updated_at = now() WHERE id = $1`,
					gid, sl.Name, sl.Pick); err != nil {
					return err
				}
			} else {
				gid = ids.New()
				if _, err := tx.Exec(ctx, `INSERT INTO inventory.modifier_groups (id, tenant_id, company_id, name, min_choices, max_choices, is_active, kind, deal_item_id)
					VALUES ($1, $2, $3, $4, $5, $5, true, 'slot', $6)`, gid, tid.TenantID, companyID, sl.Name, sl.Pick, itemID); err != nil {
					return err
				}
			}
			keepGroups = append(keepGroups, gid)
			if _, err := tx.Exec(ctx, `INSERT INTO inventory.item_modifier_groups (tenant_id, item_id, group_id, sort) VALUES ($1, $2, $3, $4)`,
				tid.TenantID, itemID, gid, si); err != nil {
				return err
			}
			keep := []uuid.UUID{}
			for pi, p := range sl.Parts {
				qty := p.Qty
				if !qty.IsPositive() {
					qty = dec.I(1)
				}
				id := uuid.Nil
				if p.ID != uuid.Nil {
					tag, err := tx.Exec(ctx, `UPDATE inventory.modifier_options SET name = $3, sort = $4, price = $5, item_id = $6, qty = $7, is_active = true
						WHERE id = $1 AND group_id = $2`, p.ID, gid, names[p.ItemID], pi, dec.Money(p.Upgrade), p.ItemID, qty)
					if err != nil {
						return err
					}
					if tag.RowsAffected() > 0 {
						id = p.ID
					}
				}
				if id == uuid.Nil {
					id = ids.New()
					if _, err := tx.Exec(ctx, `INSERT INTO inventory.modifier_options (id, tenant_id, group_id, name, sort, price, item_id, qty, is_active)
						VALUES ($1, $2, $3, $4, $5, $6, $7, $8, true)`, id, tid.TenantID, gid, names[p.ItemID], pi, dec.Money(p.Upgrade), p.ItemID, qty); err != nil {
						return err
					}
				}
				keep = append(keep, id)
			}
			if _, err := tx.Exec(ctx, `UPDATE inventory.modifier_options SET is_active = false WHERE group_id = $1 AND NOT (id = ANY($2))`, gid, keep); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.modifier_groups SET is_active = false, updated_at = now() WHERE deal_item_id = $1 AND NOT (id = ANY($2))`,
			itemID, keepGroups); err != nil {
			return err
		}
		deals, err := loadDeals(ctx, tx, companyID, itemID)
		if err != nil {
			return err
		}
		out = deals[0]
		return nil
	})
	if err != nil {
		return Deal{}, err
	}
	return out, nil
}

// ListDeals returns the company's deals (switched-off ones too), newest name order.
func (s *Service) ListDeals(ctx context.Context) ([]Deal, error) {
	companyID, err := companyOf(ctx)
	if err != nil {
		return nil, err
	}
	var out []Deal
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		out, err = loadDeals(ctx, tx, companyID, uuid.Nil)
		return err
	})
	return out, err
}

func loadDeals(ctx context.Context, tx pgx.Tx, companyID, only uuid.UUID) ([]Deal, error) {
	rows, err := tx.Query(ctx, `
		SELECT i.id, i.code, i.name, i.sale_price, d.days, coalesce(to_char(d.from_time, 'HH24:MI'), ''), coalesce(to_char(d.to_time, 'HH24:MI'), ''),
			coalesce(to_char(d.valid_from, 'YYYY-MM-DD'), ''), coalesce(to_char(d.valid_to, 'YYYY-MM-DD'), ''), d.is_active
		FROM inventory.deals d JOIN inventory.items i ON i.id = d.item_id
		WHERE d.company_id = $1 AND i.deleted_at IS NULL AND ($2::uuid IS NULL OR d.item_id = $2)
		ORDER BY i.name`, companyID, nullID(only))
	if err != nil {
		return nil, err
	}
	deals, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Deal, error) {
		var d Deal
		w := &d.Window
		err := r.Scan(&d.ItemID, &d.Code, &d.Name, &d.Price, &w.Days, &w.FromTime, &w.ToTime, &w.ValidFrom, &w.ValidTo, &w.IsActive)
		d.Slots = []DealSlot{}
		return d, err
	})
	if err != nil {
		return nil, err
	}
	if len(deals) == 0 {
		if only != uuid.Nil {
			return nil, apperr.NotFound("deal")
		}
		return []Deal{}, nil
	}
	idx := map[uuid.UUID]int{}
	dealIDs := make([]uuid.UUID, len(deals))
	for i, d := range deals {
		idx[d.ItemID], dealIDs[i] = i, d.ItemID
	}
	// Active slots in the order they were saved, with their active parts and the parts' list prices.
	srows, err := tx.Query(ctx, `
		SELECT l.item_id, g.id, g.name, g.min_choices, o.id, o.item_id, i.name, o.qty, o.price, i.sale_price
		FROM inventory.item_modifier_groups l
		JOIN inventory.modifier_groups g ON g.id = l.group_id AND g.kind = 'slot' AND g.is_active
		JOIN inventory.modifier_options o ON o.group_id = g.id AND o.is_active
		JOIN inventory.items i ON i.id = o.item_id
		WHERE l.item_id = ANY($1)
		ORDER BY l.item_id, l.sort, o.sort`, dealIDs)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var dealID, gid uuid.UUID
		var name string
		var pick int
		var p DealPart
		if err := srows.Scan(&dealID, &gid, &name, &pick, &p.ID, &p.ItemID, &p.ItemName, &p.Qty, &p.Upgrade, &p.ListPrice); err != nil {
			return nil, err
		}
		d := &deals[idx[dealID]]
		if n := len(d.Slots); n == 0 || d.Slots[n-1].ID != gid {
			d.Slots = append(d.Slots, DealSlot{ID: gid, Name: name, Pick: pick, Parts: []DealPart{}})
		}
		sl := &d.Slots[len(d.Slots)-1]
		sl.Parts = append(sl.Parts, p)
	}
	if err := srows.Err(); err != nil {
		return nil, err
	}
	for i := range deals {
		v := dec.Zero
		for _, sl := range deals[i].Slots {
			vals := make([]dec.Decimal, len(sl.Parts))
			for j, p := range sl.Parts {
				vals[j] = p.ListPrice.Mul(p.Qty)
			}
			sort.Slice(vals, func(a, b int) bool { return vals[a].LessThan(vals[b]) })
			if len(vals) > 0 {
				v = v.Add(vals[0].Mul(dec.I(int64(sl.Pick))))
			}
		}
		deals[i].ListValue = dec.Money(v)
	}
	return deals, nil
}

// dealWindows lists when each deal may be sold, for the till.
func dealWindows(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (map[string]DealWindow, error) {
	out := map[string]DealWindow{}
	rows, err := tx.Query(ctx, `
		SELECT d.item_id, d.days, coalesce(to_char(d.from_time, 'HH24:MI'), ''), coalesce(to_char(d.to_time, 'HH24:MI'), ''),
			coalesce(to_char(d.valid_from, 'YYYY-MM-DD'), ''), coalesce(to_char(d.valid_to, 'YYYY-MM-DD'), ''), d.is_active
		FROM inventory.deals d JOIN inventory.items i ON i.id = d.item_id
		WHERE d.company_id = $1 AND i.deleted_at IS NULL`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var w DealWindow
		if err := rows.Scan(&id, &w.Days, &w.FromTime, &w.ToTime, &w.ValidFrom, &w.ValidTo, &w.IsActive); err != nil {
			return nil, err
		}
		out[id.String()] = w
	}
	return out, rows.Err()
}

// CheckDeals refuses a deal that is switched off or outside its days, hours or dates at the moment of
// the sale (the company's time zone). Items that are not deals pass.
func CheckDeals(ctx context.Context, tx pgx.Tx, itemIDs []uuid.UUID, at time.Time) error {
	if len(itemIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT i.name, d.is_active,
			(d.days & (1 << (extract(isodow FROM t.local)::int - 1))) <> 0,
			d.from_time IS NULL OR CASE WHEN d.from_time < d.to_time
				THEN t.local::time >= d.from_time AND t.local::time < d.to_time
				ELSE t.local::time >= d.from_time OR t.local::time < d.to_time END,
			(d.valid_from IS NULL OR t.local::date >= d.valid_from) AND (d.valid_to IS NULL OR t.local::date <= d.valid_to)
		FROM inventory.deals d
		JOIN inventory.items i ON i.id = d.item_id
		JOIN core.companies c ON c.id = d.company_id
		CROSS JOIN LATERAL (SELECT ($2::timestamptz AT TIME ZONE c.timezone) AS local) t
		WHERE d.item_id = ANY($1)`, uniq(itemIDs), at)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var active, dayOK, timeOK, dateOK bool
		if err := rows.Scan(&name, &active, &dayOK, &timeOK, &dateOK); err != nil {
			return err
		}
		switch {
		case !active:
			return apperr.Validation("deal_not_available", "%s is switched off", name)
		case !dateOK:
			return apperr.Validation("deal_not_available", "%s is not on sale on this date", name)
		case !dayOK:
			return apperr.Validation("deal_not_available", "%s is not on sale today", name)
		case !timeOK:
			return apperr.Validation("deal_not_available", "%s is not on sale at this time", name)
		}
	}
	return rows.Err()
}
