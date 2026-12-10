package wms

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// ---------- bin stock follows stock moves posted by other modules (ADR-0008) ----------

// sell posts a credit sale through the sales module.
func (e *env) sell(customer, itemID uuid.UUID, qty string) (sales.SaleResult, error) {
	e.t.Helper()
	return (&sales.Service{Pool: e.f.Pool}).CreateSale(e.f.Ctx, sales.SaleInput{CompanyID: e.f.CompanyID, Kind: "invoice", CustomerID: customer,
		WarehouseID: e.f.WarehouseID, Date: testkit.Day(5), Lines: []sales.SaleLine{{ItemID: itemID, Qty: d(qty)}}})
}

func TestSaleReleasesBinStockInPickOrder(t *testing.T) {
	e := setup(t)
	p1, p2, b1 := e.bin("P-01", BinPick, 1), e.bin("P-02", BinPick, 2), e.bin("B-01", BinBulk, 5)
	it := e.item("SL", 10)
	e.stockIn(it, uuid.Nil, "50", "500", uuid.Nil)
	e.place(p2.ID, it.ID, uuid.Nil, "10")
	e.place(p1.ID, it.ID, uuid.Nil, "10")
	e.place(b1.ID, it.ID, uuid.Nil, "20") // 10 in no bin
	c := e.f.Customer("Shop", dec.I(1000000), 30)

	// Stock in no bin goes first: the bins do not change.
	if _, err := e.sell(c, it.ID, "8"); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "2")
	testkit.Eq(t, "P-01", e.inBin(p1.ID, it.ID, "available"), "10")
	testkit.Eq(t, "P-02", e.inBin(p2.ID, it.ID, "available"), "10")
	testkit.Eq(t, "B-01", e.inBin(b1.ID, it.ID, "available"), "20")

	// Then the bins, in walking order: 2 from no bin, 10 from P-01, 3 from P-02.
	if _, err := e.sell(c, it.ID, "15"); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "ledger", e.f.StockQty(it.ID), "27")
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "0")
	testkit.Eq(t, "P-01", e.inBin(p1.ID, it.ID, "available"), "0")
	testkit.Eq(t, "P-02", e.inBin(p2.ID, it.ID, "available"), "7")
	testkit.Eq(t, "B-01", e.inBin(b1.ID, it.ID, "available"), "20")

	// A frozen bin gives stock last.
	if err := e.s.SetFrozen(e.f.Ctx, e.f.WarehouseID, []uuid.UUID{p2.ID}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sell(c, it.ID, "5"); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "frozen P-02", e.inBin(p2.ID, it.ID, "available"), "7")
	testkit.Eq(t, "B-01", e.inBin(b1.ID, it.ID, "available"), "15")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

func TestSaleBeyondBinStockFails(t *testing.T) {
	// Negative stock is allowed by policy, so the ledger itself does not stop the sale.
	f := testkit.NewCompany(t, testkit.Options{NegativeStock: "allow"})
	e := &env{t: t, f: f, s: &Service{Pool: f.Pool}}
	p1, p2 := e.bin("P-01", BinPick, 1), e.bin("P-02", BinPick, 2)
	it, loose := e.item("BX", 10), e.item("LOOSE", 10)
	e.stockIn(it, uuid.Nil, "40", "400", uuid.Nil)
	e.place(p1.ID, it.ID, uuid.Nil, "10")
	e.place(p2.ID, it.ID, uuid.Nil, "20") // 10 in no bin
	c := e.f.Customer("Shop", dec.I(1000000), 30)

	// 41 is more than the 10 in no bin plus the 30 in bins.
	_, err := e.sell(c, it.ID, "41")
	wantCode(t, err, "insufficient_stock")
	testkit.Eq(t, "ledger unchanged", e.f.StockQty(it.ID), "40")
	testkit.Eq(t, "P-01 unchanged", e.inBin(p1.ID, it.ID, "available"), "10")
	testkit.Eq(t, "P-02 unchanged", e.inBin(p2.ID, it.ID, "available"), "20")
	if n := e.scalar(`SELECT count(*) FROM sales.invoices WHERE company_id = $1`, e.f.CompanyID); !n.IsZero() {
		t.Errorf("a failed sale left %s invoice(s)", n)
	}

	// Exactly what is there is fine.
	if _, err := e.sell(c, it.ID, "40"); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "P-01", e.inBin(p1.ID, it.ID, "available"), "0")
	testkit.Eq(t, "P-02", e.inBin(p2.ID, it.ID, "available"), "0")

	// An item the warehouse keeps in no bin still follows the negative stock policy.
	e.stockIn(loose, uuid.Nil, "3", "30", uuid.Nil)
	if _, err := e.sell(c, loose.ID, "5"); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "negative ledger", e.f.StockQty(loose.ID), "-2")
	e.assertBinInvariant()
}

