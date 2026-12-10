package reports

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Sales reports (doc 13 §5) read sales.daily_sales_summary, which the sales module maintains in the
// posting transaction, net of returns (a return adds negative rows on its own date). Profit by
// product, customer and invoice are the sales module's own reports (sales.ProfitBy*), reused for
// export in catalog.go, not duplicated here.

// Sales dimensions.
const (
	DimDay           = "day"
	DimItem          = "item"
	DimCategory      = "category"
	DimCustomer      = "customer"
	DimSalesperson   = "salesperson"
	DimBranch        = "branch"
	DimPaymentMethod = "payment_method"
)

// SalesDimensions lists the dimensions SalesBy accepts.
var SalesDimensions = []string{DimDay, DimItem, DimCategory, DimCustomer, DimSalesperson, DimBranch, DimPaymentMethod}

// SalesFilter selects the sales to summarise.
type SalesFilter struct {
	CompanyID  uuid.UUID
	Range      Range
	BranchID   uuid.UUID
	ItemID     uuid.UUID
	CustomerID uuid.UUID
	CategoryID uuid.UUID
}

// SalesRow is the sales of one value of the dimension.
type SalesRow struct {
	Key       string       `json:"key"` // date (YYYY-MM-DD), id, or payment method
	Label     string       `json:"label"`
	Code      *string      `json:"code,omitempty"`
	Qty       *dec.Decimal `json:"qty,omitempty"`      // item dimension only (base unit)
	Invoices  *int64       `json:"invoices,omitempty"` // payment-method dimension only
	Revenue   dec.Decimal  `json:"revenue"`
	Cost      *dec.Decimal `json:"cost,omitempty"`
	Profit    *dec.Decimal `json:"profit,omitempty"`
	MarginPct *dec.Decimal `json:"margin_pct,omitempty"`
	SharePct  dec.Decimal  `json:"share_pct"` // of total revenue
}

// SalesTotals are the grand totals of a sales report.
type SalesTotals struct {
	Rows      int64        `json:"rows"`
	Revenue   dec.Decimal  `json:"revenue"`
	Cost      *dec.Decimal `json:"cost,omitempty"`
	Profit    *dec.Decimal `json:"profit,omitempty"`
	MarginPct *dec.Decimal `json:"margin_pct,omitempty"`
}

// revenueCursor is the keyset of reports ordered by revenue (descending) then key.
type revenueCursor struct {
	Rev dec.Decimal `json:"r"`
	Key string      `json:"k"`
}

type salesDim struct {
	key   string // grouping expression over d (summary) and i (item)
	join  string // joins over s.k for the label
	label string
	code  string
	date  bool // ordered by date rather than by revenue
}

var salesDims = map[string]salesDim{
	DimDay:  {key: "d.sale_date", label: "to_char(s.k, 'YYYY-MM-DD')", code: "NULL::text", date: true},
	DimItem: {key: "d.item_id", join: "LEFT JOIN inventory.items x ON x.id = s.k", label: "coalesce(x.name, '?')", code: "x.code"},
	DimCategory: {key: "coalesce(i.category_id, " + nilLot + ")", join: "LEFT JOIN inventory.item_categories x ON x.id = s.k",
		label: "coalesce(x.name, 'Uncategorised')", code: "x.code"},
	DimCustomer: {key: "d.customer_id", join: "LEFT JOIN core.parties x ON x.id = s.k",
		label: "CASE WHEN s.k = " + nilLot + " THEN 'Walk-in' ELSE coalesce(x.name, '?') END", code: "x.code"},
	DimSalesperson: {key: "d.salesperson_id", join: "LEFT JOIN core.users x ON x.id = s.k",
		label: "CASE WHEN s.k = " + nilLot + " THEN 'Unassigned' ELSE coalesce(x.full_name, '?') END", code: "NULL::text"},
	DimBranch: {key: "d.branch_id", join: "LEFT JOIN core.branches x ON x.id = s.k",
		label: "CASE WHEN s.k = " + nilLot + " THEN 'No branch' ELSE coalesce(x.name, '?') END", code: "x.code"},
}

