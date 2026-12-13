package pos_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

var eq = testkit.Eq

func d(s string) dec.Decimal { return dec.S(s) }

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %q, got nil", code)
	}
	if got := apperr.Code(err); got != code {
		t.Fatalf("expected error %q, got %q (%v)", code, got, err)
	}
}

func count(t *testing.T, f *testkit.Fixture, q string, args ...any) int {
	t.Helper()
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&n) })
	return n
}

// shop is a company with one register and shampoo in stock: 100 pieces at 250, sold at 320.
type shop struct {
	f       *testkit.Fixture
	s       *pos.Service
	term    pos.Terminal
	shampoo inventory.Item
}

func newShop(t *testing.T) *shop {
	t.Helper()
	f := testkit.StandardCompany(t)
	s := pos.New(f.Pool)
	it := f.Item(inventory.ItemInput{Code: "SH200", Name: "Shampoo 200ml", Barcode: "8901234567890", SalePrice: d("320")})
	f.Stock(it.ID, uuid.Nil, d("100"), dec.Zero, d("25000"))
	term := must(s.CreateTerminal(f.Ctx, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID}))
	return &shop{f: f, s: s, term: term, shampoo: it}
}

func (sh *shop) open(t *testing.T, float string) pos.Shift {
	t.Helper()
	return must(sh.s.OpenShift(sh.f.Ctx, pos.OpenShiftInput{TerminalID: sh.term.ID, OpeningFloat: d(float), Date: testkit.Day(2)}))
}

func (sh *shop) lines(qty string) []sales.SaleLine {
	return []sales.SaleLine{{ItemID: sh.shampoo.ID, Qty: d(qty)}}
}

func tender(method, amount string) sales.Tender {
	t := sales.Tender{Method: method}
	if amount != "" {
		t.Amount = d(amount)
	}
	return t
}

func (sh *shop) sell(t *testing.T, in pos.SaleInput) pos.SaleResult {
	t.Helper()
	res, err := sh.s.Sell(sh.f.Ctx, in)
	if err != nil {
		t.Fatalf("sell: %v", err)
	}
	sh.f.AssertInvariants()
	return res
}

func tenderOf(r pos.Report, method string) pos.TenderTotal {
	for _, x := range r.Tenders {
		if x.Method == method {
			return x
		}
	}
	return pos.TenderTotal{Method: method}
}

