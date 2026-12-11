package reports

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/testkit"
)

func firstID(t *testing.T, f *testkit.Fixture, q string, args ...any) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&id) })
	return id
}

// purchaseMonth: two orders received and billed in part, a price change and a return.
//
//	PO-1 day 1 Alpha: 100 bolts × 50, expected day 3. Received 60 on day 3 (on time) and 40 on
//	     day 5 (late). Receipt 1 billed on day 5 at 55 (variance accepted): 3,300. Receipt 2 not
//	     billed: 2,000 waits in GRNI.
//	PO-2 day 2 Beta: 200 nuts × 10, no expected date. 150 received on day 6, billed on day 7: 1,500.
//	     10 nuts returned on day 8: 100.
//	Day 12 quick purchase from Beta: 10 bolts × 52 = 520.
//	PO-3 day 9 Alpha: a draft.
type purchaseMonth struct {
	f            *testkit.Fixture
	alpha, beta  uuid.UUID
	bolt, nut    inventory.Item
	po1, po2     purchase.Order
	g1, g2, g3   purchase.GRN
	bill1, bill2 purchase.PurchaseResult
}

func seedPurchases(t *testing.T) *purchaseMonth {
	t.Helper()
	f := testkit.StandardCompany(t)
	ps := &purchase.Service{Pool: f.Pool}
	m := &purchaseMonth{f: f, alpha: f.Vendor("Alpha Supplies"), beta: f.Vendor("Beta Traders")}
	m.bolt = f.Item(inventory.ItemInput{Code: "BOLT", Name: "Bolt", Uom: "pcs"})
	m.nut = f.Item(inventory.ItemInput{Code: "NUT", Name: "Nut", Uom: "pcs"})
	approve := func(in purchase.OrderInput) purchase.Order {
		po := must(ps.CreateOrder(f.Ctx, in))
		must(ps.SetOrderStatus(f.Ctx, po.ID, purchase.ActionSubmit, po.Version, ""))
		return must(ps.SetOrderStatus(f.Ctx, po.ID, purchase.ActionApprove, 0, ""))
	}
	exp := testkit.Day(3)
	m.po1 = approve(purchase.OrderInput{VendorID: m.alpha, Date: testkit.Day(1), ExpectedDate: &exp,
		Lines: []purchase.OrderLineInput{{ItemID: m.bolt.ID, Qty: d("100"), UnitPrice: d("50")}}})
	m.po2 = approve(purchase.OrderInput{VendorID: m.beta, Date: testkit.Day(2),
		Lines: []purchase.OrderLineInput{{ItemID: m.nut.ID, Qty: d("200"), UnitPrice: d("10")}}})
	m.g1 = must(ps.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: m.po1.ID, Date: testkit.Day(3),
		Lines: []purchase.ReceiveLine{{OrderLineID: m.po1.Lines[0].ID, Qty: d("60")}}}))
	m.g2 = must(ps.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: m.po1.ID, Date: testkit.Day(5)}))
	p55 := d("55")
	m.bill1 = must(ps.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: m.g1.ID, Date: testkit.Day(5), AcceptVariance: true,
		Lines: []purchase.BillGRNLine{{GRNLineID: m.g1.Lines[0].ID, UnitPrice: &p55}}}))
	m.g3 = must(ps.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: m.po2.ID, Date: testkit.Day(6),
		Lines: []purchase.ReceiveLine{{OrderLineID: m.po2.Lines[0].ID, Qty: d("150")}}}))
	m.bill2 = must(ps.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: m.g3.ID, Date: testkit.Day(7)}))
	billLine := firstID(t, f, `SELECT id FROM purchase.vendor_bill_lines WHERE vendor_bill_id = $1`, m.bill2.BillID)
	must(ps.ReturnPurchase(f.Ctx, purchase.ReturnInput{BillID: m.bill2.BillID, Date: testkit.Day(8), Reason: "Cracked",
		Lines: []purchase.ReturnLine{{BillLineID: billLine, Qty: d("10")}}}))
	must(ps.CreateOrder(f.Ctx, purchase.OrderInput{VendorID: m.alpha, Date: testkit.Day(9),
		Lines: []purchase.OrderLineInput{{ItemID: m.nut.ID, Qty: d("5"), UnitPrice: d("10")}}}))
	buy(t, f, m.beta, 12, nil, line(m.bolt.ID, "10", "52"))
	f.AssertInvariants()
	return m
}

