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
	ID               uuid.UUID   `json:"id"`
	CompanyID        uuid.UUID   `json:"company_id"`
	DocNo            string      `json:"doc_no"`
	Date             time.Time   `json:"doc_date"`
	Kind             string      `json:"kind"`
	VendorID         uuid.UUID   `json:"vendor_id"`
	VendorName       string      `json:"vendor_name"`
	WarehouseID      uuid.UUID   `json:"warehouse_id"`
	GRNID            uuid.UUID   `json:"grn_id"`
	VendorRef        string      `json:"vendor_ref,omitempty"`
	DueDate          time.Time   `json:"due_date"`
	Subtotal         dec.Decimal `json:"subtotal"`
	Freight          dec.Decimal `json:"freight_total"`
	TaxTotal         dec.Decimal `json:"tax_total"`
	Total            dec.Decimal `json:"total"`     // Subtotal + Freight + TaxTotal
	WHTTotal         dec.Decimal `json:"wht_total"` // withholding deducted: the vendor is owed Total − WHTTotal
	PricesIncludeTax bool        `json:"prices_include_tax"`
	Paid             dec.Decimal `json:"paid_amount"`
	Open             dec.Decimal `json:"open_amount"`
	PaymentMethod    string      `json:"payment_method,omitempty"`
	Status           string      `json:"status"`
	JournalID        uuid.UUID   `json:"journal_id"`
	OpenItemID       uuid.UUID   `json:"open_item_id"`
	CancelReason     string      `json:"cancel_reason,omitempty"`
	Version          int         `json:"version"`
	Lines            []BillLine  `json:"lines,omitempty"`
}

// BillLine is a vendor bill line as stored.
type BillLine struct {
	ID             uuid.UUID   `json:"id"`
	LineNo         int         `json:"line_no"`
	GRNLineID      uuid.UUID   `json:"grn_line_id"`
	GRNID          uuid.UUID   `json:"grn_id"`       // the receipt of the line (bills against receipts)
	WarehouseID    uuid.UUID   `json:"warehouse_id"` // where the goods were received
	ItemID         uuid.UUID   `json:"item_id"`
	ItemName       string      `json:"item_name"`
	LotID          uuid.UUID   `json:"lot_id"`
	LotNo          string      `json:"lot_no,omitempty"` // the batch, for a return of that batch (X5)
	ExpiryDate     *time.Time  `json:"expiry_date,omitempty"`
	EnteredQty     dec.Decimal `json:"entered_qty"`
	EnteredUom     uuid.UUID   `json:"entered_uom_id"`
	Qty            dec.Decimal `json:"qty"`
	Qty2           dec.Decimal `json:"qty2"`
	UnitPrice      dec.Decimal `json:"unit_price"`
	LineTotal      dec.Decimal `json:"line_total"`
	LandedCost     dec.Decimal `json:"landed_cost"`
	GRNValue       dec.Decimal `json:"grn_value"` // receipt value the line took off GRNI (bills against receipts)
	ReturnedQty    dec.Decimal `json:"returned_qty"`
	CountMethod    string      `json:"count_method,omitempty"`
	TaxGroupID     uuid.UUID   `json:"tax_group_id"`
	TaxAmount      dec.Decimal `json:"tax_amount"`
	TaxRecoverable dec.Decimal `json:"tax_recoverable"`
	WHTAmount      dec.Decimal `json:"wht_amount"`
}

const billCols = `b.id, b.company_id, b.doc_no, b.doc_date, b.kind, b.vendor_id, p.name, b.warehouse_id,
	coalesce(b.grn_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(b.vendor_ref, ''), b.due_date, b.subtotal, b.freight_total, b.tax_total, b.total,
	b.wht_total, b.prices_include_tax, b.paid_amount, coalesce(o.open_amount, 0), coalesce(b.payment_method, ''), b.status,
	coalesce(b.journal_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(b.open_item_id, '00000000-0000-0000-0000-000000000000'::uuid),
	coalesce(b.cancel_reason, ''), b.version`

const billFrom = ` FROM purchase.vendor_bills b JOIN core.parties p ON p.id = b.vendor_id LEFT JOIN acct.open_items o ON o.id = b.open_item_id `

