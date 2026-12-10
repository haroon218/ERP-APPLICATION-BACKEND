package purchase_test

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// approvedOrder creates and approves a purchase order.
func approvedOrder(t *testing.T, f *testkit.Fixture, vendorID uuid.UUID, day int, lines ...purchase.OrderLineInput) purchase.Order {
	t.Helper()
	s := svc(f)
	po, err := s.CreateOrder(f.Ctx, purchase.OrderInput{VendorID: vendorID, Date: testkit.Day(day), Lines: lines})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetOrderStatus(f.Ctx, po.ID, purchase.ActionApprove, 0, ""); err != nil {
		t.Fatal(err)
	}
	return po
}

func receiveGoods(t *testing.T, f *testkit.Fixture, in purchase.ReceiveInput) purchase.GRN {
	t.Helper()
	g, err := svc(f).ReceiveGoods(f.Ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	return g
}

func grnStatus(t *testing.T, f *testkit.Fixture, id uuid.UUID) string {
	t.Helper()
	g, err := svc(f).GetGRN(f.Ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return g.Status
}

// ---- QC hold ----

func TestQCHold_AcceptRejectThenBill(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Valve Co")
	item := f.Item(inventory.ItemInput{Name: "Valve", Uom: "pcs"})
	s := svc(f)
	po := approvedOrder(t, f, v, 1, purchase.OrderLineInput{ItemID: item.ID, Qty: dec.I(100), UnitPrice: dec.I(20)})

	// Everything goes to QC: owned and valued, but not available.
	g := receiveGoods(t, f, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(2), QCRequired: true})
	if g.Status != "qc_pending" || g.Lines[0].QCStatus != "pending" || !g.Lines[0].QCRequired {
		t.Fatalf("receipt = %+v", g)
	}
	testkit.Eq(t, "pending", g.Lines[0].QtyPending, "100")
	testkit.Eq(t, "in QC", f.StockQtyState(item.ID, inventory.StateQC), "100")
	testkit.Eq(t, "available", f.StockQtyState(item.ID, inventory.StateAvailable), "0")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "2000")
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "-2000")

	// Nothing can be billed before QC decides.
	_, err := s.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: g.ID, Date: testkit.Day(3)})
	wantCode(t, err, "nothing_to_bill")
	_, err = s.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: g.ID, Date: testkit.Day(3), Lines: []purchase.BillGRNLine{{GRNLineID: g.Lines[0].ID, Qty: dec.I(10)}}})
	wantCode(t, err, "over_billed")
	_, err = s.DecideQC(f.Ctx, purchase.QCInput{GRNID: g.ID, Lines: []purchase.QCLine{{GRNLineID: g.Lines[0].ID, Accepted: dec.I(90), Rejected: dec.I(20)}}})
	wantCode(t, err, "over_decided")
	_, err = s.DecideQC(f.Ctx, purchase.QCInput{GRNID: g.ID})
	wantCode(t, err, "lines_required")

	// 70 accepted, 30 rejected and returned to the vendor.
	res, err := s.DecideQC(f.Ctx, purchase.QCInput{GRNID: g.ID, Date: testkit.Day(3), Reason: "cracked body",
		Lines: []purchase.QCLine{{GRNLineID: g.Lines[0].ID, Accepted: dec.I(70), Rejected: dec.I(30)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	l := res.GRN.Lines[0]
	if res.GRN.Status != "posted" || l.QCStatus != "partial" {
		t.Fatalf("after QC: receipt %s, line %s", res.GRN.Status, l.QCStatus)
	}
	testkit.Eq(t, "accepted", l.QtyAccepted, "70")
	testkit.Eq(t, "rejected", l.QtyRejected, "30")
	testkit.Eq(t, "pending", l.QtyPending, "0")
	if res.Return == nil {
		t.Fatal("no return for the rejected goods")
	}
	testkit.Eq(t, "return value (receipt price)", res.Return.Total, "600")
	testkit.Eq(t, "return cost", res.Return.CostTotal, "600")
	testkit.Eq(t, "variance", res.Return.Variance, "0")
	testkit.Eq(t, "available", f.StockQtyState(item.ID, inventory.StateAvailable), "70")
	testkit.Eq(t, "in QC", f.StockQtyState(item.ID, inventory.StateQC), "0")
	testkit.Eq(t, "stock value", f.StockValue(item.ID), "1400")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "1400")
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "-1400")
	testkit.Eq(t, "vendor account untouched", f.PartyBalance(v, "ap"), "0")
	got, err := s.GetOrder(f.Ctx, po.ID)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "order received (rejects do not count)", got.Lines[0].QtyReceived, "70")
	if got.Status != "partially_received" {
		t.Errorf("order status = %s", got.Status)
	}
	ret, err := s.GetReturn(f.Ctx, res.Return.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ret.Kind != "qc_rejection" || ret.GRNID != g.ID || ret.BillID != uuid.Nil || ret.Reason != "cracked body" ||
		len(ret.Lines) != 1 || ret.Lines[0].GRNLineID != g.Lines[0].ID {
		t.Fatalf("return = %+v", ret)
	}
	testkit.Eq(t, "return line qty", ret.Lines[0].Qty, "30")
	testkit.Eq(t, "return line total", ret.Lines[0].LineTotal, "600")

	// Decided: nothing on the receipt waits for QC any more.
	_, err = s.DecideQC(f.Ctx, purchase.QCInput{GRNID: g.ID, Lines: []purchase.QCLine{{GRNLineID: g.Lines[0].ID, Accepted: dec.I(1)}}})
	wantCode(t, err, "wrong_status")

	// The accepted 70 are billed as ordered: GRNI is cleared exactly.
	b, err := s.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: g.ID, Date: testkit.Day(4)})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "bill", b.Total, "1400")
	testkit.Eq(t, "GRNI cleared", f.AccountBalance("2110"), "0")
	if st := grnStatus(t, f, g.ID); st != "billed" {
		t.Errorf("receipt status = %s", st)
	}

	// A replacement for the rejected 30 can be received.
	g2 := receiveGoods(t, f, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(5)})
	testkit.Eq(t, "replacement", g2.Lines[0].Qty, "30")
	if g2.OrderStatus != "received" || g2.Status != "posted" {
		t.Errorf("replacement: order %s, receipt %s", g2.OrderStatus, g2.Status)
	}
}