func TestPurchaseReports(t *testing.T) {
	m := seedPurchases(t)
	f := m.f
	s := &Service{Pool: f.Pool}

	// PO status: the draft is left out by default.
	po := must(s.POStatus(f.Ctx, POStatusFilter{Range: jan()}, PageReq{Limit: 1}))
	if len(po.Items) != 1 || po.Items[0].OrderID != m.po1.ID || po.Items[0].Status != "received" || po.NextCursor == "" {
		t.Fatalf("po page 1 %+v", po.Items)
	}
	eq(t, "PO-1 received %", *po.Items[0].ReceivedPct, "100")
	eq(t, "PO-1 billed %", *po.Items[0].BilledPct, "60")
	eq(t, "PO-1 billed value", po.Items[0].BilledValue, "3000")
	pt := po.Totals.(POStatusTotals)
	if pt.Orders != 2 {
		t.Errorf("orders %d", pt.Orders)
	}
	eq(t, "orders total", pt.Total, "7000")
	eq(t, "received value", pt.ReceivedValue, "6500")
	eq(t, "billed value", pt.BilledValue, "4500")
	po = must(s.POStatus(f.Ctx, POStatusFilter{Range: jan()}, PageReq{Cursor: po.NextCursor, Limit: 1}))
	if len(po.Items) != 1 || po.Items[0].OrderID != m.po2.ID || po.Items[0].Status != "partially_received" || po.NextCursor != "" {
		t.Fatalf("po page 2 %+v", po.Items)
	}
	eq(t, "PO-2 received %", *po.Items[0].ReceivedPct, "75")
	if drafts := must(s.POStatus(f.Ctx, POStatusFilter{Range: jan(), Status: "draft"}, PageReq{})); len(drafts.Items) != 1 {
		t.Errorf("drafts %+v", drafts.Items)
	}

	// Ordered, not received: 50 nuts (500); no expected date, so not late.
	pg := must(s.PendingGRN(f.Ctx, PendingGRNFilter{AsOf: testkit.Day(10)}, PageReq{}))
	if len(pg.Items) != 1 || pg.Items[0].ItemCode != "NUT" || pg.Items[0].DaysLate != nil {
		t.Fatalf("pending grn %+v", pg.Items)
	}
	eq(t, "pending nuts", pg.Items[0].Pending, "50")
	eq(t, "pending value", pg.Items[0].PendingValue, "500")
	if tt := pg.Totals.(PendingGRNTotals); tt.Lines != 1 || tt.LateLines != 0 {
		t.Errorf("pending totals %+v", tt)
	}

	// Register: three bills, 3,300 + 1,500 + 520.
	rg := must(s.Register(f.Ctx, RegisterFilter{Range: jan()}, PageReq{}))
	if len(rg.Items) != 3 || rg.Items[0].DocNo != m.bill1.DocNo || rg.Items[2].Kind != "quick" || rg.Items[2].VendorName != "Beta Traders" {
		t.Fatalf("register %+v", rg.Items)
	}
	eq(t, "bill 1 due", rg.Items[0].Due, "3300")
	rt := rg.Totals.(RegisterTotals)
	eq(t, "register total", rt.Total, "5320")
	if quick := must(s.Register(f.Ctx, RegisterFilter{Range: jan(), Kind: "quick"}, PageReq{})); len(quick.Items) != 1 {
		t.Errorf("quick bills %+v", quick.Items)
	}

	// Price variance: the day-12 bolts cost 52 after 55 from Alpha.
	pv := must(s.PriceVariance(f.Ctx, PriceVarianceFilter{Range: jan()}, PageReq{}))
	if len(pv.Items) != 3 {
		t.Fatalf("price rows %+v", pv.Items)
	}
	ch := must(s.PriceVariance(f.Ctx, PriceVarianceFilter{Range: jan(), ChangedOnly: true}, PageReq{}))
	if len(ch.Items) != 1 || ch.Items[0].ItemCode != "BOLT" || ch.Items[0].PrevVendor == nil || *ch.Items[0].PrevVendor != "Alpha Supplies" ||
		ch.Items[0].PrevDate == nil || *ch.Items[0].PrevDate != "2027-01-05" {
		t.Fatalf("changed prices %+v", ch.Items)
	}
	eq(t, "price", ch.Items[0].Price, "52")
	eq(t, "previous", *ch.Items[0].PrevPrice, "55")
	eq(t, "change %", *ch.Items[0].ChangePct, "-5.45")
	eq(t, "variance", *ch.Items[0].Variance, "-30")

	// Vendor performance.
	vp := must(s.VendorPerformance(f.Ctx, VendorPerformanceFilter{Range: jan()}, PageReq{}))
	if len(vp.Items) != 2 || vp.Items[0].VendorName != "Alpha Supplies" || vp.Items[1].VendorName != "Beta Traders" {
		t.Fatalf("vendor performance %+v", vp.Items)
	}
	a, b := vp.Items[0], vp.Items[1]
	if a.Orders != 1 || a.Receipts != 2 || a.LinesReceived != 2 || a.OnTimeLines != 1 {
		t.Errorf("alpha %+v", a)
	}
	eq(t, "alpha on time", *a.OnTimePct, "50")
	eq(t, "alpha billed", a.BilledValue, "3300")
	eq(t, "alpha at order price", a.OrderPriceValue, "3000")
	eq(t, "alpha price variance", *a.PriceVariancePct, "10")
	if b.Orders != 1 || b.Receipts != 1 || b.OnTimeLines != 1 {
		t.Errorf("beta %+v", b)
	}
	eq(t, "beta on time", *b.OnTimePct, "100")
	eq(t, "beta price variance", *b.PriceVariancePct, "0")

	// Returns.
	rr := must(s.PurchaseReturns(f.Ctx, PurchaseReturnFilter{Range: jan()}, PageReq{}))
	if len(rr.Items) != 1 || rr.Items[0].ItemCode != "NUT" || rr.Items[0].SourceNo == nil || *rr.Items[0].SourceNo != m.bill2.DocNo ||
		rr.Items[0].Reason == nil || *rr.Items[0].Reason != "Cracked" {
		t.Fatalf("returns %+v", rr.Items)
	}
	eq(t, "returned qty", rr.Items[0].Qty, "10")
	eq(t, "returned amount", rr.Items[0].Amount, "100")
	eq(t, "returns total", rr.Totals.(PurchaseReturnTotals).Amount, "100")

	// Pending bills: receipt 2 (40 bolts, 2,000); it equals the GRNI balance.
	pb := must(s.PendingBills(f.Ctx, PendingBillsFilter{}, PageReq{}))
	if len(pb.Items) != 1 || pb.Items[0].GRNID != m.g2.ID || pb.Items[0].OrderNo == nil || *pb.Items[0].OrderNo != m.po1.DocNo {
		t.Fatalf("pending bills %+v", pb.Items)
	}
	eq(t, "pending qty", pb.Items[0].Pending, "40")
	eq(t, "pending value", pb.Items[0].PendingValue, "2000")
	bt := pb.Totals.(PendingBillsTotals)
	eq(t, "pending total", bt.PendingValue, "2000")
	eq(t, "GL GRNI", *bt.GLGRNI, "2000")
	if len(bt.Checks) != 1 || !bt.Checks[0].OK || bt.Checks[0].Name != "grni_equals_gl" {
		t.Fatalf("checks %+v", bt.Checks)
	}
	eq(t, "testkit GRNI", f.AccountBalance("2110"), "-2000")
	// A vendor filter has no ledger check (the GRNI account is not kept per vendor).
	if v := must(s.PendingBills(f.Ctx, PendingBillsFilter{VendorID: m.beta}, PageReq{})); len(v.Items) != 0 || len(v.Totals.(PendingBillsTotals).Checks) != 0 {
		t.Errorf("beta pending %+v %+v", v.Items, v.Totals)
	}

	// Inbound: three receipts in January (60 + 40 bolts, 150 nuts), no shipments.
	io := must(s.InboundOutbound(f.Ctx, WMSFilter{Range: jan()}, PageReq{}))
	iot := io.Totals.(InOutTotals)
	if len(io.Items) != 3 || iot.Receipts != 3 || iot.LinesIn != 3 || iot.Shipments != 0 {
		t.Fatalf("inbound %+v %+v", io.Items, iot)
	}
	eq(t, "qty in", iot.QtyIn, "250")

	// Stock valuation agrees with the inventory account: 60×55 + 40×50 + 140×10 + 10×52 = 7,220.
	val := must(s.StockValuation(f.Ctx, ValuationFilter{AsOf: testkit.Day(31)}, PageReq{}))
	vt := val.Totals.(ValuationTotals)
	eq(t, "stock value", *vt.Value, "7220")
	if len(vt.Checks) != 1 || !vt.Checks[0].OK || vt.Checks[0].Name != "stock_value_equals_gl" {
		t.Fatalf("valuation checks %+v", vt.Checks)
	}

	// A stray journal breaks both checks; the reports say so instead of hiding it. Manual journals
	// may no longer touch 1400 (a control account), so the stray posting goes in below that guard.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(15), Kind: "manual",
			SourceType: "test.stray", SourceID: uuid.Must(uuid.NewV7()), Memo: "Wrong posting",
			Lines: []acct.Line{{AccountCode: "2110", Debit: d("100")}, {AccountCode: "1400", Credit: d("100")}}})
		return err
	})
	bt = must(s.PendingBills(f.Ctx, PendingBillsFilter{}, PageReq{})).Totals.(PendingBillsTotals)
	if len(bt.Checks) != 1 || bt.Checks[0].OK {
		t.Fatalf("GRNI check after the wrong posting %+v", bt.Checks)
	}
	eq(t, "GRNI ledger", bt.Checks[0].Expected, "1900")
	eq(t, "GRNI difference", bt.Checks[0].Difference, "100")
	vt = must(s.StockValuation(f.Ctx, ValuationFilter{AsOf: testkit.Day(31)}, PageReq{})).Totals.(ValuationTotals)
	if len(vt.Checks) != 1 || vt.Checks[0].OK {
		t.Fatalf("valuation check after the wrong posting %+v", vt.Checks)
	}
	eq(t, "inventory ledger", vt.Checks[0].Expected, "7120")
	eq(t, "stock difference", vt.Checks[0].Difference, "100")
}