// A day at the register: open with a float, three sales (one split between card and cash), a petty
// cash payout, an X report, then a blind close that finds the drawer 50 short.
func TestShiftDay(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	shift := sh.open(t, "5000")
	if shift.ShiftNo != 1 || shift.Status != "open" {
		t.Fatalf("shift %+v", shift)
	}
	_, err := sh.s.OpenShift(f.Ctx, pos.OpenShiftInput{TerminalID: sh.term.ID, Date: testkit.Day(2)})
	wantCode(t, err, "shift_already_open")

	// 1. Two pieces, 1,000 in cash: 360 change.
	r1 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("2"), Tenders: []sales.Tender{tender("cash", "1000")}})
	eq(t, "sale 1 total", r1.Total, "640")
	eq(t, "sale 1 cash received", r1.CashReceived, "1000")
	eq(t, "sale 1 change", r1.ChangeDue, "360")
	eq(t, "sale 1 profit", r1.Profit, "140")
	if r1.Kind != "pos" || r1.Status != "accepted" || r1.ShiftID != shift.ID {
		t.Errorf("sale 1: kind %s status %s shift %s", r1.Kind, r1.Status, r1.ShiftID)
	}
	// 2. Three pieces (960): 500 by card, 500 in cash: 460 kept, 40 change.
	r2 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("3"), Tenders: []sales.Tender{tender("card", "500"), tender("cash", "500")}})
	eq(t, "sale 2 total", r2.Total, "960")
	eq(t, "sale 2 change", r2.ChangeDue, "40")
	eq(t, "sale 2 paid", r2.Paid, "960")
	// 3. One piece by wallet.
	r3 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("wallet", "320")}})
	eq(t, "sale 3 change", r3.ChangeDue, "0")

	// Not enough cash for a walk-in.
	_, err = sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cash", "300")}})
	wantCode(t, err, "insufficient_payment")
	f.AssertInvariants()

	// Petty cash: 200 paid out for milk (Misc expense 6900).
	mv := must(sh.s.MoveCash(f.Ctx, pos.CashMovementInput{ShiftID: shift.ID, Kind: "out", Amount: d("200"), Reason: "Milk for staff tea"}))
	eq(t, "drawer after payout", mv.DrawerCash, "5900")
	_, err = sh.s.MoveCash(f.Ctx, pos.CashMovementInput{ShiftID: shift.ID, Kind: "drop", Amount: d("10000")})
	wantCode(t, err, "insufficient_cash")
	f.AssertInvariants()

	x := must(sh.s.XReport(f.Ctx, shift.ID))
	if x.Kind != "x" || x.Receipts != 3 || x.FirstReceipt != r1.DocNo || x.LastReceipt != r3.DocNo {
		t.Errorf("x report header: kind %s receipts %d first %s last %s", x.Kind, x.Receipts, x.FirstReceipt, x.LastReceipt)
	}
	eq(t, "x gross", x.GrossSales, "1920")
	eq(t, "x net", x.NetSales, "1920")
	eq(t, "x credit sales", x.CreditSales, "0")
	cash := tenderOf(x, "cash")
	if cash.Count != 2 {
		t.Errorf("cash tenders: %d", cash.Count)
	}
	eq(t, "x cash tenders", cash.Amount, "1100")
	eq(t, "x card", tenderOf(x, "card").Amount, "500")
	eq(t, "x wallet", tenderOf(x, "wallet").Amount, "320")
	eq(t, "x cash out", x.CashOut, "200")
	eq(t, "x expected cash", x.ExpectedCash, "5900")
	if len(x.Categories) != 1 {
		t.Fatalf("categories %+v", x.Categories)
	}
	eq(t, "x category sales", x.Categories[0].Sales, "1920")
	eq(t, "x category qty", x.Categories[0].Qty, "6")

	// Blind close: 5,850 counted, 50 short.
	closed := must(sh.s.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: shift.ID, Denominations: []pos.Denomination{
		{Value: d("5000"), Count: 1}, {Value: d("500"), Count: 1}, {Value: d("100"), Count: 3}, {Value: d("50"), Count: 1},
	}}))
	f.AssertInvariants()
	if closed.Shift.Status != "closed" || closed.Shift.VarianceJournalID == nil {
		t.Fatalf("closed shift %+v", closed.Shift)
	}
	eq(t, "counted", *closed.Shift.CountedCash, "5850")
	eq(t, "variance", *closed.Shift.Variance, "-50")
	eq(t, "z expected", closed.Report.ExpectedCash, "5900")
	eq(t, "Cash Over/Short 6310", f.AccountBalance("6310"), "50")
	eq(t, "Cash 1100", f.AccountBalance("1100"), "100850") // 100,000 + 640 + 460 − 200 − 50
	eq(t, "Card clearing 1210", f.AccountBalance("1210"), "820")
	eq(t, "Misc expense 6900", f.AccountBalance("6900"), "200")
	eq(t, "Sales 4100", f.AccountBalance("4100"), "-1920")
	eq(t, "COGS 5100", f.AccountBalance("5100"), "1500")
	eq(t, "stock", f.StockQty(sh.shampoo.ID), "94")

	z := must(sh.s.ZReport(f.Ctx, shift.ID))
	if z.Kind != "z" || z.Status != "closed" || z.CountedCash == nil || z.Receipts != 3 {
		t.Fatalf("z report %+v", z)
	}
	eq(t, "z variance", *z.Variance, "-50")
	eq(t, "z net", z.NetSales, "1920")

	_, err = sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cash", "")}})
	wantCode(t, err, "shift_closed")
	_, err = sh.s.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: shift.ID, Denominations: []pos.Denomination{{Value: d("1"), Count: 1}}})
	wantCode(t, err, "shift_closed")
	if n := count(t, f, `SELECT count(*) FROM audit.audit_log WHERE entity = 'pos.shift' AND entity_id = $1`, shift.ID); n < 2 {
		t.Errorf("audit rows for the shift: %d", n)
	}
	if n := count(t, f, `SELECT count(*) FROM core.outbox WHERE event_type IN ('pos.shift.opened', 'pos.shift.closed') AND aggregate_id = $1`, shift.ID); n != 2 {
		t.Errorf("outbox events for the shift: %d", n)
	}

	next := sh.open(t, "1000")
	if next.ShiftNo != 2 {
		t.Errorf("next shift no %d", next.ShiftNo)
	}
}