func TestShipmentIsNotReleasedTwice(t *testing.T) {
	e := setup(t)
	p1, p2, stg := e.bin("P-01", BinPick, 1), e.bin("P-02", BinPick, 2), e.bin("STG", BinStaging, 99)
	it := e.item("SH", 10)
	e.stockIn(it, uuid.Nil, "30", "300", uuid.Nil)
	e.place(p1.ID, it.ID, uuid.Nil, "15")
	e.place(p2.ID, it.ID, uuid.Nil, "15") // nothing in no bin
	c := e.f.Customer("Shop", dec.I(1000000), 30)

	// Pick 12 to staging, pack and ship it.
	order := ids.New()
	plan, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, StagingBinID: stg.ID,
		Orders: []PickOrder{{SourceType: "sales.order", SourceID: order, Lines: []PickLine{{ItemID: it.ID, Qty: d("12")}}}}})
	if err != nil || len(plan.Tasks) != 1 {
		t.Fatalf("plan = %+v, err = %v", plan, err)
	}
	e.confirm(plan.Tasks[0].ID, "12")
	testkit.Eq(t, "P-01 after pick", e.inBin(p1.ID, it.ID, "available"), "3")
	pkg, err := e.s.Pack(e.f.Ctx, PackInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, SourceType: "sales.order", SourceID: order, BinID: stg.ID,
		Lines: []PackLine{{ItemID: it.ID, Qty: d("12")}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Ship(e.f.Ctx, ShipInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(5), SourceType: "sales.order",
		SourceID: order, PackageIDs: []uuid.UUID{pkg.ID}}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "staging after ship", e.inBin(stg.ID, it.ID, "available"), "0")
	testkit.Eq(t, "shipped, not yet invoiced", e.unassigned(it.ID, uuid.Nil), "12")

	// The invoice posts the 12 out: they already left their bin, so no other bin gives stock.
	if _, err := e.sell(c, it.ID, "12"); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "ledger", e.f.StockQty(it.ID), "18")
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "0")
	testkit.Eq(t, "P-01", e.inBin(p1.ID, it.ID, "available"), "3")
	testkit.Eq(t, "P-02", e.inBin(p2.ID, it.ID, "available"), "15")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

func TestStateChangeKeepsStockInItsBin(t *testing.T) {
	e := setup(t)
	p1, p2 := e.bin("P-01", BinPick, 1), e.bin("P-02", BinPick, 2)
	it := e.item("SC", 10)
	e.stockIn(it, uuid.Nil, "20", "200", uuid.Nil)
	e.place(p1.ID, it.ID, uuid.Nil, "6")
	e.place(p2.ID, it.ID, uuid.Nil, "10") // 4 in no bin

	// Another module (e.g. a damage report) moves 9 to "damaged" at warehouse level: 4 come from no
	// bin; the other 5 are marked damaged where they lie, in P-01.
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		base := inventory.Move{Date: testkit.Day(3), ItemID: it.ID, WarehouseID: e.f.WarehouseID, MoveType: "state_change", SourceType: "test.damage",
			SourceID: ids.New(), PoolNeutral: true}
		from, to := base, base
		from.State, from.Qty = inventory.StateAvailable, d("-9")
		to.State, to.Qty = inventory.StateDamaged, d("9")
		_, err := inventory.Post(ctx, tx, e.f.CompanyID, []inventory.Move{from, to})
		return err
	})
	testkit.Eq(t, "P-01 available", e.inBin(p1.ID, it.ID, "available"), "1")
	testkit.Eq(t, "P-01 damaged", e.inBin(p1.ID, it.ID, "damaged"), "5")
	testkit.Eq(t, "P-02 available", e.inBin(p2.ID, it.ID, "available"), "10")
	testkit.Eq(t, "ledger damaged", e.whQty(e.f.WarehouseID, it.ID, "damaged"), "9")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