// salesSummarySQL groups the summary by one dimension. Totals are computed before the keyset filter
// so every page carries the same share of total. The placeholders are filled from salesDims.
const salesSummarySQL = `
	WITH s AS (
		SELECT {{key}} AS k, sum(d.qty) qty, sum(d.revenue) revenue, sum(d.cost) cost, sum(d.profit) profit
		FROM sales.daily_sales_summary d
		JOIN inventory.items i ON i.id = d.item_id
		WHERE d.company_id = $1 AND d.sale_date >= $2 AND d.sale_date <= $3
		  AND ($4::uuid IS NULL OR d.branch_id = $4) AND ($5::uuid[] IS NULL OR d.branch_id = ANY($5))
		  AND ($6::uuid IS NULL OR d.item_id = $6) AND ($7::uuid IS NULL OR d.customer_id = $7)
		  AND ($8::uuid IS NULL OR i.category_id = $8)
		GROUP BY 1
		HAVING sum(d.revenue) <> 0 OR sum(d.qty) <> 0 OR sum(d.cost) <> 0),
	tot AS (SELECT count(*) n, coalesce(sum(revenue), 0) revenue, coalesce(sum(cost), 0) cost, coalesce(sum(profit), 0) profit FROM s),
	t AS (
		SELECT s.k::text AS key, {{label}} AS label, {{code}} AS code, s.qty, s.revenue, s.cost, s.profit
		FROM s {{join}})
	SELECT t.key, t.label, t.code, t.qty, t.revenue, t.cost, t.profit, 0::bigint,
	       tot.n, tot.revenue, tot.cost, tot.profit
	FROM t CROSS JOIN tot
	WHERE NOT $9 OR {{keyset}}
	ORDER BY {{order}}
	LIMIT $12`

const (
	keysetByRevenue = "(t.revenue < $10 OR (t.revenue = $10 AND t.key > $11))"
	orderByRevenue  = "t.revenue DESC, t.key"
	keysetByKey     = "(t.key > $11 AND $10::numeric IS NOT NULL)"
	orderByKey      = "t.key"
)

// paymentSQL groups posted invoices of the period by tender. The unpaid part of credit sales is
// shown as "credit": invoices.credit_amount, which returns reduce, so the tenders add up to net sales. Item and category filters do not apply (a payment covers the whole invoice).
const paymentSQL = `
	WITH inv AS (
		SELECT v.id, v.credit_amount FROM sales.invoices v
		WHERE v.company_id = $1 AND v.doc_date >= $2 AND v.doc_date <= $3 AND v.status = 'posted'
		  AND ($4::uuid IS NULL OR v.branch_id = $4) AND ($5::uuid[] IS NULL OR v.branch_id = ANY($5))
		  AND ($6::uuid IS NULL OR $6 IS NOT NULL) AND ($7::uuid IS NULL OR v.customer_id = $7)
		  AND ($8::uuid IS NULL OR $8 IS NOT NULL)),
	s AS (
		SELECT p.method AS k, sum(p.amount) revenue, count(DISTINCT p.invoice_id) n
		FROM inv JOIN sales.invoice_payments p ON p.invoice_id = inv.id
		GROUP BY p.method
		UNION ALL
		SELECT 'credit', sum(inv.credit_amount), count(*) FROM inv WHERE inv.credit_amount > 0
		HAVING count(*) > 0),
	tot AS (SELECT count(*) n, coalesce(sum(revenue), 0) revenue FROM s),
	t AS (SELECT s.k AS key, s.revenue, s.n FROM s)
	SELECT t.key, initcap(replace(t.key, '_', ' ')), NULL::text, NULL::numeric, t.revenue, NULL::numeric, NULL::numeric, t.n,
	       tot.n, tot.revenue, NULL::numeric, NULL::numeric
	FROM t CROSS JOIN tot
	WHERE NOT $9 OR ` + keysetByRevenue + `
	ORDER BY ` + orderByRevenue + `
	LIMIT $12`

func salesSQL(dim string) (string, bool, error) {
	if dim == DimPaymentMethod {
		return paymentSQL, false, nil
	}
	d, ok := salesDims[dim]
	if !ok {
		return "", false, apperr.Validation("invalid_dimension", "Unknown sales dimension %q. Use one of: %s.", dim, strings.Join(SalesDimensions, ", "))
	}
	keyset, order := keysetByRevenue, orderByRevenue
	if d.date {
		keyset, order = keysetByKey, orderByKey
	}
	return strings.NewReplacer("{{key}}", d.key, "{{label}}", d.label, "{{code}}", d.code, "{{join}}", d.join,
		"{{keyset}}", keyset, "{{order}}", order).Replace(salesSummarySQL), d.date, nil
}

