package sales

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// DocFilter selects documents for the list screens of quotations, sales orders, deliveries and
// returns. Statuses matches any of the given statuses (none: all). "open" stands for the statuses
// of a document that is still being worked on: for an order on_hold, confirmed, picking and
// partially_delivered; for a quotation draft, sent and accepted. After is the keyset position of
// the last row of the previous page.
type DocFilter struct {
	CompanyID  uuid.UUID
	CustomerID uuid.UUID
	Statuses   []string
	From       time.Time
	To         time.Time
	Limit      int
	After      *DocCursor
}

// DocCursor is a keyset position: documents are listed by date, then id, newest first.
type DocCursor struct {
	Date time.Time `json:"d"`
	ID   uuid.UUID `json:"i"`
}

// QuotationRow is one row of the quotation list.
type QuotationRow struct {
	ID           uuid.UUID   `json:"id"`
	DocNo        string      `json:"doc_no"`
	Date         time.Time   `json:"doc_date"`
	ValidUntil   *time.Time  `json:"valid_until"`
	Status       string      `json:"status"`
	CustomerID   uuid.UUID   `json:"customer_id"`
	CustomerName string      `json:"customer_name"`
	Tax          dec.Decimal `json:"tax_total"`
	Total        dec.Decimal `json:"total"` // with tax
	// OrderID and OrderNo are the sales order the quotation became (zero when none).
	OrderID uuid.UUID `json:"order_id"`
	OrderNo string    `json:"order_no"`
}

// OrderRow is one row of the sales order list. The quantities are summed over the order's lines
// (base units).
type OrderRow struct {
	ID            uuid.UUID   `json:"id"`
	DocNo         string      `json:"doc_no"`
	Date          time.Time   `json:"doc_date"`
	ExpectedDate  *time.Time  `json:"expected_date"`
	Status        string      `json:"status"`
	CustomerID    uuid.UUID   `json:"customer_id"`
	CustomerName  string      `json:"customer_name"`
	WarehouseID   uuid.UUID   `json:"warehouse_id"`
	WarehouseName string      `json:"warehouse_name"`
	Tax           dec.Decimal `json:"tax_total"`
	Total         dec.Decimal `json:"total"` // with tax
	Qty           dec.Decimal `json:"qty"`
	QtyDelivered  dec.Decimal `json:"qty_delivered"`
	QtyInvoiced   dec.Decimal `json:"qty_invoiced"`
}

// DeliveryRow is one row of the delivery list.
type DeliveryRow struct {
	ID            uuid.UUID   `json:"id"`
	DocNo         string      `json:"doc_no"`
	Date          time.Time   `json:"doc_date"`
	Status        string      `json:"status"`
	OrderID       uuid.UUID   `json:"order_id"`
	OrderNo       string      `json:"order_no"`
	CustomerID    uuid.UUID   `json:"customer_id"`
	CustomerName  string      `json:"customer_name"`
	WarehouseID   uuid.UUID   `json:"warehouse_id"`
	WarehouseName string      `json:"warehouse_name"`
	Qty           dec.Decimal `json:"qty"`
	CostTotal     dec.Decimal `json:"cost_total"`
	// InvoiceID and InvoiceNo are the invoice that billed the delivery (zero while not invoiced).
	InvoiceID uuid.UUID `json:"invoice_id"`
	InvoiceNo string    `json:"invoice_no"`
}

// ReturnRow is one row of the sales return list. InvoiceID is zero for a return without an
// invoice; CustomerID is zero for a walk-in customer.
type ReturnRow struct {
	ID            uuid.UUID   `json:"id"`
	DocNo         string      `json:"doc_no"`
	Date          time.Time   `json:"doc_date"`
	Status        string      `json:"status"`
	InvoiceID     uuid.UUID   `json:"invoice_id"`
	InvoiceNo     string      `json:"invoice_no"`
	CustomerID    uuid.UUID   `json:"customer_id"`
	CustomerName  string      `json:"customer_name"`
	WarehouseID   uuid.UUID   `json:"warehouse_id"`
	WarehouseName string      `json:"warehouse_name"`
	RefundMethod  string      `json:"refund_method"` // credit_account (credit note), cash or bank
	Tax           dec.Decimal `json:"tax_total"`
	Total         dec.Decimal `json:"total"` // with tax
	CostTotal     dec.Decimal `json:"cost_total"`
	Reason        string      `json:"reason"`
}

var (
	quotationStatuses = statusSet{all: []string{"draft", "sent", "accepted", "rejected", "expired", "converted", "cancelled"},
		open: []string{"draft", "sent", "accepted"}}
	orderStatuses = statusSet{all: []string{"draft", "on_hold", "confirmed", "picking", "partially_delivered", "delivered", "closed", "cancelled"},
		open: []string{"on_hold", "confirmed", "picking", "partially_delivered"}}
	deliveryStatuses = statusSet{all: []string{"draft", "picked", "packed", "delivered", "cancelled"}}
	returnStatuses   = statusSet{all: []string{"draft", "posted", "cancelled"}}
)

