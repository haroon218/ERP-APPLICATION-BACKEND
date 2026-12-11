package tax

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Group is a set of tax codes charged together on a line, in order (GST then further tax).
type Group struct {
	ID         uuid.UUID        `json:"id"`
	CompanyID  uuid.UUID        `json:"company_id"`
	Code       string           `json:"code"`
	Name       string           `json:"name"`
	Region     string           `json:"region,omitempty"`
	Active     bool             `json:"active"`
	Version    int              `json:"version"`
	Components []GroupComponent `json:"components"`
}

// GroupComponent is a code of a group.
type GroupComponent struct {
	CodeID    uuid.UUID `json:"tax_code_id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	SortOrder int       `json:"sort_order"`
}

// GroupInput creates or replaces a group. CodeIDs are the group's tax codes in the order they apply.
type GroupInput struct {
	CompanyID uuid.UUID   `json:"company_id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Region    string      `json:"region"`
	Active    *bool       `json:"active"` // default true
	CodeIDs   []uuid.UUID `json:"tax_code_ids"`
}

func (in *GroupInput) normalise() error {
	in.Code = strings.ToUpper(strings.TrimSpace(in.Code))
	in.Name = strings.TrimSpace(in.Name)
	in.Region = strings.TrimSpace(in.Region)
	fields := map[string]string{}
	if in.Code == "" || len(in.Code) > 20 {
		fields["code"] = "1–20 characters"
	}
	if in.Name == "" {
		fields["name"] = "required"
	}
	if len(in.CodeIDs) == 0 {
		fields["tax_code_ids"] = "add at least one tax code"
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_input", "Some fields are not valid.")
		e.Fields = fields
		return e
	}
	return nil
}