func TestBinSyncSkipsHandledMoves(t *testing.T) {
	e := setup(t)
	p1 := e.bin("P-01", BinPick, 1)
	it := e.item("BH", 10)
	e.stockIn(it, uuid.Nil, "10", "100", p1.ID)
	// A caller that says it moved the bins itself, but did not, is caught by the invariant check
	// of the next WMS command, not by the hook.
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := inventory.Post(ctx, tx, e.f.CompanyID, []inventory.Move{{Date: testkit.Day(3), ItemID: it.ID, WarehouseID: e.f.WarehouseID, Qty: d("-4"),
			MoveType: "adjust_out", SourceType: "test", SourceID: ids.New(), BinsHandled: true}})
		return err
	})
	testkit.Eq(t, "P-01 untouched", e.inBin(p1.ID, it.ID, "available"), "10")
	err := e.s.tx(e.f.Ctx, func(ctx context.Context, tx pgx.Tx) error {
		return assertBinned(ctx, tx, e.f.CompanyID, e.f.WarehouseID, it.ID, uuid.Nil, "available")
	})
	wantCode(t, err, "bin_exceeds_ledger")
}

// ---------- QC of goods received from a vendor (ADR-0009) ----------

func TestInspectionOfVendorGoodsGoesThroughPurchase(t *testing.T) {
	e := setup(t)
	q1, p1 := e.bin("Q-01", BinQC, 0), e.bin("P-01", BinPick, 1)
	it := e.item("VLV", 20)
	vendor := e.f.Vendor("Valve Co")
	ps := &purchase.Service{Pool: e.f.Pool}
	po, err := ps.CreateOrder(e.f.Ctx, purchase.OrderInput{CompanyID: e.f.CompanyID, VendorID: vendor, WarehouseID: e.f.WarehouseID, Date: testkit.Day(1),
		Lines: []purchase.OrderLineInput{{ItemID: it.ID, Qty: dec.I(100), UnitPrice: dec.I(20)}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.SetOrderStatus(e.f.Ctx, po.ID, purchase.ActionApprove, 0, ""); err != nil {
		t.Fatal(err)
	}
	g, err := ps.ReceiveGoods(e.f.Ctx, purchase.ReceiveInput{CompanyID: e.f.CompanyID, OrderID: po.ID, Date: testkit.Day(2), QCRequired: true})
	if err != nil {
		t.Fatal(err)
	}
	gl := g.Lines[0]
	// The receiving clerk puts the 100 units (state qc) in the QC bin.
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: e.f.CompanyID, BinID: q1.ID, ItemID: it.ID, State: inventory.StateQC, Qty: d("100")})
	})
	inspect := func(l QCLine) (QCResult, error) {
		return e.s.Inspect(e.f.Ctx, QCInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(3),
			SourceType: "purchase.grn", SourceID: g.ID, Lines: []QCLine{l}})
	}

	// Vendor rejects go back to the vendor, not to a damaged bin.
	_, err = inspect(QCLine{GRNLineID: gl.ID, BinID: q1.ID, Accepted: d("70"), Rejected: d("30"), Reason: "cracked body", RejectBinID: p1.ID})
	wantCode(t, err, "reject_bin_not_allowed")
	_, err = inspect(QCLine{GRNLineID: gl.ID, ItemID: ids.New(), BinID: q1.ID, Accepted: d("1")})
	wantCode(t, err, "wrong_item")

	res, err := inspect(QCLine{GRNLineID: gl.ID, BinID: q1.ID, Accepted: d("70"), Rejected: d("30"), Reason: "cracked body"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.PurchaseReturns) != 1 {
		t.Errorf("purchase returns = %v, want 1", res.PurchaseReturns)
	}
	// The receipt knows the outcome.
	got, err := ps.GetGRN(e.f.Ctx, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "GRN rejected", got.Lines[0].QtyRejected, "30")
	testkit.Eq(t, "GRN accepted", got.Lines[0].QtyAccepted, "70")
	testkit.Eq(t, "GRN pending", got.Lines[0].QtyPending, "0")
	if got.Status != "posted" || got.Lines[0].QCStatus != "partial" {
		t.Errorf("GRN = %s, line %s", got.Status, got.Lines[0].QCStatus)
	}
	// The bins hold the 70 accepted units, now available; the 30 left with the return.
	testkit.Eq(t, "Q-01 available", e.inBin(q1.ID, it.ID, "available"), "70")
	testkit.Eq(t, "Q-01 qc", e.inBin(q1.ID, it.ID, "qc"), "0")
	testkit.Eq(t, "ledger available", e.whQty(e.f.WarehouseID, it.ID, "available"), "70")
	testkit.Eq(t, "ledger qc", e.whQty(e.f.WarehouseID, it.ID, "qc"), "0")
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "0")
	testkit.Eq(t, "inspection line refers to the receipt", e.scalar(`SELECT count(*) FROM wms.qc_inspection_lines WHERE grn_line_id = $1`, gl.ID), "1")

	// Deciding the same goods again is refused (nothing waits for QC any more), and nothing moves.
	_, err = inspect(QCLine{GRNLineID: gl.ID, BinID: q1.ID, Accepted: d("1")})
	wantCode(t, err, "insufficient_stock")
	testkit.Eq(t, "Q-01 after refusal", e.inBin(q1.ID, it.ID, "available"), "70")

	// The vendor can bill the 70 accepted units only.
	_, err = ps.BillGRN(e.f.Ctx, purchase.BillGRNInput{CompanyID: e.f.CompanyID, GRNID: g.ID, Date: testkit.Day(4),
		Lines: []purchase.BillGRNLine{{GRNLineID: gl.ID, Qty: dec.I(71)}}})
	wantCode(t, err, "over_billed")
	bill, err := ps.BillGRN(e.f.Ctx, purchase.BillGRNInput{CompanyID: e.f.CompanyID, GRNID: g.ID, Date: testkit.Day(4)})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "bill subtotal", bill.Subtotal, "1400")
	if got, err = ps.GetGRN(e.f.Ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "GRN billed", got.Lines[0].QtyBilled, "70")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

