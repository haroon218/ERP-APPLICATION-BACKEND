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

// Settings are a company's tax settings. A company that never saved them gets the defaults:
// rounding per line to 2 decimals, prices excluding tax, no default groups.
type Settings struct {
	CompanyID                uuid.UUID  `json:"company_id"`
	Rounding                 string     `json:"rounding"` // line, document
	Decimals                 int32      `json:"decimals"` // 0–4
	SalesPricesIncludeTax    bool       `json:"sales_prices_include_tax"`
	PurchasePricesIncludeTax bool       `json:"purchase_prices_include_tax"`
	DefaultSalesGroupID      *uuid.UUID `json:"default_sales_group_id"`
	DefaultPurchaseGroupID   *uuid.UUID `json:"default_purchase_group_id"`
	Version                  int        `json:"version"` // 0 until first saved
}

// SettingsTx returns the tax settings of a company.
func SettingsTx(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (Settings, error) {
	s := Settings{CompanyID: companyID, Rounding: RoundLine, Decimals: 2}
	err := tx.QueryRow(ctx, `
		SELECT rounding, decimals, sales_prices_include_tax, purchase_prices_include_tax, default_sales_group_id, default_purchase_group_id, version
		FROM acct.tax_settings WHERE company_id = $1`, companyID).
		Scan(&s.Rounding, &s.Decimals, &s.SalesPricesIncludeTax, &s.PurchasePricesIncludeTax, &s.DefaultSalesGroupID, &s.DefaultPurchaseGroupID, &s.Version)
	if err == pgx.ErrNoRows {
		return s, nil
	}
	return s, err
}

// GetSettings returns the caller's company tax settings.
func (s *Service) GetSettings(ctx context.Context) (Settings, error) {
	var out Settings
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		out, err = SettingsTx(ctx, tx, companyID)
		return err
	})
	return out, err
}

// checkGroup verifies that a group belongs to the company.
func checkGroup(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, groupID *uuid.UUID, field string) error {
	if groupID == nil || *groupID == uuid.Nil {
		return nil
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM acct.tax_groups WHERE id = $1 AND company_id = $2`, *groupID, companyID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		e := apperr.Validation("tax_group_not_found", "the tax group does not exist")
		e.Fields = map[string]string{field: "not a tax group of this company"}
		return e
	}
	return nil
}

// SaveSettings stores a company's tax settings. in.Version is the version last read (0 the first
// time); a different stored version fails with version_conflict.
func (s *Service) SaveSettings(ctx context.Context, in Settings) (Settings, error) {
	var out Settings
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = SaveSettingsTx(ctx, tx, in)
		return err
	})
	return out, err
}

// SaveSettingsTx is SaveSettings inside the caller's transaction.
func SaveSettingsTx(ctx context.Context, tx pgx.Tx, in Settings) (Settings, error) {
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return Settings{}, err
	}
	in.Rounding = strings.TrimSpace(in.Rounding)
	if in.Rounding == "" {
		in.Rounding = RoundLine
	}
	if in.Rounding != RoundLine && in.Rounding != RoundDocument {
		return Settings{}, apperr.Validation("bad_rounding", "rounding is line or document")
	}
	if in.Decimals < 0 || in.Decimals > 4 {
		return Settings{}, apperr.Validation("bad_decimals", "decimals is 0 to 4")
	}
	if err := checkGroup(ctx, tx, companyID, in.DefaultSalesGroupID, "default_sales_group_id"); err != nil {
		return Settings{}, err
	}
	if err := checkGroup(ctx, tx, companyID, in.DefaultPurchaseGroupID, "default_purchase_group_id"); err != nil {
		return Settings{}, err
	}
	before, err := SettingsTx(ctx, tx, companyID)
	if err != nil {
		return Settings{}, err
	}
	if before.Version != in.Version {
		return Settings{}, apperr.Conflict("version_conflict", "the tax settings were changed by someone else: reload them and try again")
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.tax_settings (company_id, tenant_id, rounding, decimals, sales_prices_include_tax, purchase_prices_include_tax,
			default_sales_group_id, default_purchase_group_id, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (company_id) DO UPDATE SET rounding = EXCLUDED.rounding, decimals = EXCLUDED.decimals,
			sales_prices_include_tax = EXCLUDED.sales_prices_include_tax, purchase_prices_include_tax = EXCLUDED.purchase_prices_include_tax,
			default_sales_group_id = EXCLUDED.default_sales_group_id, default_purchase_group_id = EXCLUDED.default_purchase_group_id,
			updated_at = now(), updated_by = EXCLUDED.updated_by, version = acct.tax_settings.version + 1`,
		companyID, id.TenantID, in.Rounding, in.Decimals, in.SalesPricesIncludeTax, in.PurchasePricesIncludeTax,
		nullUUID(deref(in.DefaultSalesGroupID)), nullUUID(deref(in.DefaultPurchaseGroupID)), nullUUID(id.UserID)); err != nil {
		return Settings{}, err
	}
	out, err := SettingsTx(ctx, tx, companyID)
	if err != nil {
		return out, err
	}
	return out, record(ctx, tx, EntitySettings, companyID, audit.ActionUpdate, before, out)
}

