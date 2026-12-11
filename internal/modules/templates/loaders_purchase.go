package templates

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// Loaders of purchase documents: purchase orders, goods received notes, vendor bills (purchase
// invoices, quick purchases included) and purchase returns.

// useCurrency prints a document in its own currency when it differs from the company's.
func useCurrency(d *Document, code string) {
	if c := strings.TrimSpace(code); c != "" {
		d.Company.Currency = c
	}
}

func loadPurchaseOrder(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	d := Document{DocType: DocPurchaseOrder, Title: "Purchase Order"}
	var companyID, branchID uuid.UUID
	var expected *time.Time
	var currency string
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, coalesce(d.branch_id, w.branch_id), d.doc_no, d.doc_date, d.expected_date, d.status, d.total, coalesce(d.notes, ''),
		       w.name, d.currency_code, `+partySQL+`
		FROM purchase.purchase_orders d
		JOIN core.warehouses w ON w.id = d.warehouse_id
		LEFT JOIN core.parties p ON p.id = d.vendor_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branchID, &d.DocNo, &d.Date, &expected, &d.Status, &d.Total, &d.Notes, &d.Warehouse, &currency},
			partyDest(&d.Vendor)...)...)
	if err != nil {
		return d, found(err, "The purchase order")
	}
	d.DueDate = dateOf(expected)
	d.Subtotal = d.Total
	if d.Header, err = docHeader(ctx, tx, companyID, branchID, d.Status); err != nil {
		return d, err
	}
	useCurrency(&d, currency)
	d.TotalWords = AmountInWords(d.Total, d.Company.Currency)
	d.Lines, d.TotalQty, err = scanLines(tx.Query(ctx, `
		SELECT l.line_no, i.code, `+barcodeSQL+`, i.name, coalesce(i.description, ''), l.entered_qty, eu.code, l.entered_qty, 0::numeric, '',
		       l.unit_price, 0::numeric, 0::numeric, l.line_total, '', '', NULL::date, '[]'::json, ''
		FROM purchase.purchase_order_lines l
		JOIN inventory.items i ON i.id = l.item_id
		JOIN inventory.uoms eu ON eu.id = l.entered_uom_id
		WHERE l.purchase_order_id = $1
		ORDER BY l.line_no`, id))
	return d, err
}

// loadGRN reads a goods receipt: quantities, lots and bins (values hidden, as on the paper the
// storekeeper signs), the order it receives against and the vendor's delivery reference.
func loadGRN(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	d := Document{DocType: DocGRN, Title: "Goods Received Note", HidePrices: true}
	var companyID, branchID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, coalesce(d.branch_id, w.branch_id), d.doc_no, d.doc_date, d.status, d.total_value, coalesce(d.notes, ''),
		       w.name, po.doc_no, coalesce(d.vendor_ref, ''), `+partySQL+`
		FROM purchase.grns d
		JOIN core.warehouses w ON w.id = d.warehouse_id
		JOIN purchase.purchase_orders po ON po.id = d.purchase_order_id
		LEFT JOIN core.parties p ON p.id = d.vendor_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branchID, &d.DocNo, &d.Date, &d.Status, &d.Total, &d.Notes, &d.Warehouse, &d.SourceNo, &d.Reference},
			partyDest(&d.Vendor)...)...)
	if err != nil {
		return d, found(err, "The goods receipt")
	}
	d.Subtotal = d.Total
	if d.Header, err = docHeader(ctx, tx, companyID, branchID, d.Status); err != nil {
		return d, err
	}
	d.Lines, d.TotalQty, err = scanLines(tx.Query(ctx, `
		SELECT l.line_no, i.code, `+barcodeSQL+`, i.name, coalesce(i.description, ''), l.entered_qty, eu.code, l.entered_qty, l.qty2, coalesce(u2.code, ''),
		       l.unit_cost, 0::numeric, 0::numeric, l.value, coalesce(lt.lot_no, ''), '', lt.expiry_date, '[]'::json, coalesce(b.code, '')
		FROM purchase.grn_lines l
		JOIN inventory.items i ON i.id = l.item_id
		JOIN inventory.uoms eu ON eu.id = l.entered_uom_id
		LEFT JOIN inventory.uoms u2 ON u2.id = i.secondary_uom_id
		LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
		LEFT JOIN wms.bins b ON b.id = l.bin_id
		WHERE l.grn_id = $1
		ORDER BY l.line_no`, id))
	return d, err
}

