package sales

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// expandModifiers turns the menu choices of each line into what posting understands (R1, ADR-0038):
// price-only options add to the line's unit price (modDelta) and are listed in its note; an option
// that sells an item becomes a child line right after its line, at the option's price, so stock,
// cost and revenue post like any line. A line without choices whose item has a required group is
// refused, except lines carried from an earlier document (an order, an approval note).
//
// A deal (R2, ADR-0039) works the same way, except that its parts (options of a slot group) are sold
// at 0 with any upgrade charge added to the deal's price; a deal outside its days, hours or dates is
// refused at the moment of the sale.
func expandModifiers(ctx context.Context, tx pgx.Tx, lines []SaleLine, at time.Time) ([]SaleLine, error) {
	ids := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		if !l.trustedPrice {
			ids = append(ids, l.ItemID)
		}
	}
	if len(ids) == 0 {
		return lines, nil
	}
	if err := inventory.CheckDeals(ctx, tx, ids, at); err != nil {
		return nil, err
	}
	// Items whose menu asks for something (any active group): only those need a closer look.
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT l.item_id, i.name, bool_or(g.min_choices > 0) OVER (PARTITION BY l.item_id)
		FROM inventory.item_modifier_groups l
		JOIN inventory.modifier_groups g ON g.id = l.group_id AND g.is_active
		JOIN inventory.items i ON i.id = l.item_id
		WHERE l.item_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	type menuItem struct {
		name     string
		required bool
	}
	menu := map[uuid.UUID]menuItem{}
	for rows.Next() {
		var id uuid.UUID
		var m menuItem
		if err := rows.Scan(&id, &m.name, &m.required); err != nil {
			rows.Close()
			return nil, err
		}
		menu[id] = m
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]SaleLine, 0, len(lines))
	for i, l := range lines {
		m, onMenu := menu[l.ItemID]
		if l.trustedPrice || (!onMenu && len(l.Modifiers) == 0) {
			out = append(out, l)
			continue
		}
		if !onMenu {
			return nil, apperr.Validation("bad_modifier", "line %d: the item has no menu choices", i+1)
		}
		if len(l.Modifiers) == 0 && !m.required {
			out = append(out, l)
			continue
		}
		if l.Amount.IsPositive() {
			return nil, apperr.Validation("bad_amount_line", "line %d: a line with menu choices cannot be sold by amount", i+1)
		}
		chosen, err := inventory.ResolveModifiers(ctx, tx, l.ItemID, m.name, l.Modifiers)
		if err != nil {
			return nil, err
		}
		qty := l.Qty
		if qty.IsZero() {
			qty = dec.I(1)
		}
		var names []string
		var children []SaleLine
		delta := dec.Zero
		for _, o := range chosen {
			if o.ItemID == uuid.Nil {
				delta = delta.Add(o.Price)
				names = append(names, o.Name)
				continue
			}
			if o.Slot {
				// A deal's part: stock and cost leave with it; the money stays on the deal.
				delta = delta.Add(o.Price)
				zero := dec.Zero
				children = append(children, SaleLine{ItemID: o.ItemID, Qty: o.Qty.Mul(qty), UnitPrice: &zero,
					trustedPrice: true, modOptionID: o.ID, dealPart: true})
				continue
			}
			price := o.Price
			if !o.Qty.Equal(dec.I(1)) {
				price = dec.Div(o.Price, o.Qty)
			}
			children = append(children, SaleLine{ItemID: o.ItemID, Qty: o.Qty.Mul(qty), UnitPrice: &price, Note: o.Name,
				trustedPrice: true, modOptionID: o.ID})
		}
		l.modDelta = delta
		if len(names) > 0 {
			note := strings.Join(names, ", ")
			if strings.TrimSpace(l.Note) != "" {
				note += "; " + strings.TrimSpace(l.Note)
			}
			l.Note = note
		}
		out = append(out, l)
		parent := len(out) // 1-based index of the line just added
		for _, c := range children {
			c.parentIdx = parent
			out = append(out, c)
		}
	}
	return out, weighDealParts(ctx, tx, out)
}

// weighDealParts gives each deal part its list value (list price × quantity), which splits the deal's
// revenue between its parts.
func weighDealParts(ctx context.Context, tx pgx.Tx, lines []SaleLine) error {
	var partIDs []uuid.UUID
	for _, l := range lines {
		if l.dealPart {
			partIDs = append(partIDs, l.ItemID)
		}
	}
	if len(partIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id, sale_price FROM inventory.items WHERE id = ANY($1)`, partIDs)
	if err != nil {
		return err
	}
	price := map[uuid.UUID]dec.Decimal{}
	for rows.Next() {
		var id uuid.UUID
		var p dec.Decimal
		if err := rows.Scan(&id, &p); err != nil {
			rows.Close()
			return err
		}
		price[id] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range lines {
		if lines[i].dealPart {
			lines[i].dealWeight = price[lines[i].ItemID].Mul(lines[i].Qty)
		}
	}
	return nil
}

// setDealShares splits each deal line's revenue (without tax, after its discount) between its parts by
// their list values, rounding to the cent with the remainder on the last part, and stores it on the parts.
// Parts that all list at 0 share equally.
func setDealShares(ctx context.Context, tx pgx.Tx, preps []linePrep, lines []lineOut) error {
	parts := map[int][]int{} // parent index (0-based) → its deal parts
	for i, p := range preps {
		if p.in.dealPart && p.in.parentIdx > 0 {
			parts[p.in.parentIdx-1] = append(parts[p.in.parentIdx-1], i)
		}
	}
	for parent, kids := range parts {
		total := lines[parent].res.LineTotal
		weight := dec.Zero
		for _, k := range kids {
			weight = weight.Add(preps[k].in.dealWeight)
		}
		left := total
		for n, k := range kids {
			share := left
			if n < len(kids)-1 {
				if weight.IsPositive() {
					share = dec.Div(total.Mul(preps[k].in.dealWeight), weight).Round(2)
				} else {
					share = dec.Div(total, dec.I(int64(len(kids)))).Round(2)
				}
			}
			left = left.Sub(share)
			if _, err := tx.Exec(ctx, `UPDATE sales.invoice_lines SET deal_share = $2, below_cost = $3 WHERE id = $1`, lines[k].res.ID, share, share.LessThan(lines[k].res.CostTotal)); err != nil {
				return err
			}
			lines[k].res.DealShare = &share
			// A part's own price is zero; it is below cost only when its share of the deal is.
			lines[k].res.BelowCost = share.LessThan(lines[k].res.CostTotal)
		}
	}
	return nil
}