// Target types of an assignment.
const (
	TargetItem     = "item"
	TargetCategory = "category"
	TargetParty    = "party"
)

// Assignment is the tax set on an item, an item category or a party. A line takes its group from
// the item, else the item's category (or the nearest parent category that has one), else the
// party, else the company default. Exempt and WithholdingCodeID apply to parties.
type Assignment struct {
	ID                uuid.UUID  `json:"id"`
	TargetType        string     `json:"target_type"`
	TargetID          uuid.UUID  `json:"target_id"`
	SalesGroupID      *uuid.UUID `json:"sales_group_id"`
	PurchaseGroupID   *uuid.UUID `json:"purchase_group_id"`
	Exempt            bool       `json:"exempt"`
	ExemptionRef      string     `json:"exemption_ref,omitempty"`
	WithholdingCodeID *uuid.UUID `json:"withholding_code_id"`
	Version           int        `json:"version"`
}

const assignmentCols = `id, target_type, target_id, sales_group_id, purchase_group_id, exempt, coalesce(exemption_ref, ''), withholding_code_id, version`

func scanAssignment(row pgx.Row) (Assignment, error) {
	var a Assignment
	err := row.Scan(&a.ID, &a.TargetType, &a.TargetID, &a.SalesGroupID, &a.PurchaseGroupID, &a.Exempt, &a.ExemptionRef, &a.WithholdingCodeID, &a.Version)
	return a, err
}

// AssignmentTx returns the assignment of a target; found is false when it has none.
func AssignmentTx(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, targetType string, targetID uuid.UUID) (Assignment, bool, error) {
	a, err := scanAssignment(tx.QueryRow(ctx, `SELECT `+assignmentCols+` FROM acct.tax_assignments
		WHERE company_id = $1 AND target_type = $2 AND target_id = $3`, companyID, targetType, targetID))
	if err == pgx.ErrNoRows {
		return Assignment{TargetType: targetType, TargetID: targetID}, false, nil
	}
	return a, err == nil, err
}

// GetAssignment returns the tax assignment of an item, category or party (not_found when none).
func (s *Service) GetAssignment(ctx context.Context, targetType string, targetID uuid.UUID) (Assignment, error) {
	var out Assignment
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		var found bool
		out, found, err = AssignmentTx(ctx, tx, companyID, targetType, targetID)
		if err == nil && !found {
			err = apperr.NotFound("tax assignment")
		}
		return err
	})
	return out, err
}

// checkTarget verifies that the target exists in the company.
func checkTarget(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, targetType string, targetID uuid.UUID) error {
	var q string
	switch targetType {
	case TargetItem:
		q = `SELECT count(*) FROM inventory.items WHERE id = $1 AND company_id = $2`
	case TargetCategory:
		q = `SELECT count(*) FROM inventory.item_categories WHERE id = $1 AND company_id = $2`
	case TargetParty:
		q = `SELECT count(*) FROM core.parties WHERE id = $1 AND company_id = $2`
	default:
		return apperr.Validation("bad_target", "assign taxes to an item, a category or a party")
	}
	var n int
	if err := tx.QueryRow(ctx, q, targetID, companyID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return apperr.NotFound(targetType)
	}
	return nil
}

// SaveAssignment sets the taxes of an item, category or party (creating or replacing the
// assignment). in.Version is the version last read (0 for a new one).
func (s *Service) SaveAssignment(ctx context.Context, in Assignment) (Assignment, error) {
	var out Assignment
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = SaveAssignmentTx(ctx, tx, in)
		return err
	})
	return out, err
}

