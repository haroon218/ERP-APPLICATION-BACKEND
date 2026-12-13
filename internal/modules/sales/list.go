package sales

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
)

// InvoiceFilter selects invoices for the list screen. After is the keyset position of the last row
// of the previous page (newest first).
type InvoiceFilter struct {
	CompanyID  uuid.UUID
	CustomerID uuid.UUID
	Kind       string
	From       time.Time
	To         time.Time
	Limit      int
	After      *InvoiceCursor
}

// InvoiceCursor is a keyset position: invoices are listed by date, then id, newest first.
type InvoiceCursor struct {
	Date time.Time `json:"d"`
	ID   uuid.UUID `json:"i"`
}

// InvoiceRow is one row of the invoice list.
type InvoiceRow struct {
	ID           uuid.UUID   `json:"id"`
	DocNo        string      `json:"doc_no"`
	Date         time.Time   `json:"doc_date"`
	Kind         string      `json:"kind"`
	Status       string      `json:"status"`
	CustomerID   uuid.UUID   `json:"customer_id"`
	CustomerName string      `json:"customer_name"`
	Tax          dec.Decimal `json:"tax_total"`
	Total        dec.Decimal `json:"total"` // with tax
	Paid         dec.Decimal `json:"paid_amount"`
	Credit       dec.Decimal `json:"credit_amount"`
	Open         dec.Decimal `json:"open_amount"` // still owed after payments and returns
	Profit       dec.Decimal `json:"profit"`
	DueDate      *time.Time  `json:"due_date"`
	// ReturnedAmount is the goods value (without tax) customers brought back against the sale;
	// ReturnedProfit is the profit those goods had made, so Profit − ReturnedProfit is what the sale earns now.
	ReturnedAmount dec.Decimal `json:"returned_amount"`
	ReturnedProfit dec.Decimal `json:"returned_profit"`
}

// ListInvoices returns one page of invoices, newest first, and the cursor of the next page (nil on
// the last page). It uses the (tenant_id, company_id, doc_date, id) index; there is no OFFSET.
// The date bounds (from, to and the cursor) are plain comparisons on doc_date, so only the monthly
// partitions in range are read (ADR-0010).
func (s *Service) ListInvoices(ctx context.Context, f InvoiceFilter) ([]InvoiceRow, *InvoiceCursor, error) {
	f.CompanyID = s.company(ctx, f.CompanyID)
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	var after *time.Time
	afterID := uuid.Nil
	if f.After != nil {
		after, afterID = &f.After.Date, f.After.ID
	}
	var out []InvoiceRow
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT v.id, v.doc_no, v.doc_date, v.kind, v.status, coalesce(v.customer_id, `+zeroUUID+`), coalesce(p.name, ''),
				v.tax_total, v.total, v.paid_amount, v.credit_amount, `+invoiceOpenSQL+`, v.profit, v.due_date, r.amount, r.profit
			FROM sales.invoices v LEFT JOIN core.parties p ON p.id = v.customer_id
			CROSS JOIN LATERAL (SELECT coalesce(sum(l.returned_amount), 0) AS amount, coalesce(sum(l.returned_amount - l.returned_cost), 0) AS profit
			                    FROM sales.invoice_lines l WHERE l.invoice_id = v.id AND l.doc_date = v.doc_date
			                      -- the list's own date bounds again, so the line partitions are pruned too
			                      AND l.doc_date >= coalesce($4::date, '-infinity'::date) AND l.doc_date <= coalesce($5::date, 'infinity'::date)
			                      AND l.doc_date <= coalesce($6::date, 'infinity'::date)) r
			WHERE v.company_id = $1
			  AND ($2::uuid IS NULL OR v.customer_id = $2) AND ($3::text IS NULL OR v.kind = $3)
			  AND v.doc_date >= coalesce($4::date, '-infinity'::date)
			  AND v.doc_date <= coalesce($5::date, 'infinity'::date)
			  AND v.doc_date <= coalesce($6::date, 'infinity'::date)
			  AND ($6::date IS NULL OR (v.doc_date, v.id) < ($6::date, $7::uuid))
			ORDER BY v.doc_date DESC, v.id DESC
			LIMIT $8`,
			f.CompanyID, nullUUID(f.CustomerID), nullStr(f.Kind), nullDate(f.From), nullDate(f.To), after, afterID, f.Limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r InvoiceRow
			if err := rows.Scan(&r.ID, &r.DocNo, &r.Date, &r.Kind, &r.Status, &r.CustomerID, &r.CustomerName, &r.Tax, &r.Total, &r.Paid, &r.Credit, &r.Open, &r.Profit,
				&r.DueDate, &r.ReturnedAmount, &r.ReturnedProfit); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	var next *InvoiceCursor
	if len(out) > f.Limit {
		out = out[:f.Limit]
		last := out[len(out)-1]
		next = &InvoiceCursor{Date: last.Date, ID: last.ID}
	}
	return out, next, nil
}