// A variance above the terminal's threshold needs a supervisor.
func TestVarianceNeedsApproval(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	term := must(sh.s.UpdateTerminal(f.Ctx, sh.term.ID, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID,
		VarianceThreshold: d("10"), Version: sh.term.Version}))
	eq(t, "threshold", term.VarianceThreshold, "10")
	_, err := sh.s.UpdateTerminal(f.Ctx, sh.term.ID, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID, Version: sh.term.Version})
	wantCode(t, err, "version_conflict")
	shift := sh.open(t, "1000")
	cashier := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{pos.PermShiftClose: true}})
	count50 := []pos.Denomination{{Value: d("50"), Count: 19}} // 950: 50 short
	_, err = sh.s.CloseShift(cashier, pos.CloseShiftInput{ShiftID: shift.ID, Denominations: count50})
	wantCode(t, err, "variance_needs_approval")
	res := must(sh.s.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: shift.ID, Denominations: count50}))
	eq(t, "variance", *res.Shift.Variance, "-50")
	f.AssertInvariants()

	// Over: counted more than expected posts Dr Cash / Cr Cash Over/Short.
	shift2 := sh.open(t, "100")
	res2 := must(sh.s.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: shift2.ID, Denominations: []pos.Denomination{{Value: d("105"), Count: 1}}}))
	eq(t, "over", *res2.Shift.Variance, "5")
	eq(t, "6310 net", f.AccountBalance("6310"), "45")
	f.AssertInvariants()
}

// Returns against a receipt, a void in the same shift, and a named customer paying part in cash.
func TestReturnVoidAndCustomer(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	shift := sh.open(t, "1000")

	// Exact cash (a cash tender without an amount).
	r1 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("2"), Tenders: []sales.Tender{tender("cash", "")}})
	eq(t, "exact cash received", r1.CashReceived, "640")
	eq(t, "exact cash change", r1.ChangeDue, "0")

	ret := must(sh.s.Return(f.Ctx, pos.ReturnInput{ShiftID: shift.ID, ReceiptNo: r1.DocNo, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("1")}}, Reason: "Wrong size"}))
	f.AssertInvariants()
	eq(t, "refund", ret.Refunded, "320")
	eq(t, "return cost", ret.CostTotal, "250")
	if ret.RefundMethod != "cash" {
		t.Errorf("refund method %s", ret.RefundMethod)
	}
	eq(t, "stock after return", f.StockQty(sh.shampoo.ID), "99")
	_, err := sh.s.Return(f.Ctx, pos.ReturnInput{ShiftID: shift.ID, ReceiptNo: r1.DocNo, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("2")}}})
	wantCode(t, err, "over_return")
	_, err = sh.s.Return(f.Ctx, pos.ReturnInput{ShiftID: shift.ID, ReceiptNo: "POS-999999", Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("1")}}})
	wantCode(t, err, "not_found")

	// A receipt voided in the same shift: stock and money come back, it shows as a void.
	r2 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cash", "500")}})
	eq(t, "change", r2.ChangeDue, "180")
	if err := sh.s.Void(f.Ctx, pos.VoidInput{InvoiceID: r2.ID, Reason: "Customer changed mind"}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	wantCode(t, sh.s.Void(f.Ctx, pos.VoidInput{InvoiceID: r2.ID, Reason: "again"}), "invoice_not_posted")
	wantCode(t, sh.s.Void(f.Ctx, pos.VoidInput{InvoiceID: r2.ID}), "reason_required")
	eq(t, "stock after void", f.StockQty(sh.shampoo.ID), "99")

	// Named customer: 10 pieces (3,200). Paying 5,000 in cash gives 1,800 change and leaves nothing owed.
	ali := f.Customer("Ali", d("20000"), 20)
	r3 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, CustomerID: ali, Lines: sh.lines("10"), Tenders: []sales.Tender{tender("cash", "5000")}})
	eq(t, "customer change", r3.ChangeDue, "1800")
	eq(t, "customer credit", r3.Credit, "0")
	eq(t, "Ali owes", f.PartyBalance(ali, "ar"), "0")
	// Paying 1,000 of 3,200: 2,200 goes on the khata.
	r4 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, CustomerID: ali, Lines: sh.lines("10"), Tenders: []sales.Tender{tender("cash", "1000")}})
	eq(t, "part paid change", r4.ChangeDue, "0")
	eq(t, "part paid credit", r4.Credit, "2200")
	eq(t, "Ali owes", f.PartyBalance(ali, "ar"), "2200")

	x := must(sh.s.XReport(f.Ctx, shift.ID))
	if x.Receipts != 3 || x.Voids != 1 || x.Returns != 1 {
		t.Errorf("x: receipts %d voids %d returns %d", x.Receipts, x.Voids, x.Returns)
	}
	eq(t, "void total", x.VoidTotal, "320")
	eq(t, "cash refunds", x.CashRefunds, "320")
	eq(t, "net sales", x.NetSales, "7040") // 640 + 3,200 + 3,200
	eq(t, "credit sales", x.CreditSales, "2200")
	eq(t, "cash sales", tenderOf(x, "cash").Amount, "4840") // 640 + 3,200 + 1,000
	eq(t, "expected cash", x.ExpectedCash, "5520")          // 1,000 + 4,840 − 320
	f.AssertInvariants()
}

