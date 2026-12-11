package tax

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Sides of a document for resolution: which group of an assignment applies.
const (
	Sales    = "sales"
	Purchase = "purchase"
)

// LineRef describes a document line for resolution.
type LineRef struct {
	ItemID     uuid.UUID
	CategoryID uuid.UUID // the item's category (uuid.Nil: none)
	PartyID    uuid.UUID // customer or vendor (uuid.Nil: walk-in)
	// GroupID set on the line itself: nil resolves it, a pointer to uuid.Nil means no tax.
	GroupID *uuid.UUID
}

// Resolved is the tax of one line.
type Resolved struct {
	GroupID    uuid.UUID   `json:"tax_group_id"` // uuid.Nil: no tax
	Source     string      `json:"source"`       // line, item, category, party, company ("" when no tax)
	Exempt     bool        `json:"exempt"`       // the party is exempt: the line is recorded with no tax
	Components []Component `json:"components"`
}

// Input is the line as Calc takes it.
func (r Resolved) Input(amount dec.Decimal, inclusive bool) LineInput {
	return LineInput{Amount: amount, Inclusive: inclusive, Components: r.Components, Exempt: r.Exempt}
}

// Resolver resolves the taxes of the lines of one document: one company, one side, one date. It
// caches what it reads and lives inside one transaction.
type Resolver struct {
	tx        pgx.Tx
	companyID uuid.UUID
	side      string
	date      time.Time
	settings  Settings
	groups    map[uuid.UUID][]Component
	assigned  map[string]*uuid.UUID // target type|id → group for the side (nil: none)
	parties   map[uuid.UUID]Assignment
	// assignments is false when the company has no item, category or party tax set: lines then
	// only take a group set on the line or the company default (one query per document).
	assignments bool
}

