package reports

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Bakery reports (X4, ADR-0053).

// BakeWasteRow is one item made in the period: made (baked), sold (less returns), wasted (written off), the waste
// as a share of what was made, the cost of the waste and the sales value.
type BakeWasteRow struct {
	Code        string      `json:"code"`
	Name        string      `json:"name"`
	Made        dec.Decimal `json:"made"`
	Sold        dec.Decimal `json:"sold"`
	Wasted      dec.Decimal `json:"wasted"`
	WastePct    dec.Decimal `json:"waste_percent"`
	WastedValue dec.Decimal `json:"wasted_value"`
	Sales       dec.Decimal `json:"sales"`
}

const bakeWasteSQL = `
	WITH m AS (
		SELECT sm.item_id, sm.move_type, sm.qty, sm.value, (a.id IS NOT NULL) AS written_off
		FROM inventory.stock_moves sm
		LEFT JOIN inventory.adjustments a ON sm.source_type = 'inventory.adjustment' AND a.id = sm.source_id AND a.kind = 'write_off'
		WHERE sm.company_id = $1 AND sm.move_date BETWEEN $2 AND $3
		  AND sm.move_type IN ('produce', 'sale', 'sale_return', 'adjust_out')
	)
	SELECT i.code, i.name,
	       coalesce(sum(m.qty) FILTER (WHERE m.move_type = 'produce'), 0),
	       coalesce(-sum(m.qty) FILTER (WHERE m.move_type IN ('sale', 'sale_return')), 0),
	       coalesce(-sum(m.qty) FILTER (WHERE m.move_type = 'adjust_out' AND m.written_off), 0),
	       coalesce(-sum(m.value) FILTER (WHERE m.move_type = 'adjust_out' AND m.written_off), 0),
	       coalesce((SELECT sum(l.line_total - l.returned_amount) FROM sales.invoice_lines l JOIN sales.invoices iv ON iv.id = l.invoice_id
	                 WHERE iv.company_id = $1 AND iv.status = 'posted' AND iv.doc_date BETWEEN $2 AND $3 AND l.item_id = i.id), 0)
	FROM m JOIN inventory.items i ON i.id = m.item_id
	WHERE ($4::uuid IS NULL OR i.category_id = $4)
	GROUP BY i.id, i.code, i.name
	HAVING coalesce(sum(m.qty) FILTER (WHERE m.move_type = 'produce'), 0) > 0
	ORDER BY i.code`

func init() {
	wrap(listReport{ID: "mfg.bake_waste", Title: "Made, sold and wasted", Permission: PermInventory,
		Header: []string{"Code", "Item", "Made", "Sold", "Wasted", "Waste %", "Wasted cost", "Sales"}},
		func(ctx context.Context, s *Service, p Params) ([]BakeWasteRow, any, error) {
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
			out := []BakeWasteRow{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, bakeWasteSQL, co, rg.From, rg.To, nullUUID(categoryID))
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (BakeWasteRow, error) {
					var x BakeWasteRow
					err := r.Scan(&x.Code, &x.Name, &x.Made, &x.Sold, &x.Wasted, &x.WastedValue, &x.Sales)
					return x, err
				})
				return err
			})
			var made, wasted, value, sales dec.Decimal
			for i := range out {
				x := &out[i]
				x.WastedValue, x.Sales = dec.Money(x.WastedValue), dec.Money(x.Sales)
				x.WastePct = dec.Zero
				if x.Made.IsPositive() {
					x.WastePct = dec.Div(x.Wasted.Mul(dec.I(100)), x.Made).Round(2)
				}
				made, wasted, value, sales = made.Add(x.Made), wasted.Add(x.Wasted), value.Add(x.WastedValue), sales.Add(x.Sales)
			}
			tot := map[string]any{"made": made, "wasted": wasted, "wasted_value": value, "sales": sales, "waste_percent": dec.Zero}
			if made.IsPositive() {
				tot["waste_percent"] = dec.Div(wasted.Mul(dec.I(100)), made).Round(2)
			}
			return out, tot, err
		},
		func(x BakeWasteRow) []string {
			return []string{x.Code, x.Name, ds(x.Made), ds(x.Sold), ds(x.Wasted), ds(x.WastePct), ds(x.WastedValue), ds(x.Sales)}
		})
}