// writeComponents replaces the codes of a group after checking them.
func writeComponents(ctx context.Context, tx pgx.Tx, tenantID, companyID, groupID uuid.UUID, codeIDs []uuid.UUID) error {
	seen := map[uuid.UUID]bool{}
	for i, cid := range codeIDs {
		if seen[cid] {
			return apperr.Validation("duplicate_code", "tax code %d appears twice in the group", i+1)
		}
		seen[cid] = true
		var kind string
		err := tx.QueryRow(ctx, `SELECT kind FROM acct.tax_codes WHERE id = $1 AND company_id = $2`, cid, companyID).Scan(&kind)
		if err == pgx.ErrNoRows {
			return apperr.Validation("tax_code_not_found", "tax code %d does not exist", i+1)
		}
		if err != nil {
			return err
		}
		if kind != KindTax {
			return apperr.Validation("withholding_in_group", "a withholding code is applied per party, not in a tax group")
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM acct.tax_group_components WHERE tax_group_id = $1`, groupID); err != nil {
		return err
	}
	for i, cid := range codeIDs {
		if _, err := tx.Exec(ctx, `INSERT INTO acct.tax_group_components (id, tenant_id, tax_group_id, tax_code_id, sort_order) VALUES ($1, $2, $3, $4, $5)`,
			ids.New(), tenantID, groupID, cid, i+1); err != nil {
			return err
		}
	}
	return nil
}

const groupCols = `g.id, g.company_id, g.code, g.name, coalesce(g.region, ''), g.is_active, g.version`

func scanGroup(row pgx.Row) (Group, error) {
	var g Group
	err := row.Scan(&g.ID, &g.CompanyID, &g.Code, &g.Name, &g.Region, &g.Active, &g.Version)
	return g, err
}

// GetGroupTx returns a group of the company with its codes.
func GetGroupTx(ctx context.Context, tx pgx.Tx, companyID, groupID uuid.UUID) (Group, error) {
	g, err := scanGroup(tx.QueryRow(ctx, `SELECT `+groupCols+` FROM acct.tax_groups g WHERE g.id = $1 AND g.company_id = $2`, groupID, companyID))
	if err == pgx.ErrNoRows {
		return g, apperr.NotFound("tax group")
	}
	if err != nil {
		return g, err
	}
	rows, err := tx.Query(ctx, `
		SELECT gc.tax_code_id, c.code, c.name, gc.sort_order FROM acct.tax_group_components gc JOIN acct.tax_codes c ON c.id = gc.tax_code_id
		WHERE gc.tax_group_id = $1 ORDER BY gc.sort_order`, groupID)
	if err != nil {
		return g, err
	}
	g.Components, err = collect(rows, func(r pgx.Rows) (GroupComponent, error) {
		var c GroupComponent
		err := r.Scan(&c.CodeID, &c.Code, &c.Name, &c.SortOrder)
		return c, err
	})
	return g, err
}

// GetGroup returns a tax group with its codes.
func (s *Service) GetGroup(ctx context.Context, groupID uuid.UUID) (Group, error) {
	var out Group
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		out, err = GetGroupTx(ctx, tx, companyID, groupID)
		return err
	})
	return out, err
}

// CreateGroup creates a tax group.
func (s *Service) CreateGroup(ctx context.Context, in GroupInput) (Group, error) {
	var out Group
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = CreateGroupTx(ctx, tx, in)
		return err
	})
	return out, err
}

// CreateGroupTx is CreateGroup inside the caller's transaction.
func CreateGroupTx(ctx context.Context, tx pgx.Tx, in GroupInput) (Group, error) {
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return Group{}, err
	}
	if err := in.normalise(); err != nil {
		return Group{}, err
	}
	active := true
	if in.Active != nil {
		active = *in.Active
	}
	groupID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.tax_groups (id, tenant_id, company_id, code, name, region, is_active, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)`,
		groupID, id.TenantID, companyID, in.Code, in.Name, nullStr(in.Region), active, nullUUID(id.UserID)); err != nil {
		return Group{}, err
	}
	if err := writeComponents(ctx, tx, id.TenantID, companyID, groupID, in.CodeIDs); err != nil {
		return Group{}, err
	}
	out, err := GetGroupTx(ctx, tx, companyID, groupID)
	if err != nil {
		return out, err
	}
	return out, record(ctx, tx, EntityGroup, groupID, audit.ActionCreate, nil, out)
}

// UpdateGroup replaces a tax group. version is the version last read; 0 skips the check. Posted
// documents keep the taxes they were posted with.
func (s *Service) UpdateGroup(ctx context.Context, groupID uuid.UUID, version int, in GroupInput) (Group, error) {
	var out Group
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, in.CompanyID)
		if err != nil {
			return err
		}
		before, err := GetGroupTx(ctx, tx, companyID, groupID)
		if err != nil {
			return err
		}
		if version != 0 && before.Version != version {
			return apperr.Conflict("version_conflict", "tax group %s was changed by someone else: reload it and try again", before.Code)
		}
		if err := in.normalise(); err != nil {
			return err
		}
		active := before.Active
		if in.Active != nil {
			active = *in.Active
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.tax_groups SET code = $2, name = $3, region = $4, is_active = $5, updated_at = now(), updated_by = $6, version = version + 1
			WHERE id = $1`, groupID, in.Code, in.Name, nullStr(in.Region), active, nullUUID(id.UserID)); err != nil {
			return err
		}
		if err := writeComponents(ctx, tx, id.TenantID, companyID, groupID, in.CodeIDs); err != nil {
			return err
		}
		if out, err = GetGroupTx(ctx, tx, companyID, groupID); err != nil {
			return err
		}
		return record(ctx, tx, EntityGroup, groupID, audit.ActionUpdate, before, out)
	})
	return out, err
}

// GroupFilter selects a page of groups, ordered by code.
type GroupFilter struct {
	Active *bool
	After  *Cursor
	Limit  int
}

// ListGroups returns a page of the company's tax groups with their codes, ordered by code.
func (s *Service) ListGroups(ctx context.Context, f GroupFilter) (List[Group], error) {
	var out List[Group]
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		var afterKey *string
		var afterID *uuid.UUID
		if f.After != nil {
			afterKey, afterID = &f.After.Key, &f.After.ID
		}
		limit := limitOf(f.Limit)
		rows, err := tx.Query(ctx, `SELECT `+groupCols+` FROM acct.tax_groups g
			WHERE g.company_id = $1 AND ($2::boolean IS NULL OR g.is_active = $2) AND ($3::text IS NULL OR (g.code, g.id) > ($3::text, $4::uuid))
			ORDER BY g.code, g.id LIMIT $5`, companyID, f.Active, afterKey, afterID, limit+1)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (Group, error) { return scanGroup(r) })
		if err != nil {
			return err
		}
		out = page(items, limit, func(g Group) Cursor { return Cursor{Key: g.Code, ID: g.ID} })
		// Components of the page in one query.
		if len(out.Items) == 0 {
			return nil
		}
		gids := make([]uuid.UUID, len(out.Items))
		at := map[uuid.UUID]int{}
		for i, g := range out.Items {
			gids[i], at[g.ID] = g.ID, i
			out.Items[i].Components = []GroupComponent{}
		}
		crows, err := tx.Query(ctx, `
			SELECT gc.tax_group_id, gc.tax_code_id, c.code, c.name, gc.sort_order FROM acct.tax_group_components gc JOIN acct.tax_codes c ON c.id = gc.tax_code_id
			WHERE gc.tax_group_id = ANY($1) ORDER BY gc.tax_group_id, gc.sort_order`, gids)
		if err != nil {
			return err
		}
		defer crows.Close()
		for crows.Next() {
			var gid uuid.UUID
			var c GroupComponent
			if err := crows.Scan(&gid, &c.CodeID, &c.Code, &c.Name, &c.SortOrder); err != nil {
				return err
			}
			i := at[gid]
			out.Items[i].Components = append(out.Items[i].Components, c)
		}
		return crows.Err()
	})
	return out, err
}
