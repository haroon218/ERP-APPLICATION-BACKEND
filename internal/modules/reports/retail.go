package reports

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Retail reports (X1, ADR-0047): what each promotion gave away, and shrinkage: stock lost (damaged,
// expired, stolen or missing at a count) by reason, against the period's sales. Category margin is
// sales.by_category; cashier performance, the hourly heat map, ABC and slow movers were already there.

// ---- promotions ----

// PromotionUseRow is one promotion's effect at the till.
type PromotionUseRow struct {
	Name     string      `json:"name"`
	Kind     string      `json:"kind"`
	Receipts int64       `json:"receipts"`
	Qty      dec.Decimal `json:"qty"`
	Discount dec.Decimal `json:"discount"`
	Sales    dec.Decimal `json:"sales"` // the promoted lines after the discount, without tax
}

const promotionUseSQL = `
	SELECT p.name, p.kind, count(DISTINCT i.id), sum(u.qty), sum(u.discount), sum(l.line_total)
	` + posReceipts + ` AND i.status = 'posted'
	GROUP BY p.id, p.name, p.kind ORDER BY 5 DESC, 1`

// PromotionUses lists the promotions given on posted receipts in the period.
func (s *Service) PromotionUses(ctx context.Context, f POSFilter) ([]PromotionUseRow, any, error) {
	sql := replaceOnce(promotionUseSQL, "JOIN pos.terminals t ON t.id = r.terminal_id", `JOIN pos.terminals t ON t.id = r.terminal_id
	JOIN pos.promotion_uses u ON u.invoice_id = i.id
	JOIN inventory.promotions p ON p.id = u.promotion_id
	JOIN sales.invoice_lines l ON l.invoice_id = i.id AND l.doc_date = i.doc_date AND l.line_no = u.line_no`)
	rows, err := restaurantRows(ctx, s, f, sql, func(r pgx.CollectableRow) (PromotionUseRow, error) {
		var x PromotionUseRow
		err := r.Scan(&x.Name, &x.Kind, &x.Receipts, &x.Qty, &x.Discount, &x.Sales)
		return x, err
	})
	var disc, sales dec.Decimal
	for _, x := range rows {
		disc, sales = disc.Add(x.Discount), sales.Add(x.Sales)
	}
	return rows, map[string]any{"discount": disc, "sales": sales}, err
}

// ---- shrinkage ----

// ShrinkageFilter selects the shrinkage report.
type ShrinkageFilter struct {
	CompanyID   uuid.UUID
	Range       Range
	WarehouseID uuid.UUID
}

// ShrinkageRow is the stock lost for one reason. Found stock (a count over the books) is its own row
// with a negative loss.
type ShrinkageRow struct {
	Reason   string      `json:"reason"`
	Lines    int64       `json:"lines"`
	Qty      dec.Decimal `json:"qty"`
	Value    dec.Decimal `json:"value"`
	SharePct dec.Decimal `json:"share_pct"` // of the net loss
}

// ShrinkageTotals compare the loss with the period's sales.
type ShrinkageTotals struct {
	Lost        dec.Decimal `json:"lost"`
	Found       dec.Decimal `json:"found"`
	NetLoss     dec.Decimal `json:"net_loss"`
	Sales       dec.Decimal `json:"sales"`
	PctOfSales  dec.Decimal `json:"pct_of_sales"`
	Adjustments int64       `json:"adjustments"`
}

// Posted adjustments, write-offs and counts (opening stock is not shrinkage). Value is signed: a loss is
// positive, found stock negative.
const shrinkageSQL = `
	SELECT coalesce(rl.name, rd.name, CASE WHEN l.qty_delta < 0 THEN 'Missing (no reason)' ELSE 'Found (no reason)' END),
	       count(*), sum(-l.qty_delta), sum(CASE WHEN l.qty_delta < 0 THEN l.value ELSE -l.value END), count(DISTINCT a.id)
	FROM inventory.adjustments a
	JOIN inventory.adjustment_lines l ON l.adjustment_id = a.id
	LEFT JOIN inventory.reason_codes rl ON rl.id = l.reason_code_id
	LEFT JOIN inventory.reason_codes rd ON rd.id = a.reason_code_id
	WHERE a.company_id = $1 AND a.doc_date >= $2 AND a.doc_date <= $3 AND a.status = 'posted' AND a.kind <> 'opening'
	  AND ($4::uuid IS NULL OR a.warehouse_id = $4) AND ($5::uuid[] IS NULL OR a.warehouse_id = ANY($5))
	GROUP BY 1 ORDER BY 4 DESC, 1`

const shrinkageSalesSQL = `
	SELECT coalesce(sum(i.total - i.tax_total), 0) FROM sales.invoices i
	WHERE i.company_id = $1 AND i.doc_date >= $2 AND i.doc_date <= $3 AND i.status = 'posted'
	  AND ($4::uuid IS NULL OR i.warehouse_id = $4) AND ($5::uuid[] IS NULL OR i.warehouse_id = ANY($5))`

// Shrinkage sums the stock lost and found by reason over the period, with the loss as a share of sales.
func (s *Service) Shrinkage(ctx context.Context, f ShrinkageFilter) ([]ShrinkageRow, any, error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return nil, nil, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return nil, nil, err
	}
	args := []any{co, rg.From, rg.To, nullUUID(f.WarehouseID), scopeWarehouses(ctx)}
	var out []ShrinkageRow
	var t ShrinkageTotals
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, shrinkageSQL, args...)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ShrinkageRow, error) {
			var x ShrinkageRow
			var docs int64
			err := r.Scan(&x.Reason, &x.Lines, &x.Qty, &x.Value, &docs)
			t.Adjustments += docs
			return x, err
		})
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, shrinkageSalesSQL, args...).Scan(&t.Sales)
	})
	if out == nil {
		out = []ShrinkageRow{}
	}
	for _, x := range out {
		if x.Value.IsNegative() {
			t.Found = t.Found.Sub(x.Value)
		} else {
			t.Lost = t.Lost.Add(x.Value)
		}
	}
	t.NetLoss = t.Lost.Sub(t.Found)
	t.PctOfSales = share(t.NetLoss, t.Sales)
	for i := range out {
		out[i].SharePct = share(out[i].Value, t.NetLoss)
	}
	return out, t, err
}

func init() {
	wrap(listReport{ID: "pos.promotions", Title: "Promotions given", Permission: PermPOS,
		Header: []string{"Promotion", "Kind", "Receipts", "Qty", "Discount", "Sales"}},
		func(ctx context.Context, s *Service, p Params) ([]PromotionUseRow, any, error) {
			f, err := posFilterFrom(p)
			if err != nil {
				return nil, nil, err
			}
			return s.PromotionUses(ctx, f)
		},
		func(x PromotionUseRow) []string {
			return []string{x.Name, strings.ReplaceAll(x.Kind, "_", " "), i64(x.Receipts), ds(x.Qty), ds(x.Discount), ds(x.Sales)}
		})
	wrap(listReport{ID: "inventory.shrinkage", Title: "Shrinkage", Permission: PermInventory,
		Header: []string{"Reason", "Lines", "Qty", "Value", "Share %"}},
		func(ctx context.Context, s *Service, p Params) ([]ShrinkageRow, any, error) {
			var f ShrinkageFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return nil, nil, err
			}
			if f.WarehouseID, err = p.uuid("warehouse_id"); err != nil {
				return nil, nil, err
			}
			return s.Shrinkage(ctx, f)
		},
		func(x ShrinkageRow) []string {
			return []string{x.Reason, i64(x.Lines), ds(x.Qty), ds(x.Value), ds(x.SharePct)}
		})
}