// statusSet is the statuses a list accepts, and what "open" stands for (nil: no "open").
type statusSet struct {
	all, open []string
}

// expand checks the requested statuses and returns them (with "open" expanded) sorted and without
// duplicates; nil means every status.
func (ss statusSet) expand(req []string) ([]string, error) {
	want := map[string]bool{}
	for _, st := range req {
		st = strings.TrimSpace(st)
		switch {
		case st == "":
		case st == "open" && ss.open != nil:
			for _, o := range ss.open {
				want[o] = true
			}
		default:
			ok := false
			for _, a := range ss.all {
				ok = ok || a == st
			}
			if !ok {
				valid := strings.Join(ss.all, ", ")
				if ss.open != nil {
					valid += ", open"
				}
				return nil, apperr.Validation("bad_status", "status %q is not one of %s", st, valid)
			}
			want[st] = true
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(want))
	for st := range want {
		out = append(out, st)
	}
	sort.Strings(out)
	return out, nil
}

// docPage is the filter, order and limit shared by the document lists. The document table is
// aliased d. Parameters: $1 company, $2 customer, $3 statuses, $4 from, $5 to, $6/$7 cursor, $8 limit.
// Each list is served by its (tenant_id, company_id, doc_date, id) index, or by the
// (tenant_id, company_id, customer_id, doc_date, id) index when a customer is given; no OFFSET.
const docPage = `
	  AND ($2::uuid IS NULL OR d.customer_id = $2)
	  AND ($3::text[] IS NULL OR d.status = ANY($3::text[]))
	  AND d.doc_date >= coalesce($4::date, '-infinity'::date)
	  AND d.doc_date <= coalesce($5::date, 'infinity'::date)
	  AND d.doc_date <= coalesce($6::date, 'infinity'::date)
	  AND ($6::date IS NULL OR (d.doc_date, d.id) < ($6::date, $7::uuid))
	ORDER BY d.doc_date DESC, d.id DESC
	LIMIT $8`

// listDocs runs one page of a document list and returns the rows and the cursor of the next page
// (nil on the last page).
func listDocs[T any](ctx context.Context, s *Service, f DocFilter, ss statusSet, query string,
	scan func(pgx.Rows) (T, DocCursor, error)) ([]T, *DocCursor, error) {
	f.CompanyID = s.company(ctx, f.CompanyID)
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	statuses, err := ss.expand(f.Statuses)
	if err != nil {
		return nil, nil, err
	}
	var st any
	if statuses != nil {
		st = statuses
	}
	if !f.From.IsZero() && !f.To.IsZero() && f.To.Before(f.From) {
		return nil, nil, apperr.Validation("bad_range", "the end date is before the start date")
	}
	var after *time.Time
	afterID := uuid.Nil
	if f.After != nil {
		a := dateOnly(f.After.Date)
		after, afterID = &a, f.After.ID
	}
	var out []T
	var curs []DocCursor
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, f.CompanyID, nullUUID(f.CustomerID), st, nullDate(f.From), nullDate(f.To), after, afterID, f.Limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, c, err := scan(rows)
			if err != nil {
				return err
			}
			out, curs = append(out, r), append(curs, c)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	var next *DocCursor
	if len(out) > f.Limit {
		out = out[:f.Limit]
		next = &curs[f.Limit-1]
	}
	return out, next, nil
}

// ListQuotations returns one page of quotations, newest first.
func (s *Service) ListQuotations(ctx context.Context, f DocFilter) ([]QuotationRow, *DocCursor, error) {
	return listDocs(ctx, s, f, quotationStatuses, `
		SELECT d.id, d.doc_no, d.doc_date, d.valid_until, d.status, d.customer_id, coalesce(p.name, ''), d.tax_total, d.total,
			coalesce(so.id, `+zeroUUID+`), coalesce(so.doc_no, '')
		FROM sales.quotations d
		LEFT JOIN core.parties p ON p.id = d.customer_id
		LEFT JOIN LATERAL (
			SELECT o.id, o.doc_no FROM sales.sales_orders o
			WHERE o.quotation_id = d.id AND o.company_id = d.company_id
			ORDER BY o.doc_date, o.id LIMIT 1) so ON true
		WHERE d.company_id = $1`+docPage,
		func(rows pgx.Rows) (QuotationRow, DocCursor, error) {
			var r QuotationRow
			err := rows.Scan(&r.ID, &r.DocNo, &r.Date, &r.ValidUntil, &r.Status, &r.CustomerID, &r.CustomerName, &r.Tax, &r.Total, &r.OrderID, &r.OrderNo)
			return r, DocCursor{Date: r.Date, ID: r.ID}, err
		})
}

// ListOrders returns one page of sales orders, newest first, with how much of each has been
// delivered and invoiced.
func (s *Service) ListOrders(ctx context.Context, f DocFilter) ([]OrderRow, *DocCursor, error) {
	return listDocs(ctx, s, f, orderStatuses, `
		SELECT d.id, d.doc_no, d.doc_date, d.expected_date, d.status, d.customer_id, coalesce(p.name, ''), d.warehouse_id, coalesce(w.name, ''),
			d.tax_total, d.total, q.qty, q.delivered, q.invoiced
		FROM sales.sales_orders d
		LEFT JOIN core.parties p ON p.id = d.customer_id
		LEFT JOIN core.warehouses w ON w.id = d.warehouse_id
		CROSS JOIN LATERAL (
			SELECT coalesce(sum(l.qty), 0) AS qty, coalesce(sum(l.qty_delivered), 0) AS delivered, coalesce(sum(l.qty_invoiced), 0) AS invoiced
			FROM sales.sales_order_lines l WHERE l.sales_order_id = d.id) q
		WHERE d.company_id = $1`+docPage,
		func(rows pgx.Rows) (OrderRow, DocCursor, error) {
			var r OrderRow
			err := rows.Scan(&r.ID, &r.DocNo, &r.Date, &r.ExpectedDate, &r.Status, &r.CustomerID, &r.CustomerName, &r.WarehouseID, &r.WarehouseName,
				&r.Tax, &r.Total, &r.Qty, &r.QtyDelivered, &r.QtyInvoiced)
			return r, DocCursor{Date: r.Date, ID: r.ID}, err
		})
}

// ListDeliveries returns one page of deliveries, newest first.
func (s *Service) ListDeliveries(ctx context.Context, f DocFilter) ([]DeliveryRow, *DocCursor, error) {
	return listDocs(ctx, s, f, deliveryStatuses, `
		SELECT d.id, d.doc_no, d.doc_date, d.status, coalesce(d.sales_order_id, `+zeroUUID+`), coalesce(o.doc_no, ''),
			d.customer_id, coalesce(p.name, ''), d.warehouse_id, coalesce(w.name, ''), q.qty, d.cost_total,
			coalesce(d.invoice_id, `+zeroUUID+`), coalesce(k.doc_no, '')
		FROM sales.deliveries d
		LEFT JOIN sales.sales_orders o ON o.id = d.sales_order_id
		LEFT JOIN core.parties p ON p.id = d.customer_id
		LEFT JOIN core.warehouses w ON w.id = d.warehouse_id
		LEFT JOIN sales.invoice_keys k ON k.id = d.invoice_id
		CROSS JOIN LATERAL (SELECT coalesce(sum(l.qty), 0) AS qty FROM sales.delivery_lines l WHERE l.delivery_id = d.id) q
		WHERE d.company_id = $1`+docPage,
		func(rows pgx.Rows) (DeliveryRow, DocCursor, error) {
			var r DeliveryRow
			err := rows.Scan(&r.ID, &r.DocNo, &r.Date, &r.Status, &r.OrderID, &r.OrderNo, &r.CustomerID, &r.CustomerName, &r.WarehouseID, &r.WarehouseName,
				&r.Qty, &r.CostTotal, &r.InvoiceID, &r.InvoiceNo)
			return r, DocCursor{Date: r.Date, ID: r.ID}, err
		})
}

// ListReturns returns one page of sales returns, newest first, with and without an invoice.
// The invoice number comes from sales.invoice_keys, so no invoice partition is read.
func (s *Service) ListReturns(ctx context.Context, f DocFilter) ([]ReturnRow, *DocCursor, error) {
	return listDocs(ctx, s, f, returnStatuses, `
		SELECT d.id, d.doc_no, d.doc_date, d.status, coalesce(d.invoice_id, `+zeroUUID+`), coalesce(k.doc_no, ''),
			coalesce(d.customer_id, `+zeroUUID+`), coalesce(p.name, ''), d.warehouse_id, coalesce(w.name, ''),
			d.refund_method, d.tax_total, d.total, d.cost_total, coalesce(d.reason, '')
		FROM sales.sales_returns d
		LEFT JOIN sales.invoice_keys k ON k.id = d.invoice_id
		LEFT JOIN core.parties p ON p.id = d.customer_id
		LEFT JOIN core.warehouses w ON w.id = d.warehouse_id
		WHERE d.company_id = $1`+docPage,
		func(rows pgx.Rows) (ReturnRow, DocCursor, error) {
			var r ReturnRow
			err := rows.Scan(&r.ID, &r.DocNo, &r.Date, &r.Status, &r.InvoiceID, &r.InvoiceNo, &r.CustomerID, &r.CustomerName, &r.WarehouseID, &r.WarehouseName,
				&r.RefundMethod, &r.Tax, &r.Total, &r.CostTotal, &r.Reason)
			return r, DocCursor{Date: r.Date, ID: r.ID}, err
		})
}