func TestInspectionWithoutReceiptStaysInWMS(t *testing.T) {
	e := setup(t)
	q1, dmg := e.bin("Q-01", BinQC, 0), e.bin("DMG", BinDamaged, 50)
	it := e.item("RET", 10)
	// Customer-returned goods waiting for inspection: qc stock that came from no vendor receipt.
	e.stockIn(it, uuid.Nil, "10", "100", uuid.Nil)
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := inventory.Post(ctx, tx, e.f.CompanyID, []inventory.Move{
			{Date: testkit.Day(2), ItemID: it.ID, WarehouseID: e.f.WarehouseID, State: inventory.StateAvailable, Qty: d("-10"), MoveType: "state_change",
				SourceType: "test", SourceID: ids.New(), PoolNeutral: true},
			{Date: testkit.Day(2), ItemID: it.ID, WarehouseID: e.f.WarehouseID, State: inventory.StateQC, Qty: d("10"), MoveType: "state_change",
				SourceType: "test", SourceID: ids.New(), PoolNeutral: true}})
		if err != nil {
			return err
		}
		return ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: e.f.CompanyID, BinID: q1.ID, ItemID: it.ID, State: inventory.StateQC, Qty: d("10")})
	})
	res, err := e.s.Inspect(e.f.Ctx, QCInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(3), SourceType: "sales.return",
		Lines: []QCLine{{ItemID: it.ID, BinID: q1.ID, Accepted: d("6"), Rejected: d("4"), Reason: "scratched", RejectBinID: dmg.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.PurchaseReturns) != 0 {
		t.Errorf("purchase returns = %v, want none", res.PurchaseReturns)
	}
	testkit.Eq(t, "Q-01 available", e.inBin(q1.ID, it.ID, "available"), "6")
	testkit.Eq(t, "DMG damaged", e.inBin(dmg.ID, it.ID, "damaged"), "4")
	testkit.Eq(t, "ledger damaged", e.whQty(e.f.WarehouseID, it.ID, "damaged"), "4")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}