func TestHoldAndResume(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	cart := json.RawMessage(`{"lines":[{"item_id":"` + sh.shampoo.ID.String() + `","qty":"2"}]}`)
	h := must(sh.s.Hold(f.Ctx, pos.HoldInput{TerminalID: sh.term.ID, Label: "Lady in red", Cart: cart}))
	must(sh.s.Hold(f.Ctx, pos.HoldInput{TerminalID: sh.term.ID, Label: "Second", Cart: json.RawMessage(`{"lines":[]}`)}))
	held := must(sh.s.ListHeld(f.Ctx, sh.term.ID))
	if len(held) != 2 || held[0].ID != h.ID || held[0].Label != "Lady in red" {
		t.Fatalf("held %+v", held)
	}
	back := must(sh.s.Resume(f.Ctx, h.ID))
	if back.Status != "resumed" {
		t.Errorf("status %s", back.Status)
	}
	var a, b any
	_ = json.Unmarshal(cart, &a)
	_ = json.Unmarshal(back.Cart, &b)
	if ja, jb := mustJSON(a), mustJSON(b); ja != jb {
		t.Errorf("cart changed: %s vs %s", ja, jb)
	}
	_, err := sh.s.Resume(f.Ctx, h.ID)
	wantCode(t, err, "cart_not_held")
	must(sh.s.Discard(f.Ctx, held[1].ID))
	if left := must(sh.s.ListHeld(f.Ctx, sh.term.ID)); len(left) != 0 {
		t.Errorf("still held: %d", len(left))
	}
	_, err = sh.s.Hold(f.Ctx, pos.HoldInput{TerminalID: sh.term.ID})
	wantCode(t, err, "cart_required")
	eq(t, "held carts reserve nothing", f.StockQty(sh.shampoo.ID), "100")
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func raw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// Offline receipts arrive in a batch: one is sent twice, one is bad, one has no id.
func TestOfflineSync(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	shift := sh.open(t, "2000")
	a, b := ids.New(), ids.New()
	sale := func(client uuid.UUID, item uuid.UUID, qty, cash string) map[string]any {
		m := map[string]any{
			"lines":   []map[string]any{{"item_id": item, "qty": qty}},
			"tenders": []map[string]any{{"method": "cash", "amount": cash}},
			"date":    "2027-01-02", "offline_at": "2027-01-02T10:15:00Z",
		}
		if client != uuid.Nil {
			m["client_uuid"] = client
		}
		return m
	}
	res := must(sh.s.Sync(f.Ctx, pos.SyncInput{TerminalID: sh.term.ID, ShiftID: shift.ID, DeviceID: "till-1", Sales: []json.RawMessage{
		raw(sale(a, sh.shampoo.ID, "2", "1000")),
		raw(sale(a, sh.shampoo.ID, "2", "1000")),
		raw(sale(b, ids.New(), "1", "500")),
		raw(sale(uuid.Nil, sh.shampoo.ID, "1", "500")),
	}}))
	f.AssertInvariants()
	if res.Accepted != 1 || res.Duplicates != 1 || res.Failed != 2 || len(res.Results) != 4 {
		t.Fatalf("batch %+v", res)
	}
	want := []string{"accepted", "duplicate", "failed", "failed"}
	for i, r := range res.Results {
		if r.Status != want[i] {
			t.Errorf("receipt %d: %s, want %s", i+1, r.Status, want[i])
		}
	}
	if res.Results[2].Error == nil || res.Results[2].Error.Code != "item_not_found" {
		t.Errorf("bad item error %+v", res.Results[2].Error)
	}
	if res.Results[3].Error == nil || res.Results[3].Error.Code != "client_uuid_required" {
		t.Errorf("missing id error %+v", res.Results[3].Error)
	}
	first := res.Results[0]
	if res.Results[1].InvoiceID == nil || *res.Results[1].InvoiceID != *first.InvoiceID {
		t.Errorf("duplicate must return the first invoice")
	}
	eq(t, "change", first.ChangeDue, "360")
	eq(t, "duplicate change", res.Results[1].ChangeDue, "360")
	if n := count(t, f, `SELECT count(*) FROM sales.invoices WHERE company_id = $1 AND client_uuid = $2`, f.CompanyID, a); n != 1 {
		t.Errorf("invoices for receipt a: %d", n)
	}
	if n := count(t, f, `SELECT count(*) FROM pos.sync_items WHERE batch_id = $1`, res.BatchID); n != 4 {
		t.Errorf("stored sync items: %d", n)
	}
	failed := must(sh.s.FailedSync(f.Ctx, 50))
	if len(failed) != 2 {
		t.Fatalf("failed items: %d", len(failed))
	}
	eq(t, "stock", f.StockQty(sh.shampoo.ID), "98")

	// The register sends receipt b again with the right item: it posts and the failure is resolved.
	res2 := must(sh.s.Sync(f.Ctx, pos.SyncInput{TerminalID: sh.term.ID, ShiftID: shift.ID, Sales: []json.RawMessage{
		raw(sale(b, sh.shampoo.ID, "1", "500")), raw(sale(a, sh.shampoo.ID, "2", "1000")),
	}}))
	if res2.Accepted != 1 || res2.Duplicates != 1 {
		t.Fatalf("second batch %+v", res2)
	}
	if failed := must(sh.s.FailedSync(f.Ctx, 50)); len(failed) != 1 {
		t.Errorf("failed items after resend: %d", len(failed))
	}

	// A receipt for a shift closed in the meantime is still taken, and flagged.
	must(sh.s.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: shift.ID, Denominations: []pos.Denomination{{Value: d("2000"), Count: 1}, {Value: d("640"), Count: 1}, {Value: d("320"), Count: 1}}}))
	late := must(sh.s.Sync(f.Ctx, pos.SyncInput{ShiftID: shift.ID, Sales: []json.RawMessage{raw(sale(ids.New(), sh.shampoo.ID, "1", "320"))}}))
	if late.Accepted != 1 || late.WithConflicts != 1 || late.Results[0].Status != "accepted_with_conflict" ||
		len(late.Results[0].Conflicts) != 1 || late.Results[0].Conflicts[0].Code != pos.ConflictShiftClosed {
		t.Errorf("late receipt %+v", late.Results)
	}
	f.AssertInvariants()
	// The Z report is reissued as revised; the count and variance of the close stay.
	z := must(sh.s.ZReport(f.Ctx, shift.ID))
	if !z.Revised || z.Revision != 1 || z.LateReceipts != 1 || z.Receipts != 3 {
		t.Errorf("revised z: revised %v revision %d late %d receipts %d", z.Revised, z.Revision, z.LateReceipts, z.Receipts)
	}
	eq(t, "revised z expected cash", z.ExpectedCash, "3280")
	eq(t, "revised z counted", *z.CountedCash, "2960")
	eq(t, "revised z variance", *z.Variance, "0")

	_, err := sh.s.Sync(f.Ctx, pos.SyncInput{ShiftID: shift.ID})
	wantCode(t, err, "no_sales")
}

