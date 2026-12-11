package templates

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Document loaders: each reads one posted document in the caller's transaction (RLS applies, so
// another tenant's id finds nothing) and maps it to its data contract. A loader runs one query for
// the document and one for its lines; the company block comes from CompanyHeader. Documents of
// another company of the same tenant are not found either.

func init() {
	RegisterLoader(DocSalesInvoice, loadSalesInvoice)
	RegisterLoader(DocPOSReceipt, loadPOSReceipt)
	RegisterLoader(DocQuotation, loadQuotation)
	RegisterLoader(DocSalesOrder, loadSalesOrder)
	RegisterLoader(DocDeliveryNote, loadDeliveryNote)
	RegisterLoader(DocCreditNote, loadCreditNote)
	RegisterLoader(DocPurchaseOrder, loadPurchaseOrder)
	RegisterLoader(DocGRN, loadGRN)
	RegisterLoader(DocVendorBill, loadVendorBill)
	RegisterLoader(DocPurchaseReturn, loadPurchaseReturn)
	RegisterLoader(DocPayment, loadPayment)
	RegisterLoader(DocStatement, loadStatement)
	RegisterLoader(DocPayslip, loadPayslip)
	RegisterLoader(DocPickList, loadPickList)
}

// printScope is the caller's active company; uuid.Nil (no company in the identity) does not filter.
func printScope(ctx context.Context) uuid.UUID {
	id, _ := tenancy.From(ctx)
	return id.CompanyID
}

// inScope is the company filter of a loader query; $2 is printScope.
func inScope(alias string) string {
	return `(` + alias + `.company_id = $2 OR $2::uuid = '00000000-0000-0000-0000-000000000000'::uuid)`
}

// found turns "no rows" into a 404 naming the document.
func found(err error, what string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.NotFound(what)
	}
	return err
}

// partySQL selects the print fields of the party joined as p (code, name, phone, e-mail, tax id,
// default address, credit limit). Every column is non-null, also when no party is joined.
const partySQL = `coalesce(p.code, ''), coalesce(p.name, ''), coalesce(p.phone, p.whatsapp, ''), coalesce(p.email, ''), coalesce(p.tax_id, ''),
	coalesce((SELECT concat_ws(', ', pa.line1, nullif(pa.line2, ''), nullif(pa.city, '')) FROM core.party_addresses pa
	          WHERE pa.party_id = p.id ORDER BY pa.is_default DESC, pa.created_at LIMIT 1), ''),
	coalesce((SELECT cp.credit_limit FROM core.customer_profiles cp WHERE cp.party_id = p.id), 0)`

func partyDest(p *Party) []any {
	return []any{&p.Code, &p.Name, &p.Phone, &p.Email, &p.TaxID, &p.Address, &p.CreditLimit}
}

// barcodeSQL is the item's first barcode (item joined as i).
const barcodeSQL = `coalesce((SELECT bc.barcode FROM inventory.item_barcodes bc WHERE bc.item_id = i.id AND bc.serial_id IS NULL ORDER BY bc.barcode LIMIT 1), '')`

// userSQL is a user's full name, ” for none.
func userSQL(col string) string {
	return `coalesce((SELECT us.full_name FROM core.users us WHERE us.id = ` + col + `), '')`
}

// scanLines reads trade-document lines. Every line query selects, in this order: line no, item
// code, barcode, item name, description, entered qty, unit, qty, qty2, second unit, unit price,
// discount, tax amount, line total, lot no, serial no, expiry date (date or null), components
// (json array) and bin. It returns the lines and the sum of their quantities.
func scanLines(rows pgx.Rows, err error) ([]Line, decimal.Decimal, error) {
	total := decimal.Zero
	if err != nil {
		return nil, total, err
	}
	defer rows.Close()
	var out []Line
	for rows.Next() {
		var l Line
		var expiry *time.Time
		var comps []byte
		if err := rows.Scan(&l.No, &l.Code, &l.Barcode, &l.Name, &l.Description, &l.EnteredQty, &l.UOM, &l.Qty, &l.Qty2, &l.UOM2,
			&l.UnitPrice, &l.Discount, &l.TaxAmount, &l.LineTotal, &l.LotNo, &l.SerialNo, &expiry, &comps, &l.Bin); err != nil {
			return nil, total, err
		}
		if expiry != nil {
			l.ExpiryDate = expiry.Format("2006-01-02")
		}
		if len(comps) > 0 && string(comps) != "[]" {
			if err := json.Unmarshal(comps, &l.Components); err != nil {
				return nil, total, err
			}
		}
		if l.Qty2.IsZero() {
			l.UOM2 = ""
		}
		total = total.Add(l.Qty)
		out = append(out, l)
	}
	return out, total, rows.Err()
}

// ledgerBalances returns a party's balance on one side of the ledger just before and just after
// the rows of a document and of the payments taken on it. For ap the sign is turned, so a
// positive balance is what the company owes. A document with no ledger rows gets the current
// balance for both.
func ledgerBalances(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string, docID uuid.UUID) (before, after decimal.Decimal, err error) {
	var total decimal.Decimal
	var has bool
	err = tx.QueryRow(ctx, `
		WITH src AS (
			SELECT $4::uuid AS id
			UNION ALL
			SELECT y.id FROM acct.payments y WHERE y.company_id = $1 AND y.party_id = $2 AND y.source_id = $4),
		m AS (
			SELECT min(l.seq) AS lo, max(l.seq) AS hi FROM acct.party_ledger l
			WHERE l.company_id = $1 AND l.party_id = $2 AND l.side = $3 AND l.source_id IN (SELECT id FROM src))
		SELECT coalesce(sum(l.debit - l.credit) FILTER (WHERE l.seq < m.lo), 0),
		       coalesce(sum(l.debit - l.credit) FILTER (WHERE l.seq <= m.hi), 0),
		       coalesce(sum(l.debit - l.credit), 0),
		       m.lo IS NOT NULL
		FROM m LEFT JOIN acct.party_ledger l ON l.company_id = $1 AND l.party_id = $2 AND l.side = $3
		GROUP BY m.lo, m.hi`, companyID, partyID, side, docID).Scan(&before, &after, &total, &has)
	if err != nil {
		return before, after, err
	}
	if !has {
		before, after = total, total
	}
	if side == "ap" {
		before, after = before.Neg(), after.Neg()
	}
	return before, after, nil
}

// methodLabel is how a payment method prints.
func methodLabel(m string) string {
	switch m {
	case "":
		return ""
	case "bank":
		return "Bank transfer"
	case "credit_note":
		return "Credit note"
	case "advance":
		return "Advance"
	case "credit_account":
		return "On account"
	}
	return strings.ToUpper(m[:1]) + m[1:]
}

// docHeader reads the company block and marks a cancelled document.
func docHeader(ctx context.Context, tx pgx.Tx, companyID, branchID uuid.UUID, status string) (Header, error) {
	h, err := CompanyHeader(ctx, tx, companyID, branchID)
	if err != nil {
		return h, err
	}
	if status == "cancelled" {
		h.Copy = "Cancelled"
	}
	return h, nil
}

func dateOf(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func uuidOf(p *uuid.UUID) uuid.UUID {
	if p == nil {
		return uuid.Nil
	}
	return *p
}