// loadVendorBill reads a vendor bill (a quick purchase or a bill against receipts): tax and
// charges, what was paid on it, and what is owed to the vendor before and after it.
func loadVendorBill(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	d := Document{DocType: DocVendorBill, Title: "Purchase Invoice"}
	var (
		companyID, branchID uuid.UUID
		vendorID            uuid.UUID
		freight             decimal.Decimal
		method, currency    string
	)
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, coalesce(d.branch_id, w.branch_id), d.doc_no, d.doc_date, d.due_date, d.status, d.vendor_id,
		       d.subtotal, d.tax_total, d.freight_total, d.total, d.paid_amount, coalesce(d.payment_method, ''), coalesce(d.notes, ''),
		       w.name, coalesce(g.doc_no, ''), coalesce(d.vendor_ref, ''), d.currency_code, `+partySQL+`
		FROM purchase.vendor_bills d
		JOIN core.warehouses w ON w.id = d.warehouse_id
		LEFT JOIN purchase.grns g ON g.id = d.grn_id
		LEFT JOIN core.parties p ON p.id = d.vendor_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branchID, &d.DocNo, &d.Date, &d.DueDate, &d.Status, &vendorID,
			&d.Subtotal, &d.TaxTotal, &freight, &d.Total, &d.PaidAmount, &method, &d.Notes,
			&d.Warehouse, &d.SourceNo, &d.Reference, &currency}, partyDest(&d.Vendor)...)...)
	if err != nil {
		return d, found(err, "The vendor bill")
	}
	if d.TaxTotal.IsPositive() {
		d.Taxes = append(d.Taxes, Tax{Name: "Tax", Taxable: d.Subtotal, Amount: d.TaxTotal})
	}
	if freight.IsPositive() {
		d.Taxes = append(d.Taxes, Tax{Name: "Freight and charges", Amount: freight})
	}
	if d.PaidAmount.IsPositive() {
		d.Payments = []PaymentLine{{Method: methodLabel(method), Amount: d.PaidAmount}}
	}
	if open := d.Total.Sub(d.PaidAmount); open.IsPositive() {
		d.CreditAmount = open
	}
	if d.Header, err = docHeader(ctx, tx, companyID, branchID, d.Status); err != nil {
		return d, err
	}
	useCurrency(&d, currency)
	d.TotalWords = AmountInWords(d.Total, d.Company.Currency)
	if d.Vendor.BalanceBefore, d.Vendor.BalanceAfter, err = ledgerBalances(ctx, tx, companyID, vendorID, "ap", id); err != nil {
		return d, err
	}
	d.Lines, d.TotalQty, err = scanLines(tx.Query(ctx, `
		SELECT l.line_no, i.code, `+barcodeSQL+`, i.name, coalesce(i.description, ''), l.entered_qty, eu.code, l.entered_qty, l.qty2, coalesce(u2.code, ''),
		       l.unit_price, 0::numeric, 0::numeric, l.line_total, coalesce(lt.lot_no, ''), '', lt.expiry_date, '[]'::json, ''
		FROM purchase.vendor_bill_lines l
		JOIN inventory.items i ON i.id = l.item_id
		JOIN inventory.uoms eu ON eu.id = l.entered_uom_id
		LEFT JOIN inventory.uoms u2 ON u2.id = i.secondary_uom_id
		LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
		WHERE l.vendor_bill_id = $1
		ORDER BY l.line_no`, id))
	return d, err
}

// loadPurchaseReturn reads a return to the vendor (a debit note against a bill, or goods rejected
// on a receipt).
func loadPurchaseReturn(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	d := Document{DocType: DocPurchaseReturn, Title: "Purchase Return"}
	var companyID, branchID, vendorID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, w.branch_id, d.doc_no, d.doc_date, d.status, d.vendor_id, d.total, coalesce(d.reason, ''), w.name,
		       coalesce(b.doc_no, g.doc_no, ''), coalesce(b.vendor_ref, g.vendor_ref, ''), `+partySQL+`
		FROM purchase.purchase_returns d
		JOIN core.warehouses w ON w.id = d.warehouse_id
		LEFT JOIN purchase.vendor_bills b ON b.id = d.vendor_bill_id
		LEFT JOIN purchase.grns g ON g.id = d.grn_id
		LEFT JOIN core.parties p ON p.id = d.vendor_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branchID, &d.DocNo, &d.Date, &d.Status, &vendorID, &d.Total, &d.Notes, &d.Warehouse, &d.SourceNo, &d.Reference},
			partyDest(&d.Vendor)...)...)
	if err != nil {
		return d, found(err, "The purchase return")
	}
	d.Subtotal = d.Total
	if d.Header, err = docHeader(ctx, tx, companyID, branchID, d.Status); err != nil {
		return d, err
	}
	d.TotalWords = AmountInWords(d.Total, d.Company.Currency)
	if d.Vendor.BalanceBefore, d.Vendor.BalanceAfter, err = ledgerBalances(ctx, tx, companyID, vendorID, "ap", id); err != nil {
		return d, err
	}
	d.Lines, d.TotalQty, err = scanLines(tx.Query(ctx, `
		SELECT l.line_no, i.code, `+barcodeSQL+`, i.name, coalesce(i.description, ''), l.qty, bu.code, l.qty, l.qty2, coalesce(u2.code, ''),
		       l.unit_price, 0::numeric, 0::numeric, l.line_total, coalesce(lt.lot_no, ''), '', lt.expiry_date, '[]'::json, ''
		FROM purchase.purchase_return_lines l
		JOIN inventory.items i ON i.id = l.item_id
		JOIN inventory.uoms bu ON bu.id = i.base_uom_id
		LEFT JOIN inventory.uoms u2 ON u2.id = i.secondary_uom_id
		LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
		WHERE l.purchase_return_id = $1
		ORDER BY l.line_no`, id))
	return d, err
}