// 14 cashiers sell the last 10 pieces at the same moment: exactly 10 receipts post.
func TestConcurrentLastUnits(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := pos.New(f.Pool)
	it := f.Item(inventory.ItemInput{Name: "Last Ten", SalePrice: d("100")})
	f.Stock(it.ID, uuid.Nil, d("10"), dec.Zero, d("600"))
	term := must(s.CreateTerminal(f.Ctx, pos.TerminalInput{Code: "R9", Name: "Register 9", WarehouseID: f.WarehouseID}))
	shift := must(s.OpenShift(f.Ctx, pos.OpenShiftInput{TerminalID: term.ID, Date: testkit.Day(2)}))

	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, short := 0, 0
	var other []error
	for i := 0; i < 14; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{{ItemID: it.ID, Qty: d("1")}},
				Tenders: []sales.Tender{{Method: "cash"}}, ClientUUID: ids.New()})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case apperr.Code(err) == "insufficient_stock":
				short++
			default:
				other = append(other, err)
			}
		}()
	}
	wg.Wait()
	if len(other) > 0 {
		t.Fatalf("unexpected errors: %v", other)
	}
	if ok != 10 || short != 4 {
		t.Fatalf("succeeded %d, out of stock %d; want 10 and 4", ok, short)
	}
	eq(t, "stock", f.StockQty(it.ID), "0")
	x := must(s.XReport(f.Ctx, shift.ID))
	eq(t, "cash", x.CashSales, "1000")
	f.AssertInvariants()
}