func TestQCRejectEverything_VarianceAndClosedReceipt(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Gasket", Uom: "pcs"})
	s := svc(f)
	// 10 already in stock at 25; the receipt brings 10 at 15 into the same average pool.
	buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(25)}}})
	po := approvedOrder(t, f, v, 1, purchase.OrderLineInput{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(15)})
	g := receiveGoods(t, f, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(2),
		Lines: []purchase.ReceiveLine{{OrderLineID: po.Lines[0].ID, Qty: dec.I(10), QCRequired: true}}})
	testkit.Eq(t, "stock value", f.StockValue(item.ID), "400") // average 20 over 20 units

	// Reject 4: they leave at the average cost 20 (80) against a receipt value of 60.
	r1, err := s.DecideQC(f.Ctx, purchase.QCInput{GRNID: g.ID, Date: testkit.Day(3),
		Lines: []purchase.QCLine{{GRNLineID: g.Lines[0].ID, Rejected: dec.I(4)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if r1.GRN.Status != "qc_pending" || r1.GRN.Lines[0].QCStatus != "pending" {
		t.Fatalf("after first rejection: %s / %s", r1.GRN.Status, r1.GRN.Lines[0].QCStatus)
	}
	testkit.Eq(t, "return 1 value", r1.Return.Total, "60")
	testkit.Eq(t, "return 1 cost", r1.Return.CostTotal, "80")
	testkit.Eq(t, "return 1 variance", r1.Return.Variance, "20")
	testkit.Eq(t, "PPV", f.AccountBalance("5110"), "20")

	// The other 6 too: nothing is left to bill, the receipt closes and the order is open again.
	r2, err := s.DecideQC(f.Ctx, purchase.QCInput{GRNID: g.ID, Date: testkit.Day(4),
		Lines: []purchase.QCLine{{GRNLineID: g.Lines[0].ID, Rejected: dec.I(6)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if r2.GRN.Status != "closed" || r2.GRN.Lines[0].QCStatus != "rejected" {
		t.Fatalf("after rejecting all: %s / %s", r2.GRN.Status, r2.GRN.Lines[0].QCStatus)
	}
	testkit.Eq(t, "return 2 value (exact rest of 150)", r2.Return.Total, "90")
	testkit.Eq(t, "return 2 cost", r2.Return.CostTotal, "120")
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "0")
	testkit.Eq(t, "PPV", f.AccountBalance("5110"), "50")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "200")
	testkit.Eq(t, "stock", f.StockQty(item.ID), "10")
	got, _ := s.GetOrder(f.Ctx, po.ID)
	if got.Status != "approved" {
		t.Errorf("order status = %s", got.Status)
	}
	_, err = s.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: g.ID, Date: testkit.Day(5)})
	wantCode(t, err, "wrong_status")
	_, err = s.CancelGRN(f.Ctx, purchase.CancelInput{ID: g.ID, Reason: "x"})
	wantCode(t, err, "wrong_status")

	// Both returns are listed, newest first.
	rets, err := s.ListReturns(f.Ctx, purchase.ListFilter{VendorID: v})
	if err != nil {
		t.Fatal(err)
	}
	if len(rets.Items) != 2 || rets.Next != nil || rets.Items[0].ID != r2.Return.ID || rets.Items[1].ID != r1.Return.ID ||
		rets.Items[1].Kind != "qc_rejection" || rets.Items[1].GRNNo != g.DocNo {
		t.Fatalf("returns = %+v", rets)
	}
}

func TestQC_CancelReceiptHoldingQCAndAcceptedGoods(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Hose", Uom: "pcs"})
	s := svc(f)
	po := approvedOrder(t, f, v, 1, purchase.OrderLineInput{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(7)})
	g := receiveGoods(t, f, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(2), QCRequired: true})
	if _, err := s.DecideQC(f.Ctx, purchase.QCInput{GRNID: g.ID, Date: testkit.Day(3),
		Lines: []purchase.QCLine{{GRNLineID: g.Lines[0].ID, Accepted: dec.I(4), Rejected: dec.I(2)}}}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "available", f.StockQtyState(item.ID, inventory.StateAvailable), "4")
	testkit.Eq(t, "in QC", f.StockQtyState(item.ID, inventory.StateQC), "4")
	testkit.Eq(t, "GRNI after rejecting 2", f.AccountBalance("2110"), "-56")

	// Cancelling takes out what is still held, in QC and accepted; the rejected 2 stay on their return.
	cg, err := s.CancelGRN(f.Ctx, purchase.CancelInput{ID: g.ID, Reason: "supplier recalled the batch"})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if cg.Status != "cancelled" {
		t.Errorf("receipt status = %s", cg.Status)
	}
	testkit.Eq(t, "stock", f.StockQty(item.ID), "0")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "0")
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "0")
	testkit.Eq(t, "PPV", f.AccountBalance("5110"), "0")
	got, _ := s.GetOrder(f.Ctx, po.ID)
	if got.Status != "approved" {
		t.Errorf("order status = %s", got.Status)
	}
	testkit.Eq(t, "order line received", got.Lines[0].QtyReceived, "0")
}

