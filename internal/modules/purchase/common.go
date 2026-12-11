package purchase

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Events written to the outbox by this module (aggregate type = the entity).
const (
	EventBillPosted        = "purchase.bill.posted"
	EventBillCancelled     = "purchase.bill.cancelled"
	EventGRNPosted         = "purchase.grn.posted"
	EventGRNCancelled      = "purchase.grn.cancelled"
	EventGRNQCDecided      = "purchase.grn.qc_decided"
	EventReturnPosted      = "purchase.return.posted"
	EventOrderChanged      = "purchase.order.status_changed"
	EventLandedCostPosted  = "inventory.landed_cost.posted"
	EventVendorPaymentMade = "acct.payment.posted"
)

// record writes the audit row of a change and, when event is set, its outbox event, inside the
// business transaction so both commit or roll back with the change.
func record(ctx context.Context, tx pgx.Tx, entity string, entityID uuid.UUID, action, event string, before, after any) error {
	if err := audit.Write(ctx, tx, entity, entityID, action, before, after); err != nil {
		return err
	}
	if event == "" {
		return nil
	}
	return events.Emit(ctx, tx, event, entity, entityID, after)
}

// scope returns the caller identity and the company a command runs in: the one given, or the
// caller's own.
func scope(ctx context.Context, companyID uuid.UUID) (tenancy.Identity, uuid.UUID, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return id, uuid.Nil, tenancy.ErrNoIdentity
	}
	if companyID == uuid.Nil {
		companyID = id.CompanyID
	}
	if companyID == uuid.Nil {
		return id, uuid.Nil, apperr.Validation("company_required", "a company is required")
	}
	return id, companyID, nil
}

// defaultWarehouse returns the given warehouse after checking it, or the company's first active one.
func defaultWarehouse(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) (uuid.UUID, error) {
	if warehouseID != uuid.Nil {
		return warehouseID, checkWarehouse(ctx, tx, companyID, warehouseID)
	}
	err := tx.QueryRow(ctx, `SELECT id FROM core.warehouses WHERE company_id = $1 AND deleted_at IS NULL AND is_active ORDER BY code LIMIT 1`, companyID).Scan(&warehouseID)
	if err == pgx.ErrNoRows {
		return uuid.Nil, apperr.Validation("warehouse_required", "the company has no warehouse")
	}
	return warehouseID, err
}

func orToday(t time.Time) time.Time {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return dateOnly(t)
}

// poolState is the quantity and value of one cost pool.
type poolState struct {
	Qty   dec.Decimal
	Value dec.Decimal
}

// poolTracker hands out the stock that is still in each cost pool, so that several lines of the
// same item cannot each claim the same units when an amount is split between stock and expense.
type poolTracker struct {
	companyID uuid.UUID
	pools     map[[2]uuid.UUID]*poolState
}

func newPoolTracker(companyID uuid.UUID) *poolTracker {
	return &poolTracker{companyID: companyID, pools: map[[2]uuid.UUID]*poolState{}}
}

func (p *poolTracker) pool(ctx context.Context, tx pgx.Tx, item inventory.Item, lotID uuid.UUID) (*poolState, error) {
	key := [2]uuid.UUID{item.ID, uuid.Nil}
	if item.CostByLot {
		key[1] = lotID
	}
	if ps, ok := p.pools[key]; ok {
		return ps, nil
	}
	ps := &poolState{}
	err := tx.QueryRow(ctx, `SELECT qty, value FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 FOR UPDATE`,
		p.companyID, key[0], key[1]).Scan(&ps.Qty, &ps.Value)
	if err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	p.pools[key] = ps
	return ps, nil
}

// split divides an amount that belongs to qty units of a line between the part of those units that
// is still in stock (it changes the stock value) and the part already issued (it is an expense).
// A reduction larger than the value left in the pool is taken as expense in full.
func (p *poolTracker) split(ctx context.Context, tx pgx.Tx, item inventory.Item, lotID uuid.UUID, qty, amount dec.Decimal) (stock, expense dec.Decimal, err error) {
	if amount.IsZero() {
		return dec.Zero, dec.Zero, nil
	}
	ps, err := p.pool(ctx, tx, item, lotID)
	if err != nil {
		return dec.Zero, dec.Zero, err
	}
	in := qty
	if ps.Qty.LessThan(in) {
		in = ps.Qty
	}
	if !in.IsPositive() || !qty.IsPositive() {
		return dec.Zero, amount, nil
	}
	stock = amount
	if !in.Equal(qty) {
		stock = dec.Money(amount.Mul(in).Div(qty))
	}
	if stock.IsNegative() && ps.Value.Add(stock).IsNegative() {
		return dec.Zero, amount, nil
	}
	ps.Qty = ps.Qty.Sub(in)
	ps.Value = ps.Value.Add(stock)
	return stock, amount.Sub(stock), nil
}

// settlement is what booking a bill against the vendor did.
type settlement struct {
	OpenItemID   uuid.UUID
	Advance      dec.Decimal
	Paid         dec.Decimal
	Open         dec.Decimal
	PaymentID    uuid.UUID
	PaymentDocNo string
}