func TestLookup(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	r := must(sh.s.Lookup(f.Ctx, sh.term.ID, "8901234567890"))
	if r.ItemID != sh.shampoo.ID || r.Barcode != "8901234567890" {
		t.Fatalf("by barcode %+v", r)
	}
	eq(t, "price", r.Price, "320")
	eq(t, "stock", r.Stock, "100")
	eq(t, "factor", r.Factor, "1")
	byCode := must(sh.s.Lookup(f.Ctx, sh.term.ID, "SH200"))
	if byCode.ItemID != sh.shampoo.ID || byCode.Barcode != "" {
		t.Errorf("by code %+v", byCode)
	}
	if byCode.TrackMode != "qty_only" || byCode.SecondaryUom != "" {
		t.Errorf("plain item: track mode %q, second unit %q", byCode.TrackMode, byCode.SecondaryUom)
	}
	// A set kept with its weight, priced 3,000 per kg (Scenario 11): the register can sell it by the scale.
	f.Item(inventory.ItemInput{Code: "MSET", Name: "Mixed Set", Uom: "pcs", SecondaryUom: "g", StdQty2PerQty: d("100"), SalePrice: d("300"),
		AltUoms: []inventory.AltUom{{UomCode: "kg", Factor: d("10"), SalePrice: d("3000")}}})
	set := must(sh.s.Lookup(f.Ctx, sh.term.ID, "MSET"))
	if set.TrackMode != "dual" || set.SecondaryUom != "g" {
		t.Errorf("dual item: track mode %q, second unit %q", set.TrackMode, set.SecondaryUom)
	}
	eq(t, "kg price", set.KgPrice, "3000")
	_, err := sh.s.Lookup(f.Ctx, sh.term.ID, "0000000000000")
	wantCode(t, err, "not_found")
	_, err = sh.s.Lookup(f.Ctx, ids.New(), "SH200")
	wantCode(t, err, "not_found")
}

