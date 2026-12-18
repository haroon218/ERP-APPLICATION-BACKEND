package reports

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Batch yield (process manufacturing, X9, ADR-0055): each batch made from a recipe in the period: the batch size
// the ingredients were issued for, what was made, the yield (made ÷ batch size), the by-products that came out
// with it, the batch cost and the cost of one unit of the product.

// BatchYieldRow is one batch.
type BatchYieldRow struct {
	Date       string      `json:"date"`
	DocNo      string      `json:"doc_no"`
	Code       string      `json:"code"`
	Name       string      `json:"name"`
	Planned    dec.Decimal `json:"planned_qty"`
	Made       dec.Decimal `json:"made_qty"`
	YieldPct   dec.Decimal `json:"yield_percent"`
	Byproducts dec.Decimal `json:"byproduct_qty"`
	Cost       dec.Decimal `json:"cost"`
	UnitCost   dec.Decimal `json:"unit_cost"`
}

// batchYieldSQL: $1 company, $2 from, $3 to, $4 item (optional).
const batchYieldSQL = `
	SELECT to_char(t.doc_date, 'YYYY-MM-DD'), t.doc_no, i.code, i.name, t.planned_qty, mo.qty, t.yield_pct,
	       (SELECT coalesce(sum(o.qty), 0) FROM mfg.transformation_outputs o WHERE o.transformation_id = t.id AND NOT o.is_waste) - mo.qty,
	       t.output_cost, mo.cost_total
	FROM mfg.transformations t` + mainOutput + `
	JOIN inventory.items i ON i.id = mo.item_id
	WHERE t.company_id = $1 AND t.doc_date BETWEEN $2 AND $3 AND t.status = 'posted' AND t.kind = 'assemble' AND t.planned_qty IS NOT NULL
	  AND ($4::uuid IS NULL OR mo.item_id = $4)
	ORDER BY t.doc_date, t.doc_no LIMIT 1000`

func init() {
	wrap(listReport{ID: "mfg.batch_yield", Title: "Batch yield", Permission: PermMfg,
		Header: []string{"Date", "Batch", "Code", "Product", "Batch size", "Made", "Yield %", "By-products", "Batch cost", "Cost per unit"}},
		func(ctx context.Context, s *Service, p Params) ([]BatchYieldRow, any, error) {
			rg, err := p.rangeOf()
			if err != nil {
				return nil, nil, err
			}
			itemID, err := p.uuid("item_id")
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
			out := []BatchYieldRow{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, batchYieldSQL, co, rg.From, rg.To, nullUUID(itemID))
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (BatchYieldRow, error) {
					var x BatchYieldRow
					var unit dec.Decimal
					err := r.Scan(&x.Date, &x.DocNo, &x.Code, &x.Name, &x.Planned, &x.Made, &x.YieldPct, &x.Byproducts, &x.Cost, &unit)
					if x.Made.IsPositive() {
						x.UnitCost = dec.Money(dec.Div(unit, x.Made))
					}
					x.YieldPct, x.Cost = x.YieldPct.Round(2), dec.Money(x.Cost)
					return x, err
				})
				return err
			})
			var planned, made, cost dec.Decimal
			for _, x := range out {
				planned, made, cost = planned.Add(x.Planned), made.Add(x.Made), cost.Add(x.Cost)
			}
			return out, map[string]any{"planned_qty": planned, "made_qty": made, "cost": cost, "yield_percent": sharePct(made, planned)}, err
		},
		func(x BatchYieldRow) []string {
			return []string{x.Date, x.DocNo, x.Code, x.Name, ds(x.Planned), ds(x.Made), ds(x.YieldPct), ds(x.Byproducts), ds(x.Cost), ds(x.UnitCost)}
		})
}
