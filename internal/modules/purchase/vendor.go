package purchase

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Bill is a vendor bill as stored.
type Bill struct {
	ID            uuid.UUID   `json:"id"`
	CompanyID     uuid.UUID   `json:"company_id"`
	DocNo         string      `json:"doc_no"`
	Date          time.Time   `json:"doc_date"`
	Kind          string      `json:"kind"`
	VendorID      uuid.UUID   `json:"vendor_id"`
	VendorName    string      `json:"vendor_name"`
	WarehouseID   uuid.UUID   `json:"warehouse_id"`
	GRNID         uuid.UUID   `json:"grn_id"`
	VendorRef     string      `json:"vendor_ref,omitempty"`
	DueDate       time.Time   `json:"due_date"`
	Subtotal      dec.Decimal `json:"subtotal"`
	Freight       dec.Decimal `json:"freight_total"`
	Total         dec.Decimal `json:"total"`
	Paid          dec.Decimal `json:"paid_amount"`
	Open          dec.Decimal `json:"open_amount"`
	PaymentMethod string      `json:"payment_method,omitempty"`
	Status        string      `json:"status"`
	JournalID     uuid.UUID   `json:"journal_id"`
	OpenItemID    uuid.UUID   `json:"open_item_id"`
	CancelReason  string      `json:"cancel_reason,omitempty"`
	Version       int         `json:"version"`
	Lines         []BillLine  `json:"lines,omitempty"`
}

// BillLine is a vendor bill line as stored.
type BillLine struct {
	ID          uuid.UUID   `json:"id"`
	LineNo      int         `json:"line_no"`
	GRNLineID   uuid.UUID   `json:"grn_line_id"`
	ItemID      uuid.UUID   `json:"item_id"`
	ItemName    string      `json:"item_name"`
	LotID       uuid.UUID   `json:"lot_id"`
	EnteredQty  dec.Decimal `json:"entered_qty"`
	EnteredUom  uuid.UUID   `json:"entered_uom_id"`
	Qty         dec.Decimal `json:"qty"`
	Qty2        dec.Decimal `json:"qty2"`
	UnitPrice   dec.Decimal `json:"unit_price"`
	LineTotal   dec.Decimal `json:"line_total"`
	LandedCost  dec.Decimal `json:"landed_cost"`
	ReturnedQty dec.Decimal `json:"returned_qty"`
	CountMethod string      `json:"count_method,omitempty"`
}

const billCols = `b.id, b.company_id, b.doc_no, b.doc_date, b.kind, b.vendor_id, p.name, b.warehouse_id,
	coalesce(b.grn_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(b.vendor_ref, ''), b.due_date, b.subtotal, b.freight_total, b.total,
	b.paid_amount, coalesce(o.open_amount, 0), coalesce(b.payment_method, ''), b.status,
	coalesce(b.journal_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(b.open_item_id, '00000000-0000-0000-0000-000000000000'::uuid),
	coalesce(b.cancel_reason, ''), b.version`

const billFrom = ` FROM purchase.vendor_bills b JOIN core.parties p ON p.id = b.vendor_id LEFT JOIN acct.open_items o ON o.id = b.open_item_id `

func scanBill(row pgx.Row) (Bill, error) {
	var b Bill
	err := row.Scan(&b.ID, &b.CompanyID, &b.DocNo, &b.Date, &b.Kind, &b.VendorID, &b.VendorName, &b.WarehouseID, &b.GRNID, &b.VendorRef, &b.DueDate,
		&b.Subtotal, &b.Freight, &b.Total, &b.Paid, &b.Open, &b.PaymentMethod, &b.Status, &b.JournalID, &b.OpenItemID, &b.CancelReason, &b.Version)
	return b, err
}