// SalesBy summarises sales of the period by one dimension: day (in date order) or item, category,
// customer, salesperson, branch, payment method (largest revenue first).
func (s *Service) SalesBy(ctx context.Context, dim string, f SalesFilter, pg PageReq) (Page[SalesRow], error) {
	var out Page[SalesRow]
	sql, byDate, err := salesSQL(dim)
	if err != nil {
		return out, err
	}
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return out, err
	}
	var cur revenueCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	showCost, showProfit := can(ctx, PermCostView), can(ctx, PermProfitView)
	var tot SalesTotals
	var totCost, totProfit *dec.Decimal
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, co, rg.From, rg.To, nullUUID(f.BranchID), scopeBranches(ctx), nullUUID(f.ItemID),
			nullUUID(f.CustomerID), nullUUID(f.CategoryID), after, cur.Rev, cur.Key, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (SalesRow, error) {
			var x SalesRow
			var qty, cost, profit *dec.Decimal
			var n int64
			if err := r.Scan(&x.Key, &x.Label, &x.Code, &qty, &x.Revenue, &cost, &profit, &n,
				&tot.Rows, &tot.Revenue, &totCost, &totProfit); err != nil {
				return x, err
			}
			if dim == DimItem {
				x.Qty = qty
			}
			if dim == DimPaymentMethod {
				x.Invoices = &n
			}
			x.SharePct = pct(x.Revenue, tot.Revenue)
			if cost != nil && showCost {
				x.Cost = cost
			}
			if profit != nil && showProfit {
				x.Profit = profit
				m := pct(*profit, x.Revenue)
				x.MarginPct = &m
			}
			return x, nil
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x SalesRow) any {
		if byDate {
			return revenueCursor{Rev: dec.Zero, Key: x.Key}
		}
		return revenueCursor{Rev: x.Revenue, Key: x.Key}
	})
	if !after {
		if totCost != nil && showCost {
			tot.Cost = totCost
		}
		if totProfit != nil && showProfit {
			tot.Profit = totProfit
			m := pct(*totProfit, tot.Revenue)
			tot.MarginPct = &m
		}
		out.Totals = tot
	}
	return out, nil
}

// pct is a / b × 100 rounded to 2 places (0 when b is 0).
func pct(a, b dec.Decimal) dec.Decimal {
	if b.IsZero() {
		return dec.Zero
	}
	return a.Mul(dec.I(100)).Div(b).Round(2)
}

// HeatCell is the sales of one weekday and hour.
type HeatCell struct {
	Weekday int          `json:"weekday"` // 1 = Monday … 7 = Sunday (ISO)
	Hour    int          `json:"hour"`    // 0–23
	Qty     dec.Decimal  `json:"qty"`
	Revenue dec.Decimal  `json:"revenue"`
	Profit  *dec.Decimal `json:"profit,omitempty"`
}

// Heatmap is sales by weekday and hour, with the busiest cell.
type Heatmap struct {
	From  string     `json:"from"`
	To    string     `json:"to"`
	Cells []HeatCell `json:"cells"` // only cells with sales, ordered by weekday then hour
	Peak  *HeatCell  `json:"peak"`
}

const heatmapSQL = `
	SELECT extract(isodow FROM d.sale_date)::int, d.sale_hour, sum(d.qty), sum(d.revenue), sum(d.profit)
	FROM sales.daily_sales_summary d
	WHERE d.company_id = $1 AND d.sale_date >= $2 AND d.sale_date <= $3
	  AND ($4::uuid IS NULL OR d.branch_id = $4) AND ($5::uuid[] IS NULL OR d.branch_id = ANY($5))
	  AND ($6::uuid IS NULL OR d.item_id = $6)
	GROUP BY 1, 2
	HAVING sum(d.revenue) <> 0 OR sum(d.qty) <> 0
	ORDER BY 1, 2`

// SalesHeatmap returns revenue by weekday and hour for the period (at most 168 cells).
func (s *Service) SalesHeatmap(ctx context.Context, f SalesFilter) (Heatmap, error) {
	var out Heatmap
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return out, err
	}
	out.From, out.To = rg.From.Format(time.DateOnly), rg.To.Format(time.DateOnly)
	showProfit := can(ctx, PermProfitView)
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, heatmapSQL, co, rg.From, rg.To, nullUUID(f.BranchID), scopeBranches(ctx), nullUUID(f.ItemID))
		if err != nil {
			return err
		}
		out.Cells, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (HeatCell, error) {
			var c HeatCell
			var profit dec.Decimal
			err := r.Scan(&c.Weekday, &c.Hour, &c.Qty, &c.Revenue, &profit)
			if showProfit {
				c.Profit = &profit
			}
			return c, err
		})
		return err
	})
	if err != nil {
		return out, err
	}
	if out.Cells == nil {
		out.Cells = []HeatCell{}
	}
	for i := range out.Cells {
		if out.Peak == nil || out.Cells[i].Revenue.GreaterThan(out.Peak.Revenue) {
			out.Peak = &out.Cells[i]
		}
	}
	return out, nil
}