// A pharmacy item shows the batches the register may sell, first to expire first, never an expired one;
// a sale without a batch takes the first to expire, a sale may name another.
func TestLookupBatches(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	med := f.Item(inventory.ItemInput{Code: "PANA", Name: "Panadol", Uom: "pcs", Lots: true, Expiry: true, SalePrice: d("5")})
	later, soon, old := f.Lot(med.ID, "B-LATE", dec.Zero), f.Lot(med.ID, "B-SOON", dec.Zero), f.Lot(med.ID, "B-OLD", dec.Zero)
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inventory.lots SET expiry_date = CASE id WHEN $1 THEN current_date + 400 WHEN $2 THEN current_date + 40 ELSE current_date - 1 END
			WHERE id = ANY($3)`, later, soon, []uuid.UUID{later, soon, old})
		return err
	})
	for _, lot := range []uuid.UUID{later, soon, old} {
		f.Stock(med.ID, lot, d("10"), dec.Zero, d("30"))
	}
	r := must(sh.s.Lookup(f.Ctx, sh.term.ID, "PANA"))
	if len(r.Lots) != 2 || r.Lots[0].LotNo != "B-SOON" || r.Lots[1].LotNo != "B-LATE" {
		t.Fatalf("batches %+v, want B-SOON then B-LATE (B-OLD is expired)", r.Lots)
	}
	eq(t, "B-SOON on hand", r.Lots[0].Qty, "10")
	if r.Lots[0].ExpiryDate == nil {
		t.Error("B-SOON has no expiry date")
	}
	// The till sells today, the day the batch dates above are counted from.
	shift := must(sh.s.OpenShift(f.Ctx, pos.OpenShiftInput{TerminalID: sh.term.ID, OpeningFloat: d("0"), Date: time.Now()}))
	res := must(sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{{ItemID: med.ID, Qty: d("2")}}, Tenders: []sales.Tender{{Method: "cash"}}}))
	if res.Lines[0].LotID != soon {
		t.Errorf("automatic batch %s, want B-SOON", res.Lines[0].LotID)
	}
	res = must(sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{{ItemID: med.ID, LotID: later, Qty: d("1")}}, Tenders: []sales.Tender{{Method: "cash"}}}))
	if res.Lines[0].LotID != later {
		t.Errorf("chosen batch %s, want B-LATE", res.Lines[0].LotID)
	}
	// B-OLD is past its date (the nightly job has not marked it yet): it cannot be sold, chosen or not.
	_, err := sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{{ItemID: med.ID, LotID: old, Qty: d("1")}}, Tenders: []sales.Tender{{Method: "cash"}}})
	wantCode(t, err, "lot_expired")
	_, err = sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{{ItemID: med.ID, Qty: d("18")}}, Tenders: []sales.Tender{{Method: "cash"}}})
	wantCode(t, err, "insufficient_stock") // 8 + 9 good units left; the 10 expired ones do not count
	f.AssertInvariants()
}

// A line discount above the terminal's limit needs pos.discount.override.
func TestDiscountLimit(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	limit := d("10")
	must(sh.s.UpdateTerminal(f.Ctx, sh.term.ID, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID,
		MaxLineDiscountPct: &limit, Version: sh.term.Version}))
	shift := sh.open(t, "0")
	cashier := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{pos.PermSaleCreate: true, sales.PermDiscountApply: true}})
	line := func(discount string) []sales.SaleLine {
		return []sales.SaleLine{{ItemID: sh.shampoo.ID, Qty: d("1"), Discount: d(discount)}}
	}
	_, err := sh.s.Sell(cashier, pos.SaleInput{ShiftID: shift.ID, Lines: line("50"), Tenders: []sales.Tender{{Method: "cash"}}})
	wantCode(t, err, "discount_over_limit")
	eq(t, "nothing posted", f.StockQty(sh.shampoo.ID), "100")
	res, err := sh.s.Sell(cashier, pos.SaleInput{ShiftID: shift.ID, Lines: line("20"), Tenders: []sales.Tender{{Method: "cash"}}})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "discounted total", res.Total, "300")
	// The owner may give more.
	res2 := must(sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: line("50"), Tenders: []sales.Tender{{Method: "cash"}}}))
	eq(t, "owner discount total", res2.Total, "270")
	if n := count(t, f, `SELECT count(*) FROM audit.audit_log WHERE entity_id = $1 AND action = 'override'`, res2.ID); n != 1 {
		t.Errorf("override audit rows: %d", n)
	}
	f.AssertInvariants()
}