func scanBill(row pgx.Row) (Bill, error) {
	var b Bill
	err := row.Scan(&b.ID, &b.CompanyID, &b.DocNo, &b.Date, &b.Kind, &b.VendorID, &b.VendorName, &b.WarehouseID, &b.GRNID, &b.VendorRef, &b.DueDate,
		&b.Subtotal, &b.Freight, &b.TaxTotal, &b.Total, &b.WHTTotal, &b.PricesIncludeTax, &b.Paid, &b.Open, &b.PaymentMethod, &b.Status, &b.JournalID, &b.OpenItemID, &b.CancelReason, &b.Version)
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
		SELECT l.id, l.line_no, coalesce(l.grn_line_id, `+zeroID+`), coalesce(gl.grn_id, `+zeroID+`), coalesce(gl.warehouse_id, b.warehouse_id),
			l.item_id, i.name, l.lot_id, l.entered_qty, l.entered_uom_id, l.qty, l.qty2, l.unit_price, l.line_total, l.landed_cost, l.grn_value,
			l.returned_qty, coalesce(l.count_method, ''), coalesce(l.tax_group_id, `+zeroID+`), l.tax_amount, l.tax_recoverable, l.wht_amount,
			coalesce(lt.lot_no, ''), lt.expiry_date
		FROM purchase.vendor_bill_lines l JOIN purchase.vendor_bills b ON b.id = l.vendor_bill_id JOIN inventory.items i ON i.id = l.item_id
		LEFT JOIN purchase.grn_lines gl ON gl.id = l.grn_line_id
		LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
		WHERE l.vendor_bill_id = $1 ORDER BY l.line_no`, billID)
	if err != nil {
		return nil, err
	}
	return collect(rows, func(r pgx.Rows) (BillLine, error) {
		var l BillLine
		err := r.Scan(&l.ID, &l.LineNo, &l.GRNLineID, &l.GRNID, &l.WarehouseID, &l.ItemID, &l.ItemName, &l.LotID, &l.EnteredQty, &l.EnteredUom,
			&l.Qty, &l.Qty2, &l.UnitPrice, &l.LineTotal, &l.LandedCost, &l.GRNValue, &l.ReturnedQty, &l.CountMethod,
			&l.TaxGroupID, &l.TaxAmount, &l.TaxRecoverable, &l.WHTAmount, &l.LotNo, &l.ExpiryDate)
		return l, err
	})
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

// ListBills returns vendor bills (without lines), newest first.
func (s *Service) ListBills(ctx context.Context, f ListFilter) (List[Bill], error) {
	var out List[Bill]
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, f.CompanyID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+billCols+billFrom+docWhere("b", `$2::uuid IS NULL OR b.vendor_id = $2`, ""), f.args(companyID)...)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (Bill, error) { return scanBill(r) })
		out = page(items, f.limit(), func(b Bill) Cursor { return Cursor{b.Date, b.ID} })
		return err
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
	seq         int64
}

// LedgerCursor is a keyset position in a vendor ledger. The ledger is ordered by (doc_date, seq),
// newest first: seq is the order the entries were posted in, which the running balance follows.
type LedgerCursor struct {
	Date time.Time `json:"d"`
	Seq  int64     `json:"s"`
}

// LedgerFilter selects a page of a vendor's ledger.
type LedgerFilter struct {
	VendorID uuid.UUID
	From, To *time.Time    // optional doc_date range, inclusive
	After    *LedgerCursor // start after this position (the previous page's Next)
	Limit    int           // default 50, at most 200
}

// VendorLedger is a page of a vendor's account, newest entry first. Opening is what we owed before
// From and Closing what we owe at the end of the range (the same on every page); Balance on each row
// is what we owed after it.
type VendorLedger struct {
	VendorID uuid.UUID     `json:"vendor_id"`
	Name     string        `json:"vendor_name"`
	Opening  dec.Decimal   `json:"opening_balance"`
	Rows     []LedgerRow   `json:"rows"`
	Closing  dec.Decimal   `json:"closing_balance"`
	Next     *LedgerCursor `json:"-"` // nil on the last page
}

// VendorLedger returns a page of the ledger of a vendor.
func (s *Service) VendorLedger(ctx context.Context, f LedgerFilter) (VendorLedger, error) {
	out := VendorLedger{VendorID: f.VendorID, Rows: []LedgerRow{}}
	limit := ListFilter{Limit: f.Limit}.limit()
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		v, err := loadVendor(ctx, tx, companyID, f.VendorID)
		if err != nil {
			return err
		}
		out.Name = v.Name
		const where = ` FROM acct.party_ledger WHERE company_id = $1 AND party_id = $2 AND side = 'ap'
			AND ($3::date IS NULL OR doc_date >= $3) AND ($4::date IS NULL OR doc_date <= $4)`
		if f.From != nil {
			if err := tx.QueryRow(ctx, `SELECT coalesce(sum(credit - debit), 0) FROM acct.party_ledger WHERE company_id = $1 AND party_id = $2 AND side = 'ap' AND doc_date < $3`,
				companyID, f.VendorID, *f.From).Scan(&out.Opening); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(credit - debit), 0)`+where, companyID, f.VendorID, f.From, f.To).Scan(&out.Closing); err != nil {
			return err
		}
		out.Closing = out.Closing.Add(out.Opening)
		var after, afterSeq any
		if f.After != nil {
			after, afterSeq = f.After.Date, f.After.Seq
		}
		rows, err := tx.Query(ctx, `SELECT doc_date, due_date, doc_no, source_type, source_id, coalesce(description, ''), debit, credit, seq`+where+`
			AND ($5::date IS NULL OR (doc_date, seq) < ($5::date, $6::bigint))
			ORDER BY doc_date DESC, seq DESC LIMIT $7`, companyID, f.VendorID, f.From, f.To, after, afterSeq, limit+1)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (LedgerRow, error) {
			var l LedgerRow
			err := r.Scan(&l.Date, &l.DueDate, &l.DocNo, &l.SourceType, &l.SourceID, &l.Description, &l.Debit, &l.Credit, &l.seq)
			return l, err
		})
		if err != nil || len(items) == 0 {
			return err
		}
		if len(items) > limit {
			items = items[:limit]
			out.Next = &LedgerCursor{Date: items[limit-1].Date, Seq: items[limit-1].seq}
		}
		// Balance after the newest row of the page, then walk back one entry at a time.
		var bal dec.Decimal
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(credit - debit), 0)`+where+` AND (doc_date, seq) <= ($5::date, $6::bigint)`,
			companyID, f.VendorID, f.From, f.To, items[0].Date, items[0].seq).Scan(&bal); err != nil {
			return err
		}
		bal = bal.Add(out.Opening)
		for i := range items {
			items[i].Balance = bal
			bal = bal.Sub(items[i].Credit).Add(items[i].Debit)
		}
		out.Rows = items
		return nil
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
	After       *Cursor // start after this position (the previous page's Next)
	Limit       int     // default 50, at most 200
}

// Payables lists what is owed to vendors, newest document first (keyset on doc_date and the open
// item id). Credits held by vendors (advances, returns of paid goods) are not listed.
func (s *Service) Payables(ctx context.Context, f PayablesFilter) (List[Payable], error) {
	var out List[Payable]
	limit := ListFilter{Limit: f.Limit}.limit()
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, f.CompanyID)
		if err != nil {
			return err
		}
		var after, afterID any
		if f.After != nil {
			after, afterID = f.After.Date, f.After.ID
		}
		rows, err := tx.Query(ctx, `
			SELECT o.id, o.party_id, p.name, o.source_type, o.source_id, o.doc_no, o.doc_date, o.due_date, o.amount, o.open_amount,
				greatest(($3::date - o.due_date), 0)
			FROM acct.open_items o JOIN core.parties p ON p.id = o.party_id
			WHERE o.company_id = $1 AND o.side = 'ap' AND o.open_amount > 0 AND ($2::uuid IS NULL OR o.party_id = $2)
			  AND (NOT $4 OR o.due_date < $3::date) AND ($5::date IS NULL OR (o.doc_date, o.id) < ($5::date, $6::uuid))
			ORDER BY o.doc_date DESC, o.id DESC LIMIT $7`, companyID, nullUUID(f.VendorID), orToday(f.AsOf), f.OverdueOnly, after, afterID, limit+1)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (Payable, error) {
			var p Payable
			err := r.Scan(&p.OpenItemID, &p.VendorID, &p.VendorName, &p.SourceType, &p.SourceID, &p.DocNo, &p.Date, &p.DueDate, &p.Amount, &p.Open, &p.DaysOverdue)
			p.Overdue = p.DaysOverdue > 0
			return p, err
		})
		out = page(items, limit, func(p Payable) Cursor { return Cursor{p.Date, p.OpenItemID} })
		return err
	})
	return out, err
}
