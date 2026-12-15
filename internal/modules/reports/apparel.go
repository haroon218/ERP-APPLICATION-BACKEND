package reports

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Apparel reports (X6, ADR-0051).

// SellThroughRow is one style (a template item with its variants, or a plain item) in the period. Sell-through is
// sold ÷ (sold + on hand at the end): the share of what was there to sell that sold.
type SellThroughRow struct {
	Code        string      `json:"code"`
	Style       string      `json:"style"`
	Season      string      `json:"season"`
	Collection  string      `json:"collection"`
	Received    dec.Decimal `json:"received"`
	Sold        dec.Decimal `json:"sold"`
	OnHand      dec.Decimal `json:"on_hand"`
	SellThrough dec.Decimal `json:"sell_through"`
	Sales       dec.Decimal `json:"sales"`
}

// Styles with variants are counted through their variants (the style itself holds no stock).
const sellThroughSQL = `
	WITH m AS (
		SELECT coalesce(i.template_id, i.id) AS style_id, sm.move_type, sm.qty, sm.move_date, sm.state
		FROM inventory.stock_moves sm JOIN inventory.items i ON i.id = sm.item_id
		WHERE sm.company_id = $1 AND sm.move_date <= $3
	)
	SELECT s.code, s.name, coalesce(s.season, ''), coalesce(s.collection, ''),
	       coalesce(sum(m.qty) FILTER (WHERE m.move_date >= $2 AND m.move_type IN ('purchase', 'purchase_return', 'opening')), 0),
	       coalesce(-sum(m.qty) FILTER (WHERE m.move_date >= $2 AND m.move_type IN ('sale', 'sale_return')), 0),
	       coalesce(sum(m.qty) FILTER (WHERE m.state = 'available'), 0),
	       coalesce((SELECT sum(l.line_total - l.returned_amount) FROM sales.invoice_lines l JOIN sales.invoices iv ON iv.id = l.invoice_id
	                 JOIN inventory.items li ON li.id = l.item_id
	                 WHERE iv.company_id = $1 AND iv.status = 'posted' AND iv.doc_date BETWEEN $2 AND $3 AND coalesce(li.template_id, li.id) = s.id), 0)
	FROM m JOIN inventory.items s ON s.id = m.style_id
	WHERE ($4 = '' OR s.season = $4) AND ($5 = '' OR s.collection = $5) AND ($6::uuid IS NULL OR s.category_id = $6)
	GROUP BY s.id, s.code, s.name, s.season, s.collection
	HAVING sum(abs(m.qty)) FILTER (WHERE m.move_date >= $2) > 0 OR sum(m.qty) FILTER (WHERE m.state = 'available') <> 0
	ORDER BY s.code`

func init() {
	wrap(listReport{ID: "inventory.sell_through", Title: "Sell-through by style", Permission: PermInventory,
		Header: []string{"Code", "Style", "Season", "Collection", "Received", "Sold", "On hand", "Sell-through %", "Sales"}},
		func(ctx context.Context, s *Service, p Params) ([]SellThroughRow, any, error) {
			rg, err := p.rangeOf()
			if err != nil {
				return nil, nil, err
			}
			categoryID, err := p.uuid("category_id")
			if err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			if rg, err = defaultRange(rg); err != nil {
				return nil, nil, err
			}
			out := []SellThroughRow{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, sellThroughSQL, co, rg.From, rg.To, p.str("season"), p.str("collection"), nullUUID(categoryID))
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (SellThroughRow, error) {
					var x SellThroughRow
					err := r.Scan(&x.Code, &x.Style, &x.Season, &x.Collection, &x.Received, &x.Sold, &x.OnHand, &x.Sales)
					return x, err
				})
				return err
			})
			var sold, onHand dec.Decimal
			for i := range out {
				x := &out[i]
				x.Sales = dec.Money(x.Sales)
				x.SellThrough = dec.Zero
				if base := x.Sold.Add(x.OnHand); base.IsPositive() {
					x.SellThrough = dec.Div(x.Sold.Mul(dec.I(100)), base).Round(2)
				}
				sold, onHand = sold.Add(x.Sold), onHand.Add(x.OnHand)
			}
			tot := map[string]any{"sold": sold, "on_hand": onHand, "sell_through": dec.Zero}
			if base := sold.Add(onHand); base.IsPositive() {
				tot["sell_through"] = dec.Div(sold.Mul(dec.I(100)), base).Round(2)
			}
			return out, tot, err
		},
		func(x SellThroughRow) []string {
			return []string{x.Code, x.Style, x.Season, x.Collection, ds(x.Received), ds(x.Sold), ds(x.OnHand), ds(x.SellThrough), ds(x.Sales)}
		})
}
