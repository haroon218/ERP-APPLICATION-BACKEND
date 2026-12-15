package inventory

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Trade schemes (X2, ADR-0049): the promotions of a wholesale sale. A promotion may be limited to
// customer groups (PromoRule.CustomerGroupIDs); it then counts only for customers in one of them, at
// the till too. On an invoice or Quick Sale that asks for schemes, buy X get Y gives free goods on
// top of what was ordered ("10 + 1": for every full X ordered, Y more go out free); the other kinds
// are a line discount worked out as at the till.

// SchemeLine is what the schemes give one line: a discount, or free units (in base units) of the
// line's item. Both zero means none.
type SchemeLine struct {
	PromotionID uuid.UUID   `json:"promotion_id,omitempty"`
	Name        string      `json:"name,omitempty"`
	Discount    dec.Decimal `json:"discount"`
	FreeQty     dec.Decimal `json:"free_qty"`
}

// CustomerGroupOf answers the customer's group, or uuid.Nil.
func CustomerGroupOf(ctx context.Context, tx pgx.Tx, customerID uuid.UUID) (uuid.UUID, error) {
	if customerID == uuid.Nil {
		return uuid.Nil, nil
	}
	var g *uuid.UUID
	err := tx.QueryRow(ctx, `SELECT customer_group_id FROM core.customer_profiles WHERE party_id = $1`, customerID).Scan(&g)
	if err == pgx.ErrNoRows || g == nil {
		return uuid.Nil, nil
	}
	return *g, err
}

// ForGroup keeps the promotions open to a customer of the group (uuid.Nil: no group, or no customer).
func ForGroup(promos []Promotion, groupID uuid.UUID) []Promotion {
	var out []Promotion
	for _, p := range promos {
		if len(p.Rule.CustomerGroupIDs) == 0 {
			out = append(out, p)
			continue
		}
		for _, g := range p.Rule.CustomerGroupIDs {
			if g == groupID && groupID != uuid.Nil {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// EvaluateSchemes works out the schemes of a sale. Lines are in base units (Gross is the line before
// discount). A line covered by a buy X get Y scheme gets free goods (the most of them) and no
// discount; the other lines get the till's promotions.
func EvaluateSchemes(promos []Promotion, lines []PromoLine, local time.Time) []SchemeLine {
	out := make([]SchemeLine, len(lines))
	rest := make([]PromoLine, len(lines))
	var others []Promotion
	for _, p := range promos {
		if p.Kind != "buy_x_get_y" {
			others = append(others, p)
		}
	}
	for i, l := range lines {
		rest[i] = l
		if !l.Qty.IsPositive() {
			continue
		}
		for _, p := range promos {
			r := p.Rule
			if p.Kind != "buy_x_get_y" || !p.Active || !p.openAt(local) || !p.Applies(l.ItemID, l.CategoryID) ||
				!r.BuyQty.IsPositive() || !r.GetQty.IsPositive() || l.Qty.LessThan(r.MinQty) {
				continue
			}
			free := l.Qty.Div(r.BuyQty).Floor().Mul(r.GetQty)
			if free.GreaterThan(out[i].FreeQty) {
				out[i] = SchemeLine{PromotionID: p.ID, Name: p.Name, FreeQty: free}
			}
		}
		if out[i].FreeQty.IsPositive() {
			rest[i] = PromoLine{} // taken: no discount on top of free goods
		}
	}
	for i, d := range EvaluatePromotions(others, rest, local) {
		if d.Discount.IsPositive() {
			out[i] = SchemeLine{PromotionID: d.PromotionID, Name: d.Name, Discount: d.Discount}
		}
	}
	return out
}

// QuoteSchemes works out the schemes of a sale to a customer at a moment (company time zone).
func QuoteSchemes(ctx context.Context, tx pgx.Tx, companyID, customerID uuid.UUID, at time.Time, lines []PromoLine) ([]SchemeLine, error) {
	promos, local, err := promotionsAt(ctx, tx, companyID, customerID, at, lines)
	if err != nil || len(promos) == 0 {
		return make([]SchemeLine, len(lines)), err
	}
	return EvaluateSchemes(promos, lines, local), nil
}

// promotionsAt loads the promotions valid at the moment for the customer and fills the lines'
// categories.
func promotionsAt(ctx context.Context, tx pgx.Tx, companyID, customerID uuid.UUID, at time.Time, lines []PromoLine) ([]Promotion, time.Time, error) {
	var tz string
	if err := tx.QueryRow(ctx, `SELECT timezone FROM core.companies WHERE id = $1`, companyID).Scan(&tz); err != nil {
		return nil, at, err
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	local := at.In(loc)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	promos, err := loadPromotions(ctx, tx, companyID, &day)
	if err != nil || len(promos) == 0 {
		return nil, local, err
	}
	group, err := CustomerGroupOf(ctx, tx, customerID)
	if err != nil {
		return nil, local, err
	}
	if promos = ForGroup(promos, group); len(promos) == 0 {
		return nil, local, nil
	}
	var itemIDs []uuid.UUID
	for _, l := range lines {
		itemIDs = append(itemIDs, l.ItemID)
	}
	rows, err := tx.Query(ctx, `SELECT id, category_id FROM inventory.items WHERE id = ANY($1)`, itemIDs)
	if err != nil {
		return nil, local, err
	}
	cats := map[uuid.UUID]uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		var cat *uuid.UUID
		if err := rows.Scan(&id, &cat); err != nil {
			rows.Close()
			return nil, local, err
		}
		if cat != nil {
			cats[id] = *cat
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, local, err
	}
	for i := range lines {
		lines[i].CategoryID = cats[lines[i].ItemID]
	}
	return promos, local, nil
}