// NewResolver starts resolving lines of a document of the company dated date. side is Sales or
// Purchase.
func NewResolver(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, side string, date time.Time) (*Resolver, error) {
	if side != Sales && side != Purchase {
		return nil, apperr.Validation("bad_side", "tax side is sales or purchase")
	}
	s, err := SettingsTx(ctx, tx, companyID)
	if err != nil {
		return nil, err
	}
	var has bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.tax_assignments WHERE company_id = $1)`, companyID).Scan(&has); err != nil {
		return nil, err
	}
	return &Resolver{
		tx: tx, companyID: companyID, side: side, date: dateOnly(date), settings: s, assignments: has,
		groups: map[uuid.UUID][]Component{}, assigned: map[string]*uuid.UUID{}, parties: map[uuid.UUID]Assignment{},
	}, nil
}

// Settings returns the company's tax settings.
func (r *Resolver) Settings() Settings { return r.settings }

// Inclusive is whether prices include tax: the document's own choice, else the company setting
// for the side.
func (r *Resolver) Inclusive(doc *bool) bool {
	if doc != nil {
		return *doc
	}
	if r.side == Sales {
		return r.settings.SalesPricesIncludeTax
	}
	return r.settings.PurchasePricesIncludeTax
}

// Mode returns the calculation mode of the document: the company's rounding and decimals,
// prices including tax as Inclusive decides, and the withholding (nil for none).
func (r *Resolver) Mode(inclusive bool, wh *Withholding) Mode {
	return Mode{Inclusive: inclusive, Rounding: r.settings.Rounding, Decimals: r.settings.Decimals, Withholding: wh}
}

// Group returns the components of a group with the rates that apply on the document date.
func (r *Resolver) Group(ctx context.Context, groupID uuid.UUID) ([]Component, error) {
	if cs, ok := r.groups[groupID]; ok {
		return cs, nil
	}
	var code string
	var active bool
	err := r.tx.QueryRow(ctx, `SELECT code, is_active FROM acct.tax_groups WHERE id = $1 AND company_id = $2`, groupID, r.companyID).Scan(&code, &active)
	if err == pgx.ErrNoRows {
		return nil, apperr.Validation("tax_group_not_found", "the tax group does not exist")
	}
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, apperr.Validation("tax_group_inactive", "tax group %s is not active", code)
	}
	rows, err := r.tx.Query(ctx, `
		SELECT c.id, c.code, c.name, c.treatment, c.is_compound, c.is_recoverable,
			coalesce(c.sales_account_id, '00000000-0000-0000-0000-000000000000'::uuid),
			coalesce(c.purchase_account_id, '00000000-0000-0000-0000-000000000000'::uuid), c.is_active,
			(SELECT r.rate FROM acct.tax_rates r WHERE r.tax_code_id = c.id AND r.effective_from <= $2 ORDER BY r.effective_from DESC LIMIT 1)
		FROM acct.tax_group_components gc JOIN acct.tax_codes c ON c.id = gc.tax_code_id
		WHERE gc.tax_group_id = $1 ORDER BY gc.sort_order`, groupID, r.date)
	if err != nil {
		return nil, err
	}
	type row struct {
		c      Component
		active bool
		rate   *dec.Decimal
	}
	list, err := collect(rows, func(rs pgx.Rows) (row, error) {
		var x row
		err := rs.Scan(&x.c.CodeID, &x.c.Code, &x.c.Name, &x.c.Treatment, &x.c.Compound, &x.c.Recoverable,
			&x.c.SalesAccountID, &x.c.PurchaseAccountID, &x.active, &x.rate)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	cs := make([]Component, len(list))
	for i, x := range list {
		if !x.active {
			return nil, apperr.Validation("tax_code_inactive", "tax %s of group %s is not active", x.c.Code, code)
		}
		if x.rate == nil {
			return nil, apperr.Validation("no_tax_rate", "tax %s has no rate on %s", x.c.Code, r.date.Format("2006-01-02"))
		}
		x.c.Rate = *x.rate
		cs[i] = x.c
	}
	r.groups[groupID] = cs
	return cs, nil
}

// party returns the assignment of a party (empty when none).
func (r *Resolver) party(ctx context.Context, partyID uuid.UUID) (Assignment, error) {
	if !r.assignments {
		return Assignment{}, nil
	}
	if a, ok := r.parties[partyID]; ok {
		return a, nil
	}
	a, _, err := AssignmentTx(ctx, r.tx, r.companyID, TargetParty, partyID)
	if err != nil {
		return a, err
	}
	r.parties[partyID] = a
	return a, nil
}

func (r *Resolver) sideGroup(a Assignment) *uuid.UUID {
	g := a.PurchaseGroupID
	if r.side == Sales {
		g = a.SalesGroupID
	}
	if g == nil || *g == uuid.Nil {
		return nil
	}
	return g
}

// itemGroup returns the group set on an item, or on its category or the nearest parent category.
func (r *Resolver) itemGroup(ctx context.Context, itemID, categoryID uuid.UUID) (*uuid.UUID, string, error) {
	if !r.assignments {
		return nil, "", nil
	}
	if itemID != uuid.Nil {
		key := TargetItem + "|" + itemID.String()
		g, ok := r.assigned[key]
		if !ok {
			a, _, err := AssignmentTx(ctx, r.tx, r.companyID, TargetItem, itemID)
			if err != nil {
				return nil, "", err
			}
			g = r.sideGroup(a)
			r.assigned[key] = g
		}
		if g != nil {
			return g, TargetItem, nil
		}
	}
	if categoryID == uuid.Nil {
		return nil, "", nil
	}
	key := TargetCategory + "|" + categoryID.String()
	g, ok := r.assigned[key]
	if !ok {
		col := "purchase_group_id"
		if r.side == Sales {
			col = "sales_group_id"
		}
		var found uuid.UUID
		err := r.tx.QueryRow(ctx, `
			WITH RECURSIVE up AS (
				SELECT id, parent_id, 0 AS depth FROM inventory.item_categories WHERE id = $1
				UNION ALL
				SELECT c.id, c.parent_id, up.depth + 1 FROM inventory.item_categories c JOIN up ON c.id = up.parent_id WHERE up.depth < 32)
			SELECT a.`+col+` FROM up JOIN acct.tax_assignments a ON a.target_type = 'category' AND a.target_id = up.id AND a.company_id = $2
			WHERE a.`+col+` IS NOT NULL ORDER BY up.depth LIMIT 1`, categoryID, r.companyID).Scan(&found)
		switch {
		case err == pgx.ErrNoRows:
		case err != nil:
			return nil, "", err
		default:
			g = &found
		}
		r.assigned[key] = g
	}
	if g != nil {
		return g, TargetCategory, nil
	}
	return nil, "", nil
}

// Line resolves the tax of one line: the group on the line, else the item's, else its category's
// (nearest parent first), else the party's, else the company default for the side. An exempt
// party keeps the group (for the register) but pays no tax.
func (r *Resolver) Line(ctx context.Context, l LineRef) (Resolved, error) {
	var out Resolved
	var group *uuid.UUID
	switch {
	case l.GroupID != nil:
		group, out.Source = l.GroupID, "line"
	default:
		g, src, err := r.itemGroup(ctx, l.ItemID, l.CategoryID)
		if err != nil {
			return out, err
		}
		group, out.Source = g, src
	}
	var pa Assignment
	if l.PartyID != uuid.Nil {
		var err error
		if pa, err = r.party(ctx, l.PartyID); err != nil {
			return out, err
		}
		if group == nil {
			if g := r.sideGroup(pa); g != nil {
				group, out.Source = g, TargetParty
			}
		}
	}
	if group == nil {
		def := r.settings.DefaultPurchaseGroupID
		if r.side == Sales {
			def = r.settings.DefaultSalesGroupID
		}
		if def != nil && *def != uuid.Nil {
			group, out.Source = def, "company"
		}
	}
	if group == nil || *group == uuid.Nil {
		return Resolved{}, nil
	}
	cs, err := r.Group(ctx, *group)
	if err != nil {
		return out, err
	}
	out.GroupID, out.Components, out.Exempt = *group, cs, pa.Exempt
	return out, nil
}

// Withholding returns the withholding that applies to a document with a party: the document's own
// choice (a pointer to uuid.Nil means none), else the party's withholding code. Nil when none.
func (r *Resolver) Withholding(ctx context.Context, partyID uuid.UUID, doc *uuid.UUID) (*Withholding, error) {
	codeID := uuid.Nil
	switch {
	case doc != nil:
		codeID = *doc
	case partyID != uuid.Nil:
		pa, err := r.party(ctx, partyID)
		if err != nil {
			return nil, err
		}
		codeID = deref(pa.WithholdingCodeID)
	}
	if codeID == uuid.Nil {
		return nil, nil
	}
	var w Withholding
	var kind string
	var active bool
	var rate *dec.Decimal
	err := r.tx.QueryRow(ctx, `
		SELECT c.id, c.code, c.name, c.kind, c.withholding_base, c.is_active,
			coalesce(CASE WHEN $3 = 'sales' THEN c.sales_account_id ELSE c.purchase_account_id END, '00000000-0000-0000-0000-000000000000'::uuid),
			(SELECT r.rate FROM acct.tax_rates r WHERE r.tax_code_id = c.id AND r.effective_from <= $4 ORDER BY r.effective_from DESC LIMIT 1)
		FROM acct.tax_codes c WHERE c.id = $1 AND c.company_id = $2`, codeID, r.companyID, r.side, r.date).
		Scan(&w.CodeID, &w.Code, &w.Name, &kind, &w.Base, &active, &w.AccountID, &rate)
	if err == pgx.ErrNoRows {
		return nil, apperr.Validation("tax_code_not_found", "the withholding code does not exist")
	}
	if err != nil {
		return nil, err
	}
	if kind != KindWithholding {
		return nil, apperr.Validation("not_withholding", "tax %s is not a withholding tax", w.Code)
	}
	if !active {
		return nil, apperr.Validation("tax_code_inactive", "withholding %s is not active", w.Code)
	}
	if rate == nil {
		return nil, apperr.Validation("no_tax_rate", "withholding %s has no rate on %s", w.Code, r.date.Format("2006-01-02"))
	}
	w.Rate = *rate
	return &w, nil
}

// ResolveLine resolves the tax of a single line; documents with several lines use a Resolver.
func ResolveLine(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, side string, date time.Time, l LineRef) (Resolved, error) {
	r, err := NewResolver(ctx, tx, companyID, side, date)
	if err != nil {
		return Resolved{}, err
	}
	return r.Line(ctx, l)
}