// ---- one bill for several receipts ----

func TestBillCoveringSeveralReceipts(t *testing.T) {
	f := testkit.StandardCompany(t)
	v, w := f.Vendor("Vendor V"), f.Vendor("Vendor W")
	nut := f.Item(inventory.ItemInput{Name: "Nut", Uom: "pcs"})
	bolt := f.Item(inventory.ItemInput{Name: "Bolt", Uom: "pcs"})
	s := svc(f)
	po1 := approvedOrder(t, f, v, 1, purchase.OrderLineInput{ItemID: nut.ID, Qty: dec.I(10), UnitPrice: dec.I(10)}) // 100
	po2 := approvedOrder(t, f, v, 1, purchase.OrderLineInput{ItemID: bolt.ID, Qty: dec.I(5), UnitPrice: dec.I(40)}) // 200
	po3 := approvedOrder(t, f, w, 1, purchase.OrderLineInput{ItemID: nut.ID, Qty: dec.I(1), UnitPrice: dec.I(10)})  // 10
	g1 := receiveGoods(t, f, purchase.ReceiveInput{OrderID: po1.ID, Date: testkit.Day(2)})
	g2 := receiveGoods(t, f, purchase.ReceiveInput{OrderID: po2.ID, Date: testkit.Day(3)})
	g3 := receiveGoods(t, f, purchase.ReceiveInput{OrderID: po3.ID, Date: testkit.Day(3)})

	_, err := s.BillReceipts(f.Ctx, purchase.BillReceiptsInput{GRNIDs: []uuid.UUID{g1.ID, g3.ID}, Date: testkit.Day(5)})
	wantCode(t, err, "vendor_mismatch")
	_, err = s.BillReceipts(f.Ctx, purchase.BillReceiptsInput{Date: testkit.Day(5)})
	wantCode(t, err, "grns_required")

	// One bill for both of V's deliveries.
	b, err := s.BillReceipts(f.Ctx, purchase.BillReceiptsInput{GRNIDs: []uuid.UUID{g1.ID, g2.ID}, Date: testkit.Day(5), VendorRef: "INV-77"})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "bill", b.Total, "300")
	if len(b.GRNIDs) != 2 || len(b.Lines) != 2 {
		t.Fatalf("bill = %+v", b)
	}
	testkit.Eq(t, "GRNI left: W's receipt", f.AccountBalance("2110"), "-10")
	testkit.Eq(t, "we owe V", f.PartyBalance(v, "ap"), "-300")
	bill, err := s.GetBill(f.Ctx, b.BillID)
	if err != nil {
		t.Fatal(err)
	}
	if bill.GRNID != uuid.Nil || bill.Lines[0].GRNID != g1.ID || bill.Lines[1].GRNID != g2.ID {
		t.Fatalf("bill receipts: head %s, lines %s %s", bill.GRNID, bill.Lines[0].GRNID, bill.Lines[1].GRNID)
	}
	for _, id := range []uuid.UUID{g1.ID, g2.ID} {
		if st := grnStatus(t, f, id); st != "billed" {
			t.Errorf("receipt status = %s", st)
		}
	}
	m, err := s.MatchBill(f.Ctx, b.BillID)
	if err != nil || !m.Matched || len(m.Rows) != 2 || m.Rows[0].GRNNo != g1.DocNo || m.Rows[1].GRNNo != g2.DocNo {
		t.Fatalf("match = %+v, %v", m, err)
	}
	testkit.Eq(t, "match received value", m.Rows[1].ReceivedValue, "200")

	// Cancelling the bill opens both receipts for billing again.
	if _, err := s.CancelBill(f.Ctx, purchase.CancelInput{ID: b.BillID, Reason: "wrong vendor reference"}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "GRNI back", f.AccountBalance("2110"), "-310")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "0")
	for _, id := range []uuid.UUID{g1.ID, g2.ID} {
		if st := grnStatus(t, f, id); st != "posted" {
			t.Errorf("receipt status after cancel = %s", st)
		}
	}

	// Lines without receipt ids: the receipts are those of the lines. 4 of 10 nuts and all bolts.
	_, err = s.BillReceipts(f.Ctx, purchase.BillReceiptsInput{Date: testkit.Day(6), Lines: []purchase.BillGRNLine{
		{GRNLineID: g1.Lines[0].ID, Qty: dec.I(1)}, {GRNLineID: g1.Lines[0].ID, Qty: dec.I(1)}}})
	wantCode(t, err, "duplicate_line")
	b2, err := s.BillReceipts(f.Ctx, purchase.BillReceiptsInput{Date: testkit.Day(6), Lines: []purchase.BillGRNLine{
		{GRNLineID: g1.Lines[0].ID, Qty: dec.I(4)}, {GRNLineID: g2.Lines[0].ID}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "partial bill", b2.Total, "240")
	if st := grnStatus(t, f, g1.ID); st != "posted" {
		t.Errorf("nuts receipt = %s", st)
	}
	if st := grnStatus(t, f, g2.ID); st != "billed" {
		t.Errorf("bolts receipt = %s", st)
	}
	// The rest of the nuts takes the exact rest of the receipt value.
	b3, err := s.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: g1.ID, Date: testkit.Day(7)})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "rest", b3.Total, "60")
	testkit.Eq(t, "GRNI: only W's receipt", f.AccountBalance("2110"), "-10")
	testkit.Eq(t, "we owe V", f.PartyBalance(v, "ap"), "-300")
}