// settleBill books a posted bill against the vendor: the payable (open item and ledger row with its
// due date), the withholding tax deducted from it, any advance the vendor already holds, and the
// payment made with the purchase. total is the bill with tax; the vendor is owed total − wht.
func settleBill(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, v vendor, billID uuid.UUID, docNo string, date, due time.Time, total, wht dec.Decimal, journalID uuid.UUID, pay *PaymentInput) (settlement, error) {
	var out settlement
	if pay != nil && (pay.Method == "none" || pay.Method == "credit") {
		pay = nil
	}
	payable := total.Sub(wht)
	if !total.IsPositive() || !payable.IsPositive() {
		if pay != nil && pay.Amount.IsPositive() {
			return out, apperr.Validation("over_payment", "the payment is more than the bill")
		}
		return out, nil
	}
	var err error
	if out.OpenItemID, err = acct.AddOpenItem(ctx, tx, acct.OpenItem{
		CompanyID: companyID, PartyID: v.ID, Side: acct.SideAP, SourceType: SrcVendorBill, SourceID: billID,
		DocNo: docNo, Date: date, DueDate: due, Amount: payable,
	}); err != nil {
		return out, err
	}
	if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
		CompanyID: companyID, PartyID: v.ID, Side: acct.SideAP, Date: date, DueDate: &due, SourceType: SrcVendorBill, SourceID: billID,
		DocNo: docNo, Description: "Purchase bill", Credit: total, JournalID: journalID,
	}); err != nil {
		return out, err
	}
	if wht.IsPositive() {
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
			CompanyID: companyID, PartyID: v.ID, Side: acct.SideAP, Date: date, SourceType: SrcVendorBill, SourceID: billID,
			DocNo: docNo, Description: "Withholding tax deducted", Debit: wht, JournalID: journalID,
		}); err != nil {
			return out, err
		}
	}
	if out.Advance, err = acct.ApplyAdvances(ctx, tx, companyID, v.ID, acct.SideAP, out.OpenItemID, payable, date, SrcVendorBill, billID); err != nil {
		return out, err
	}
	out.Open = payable.Sub(out.Advance)
	if pay == nil {
		return out, nil
	}
	amount := dec.Money(pay.Amount)
	if amount.IsNegative() {
		return out, apperr.Validation("bad_amount", "payment amount cannot be negative")
	}
	if amount.IsZero() {
		amount = out.Open
	}
	if amount.GreaterThan(out.Open) {
		return out, apperr.Validation("over_payment", "the payment %s is more than the %s still open on the bill", amount, out.Open)
	}
	if !amount.IsPositive() {
		return out, nil
	}
	if _, err := acct.MethodRole(pay.Method); err != nil {
		return out, err
	}
	res, err := acct.PostPayment(ctx, tx, acct.PaymentInput{
		CompanyID: companyID, Date: date, Direction: "out", PartyID: v.ID, Method: pay.Method, Amount: amount,
		Reference: pay.Reference, Allocations: []acct.Allocation{{OpenItemID: out.OpenItemID, Amount: amount}},
		SourceType: SrcVendorBill, SourceID: billID,
	})
	if err != nil {
		return out, err
	}
	out.Paid, out.Open, out.PaymentID, out.PaymentDocNo = amount, out.Open.Sub(amount), res.ID, res.DocNo
	return out, link(ctx, tx, companyID, SrcPayment, res.ID, SrcVendorBill, billID, "pays")
}

// billHeader is a vendor bill row to insert as posted.
type billHeader struct {
	ID          uuid.UUID
	CompanyID   uuid.UUID
	DocNo       string
	Date        time.Time
	Kind        string
	VendorID    uuid.UUID
	WarehouseID uuid.UUID
	GRNID       uuid.UUID
	VendorRef   string
	DueDate     time.Time
	Subtotal    dec.Decimal
	Freight     dec.Decimal
	Tax         dec.Decimal // tax on the lines and on the vendor's own charges
	WHT         dec.Decimal // withholding deducted: the vendor is owed Total − WHT
	Total       dec.Decimal // Subtotal + Freight + Tax
	Inclusive   bool        // prices were entered including tax
	WHTCodeID   uuid.UUID
	Notes       string
}

func insertBill(ctx context.Context, tx pgx.Tx, id tenancy.Identity, b billHeader) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO purchase.vendor_bills (id, tenant_id, company_id, doc_no, doc_date, kind, vendor_id, warehouse_id, grn_id, vendor_ref, due_date,
			subtotal, freight_total, total, status, notes, posted_at, posted_by, created_by, updated_by, tax_total, wht_total, prices_include_tax, withholding_code_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, 'posted', $15, now(), $16, $16, $16, $17, $18, $19, $20)`,
		b.ID, id.TenantID, b.CompanyID, b.DocNo, b.Date, b.Kind, b.VendorID, b.WarehouseID, nullUUID(b.GRNID), nullStr(b.VendorRef), b.DueDate,
		b.Subtotal, b.Freight, b.Total, nullStr(b.Notes), nullUUID(id.UserID), b.Tax, b.WHT, b.Inclusive, nullUUID(b.WHTCodeID))
	return err
}

// finishBill stores what posting and settlement produced on the bill row.
func finishBill(ctx context.Context, tx pgx.Tx, billID, journalID uuid.UUID, st settlement, pay *PaymentInput) error {
	var method *string
	if pay != nil && st.Paid.IsPositive() {
		m := pay.Method
		if m == "" {
			m = "cash"
		}
		method = &m
	}
	_, err := tx.Exec(ctx, `UPDATE purchase.vendor_bills SET journal_id = $2, open_item_id = $3, paid_amount = $4, payment_method = $5 WHERE id = $1`,
		billID, nullUUID(journalID), nullUUID(st.OpenItemID), st.Advance.Add(st.Paid), method)
	return err
}
