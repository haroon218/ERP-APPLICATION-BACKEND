package templates

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// Loaders of sales documents: invoices and quick sales, POS receipts, quotations, sales orders,
// delivery notes and credit notes (sales returns).

func loadSalesInvoice(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	return loadInvoice(ctx, tx, id, DocSalesInvoice)
}

func loadPOSReceipt(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	return loadInvoice(ctx, tx, id, DocPOSReceipt)
}

// loadInvoice reads a sales invoice of any kind (invoice, quick, pos) with its lines, tenders,
// installment plan, POS register and shift, and the customer's balance before and after it.
func loadInvoice(ctx context.Context, tx pgx.Tx, id uuid.UUID, docType string) (Document, error) {
	d := Document{DocType: docType}
	var (
		companyID, branchID    uuid.UUID
		customerID             *uuid.UUID
		kind                   string
		due                    *time.Time
		payments, installments []byte
		fiscalNo, fiscalQR     string
	)
	args := []any{&companyID, &branchID, &d.DocNo, &d.Date, &kind, &d.Status, &customerID,
		&d.Subtotal, &d.DiscountTotal, &d.TaxTotal, &d.Rounding, &d.Total, &d.PaidAmount, &d.CreditAmount, &due,
		&d.Notes, &d.Warehouse, &d.SourceNo, &d.Salesperson, &d.Cashier, &d.Register, &d.ShiftNo, &d.ChangeDue,
		&fiscalNo, &fiscalQR, &payments, &installments}
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, coalesce(d.branch_id, w.branch_id), d.doc_no, d.doc_date, d.kind, d.status, d.customer_id,
		       d.subtotal, d.discount_total, d.tax_total, d.rounding, d.total, d.paid_amount, d.credit_amount, d.due_date,
		       coalesce(d.notes, ''), w.name, coalesce(so.doc_no, ''),
		       coalesce((SELECT us.full_name FROM core.users us WHERE us.id = d.salesperson_id),
		                (SELECT ep.name FROM hr.employees e JOIN core.parties ep ON ep.id = e.party_id WHERE e.id = d.salesperson_id),
		                (SELECT sp.name FROM core.parties sp WHERE sp.id = d.salesperson_id), ''),
		       `+userSQL("d.created_by")+`, coalesce(t.name, ''), coalesce(s.shift_no::text, ''), coalesce(r.change_due, 0),
		       coalesce(d.custom->>'fiscal_invoice_no', ''), coalesce(d.custom->>'fiscal_qr', ''),
		       (SELECT coalesce(json_agg(json_build_object('method', ip.method, 'amount', ip.amount, 'reference', coalesce(ip.reference, '')) ORDER BY ip.id), '[]')
		          FROM sales.invoice_payments ip WHERE ip.invoice_id = d.id),
		       (SELECT coalesce(json_agg(json_build_object('no', x.installment_no, 'due_date', to_char(x.due_date, 'YYYY-MM-DD"T00:00:00Z"'), 'amount', x.amount)
		                                  ORDER BY x.installment_no), '[]')
		          FROM sales.installment_plans pl JOIN sales.installments x ON x.plan_id = pl.id WHERE pl.invoice_id = d.id),
		       `+partySQL+`
		FROM sales.invoices d
		JOIN core.warehouses w ON w.id = d.warehouse_id
		LEFT JOIN core.parties p ON p.id = d.customer_id
		LEFT JOIN sales.sales_orders so ON so.id = d.sales_order_id
		LEFT JOIN pos.receipts r ON r.invoice_id = d.id
		LEFT JOIN pos.terminals t ON t.id = r.terminal_id
		LEFT JOIN pos.shifts s ON s.id = r.shift_id
		WHERE d.id = $1 AND d.doc_date = (SELECT k.doc_date FROM sales.invoice_keys k WHERE k.id = $1) -- one monthly partition (ADR-0010)
		  AND `+inScope("d"), id, printScope(ctx)).Scan(append(args, partyDest(&d.Customer)...)...)
	if err != nil {
		return d, found(err, "The sales invoice")
	}
	if err := json.Unmarshal(payments, &d.Payments); err != nil {
		return d, err
	}
	for i := range d.Payments {
		d.Payments[i].Method = methodLabel(d.Payments[i].Method)
	}
	if err := json.Unmarshal(installments, &d.Installments); err != nil {
		return d, err
	}
	d.DueDate = dateOf(due)
	d.Fiscal = Fiscal{InvoiceNo: fiscalNo, QRPayload: fiscalQR}
	switch {
	case kind == "pos" || docType == DocPOSReceipt:
		d.Title = "Receipt"
	case d.TaxTotal.IsPositive():
		d.Title = "Tax Invoice"
	case kind == "quick":
		d.Title = "Sales Receipt"
	default:
		d.Title = "Invoice"
	}
	if d.TaxTotal.IsPositive() {
		d.Taxes = []Tax{{Name: "Tax", Taxable: d.Subtotal.Sub(d.DiscountTotal), Amount: d.TaxTotal}}
	}
	if d.Header, err = docHeader(ctx, tx, companyID, branchID, d.Status); err != nil {
		return d, err
	}
	d.TotalWords = AmountInWords(d.Total, d.Company.Currency)
	if customerID != nil {
		if d.Customer.BalanceBefore, d.Customer.BalanceAfter, err = ledgerBalances(ctx, tx, companyID, *customerID, "ar", id); err != nil {
			return d, err
		}
	}
	d.Lines, d.TotalQty, err = scanLines(tx.Query(ctx, `
		SELECT l.line_no, i.code, `+barcodeSQL+`, i.name, coalesce(i.description, ''), l.entered_qty, eu.code, l.entered_qty, l.qty2, coalesce(u2.code, ''),
		       l.unit_price, l.discount, l.tax_amount, l.line_total, coalesce(lt.lot_no, ''), coalesce(sr.serial_no, ''), lt.expiry_date,
		       (SELECT coalesce(json_agg(json_build_object('name', ci.name, 'qty', c.qty, 'uom', cu.code) ORDER BY c.id), '[]')
		          FROM sales.invoice_line_components c JOIN inventory.items ci ON ci.id = c.item_id JOIN inventory.uoms cu ON cu.id = ci.base_uom_id
		         WHERE c.invoice_line_id = l.id),
		       ''
		FROM sales.invoice_lines l
		JOIN inventory.items i ON i.id = l.item_id
		JOIN inventory.uoms eu ON eu.id = l.entered_uom_id
		LEFT JOIN inventory.uoms u2 ON u2.id = coalesce(l.price_uom_id, i.secondary_uom_id)
		LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
		LEFT JOIN inventory.serials sr ON sr.id = l.serial_id
		WHERE l.invoice_id = $1 AND l.doc_date = $2
		ORDER BY l.line_no`, id, d.Date))
	return d, err
}

// orderLinesSQL reads quotation and sales order lines (entered quantity and unit, price per
// entered unit); $1 is the document id.
func orderLinesSQL(table, fk string) string {
	return `
		SELECT l.line_no, i.code, ` + barcodeSQL + `, i.name, coalesce(i.description, ''), l.entered_qty, eu.code, l.entered_qty, 0::numeric, '',
		       l.unit_price, l.discount, 0::numeric, l.line_total, '', '', NULL::date, '[]'::json, ''
		FROM ` + table + ` l
		JOIN inventory.items i ON i.id = l.item_id
		JOIN inventory.uoms eu ON eu.id = l.entered_uom_id
		WHERE l.` + fk + ` = $1
		ORDER BY l.line_no`
}

// finishOrderTotals sets subtotal and discount from the lines of a quotation or order (whose
// headers keep only the total).
func finishOrderTotals(d *Document) {
	disc := decimal.Zero
	for _, l := range d.Lines {
		disc = disc.Add(l.Discount)
	}
	d.DiscountTotal = disc
	d.Subtotal = d.Total.Add(disc)
	d.TotalWords = AmountInWords(d.Total, d.Company.Currency)
}

func loadQuotation(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	d := Document{DocType: DocQuotation, Title: "Quotation"}
	var companyID uuid.UUID
	var valid *time.Time
	var branch *uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, d.branch_id, d.doc_no, d.doc_date, d.valid_until, d.status, d.total, coalesce(d.notes, ''), `+partySQL+`
		FROM sales.quotations d LEFT JOIN core.parties p ON p.id = d.customer_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branch, &d.DocNo, &d.Date, &valid, &d.Status, &d.Total, &d.Notes}, partyDest(&d.Customer)...)...)
	if err != nil {
		return d, found(err, "The quotation")
	}
	d.ValidUntil = dateOf(valid)
	if d.Header, err = docHeader(ctx, tx, companyID, uuidOf(branch), d.Status); err != nil {
		return d, err
	}
	if d.Lines, d.TotalQty, err = scanLines(tx.Query(ctx, orderLinesSQL("sales.quotation_lines", "quotation_id"), id)); err != nil {
		return d, err
	}
	finishOrderTotals(&d)
	return d, nil
}

func loadSalesOrder(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	d := Document{DocType: DocSalesOrder, Title: "Sales Order"}
	var companyID, branchID uuid.UUID
	var expected *time.Time
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, coalesce(d.branch_id, w.branch_id), d.doc_no, d.doc_date, d.expected_date, d.status, d.total, coalesce(d.notes, ''),
		       w.name, coalesce(q.doc_no, ''), `+partySQL+`
		FROM sales.sales_orders d
		JOIN core.warehouses w ON w.id = d.warehouse_id
		LEFT JOIN sales.quotations q ON q.id = d.quotation_id
		LEFT JOIN core.parties p ON p.id = d.customer_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branchID, &d.DocNo, &d.Date, &expected, &d.Status, &d.Total, &d.Notes, &d.Warehouse, &d.SourceNo}, partyDest(&d.Customer)...)...)
	if err != nil {
		return d, found(err, "The sales order")
	}
	d.DueDate = dateOf(expected)
	d.ShipTo = d.Customer.Address
	if d.Header, err = docHeader(ctx, tx, companyID, branchID, d.Status); err != nil {
		return d, err
	}
	if d.Lines, d.TotalQty, err = scanLines(tx.Query(ctx, orderLinesSQL("sales.sales_order_lines", "sales_order_id"), id)); err != nil {
		return d, err
	}
	finishOrderTotals(&d)
	return d, nil
}

// loadDeliveryNote reads a delivery: quantities only (prices hidden), the order it delivers and
// the route.
func loadDeliveryNote(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	d := Document{DocType: DocDeliveryNote, Title: "Delivery Note", HidePrices: true}
	var companyID, branchID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, coalesce(d.branch_id, w.branch_id), d.doc_no, d.doc_date, d.status, coalesce(d.notes, ''), w.name,
		       coalesce(so.doc_no, inv.doc_no, ''), coalesce(rt.name, ''), `+partySQL+`
		FROM sales.deliveries d
		JOIN core.warehouses w ON w.id = d.warehouse_id
		LEFT JOIN sales.sales_orders so ON so.id = d.sales_order_id
		LEFT JOIN sales.invoice_keys inv ON inv.id = d.invoice_id
		LEFT JOIN sales.routes rt ON rt.id = d.route_id
		LEFT JOIN core.parties p ON p.id = d.customer_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branchID, &d.DocNo, &d.Date, &d.Status, &d.Notes, &d.Warehouse, &d.SourceNo, &d.Reference}, partyDest(&d.Customer)...)...)
	if err != nil {
		return d, found(err, "The delivery")
	}
	d.ShipTo = d.Customer.Address
	if d.Header, err = docHeader(ctx, tx, companyID, branchID, d.Status); err != nil {
		return d, err
	}
	d.Lines, d.TotalQty, err = scanLines(tx.Query(ctx, `
		SELECT l.line_no, i.code, `+barcodeSQL+`, i.name, coalesce(i.description, ''), l.qty, bu.code, l.qty, l.qty2, coalesce(u2.code, ''),
		       0::numeric, 0::numeric, 0::numeric, 0::numeric, '', '', NULL::date, '[]'::json, ''
		FROM sales.delivery_lines l
		JOIN inventory.items i ON i.id = l.item_id
		JOIN inventory.uoms bu ON bu.id = i.base_uom_id
		LEFT JOIN inventory.uoms u2 ON u2.id = i.secondary_uom_id
		WHERE l.delivery_id = $1
		ORDER BY l.line_no`, id))
	return d, err
}

// NoInvoiceReturn is printed as the reference of a sales return taken without an invoice.
const NoInvoiceReturn = "Return without invoice"

// loadCreditNote reads a sales return: the invoice it returns against (or "Return without
// invoice" and the reason when there is none), the refund method and the customer's balance
// before and after.
func loadCreditNote(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	d := Document{DocType: DocCreditNote, Title: "Credit Note"}
	var companyID, branchID uuid.UUID
	var customerID, invoiceID *uuid.UUID
	var refund, reason string
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, coalesce(d.branch_id, w.branch_id), d.doc_no, d.doc_date, d.status, d.customer_id, d.total, d.refund_method,
		       coalesce(d.reason, ''), w.name, d.invoice_id, coalesce(inv.doc_no, ''), `+partySQL+`
		FROM sales.sales_returns d
		JOIN core.warehouses w ON w.id = d.warehouse_id
		LEFT JOIN sales.invoice_keys inv ON inv.id = d.invoice_id
		LEFT JOIN core.parties p ON p.id = d.customer_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branchID, &d.DocNo, &d.Date, &d.Status, &customerID, &d.Total, &refund, &reason, &d.Warehouse,
			&invoiceID, &d.SourceNo}, partyDest(&d.Customer)...)...)
	if err != nil {
		return d, found(err, "The sales return")
	}
	d.Subtotal = d.Total
	d.Notes = reason
	if invoiceID == nil {
		d.Reference = NoInvoiceReturn
	}
	d.Payments = []PaymentLine{{Method: "Refund: " + methodLabel(refund), Amount: d.Total}}
	if d.Header, err = docHeader(ctx, tx, companyID, branchID, d.Status); err != nil {
		return d, err
	}
	d.TotalWords = AmountInWords(d.Total, d.Company.Currency)
	if customerID != nil {
		if d.Customer.BalanceBefore, d.Customer.BalanceAfter, err = ledgerBalances(ctx, tx, companyID, *customerID, "ar", id); err != nil {
			return d, err
		}
	}
	d.Lines, d.TotalQty, err = scanLines(tx.Query(ctx, `
		SELECT l.line_no, i.code, `+barcodeSQL+`, i.name, coalesce(i.description, ''), l.qty, bu.code, l.qty, l.qty2, coalesce(u2.code, ''),
		       l.unit_price, 0::numeric, 0::numeric, l.line_total, coalesce(lt.lot_no, ''), '', lt.expiry_date, '[]'::json, ''
		FROM sales.sales_return_lines l
		JOIN inventory.items i ON i.id = l.item_id
		JOIN inventory.uoms bu ON bu.id = i.base_uom_id
		LEFT JOIN inventory.uoms u2 ON u2.id = i.secondary_uom_id
		LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
		WHERE l.sales_return_id = $1
		ORDER BY l.line_no`, id))
	return d, err
}