// ---- keyset lists ----

// pages reads every page of a keyset list.
func pages[T any](t *testing.T, fetch func(after *purchase.Cursor) (purchase.List[T], error)) [][]T {
	t.Helper()
	var out [][]T
	var after *purchase.Cursor
	for range 50 {
		l, err := fetch(after)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, l.Items)
		if l.Next == nil {
			return out
		}
		after = l.Next
	}
	t.Fatal("too many pages")
	return nil
}

func sizes[T any](ps [][]T) []int {
	out := make([]int, len(ps))
	for i, p := range ps {
		out[i] = len(p)
	}
	return out
}

func TestKeysetLists(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Cable", Uom: "pcs"})
	s := svc(f)

	// Orders: two on day 3, one on each of days 1, 2 and 4.
	var orders []purchase.Order
	for _, d := range []int{1, 2, 3, 3, 4} {
		po, err := s.CreateOrder(f.Ctx, purchase.OrderInput{VendorID: v, Date: testkit.Day(d),
			Lines: []purchase.OrderLineInput{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(2)}}})
		if err != nil {
			t.Fatal(err)
		}
		orders = append(orders, po)
	}
	want := slices.Clone(orders)
	slices.SortFunc(want, func(a, b purchase.Order) int { // newest first, then id descending
		if c := b.Date.Compare(a.Date); c != 0 {
			return c
		}
		return bytes.Compare(b.ID[:], a.ID[:])
	})
	ps := pages(t, func(after *purchase.Cursor) (purchase.List[purchase.Order], error) {
		return s.ListOrders(f.Ctx, purchase.ListFilter{Limit: 2, After: after})
	})
	if got := sizes(ps); !slices.Equal(got, []int{2, 2, 1}) {
		t.Fatalf("order pages = %v", got)
	}
	var got []uuid.UUID
	for _, p := range ps {
		for _, o := range p {
			got = append(got, o.ID)
		}
	}
	for i := range want {
		if got[i] != want[i].ID {
			t.Fatalf("order %d = %s, want %s (newest first, ties by id)", i, got[i], want[i].ID)
		}
	}
	from := testkit.Day(3)
	l, err := s.ListOrders(f.Ctx, purchase.ListFilter{Status: "draft", From: &from})
	if err != nil || len(l.Items) != 3 || l.Next != nil {
		t.Fatalf("orders from day 3 = %d, %v", len(l.Items), err)
	}

	// Receipts: three parts of one order on days 5, 6 and 7.
	po := approvedOrder(t, f, v, 5, purchase.OrderLineInput{ItemID: item.ID, Qty: dec.I(30), UnitPrice: dec.I(2)})
	for d := 5; d <= 7; d++ {
		receiveGoods(t, f, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(d), Lines: []purchase.ReceiveLine{{OrderLineID: po.Lines[0].ID, Qty: dec.I(10)}}})
	}
	gp := pages(t, func(after *purchase.Cursor) (purchase.List[purchase.GRN], error) {
		return s.ListGRNs(f.Ctx, purchase.ListFilter{OrderID: po.ID, Limit: 2, After: after})
	})
	if got := sizes(gp); !slices.Equal(got, []int{2, 1}) || !gp[0][0].Date.Equal(testkit.Day(7)) || !gp[1][0].Date.Equal(testkit.Day(5)) || gp[0][0].OrderNo != po.DocNo {
		t.Fatalf("receipt pages = %v", got)
	}

	// Bills, payables and the vendor ledger: three bills on credit, then a payment.
	for i, amt := range []int64{4000, 1000, 500} {
		buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(10 + i),
			Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(1), UnitPrice: dec.I(amt)}}})
	}
	bp := pages(t, func(after *purchase.Cursor) (purchase.List[purchase.Bill], error) {
		return s.ListBills(f.Ctx, purchase.ListFilter{VendorID: v, Limit: 2, After: after})
	})
	if got := sizes(bp); !slices.Equal(got, []int{2, 1}) {
		t.Fatalf("bill pages = %v", got)
	}
	testkit.Eq(t, "newest bill", bp[0][0].Total, "500")
	testkit.Eq(t, "oldest bill", bp[1][0].Total, "4000")
	pp := pages(t, func(after *purchase.Cursor) (purchase.List[purchase.Payable], error) {
		return s.Payables(f.Ctx, purchase.PayablesFilter{VendorID: v, AsOf: testkit.Day(12), Limit: 2, After: after})
	})
	if got := sizes(pp); !slices.Equal(got, []int{2, 1}) {
		t.Fatalf("payable pages = %v", got)
	}
	testkit.Eq(t, "oldest payable", pp[1][0].Open, "4000")
	if _, err := s.PayVendor(f.Ctx, purchase.PayVendorInput{VendorID: v, Date: testkit.Day(13), Method: "cash", Amount: dec.I(2000)}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()

	full, err := s.VendorLedger(f.Ctx, purchase.LedgerFilter{VendorID: v})
	if err != nil {
		t.Fatal(err)
	}
	wantBal := []string{"3500", "5500", "5000", "4000"} // payment, then the bills, newest first
	if len(full.Rows) != len(wantBal) || full.Next != nil {
		t.Fatalf("ledger = %+v", full.Rows)
	}
	for i, w := range wantBal {
		testkit.Eq(t, "ledger balance", full.Rows[i].Balance, w)
	}
	testkit.Eq(t, "closing", full.Closing, "3500")
	// One row per page: same rows, same balances.
	var after *purchase.LedgerCursor
	for i := range wantBal {
		page, err := s.VendorLedger(f.Ctx, purchase.LedgerFilter{VendorID: v, Limit: 1, After: after})
		if err != nil || len(page.Rows) != 1 {
			t.Fatalf("ledger page %d: %+v %v", i, page.Rows, err)
		}
		testkit.Eq(t, "paged balance", page.Rows[0].Balance, wantBal[i])
		testkit.Eq(t, "paged closing", page.Closing, "3500")
		if (page.Next == nil) != (i == len(wantBal)-1) {
			t.Fatalf("ledger page %d next = %v", i, page.Next)
		}
		after = page.Next
	}
	from = testkit.Day(11)
	part, err := s.VendorLedger(f.Ctx, purchase.LedgerFilter{VendorID: v, From: &from})
	if err != nil || len(part.Rows) != 3 {
		t.Fatalf("ledger from day 11: %+v %v", part.Rows, err)
	}
	testkit.Eq(t, "opening", part.Opening, "4000")
	testkit.Eq(t, "first row of the range", part.Rows[2].Balance, "5000")
	testkit.Eq(t, "closing of the range", part.Closing, "3500")

	// Requisitions and RFQs.
	for d := 1; d <= 3; d++ {
		if _, err := s.CreateRequisition(f.Ctx, purchase.RequisitionInput{Date: testkit.Day(d), Notes: "more cable",
			Lines: []purchase.RequestLine{{ItemID: item.ID, Qty: dec.I(int64(d))}}}); err != nil {
			t.Fatal(err)
		}
	}
	rp := pages(t, func(after *purchase.Cursor) (purchase.List[purchase.Requisition], error) {
		return s.ListRequisitions(f.Ctx, purchase.ListFilter{Limit: 2, After: after})
	})
	if got := sizes(rp); !slices.Equal(got, []int{2, 1}) || rp[0][0].Notes != "more cable" {
		t.Fatalf("requisition pages = %v", got)
	}
	req, err := s.GetRequisition(f.Ctx, rp[1][0].ID)
	if err != nil || len(req.Lines) != 1 {
		t.Fatalf("requisition = %+v %v", req, err)
	}
	testkit.Eq(t, "oldest requisition qty", req.Lines[0].Qty, "1")
	rfq, err := s.CreateRFQ(f.Ctx, purchase.RFQInput{Date: testkit.Day(4), RequisitionID: req.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRFQ(f.Ctx, purchase.RFQInput{Date: testkit.Day(5), Lines: []purchase.RequestLine{{ItemID: item.ID, Qty: dec.I(9)}}}); err != nil {
		t.Fatal(err)
	}
	qp := pages(t, func(after *purchase.Cursor) (purchase.List[purchase.RFQ], error) {
		return s.ListRFQs(f.Ctx, purchase.ListFilter{Limit: 1, After: after})
	})
	if got := sizes(qp); !slices.Equal(got, []int{1, 1}) || qp[1][0].ID != rfq.ID || qp[1][0].RequisitionID != req.ID {
		t.Fatalf("rfq pages = %v", got)
	}
	got1, err := s.GetRFQ(f.Ctx, rfq.ID)
	if err != nil || len(got1.Lines) != 1 {
		t.Fatalf("rfq = %+v %v", got1, err)
	}
	// Only RFQs the vendor quoted on: none yet.
	quoted, err := s.ListRFQs(f.Ctx, purchase.ListFilter{VendorID: v})
	if err != nil || len(quoted.Items) != 0 {
		t.Fatalf("rfqs quoted by the vendor = %+v %v", quoted, err)
	}
}

// ---- HTTP ----

func TestHTTP_QCBillFromReceiptsAndLists(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Filter", Uom: "pcs"})
	order := func(day string) string {
		t.Helper()
		rec, out := call(t, f, f.Ctx, http.MethodPost, "/orders", `{"vendor_id":"`+v.String()+`","doc_date":"`+day+`",
			"lines":[{"item_id":"`+item.ID.String()+`","entered_qty":"10","unit_price":"5"}]}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create order: %d %s", rec.Code, rec.Body.String())
		}
		return out["id"].(string)
	}
	poID := order("2027-01-01")
	if rec, _ := call(t, f, f.Ctx, http.MethodPost, "/orders/"+poID+"/approve", ""); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	rec, out := call(t, f, f.Ctx, http.MethodPost, "/orders/"+poID+"/receive", `{"doc_date":"2027-01-02","qc_required":true}`)
	if rec.Code != http.StatusCreated || out["status"] != "qc_pending" {
		t.Fatalf("receive: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
	grnID := out["id"].(string)
	lineID := out["lines"].([]any)[0].(map[string]any)["id"].(string)
	qc := `{"doc_date":"2027-01-03","reason":"torn","lines":[{"grn_line_id":"` + lineID + `","accepted":"8","rejected":"2"}]}`

	// QC decisions need purchase.grn.approve.
	clerk := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{"purchase.grn.view": true}})
	if rec, _ = call(t, f, clerk, http.MethodPost, "/grns/"+grnID+"/qc", qc); rec.Code != http.StatusForbidden {
		t.Fatalf("clerk QC: %d", rec.Code)
	}
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/grns/"+grnID+"/qc", qc)
	if rec.Code != http.StatusOK || out["grn"].(map[string]any)["status"] != "posted" || out["return"].(map[string]any)["total"] != "10" {
		t.Fatalf("qc: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
	retID := out["return"].(map[string]any)["id"].(string)

	// One bill from the receipt list.
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/vendor-bills", `{"grn_ids":["`+grnID+`"],"doc_date":"2027-01-04"}`)
	if rec.Code != http.StatusCreated || out["total"] != "40" {
		t.Fatalf("bill from receipts: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "0")
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/vendor-bills/from-grns", `{"grn_ids":["`+grnID+`"]}`)
	if rec.Code != http.StatusConflict || out["code"] != "wrong_status" {
		t.Fatalf("bill again: %d %s", rec.Code, rec.Body.String())
	}

	// Lists and documents.
	rec, out = call(t, f, f.Ctx, http.MethodGet, "/grns?purchase_order_id="+poID, "")
	items, _ := out["items"].([]any)
	if rec.Code != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["status"] != "billed" {
		t.Fatalf("grns: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(t, f, f.Ctx, http.MethodGet, "/returns", "")
	items, _ = out["items"].([]any)
	if rec.Code != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["kind"] != "qc_rejection" {
		t.Fatalf("returns: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(t, f, f.Ctx, http.MethodGet, "/returns/"+retID, "")
	if rec.Code != http.StatusOK || len(out["lines"].([]any)) != 1 || out["grn_id"] != grnID {
		t.Fatalf("return: %d %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/requisitions", "/rfqs"} {
		rec, out = call(t, f, f.Ctx, http.MethodGet, path, "")
		if items, ok := out["items"].([]any); rec.Code != http.StatusOK || !ok || len(items) != 0 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}

	// Keyset pages of orders: 3 orders, 2 per page.
	order("2027-01-05")
	order("2027-01-06")
	rec, out = call(t, f, f.Ctx, http.MethodGet, "/orders?limit=2", "")
	cursor, _ := out["next_cursor"].(string)
	if rec.Code != http.StatusOK || len(out["items"].([]any)) != 2 || cursor == "" {
		t.Fatalf("orders page 1: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(t, f, f.Ctx, http.MethodGet, "/orders?limit=2&cursor="+cursor, "")
	if rec.Code != http.StatusOK || len(out["items"].([]any)) != 1 || out["next_cursor"] != nil ||
		out["items"].([]any)[0].(map[string]any)["id"] != poID {
		t.Fatalf("orders page 2: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(t, f, f.Ctx, http.MethodGet, "/orders?cursor=bogus", "")
	if rec.Code != http.StatusUnprocessableEntity || out["code"] != "invalid_cursor" {
		t.Fatalf("bad cursor: %d %s", rec.Code, rec.Body.String())
	}

	// Vendor ledger, one row per page: the payment, then the bill.
	if rec, _ = call(t, f, f.Ctx, http.MethodPost, "/vendor-payments", `{"vendor_id":"`+v.String()+`","method":"cash","amount":"40","doc_date":"2027-01-07"}`); rec.Code != http.StatusCreated {
		t.Fatalf("pay: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(t, f, f.Ctx, http.MethodGet, "/vendors/"+v.String()+"/ledger?limit=1", "")
	cursor, _ = out["next_cursor"].(string)
	rows, _ := out["rows"].([]any)
	if rec.Code != http.StatusOK || len(rows) != 1 || cursor == "" || rows[0].(map[string]any)["balance"] != "0" {
		t.Fatalf("ledger page 1: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(t, f, f.Ctx, http.MethodGet, "/vendors/"+v.String()+"/ledger?limit=1&cursor="+cursor, "")
	rows, _ = out["rows"].([]any)
	if rec.Code != http.StatusOK || len(rows) != 1 || out["next_cursor"] != nil || rows[0].(map[string]any)["balance"] != "40" {
		t.Fatalf("ledger page 2: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
}
