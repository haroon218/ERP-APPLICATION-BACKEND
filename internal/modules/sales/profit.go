package sales

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
)

// Profit reports read the cost stored on each invoice line at the moment of sale, so they never
// recompute history. Returns are taken off the line they belong to (quantity, revenue and cost),
// and late cost corrections (sales.profit_adjustments) are added to the cost.

// ProfitFilter selects sales by invoice date. All fields except CompanyID are optional.
type ProfitFilter struct {
	CompanyID  uuid.UUID
	From       time.Time
	To         time.Time
	CustomerID uuid.UUID
	ItemID     uuid.UUID
	InvoiceID  uuid.UUID
}

// ProfitRow is one row of a profit report. Which identifying fields are set depends on the report.
type ProfitRow struct {
	InvoiceID    uuid.UUID   `json:"invoice_id,omitempty"`
	LineID       uuid.UUID   `json:"line_id,omitempty"`
	DocNo        string      `json:"doc_no,omitempty"`
	DocDate      *time.Time  `json:"doc_date,omitempty"`
	ItemID       uuid.UUID   `json:"item_id,omitempty"`
	ItemName     string      `json:"item_name,omitempty"`
	CustomerID   uuid.UUID   `json:"customer_id,omitempty"`
	CustomerName string      `json:"customer_name,omitempty"`
	Qty          dec.Decimal `json:"qty"`      // net of returns, base unit
	Revenue      dec.Decimal `json:"revenue"`  // net of returns and discounts
	Cost         dec.Decimal `json:"cost"`     // net of returns
	Profit       dec.Decimal `json:"profit"`   // revenue − cost
	Returned     dec.Decimal `json:"returned"` // revenue given back by returns
}

// The net figures of one invoice line.
const profitLineExpr = `
	(l.qty - l.returned_qty) AS qty,
	` + lineRevenue + ` AS revenue,
	(l.cost_total - l.returned_cost - coalesce(pa.amount, 0)) AS cost,
	l.returned_amount AS returned`

// The invoice tables are partitioned by month on doc_date (ADR-0010). Lines join their invoice on
// (id, doc_date) and both sides carry the date bounds as plain comparisons, so only the partitions
// of the period are read.
const profitFrom = `
	FROM sales.invoice_lines l
	JOIN sales.invoices v ON v.id = l.invoice_id AND v.doc_date = l.doc_date
	JOIN inventory.items i ON i.id = l.item_id
	LEFT JOIN core.parties p ON p.id = v.customer_id
	LEFT JOIN (
		SELECT invoice_line_id, sum(amount) AS amount FROM sales.profit_adjustments
		WHERE company_id = $1 AND invoice_doc_date >= coalesce($2::date, '-infinity'::date) AND invoice_doc_date <= coalesce($3::date, 'infinity'::date)
		GROUP BY invoice_line_id) pa ON pa.invoice_line_id = l.id
	WHERE v.company_id = $1 AND l.company_id = $1 AND v.status = 'posted'
	  AND v.doc_date >= coalesce($2::date, '-infinity'::date) AND v.doc_date <= coalesce($3::date, 'infinity'::date)
	  AND l.doc_date >= coalesce($2::date, '-infinity'::date) AND l.doc_date <= coalesce($3::date, 'infinity'::date)
	  AND ($4::uuid IS NULL OR v.customer_id = $4) AND ($5::uuid IS NULL OR l.item_id = $5) AND ($6::uuid IS NULL OR v.id = $6)`

// Returns without an invoice (valued at the item's cost on the day) count as negative sales on the
// day of the return in the product and customer reports. They never match an invoice filter.
const noInvoiceReturnCols = `
	(-rl.qty) AS qty, (-rl.line_total) AS revenue, (-rl.cost_total) AS cost, rl.line_total AS returned`

const noInvoiceReturnFrom = `
	FROM sales.sales_return_lines rl
	JOIN sales.sales_returns r ON r.id = rl.sales_return_id
	JOIN inventory.items i ON i.id = rl.item_id
	LEFT JOIN core.parties p ON p.id = r.customer_id
	WHERE r.company_id = $1 AND r.invoice_id IS NULL AND r.status = 'posted'
	  AND r.doc_date >= coalesce($2::date, '-infinity'::date) AND r.doc_date <= coalesce($3::date, 'infinity'::date)
	  AND ($4::uuid IS NULL OR r.customer_id = $4) AND ($5::uuid IS NULL OR rl.item_id = $5) AND $6::uuid IS NULL`

func (s *Service) profitQuery(ctx context.Context, f ProfitFilter, sql string, scan func(pgx.Rows) (ProfitRow, error)) ([]ProfitRow, error) {
	f.CompanyID = s.company(ctx, f.CompanyID)
	var out []ProfitRow
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, f.CompanyID, nullDate(f.From), nullDate(f.To), nullUUID(f.CustomerID), nullUUID(f.ItemID), nullUUID(f.InvoiceID))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scan(rows)
			if err != nil {
				return err
			}
			r.Profit = r.Revenue.Sub(r.Cost)
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// ProfitByLine returns the profit of every invoice line.
func (s *Service) ProfitByLine(ctx context.Context, f ProfitFilter) ([]ProfitRow, error) {
	return s.profitQuery(ctx, f, `
		SELECT v.id, l.id, v.doc_no, v.doc_date, l.item_id, i.name, coalesce(v.customer_id, `+zeroUUID+`), coalesce(p.name, ''),`+profitLineExpr+profitFrom+`
		ORDER BY v.doc_date, v.doc_no, l.line_no`,
		func(rows pgx.Rows) (ProfitRow, error) {
			var r ProfitRow
			var d time.Time
			err := rows.Scan(&r.InvoiceID, &r.LineID, &r.DocNo, &d, &r.ItemID, &r.ItemName, &r.CustomerID, &r.CustomerName, &r.Qty, &r.Revenue, &r.Cost, &r.Returned)
			r.DocDate = &d
			return r, err
		})
}

