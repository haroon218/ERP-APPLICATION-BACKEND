package sales

import (
	"context"
	"strings"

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
func expandModifiers(ctx context.Context, tx pgx.Tx, lines []SaleLine) ([]SaleLine, error) {
	ids := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		if !l.trustedPrice {
			ids = append(ids, l.ItemID)
		}
	}
	if len(ids) == 0 {
		return lines, nil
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
	return out, nil
}