// SaveAssignmentTx is SaveAssignment inside the caller's transaction.
func SaveAssignmentTx(ctx context.Context, tx pgx.Tx, in Assignment) (Assignment, error) {
	id, companyID, err := scope(ctx, uuid.Nil)
	if err != nil {
		return Assignment{}, err
	}
	if err := checkTarget(ctx, tx, companyID, in.TargetType, in.TargetID); err != nil {
		return Assignment{}, err
	}
	if in.TargetType != TargetParty && (in.Exempt || deref(in.WithholdingCodeID) != uuid.Nil) {
		return Assignment{}, apperr.Validation("party_only", "exemption and withholding are set on a party")
	}
	if err := checkGroup(ctx, tx, companyID, in.SalesGroupID, "sales_group_id"); err != nil {
		return Assignment{}, err
	}
	if err := checkGroup(ctx, tx, companyID, in.PurchaseGroupID, "purchase_group_id"); err != nil {
		return Assignment{}, err
	}
	if w := deref(in.WithholdingCodeID); w != uuid.Nil {
		var kind string
		err := tx.QueryRow(ctx, `SELECT kind FROM acct.tax_codes WHERE id = $1 AND company_id = $2`, w, companyID).Scan(&kind)
		if err == pgx.ErrNoRows || (err == nil && kind != KindWithholding) {
			e := apperr.Validation("not_withholding", "the withholding code is not a withholding tax of this company")
			e.Fields = map[string]string{"withholding_code_id": "not a withholding code"}
			return Assignment{}, e
		}
		if err != nil {
			return Assignment{}, err
		}
	}
	before, found, err := AssignmentTx(ctx, tx, companyID, in.TargetType, in.TargetID)
	if err != nil {
		return Assignment{}, err
	}
	if before.Version != in.Version {
		return Assignment{}, apperr.Conflict("version_conflict", "the tax assignment was changed by someone else: reload it and try again")
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.tax_assignments (id, tenant_id, company_id, target_type, target_id, sales_group_id, purchase_group_id, exempt, exemption_ref,
			withholding_code_id, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (tenant_id, company_id, target_type, target_id) DO UPDATE SET sales_group_id = EXCLUDED.sales_group_id,
			purchase_group_id = EXCLUDED.purchase_group_id, exempt = EXCLUDED.exempt, exemption_ref = EXCLUDED.exemption_ref,
			withholding_code_id = EXCLUDED.withholding_code_id, updated_at = now(), updated_by = EXCLUDED.updated_by,
			version = acct.tax_assignments.version + 1`,
		ids.New(), id.TenantID, companyID, in.TargetType, in.TargetID, nullUUID(deref(in.SalesGroupID)), nullUUID(deref(in.PurchaseGroupID)),
		in.Exempt, nullStr(strings.TrimSpace(in.ExemptionRef)), nullUUID(deref(in.WithholdingCodeID)), nullUUID(id.UserID)); err != nil {
		return Assignment{}, err
	}
	out, _, err := AssignmentTx(ctx, tx, companyID, in.TargetType, in.TargetID)
	if err != nil {
		return out, err
	}
	action := audit.ActionUpdate
	var prev any = before
	if !found {
		action, prev = audit.ActionCreate, nil
	}
	return out, record(ctx, tx, EntityAssignment, out.ID, action, prev, out)
}

// DeleteAssignment removes the taxes set on an item, category or party; it then falls back to the
// next level (category, party, company default).
func (s *Service) DeleteAssignment(ctx context.Context, targetType string, targetID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		before, found, err := AssignmentTx(ctx, tx, companyID, targetType, targetID)
		if err != nil {
			return err
		}
		if !found {
			return apperr.NotFound("tax assignment")
		}
		if _, err := tx.Exec(ctx, `DELETE FROM acct.tax_assignments WHERE id = $1`, before.ID); err != nil {
			return err
		}
		return record(ctx, tx, EntityAssignment, before.ID, audit.ActionDelete, before, nil)
	})
}

// AssignmentFilter selects a page of assignments, ordered by id.
type AssignmentFilter struct {
	TargetType string // item, category, party; empty for all
	After      *Cursor
	Limit      int
}

// ListAssignments returns a page of the company's tax assignments.
func (s *Service) ListAssignments(ctx context.Context, f AssignmentFilter) (List[Assignment], error) {
	var out List[Assignment]
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		var after *uuid.UUID
		if f.After != nil {
			after = &f.After.ID
		}
		limit := limitOf(f.Limit)
		rows, err := tx.Query(ctx, `SELECT `+assignmentCols+` FROM acct.tax_assignments
			WHERE company_id = $1 AND ($2 = '' OR target_type = $2) AND ($3::uuid IS NULL OR id > $3)
			ORDER BY id LIMIT $4`, companyID, f.TargetType, after, limit+1)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (Assignment, error) { return scanAssignment(r) })
		out = page(items, limit, func(a Assignment) Cursor { return Cursor{ID: a.ID} })
		return err
	})
	return out, err
}