// ProfitByInvoice returns the profit of every invoice.
func (s *Service) ProfitByInvoice(ctx context.Context, f ProfitFilter) ([]ProfitRow, error) {
	return s.profitQuery(ctx, f, `
		SELECT x.invoice_id, x.doc_no, x.doc_date, x.customer_id, x.customer_name, sum(x.qty), sum(x.revenue), sum(x.cost), sum(x.returned)
		FROM (SELECT v.id AS invoice_id, v.doc_no, v.doc_date, coalesce(v.customer_id, `+zeroUUID+`) AS customer_id, coalesce(p.name, '') AS customer_name,`+profitLineExpr+profitFrom+`) x
		GROUP BY x.invoice_id, x.doc_no, x.doc_date, x.customer_id, x.customer_name
		ORDER BY x.doc_date, x.doc_no`,
		func(rows pgx.Rows) (ProfitRow, error) {
			var r ProfitRow
			var d time.Time
			err := rows.Scan(&r.InvoiceID, &r.DocNo, &d, &r.CustomerID, &r.CustomerName, &r.Qty, &r.Revenue, &r.Cost, &r.Returned)
			r.DocDate = &d
			return r, err
		})
}

const lineRevenue = `(l.line_total - l.returned_amount)`

// dealShift moves a deal's price from the deal to the dishes in it, by each dish's share (ADR-0039), so the
// profit of a dish counts what it earned inside deals. The total does not change.
const dealShift = ` + coalesce(l.deal_share * (1 - l.returned_qty / nullif(l.qty, 0)), 0) - coalesce(ds.amount, 0)`

const dealShares = `
	LEFT JOIN (
		SELECT parent_line_id, sum(deal_share * (1 - returned_qty / nullif(qty, 0))) AS amount FROM sales.invoice_lines
		WHERE company_id = $1 AND deal_share IS NOT NULL AND doc_date >= coalesce($2::date, '-infinity'::date) AND doc_date <= coalesce($3::date, 'infinity'::date)
		GROUP BY parent_line_id) ds ON ds.parent_line_id = l.id
	WHERE v.company_id = $1`

// ProfitByProduct returns the profit of every item sold. Returns without an invoice count on the
// day of the return.
func (s *Service) ProfitByProduct(ctx context.Context, f ProfitFilter) ([]ProfitRow, error) {
	return s.profitQuery(ctx, f, `
		SELECT x.item_id, x.item_name, sum(x.qty), sum(x.revenue), sum(x.cost), sum(x.returned)
		FROM (SELECT l.item_id, i.name AS item_name,`+strings.Replace(profitLineExpr, lineRevenue, lineRevenue+dealShift, 1)+strings.Replace(profitFrom, "\n\tWHERE v.company_id = $1", dealShares, 1)+`
			UNION ALL SELECT rl.item_id, i.name,`+noInvoiceReturnCols+noInvoiceReturnFrom+`) x
		GROUP BY x.item_id, x.item_name
		ORDER BY sum(x.revenue) - sum(x.cost) DESC, x.item_name`,
		func(rows pgx.Rows) (ProfitRow, error) {
			var r ProfitRow
			err := rows.Scan(&r.ItemID, &r.ItemName, &r.Qty, &r.Revenue, &r.Cost, &r.Returned)
			return r, err
		})
}

// ProfitByCustomer returns the profit made on every customer (walk-in sales are one row without a
// customer). Returns without an invoice count on the day of the return.
func (s *Service) ProfitByCustomer(ctx context.Context, f ProfitFilter) ([]ProfitRow, error) {
	return s.profitQuery(ctx, f, `
		SELECT x.customer_id, x.customer_name, sum(x.qty), sum(x.revenue), sum(x.cost), sum(x.returned)
		FROM (SELECT coalesce(v.customer_id, `+zeroUUID+`) AS customer_id, coalesce(p.name, 'Walk-in') AS customer_name,`+profitLineExpr+profitFrom+`
			UNION ALL SELECT coalesce(r.customer_id, `+zeroUUID+`), coalesce(p.name, 'Walk-in'),`+noInvoiceReturnCols+noInvoiceReturnFrom+`) x
		GROUP BY x.customer_id, x.customer_name
		ORDER BY sum(x.revenue) - sum(x.cost) DESC, x.customer_name`,
		func(rows pgx.Rows) (ProfitRow, error) {
			var r ProfitRow
			err := rows.Scan(&r.CustomerID, &r.CustomerName, &r.Qty, &r.Revenue, &r.Cost, &r.Returned)
			return r, err
		})
}