func loadBill(ctx context.Context, tx pgx.Tx, companyID, billID uuid.UUID, lock bool) (Bill, error) {
	if lock {
		var n int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM purchase.vendor_bills WHERE id = $1 AND company_id = $2 FOR UPDATE`, billID, companyID).Scan(&n); err != nil {
			if err == pgx.ErrNoRows {
				return Bill{}, apperr.NotFound("vendor bill")
			}
			return Bill{}, err
		}
	}
	b, err := scanBill(tx.QueryRow(ctx, `SELECT `+billCols+billFrom+` WHERE b.id = $1 AND b.company_id = $2`, billID, companyID))
	if err == pgx.ErrNoRows {
		return b, apperr.NotFound("vendor bill")
	}
	return b, err
}

func loadBillLines(ctx context.Context, tx pgx.Tx, billID uuid.UUID) ([]BillLine, error) {
	rows, err := tx.Query(ctx, `
		SELECT l.id, l.line_no, coalesce(l.grn_line_id, '00000000-0000-0000-0000-000000000000'::uuid), l.item_id, i.name, l.lot_id, l.entered_qty,
			l.entered_uom_id, l.qty, l.qty2, l.unit_price, l.line_total, l.landed_cost, l.returned_qty, coalesce(l.count_method, '')
		FROM purchase.vendor_bill_lines l JOIN inventory.items i ON i.id = l.item_id
		WHERE l.vendor_bill_id = $1 ORDER BY l.line_no`, billID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BillLine
	for rows.Next() {
		var l BillLine
		if err := rows.Scan(&l.ID, &l.LineNo, &l.GRNLineID, &l.ItemID, &l.ItemName, &l.LotID, &l.EnteredQty, &l.EnteredUom, &l.Qty, &l.Qty2,
			&l.UnitPrice, &l.LineTotal, &l.LandedCost, &l.ReturnedQty, &l.CountMethod); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// GetBill returns a vendor bill with its lines.
func (s *Service) GetBill(ctx context.Context, billID uuid.UUID) (Bill, error) {
	var b Bill
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		if b, err = loadBill(ctx, tx, companyID, billID, false); err != nil {
			return err
		}
		b.Lines, err = loadBillLines(ctx, tx, billID)
		return err
	})
	return b, err
}

// BillFilter narrows a list of vendor bills.
type BillFilter struct {
	CompanyID uuid.UUID
	VendorID  uuid.UUID
	Status    string
	From, To  *time.Time
	Limit     int
}

// ListBills returns vendor bills, newest first.
func (s *Service) ListBills(ctx context.Context, f BillFilter) ([]Bill, error) {
	var out []Bill
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, f.CompanyID)
		if err != nil {
			return err
		}
		if f.Limit <= 0 || f.Limit > 200 {
			f.Limit = 50
		}
		rows, err := tx.Query(ctx, `SELECT `+billCols+billFrom+`
			WHERE b.company_id = $1 AND ($2::uuid IS NULL OR b.vendor_id = $2) AND ($3::text IS NULL OR b.status = $3)
			  AND ($4::date IS NULL OR b.doc_date >= $4) AND ($5::date IS NULL OR b.doc_date <= $5)
			ORDER BY b.doc_date DESC, b.id DESC LIMIT $6`, companyID, nullUUID(f.VendorID), nullStr(f.Status), f.From, f.To, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			b, err := scanBill(rows)
			if err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// PayVendorInput is the Pay Vendor screen.
type PayVendorInput struct {
	CompanyID uuid.UUID   `json:"company_id"`
	VendorID  uuid.UUID   `json:"vendor_id"`
	Date      time.Time   `json:"-"`
	Method    string      `json:"method"` // cash, bank, card, cheque, wallet
	Amount    dec.Decimal `json:"amount"`
	Reference string      `json:"reference"`
	Notes     string      `json:"notes"`
	// Allocations names the bills to settle. Empty settles the oldest due first; anything left over
	// stays as an advance that the next bill uses up.
	Allocations []acct.Allocation `json:"allocations"`
}

// PayVendor pays a vendor: Dr AP (Dr Vendor Advances for the unallocated rest) / Cr Cash or Bank.
func (s *Service) PayVendor(ctx context.Context, in PayVendorInput) (acct.PaymentResult, error) {
	var out acct.PaymentResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, in.CompanyID)
		if err != nil {
			return err
		}
		v, err := loadVendor(ctx, tx, companyID, in.VendorID)
		if err != nil {
			return err
		}
		if out, err = acct.PostPayment(ctx, tx, acct.PaymentInput{
			CompanyID: companyID, Date: orToday(in.Date), Direction: "out", PartyID: v.ID, Method: in.Method, Amount: in.Amount,
			Reference: in.Reference, Notes: in.Notes, Allocations: in.Allocations,
		}); err != nil {
			return err
		}
		for _, a := range out.Allocated {
			var billID uuid.UUID
			err := tx.QueryRow(ctx, `UPDATE purchase.vendor_bills SET paid_amount = paid_amount + $2, updated_at = now() WHERE open_item_id = $1 RETURNING id`,
				a.OpenItemID, a.Amount).Scan(&billID)
			if err == pgx.ErrNoRows {
				continue // a payable that is not a bill (a landed cost)
			}
			if err != nil {
				return err
			}
			if err := link(ctx, tx, companyID, SrcPayment, out.ID, SrcVendorBill, billID, "pays"); err != nil {
				return err
			}
		}
		return record(ctx, tx, SrcPayment, out.ID, audit.ActionPost, EventVendorPaymentMade, nil,
			map[string]any{"payment": out, "direction": "out", "vendor_id": v.ID, "method": in.Method, "amount": in.Amount})
	})
	return out, err
}

// LedgerRow is one line of a vendor's ledger. Balance is what we owe after the row.
type LedgerRow struct {
	Date        time.Time   `json:"doc_date"`
	DueDate     *time.Time  `json:"due_date,omitempty"`
	DocNo       string      `json:"doc_no"`
	SourceType  string      `json:"source_type"`
	SourceID    uuid.UUID   `json:"source_id"`
	Description string      `json:"description"`
	Debit       dec.Decimal `json:"debit"`  // payments, returns
	Credit      dec.Decimal `json:"credit"` // bills
	Balance     dec.Decimal `json:"balance"`
}

// VendorLedger is a vendor's account: what we owed at the start, every bill, payment and return
// in the period, and what we owe at the end.
type VendorLedger struct {
	VendorID uuid.UUID   `json:"vendor_id"`
	Name     string      `json:"vendor_name"`
	Opening  dec.Decimal `json:"opening_balance"`
	Rows     []LedgerRow `json:"rows"`
	Closing  dec.Decimal `json:"closing_balance"`
}

// VendorLedger returns the ledger of a vendor between two dates (either may be nil).
func (s *Service) VendorLedger(ctx context.Context, vendorID uuid.UUID, from, to *time.Time) (VendorLedger, error) {
	out := VendorLedger{VendorID: vendorID}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		v, err := loadVendor(ctx, tx, companyID, vendorID)
		if err != nil {
			return err
		}
		out.Name = v.Name
		if from != nil {
			if err := tx.QueryRow(ctx, `SELECT coalesce(sum(credit - debit), 0) FROM acct.party_ledger WHERE company_id = $1 AND party_id = $2 AND side = 'ap' AND doc_date < $3`,
				companyID, vendorID, *from).Scan(&out.Opening); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `
			SELECT doc_date, due_date, doc_no, source_type, source_id, coalesce(description, ''), debit, credit
			FROM acct.party_ledger
			WHERE company_id = $1 AND party_id = $2 AND side = 'ap' AND ($3::date IS NULL OR doc_date >= $3) AND ($4::date IS NULL OR doc_date <= $4)
			ORDER BY doc_date, seq`, companyID, vendorID, from, to)
		if err != nil {
			return err
		}
		defer rows.Close()
		bal := out.Opening
		for rows.Next() {
			var r LedgerRow
			if err := rows.Scan(&r.Date, &r.DueDate, &r.DocNo, &r.SourceType, &r.SourceID, &r.Description, &r.Debit, &r.Credit); err != nil {
				return err
			}
			bal = bal.Add(r.Credit).Sub(r.Debit)
			r.Balance = bal
			out.Rows = append(out.Rows, r)
		}
		out.Closing = bal
		return rows.Err()
	})
	return out, err
}

// Payable is an unpaid vendor document.
type Payable struct {
	OpenItemID  uuid.UUID   `json:"open_item_id"`
	VendorID    uuid.UUID   `json:"vendor_id"`
	VendorName  string      `json:"vendor_name"`
	SourceType  string      `json:"source_type"`
	SourceID    uuid.UUID   `json:"source_id"`
	DocNo       string      `json:"doc_no"`
	Date        time.Time   `json:"doc_date"`
	DueDate     time.Time   `json:"due_date"`
	Amount      dec.Decimal `json:"amount"`
	Open        dec.Decimal `json:"open_amount"`
	DaysOverdue int         `json:"days_overdue"` // 0 when not yet due
	Overdue     bool        `json:"overdue"`
}

// PayablesFilter narrows the payables list.
type PayablesFilter struct {
	CompanyID uuid.UUID
	VendorID  uuid.UUID
	// AsOf is the day the list is for (default today): a payable is overdue when its due date is before it.
	AsOf        time.Time
	OverdueOnly bool
}

// Payables lists what is owed to vendors, earliest due date first. Credits held by vendors
// (advances, returns of paid goods) are not listed.
func (s *Service) Payables(ctx context.Context, f PayablesFilter) ([]Payable, error) {
	var out []Payable
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, f.CompanyID)
		if err != nil {
			return err
		}
		asOf := orToday(f.AsOf)
		rows, err := tx.Query(ctx, `
			SELECT o.id, o.party_id, p.name, o.source_type, o.source_id, o.doc_no, o.doc_date, o.due_date, o.amount, o.open_amount,
				greatest(($3::date - o.due_date), 0)
			FROM acct.open_items o JOIN core.parties p ON p.id = o.party_id
			WHERE o.company_id = $1 AND o.side = 'ap' AND o.open_amount > 0 AND ($2::uuid IS NULL OR o.party_id = $2)
			  AND (NOT $4 OR o.due_date < $3::date)
			ORDER BY o.due_date, o.doc_date, o.id`, companyID, nullUUID(f.VendorID), asOf, f.OverdueOnly)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r Payable
			if err := rows.Scan(&r.OpenItemID, &r.VendorID, &r.VendorName, &r.SourceType, &r.SourceID, &r.DocNo, &r.Date, &r.DueDate, &r.Amount, &r.Open, &r.DaysOverdue); err != nil {
				return err
			}
			r.Overdue = r.DaysOverdue > 0
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}
