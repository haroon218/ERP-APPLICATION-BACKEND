package wms

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

type env struct {
	t *testing.T
	f *testkit.Fixture
	s *Service
}

func setup(t *testing.T) *env {
	t.Helper()
	f := testkit.NewCompany(t, testkit.Options{})
	return &env{t: t, f: f, s: &Service{Pool: f.Pool}}
}

func d(s string) dec.Decimal { return dec.S(s) }

func dp(s string) *dec.Decimal { v := dec.S(s); return &v }

// node creates a location node in the MAIN warehouse.
func (e *env) node(parent uuid.UUID, level, code, binType string, seq int, capQty *dec.Decimal) Bin {
	e.t.Helper()
	b, err := e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ParentID: parent, Level: level, Code: code,
		BinType: binType, PickSequence: seq, CapacityQty: capQty})
	if err != nil {
		e.t.Fatalf("create %s %s: %v", level, code, err)
	}
	return b
}

// bin creates a top-level bin.
func (e *env) bin(code, binType string, seq int) Bin {
	e.t.Helper()
	return e.node(uuid.Nil, "bin", code, binType, seq, nil)
}

func (e *env) item(code string, cost int64) inventory.Item {
	e.t.Helper()
	return e.f.Item(inventory.ItemInput{Code: code, Name: "Item " + code, Uom: "pcs", CostPrice: dec.I(cost), SalePrice: dec.I(cost * 2)})
}

// stockIn puts opening stock in the ledger and, when binID is set, the same quantity in that bin.
func (e *env) stockIn(item inventory.Item, lotID uuid.UUID, qty, value string, binID uuid.UUID) {
	e.t.Helper()
	e.f.Stock(item.ID, lotID, d(qty), dec.Zero, d(value))
	if binID != uuid.Nil {
		e.place(binID, item.ID, lotID, qty)
	}
}

func (e *env) place(binID, itemID, lotID uuid.UUID, qty string) {
	e.t.Helper()
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: e.f.CompanyID, BinID: binID, ItemID: itemID, LotID: lotID, Qty: d(qty)})
	})
}

func (e *env) scalar(q string, args ...any) dec.Decimal {
	e.t.Helper()
	var v dec.Decimal
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&v) })
	return v
}

func (e *env) text(q string, args ...any) string {
	e.t.Helper()
	var v string
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&v) })
	return v
}

// inBin returns the quantity of an item in a bin in a state, over all lots.
func (e *env) inBin(binID, itemID uuid.UUID, state string) dec.Decimal {
	e.t.Helper()
	return e.scalar(`SELECT coalesce(sum(qty), 0) FROM wms.bin_stock WHERE bin_id = $1 AND item_id = $2 AND state = $3`, binID, itemID, state)
}

// whQty returns the ledger quantity of an item in a warehouse and state.
func (e *env) whQty(warehouseID, itemID uuid.UUID, state string) dec.Decimal {
	e.t.Helper()
	return e.scalar(`SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances WHERE warehouse_id = $1 AND item_id = $2 AND state = $3`, warehouseID, itemID, state)
}

func (e *env) unassigned(itemID, lotID uuid.UUID) dec.Decimal {
	e.t.Helper()
	var u dec.Decimal
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		u, err = Unassigned(ctx, tx, e.f.CompanyID, e.f.WarehouseID, itemID, lotID, "available")
		return err
	})
	return u
}

// assertBinInvariant checks the rule of this module: for every item, lot, warehouse and state the
// bins never hold more than the stock ledger; the rest is unassigned stock, never negative.
func (e *env) assertBinInvariant() {
	e.t.Helper()
	n := e.scalar(`
		SELECT count(*) FROM (
			SELECT warehouse_id, item_id, lot_id, state, sum(qty) AS q FROM wms.bin_stock WHERE company_id = $1 GROUP BY 1, 2, 3, 4) s
		LEFT JOIN (
			SELECT warehouse_id, item_id, lot_id, state, sum(qty) AS q FROM inventory.stock_balances WHERE company_id = $1 GROUP BY 1, 2, 3, 4) b
			USING (warehouse_id, item_id, lot_id, state)
		WHERE s.q > coalesce(b.q, 0)`, e.f.CompanyID)
	if !n.IsZero() {
		e.t.Errorf("bin stock invariant broken: %s item/lot/state combination(s) hold more in bins than in the ledger", n.String())
	}
	if n := e.scalar(`SELECT count(*) FROM wms.bin_stock WHERE company_id = $1 AND qty < 0`, e.f.CompanyID); !n.IsZero() {
		e.t.Errorf("negative bin stock rows: %s", n.String())
	}
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %q, got none", code)
	}
	if got := apperr.Code(err); got != code {
		t.Fatalf("expected error %q, got %q (%v)", code, got, err)
	}
}

func (e *env) confirm(taskID uuid.UUID, qty string) Task {
	e.t.Helper()
	t, err := e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: taskID, Qty: d(qty)})
	if err != nil {
		e.t.Fatalf("confirm task: %v", err)
	}
	return t
}

// ---------- bins ----------

func TestBinTreeAndCapacity(t *testing.T) {
	e := setup(t)
	zone := e.node(uuid.Nil, "zone", "Z1", "", 0, nil)
	aisle := e.node(zone.ID, "aisle", "A1", "", 0, nil)
	bin := e.node(aisle.ID, "bin", "A1-01", BinBulk, 5, dp("10"))
	if bin.Path != "/Z1/A1/A1-01/" {
		t.Errorf("path = %q, want /Z1/A1/A1-01/", bin.Path)
	}
	if bin.ParentID != aisle.ID || bin.Level != "bin" || bin.BinType != BinBulk {
		t.Errorf("bin = %+v", bin)
	}

	// A node cannot sit inside a node of the same or a deeper level.
	_, err := e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ParentID: bin.ID, Level: "zone", Code: "Z9"})
	wantCode(t, err, "bad_bin_level")
	_, err = e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ParentID: aisle.ID, Level: "aisle", Code: "A9"})
	wantCode(t, err, "bad_bin_level")
	// Codes are unique in a warehouse.
	_, err = e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ParentID: aisle.ID, Level: "bin", Code: "A1-01"})
	wantCode(t, err, "duplicate_bin")

	// Configurable depth: a warehouse limited to 2 levels refuses a third.
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE core.warehouses SET bin_depth = 2 WHERE id = $1`, e.f.WarehouseID)
		return err
	})
	_, err = e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ParentID: aisle.ID, Level: "bin", Code: "A1-02"})
	wantCode(t, err, "bin_too_deep")
	flat := e.node(zone.ID, "bin", "Z1-01", BinBulk, 6, nil) // depth 2 is fine
	if flat.Path != "/Z1/Z1-01/" {
		t.Errorf("path = %q", flat.Path)
	}
	tree, err := e.s.ListBins(e.f.Ctx, e.f.WarehouseID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tree) != 4 || tree[0].Code != "Z1" || tree[1].Code != "A1" || tree[2].Code != "A1-01" || tree[3].Code != "Z1-01" {
		t.Errorf("tree order wrong: %+v", tree)
	}

	// Capacity by quantity.
	it := e.item("CAP", 10)
	e.f.Stock(it.ID, uuid.Nil, d("100"), dec.Zero, d("1000"))
	place := func(binID uuid.UUID, qty string) error {
		return e.s.tx(e.f.Ctx, func(ctx context.Context, tx pgx.Tx) error {
			return ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: e.f.CompanyID, BinID: binID, ItemID: it.ID, Qty: d(qty)})
		})
	}
	if err := place(bin.ID, "8"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, place(bin.ID, "3"), "bin_full")
	if err := place(bin.ID, "2"); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "A1-01 qty", e.inBin(bin.ID, it.ID, "available"), "10")
	// Only bins hold stock.
	wantCode(t, place(aisle.ID, "1"), "not_a_bin")

	// Capacity by weight: 5 kg per unit, the bin carries 50 kg.
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inventory.items SET weight = 5 WHERE id = $1`, it.ID)
		return err
	})
	heavy, err := e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Level: "bin", Code: "HVY", CapacityWeight: dp("50")})
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, place(heavy.ID, "11"), "bin_full")
	if err := place(heavy.ID, "10"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, place(heavy.ID, "1"), "bin_full")

	// Scanning a bin label shows the contents.
	scan, err := e.s.ScanBin(e.f.Ctx, e.f.WarehouseID, "A1-01")
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Contents) != 1 || !scan.Contents[0].Qty.Equal(d("10")) {
		t.Errorf("scan contents = %+v", scan.Contents)
	}
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "80")
	e.assertBinInvariant()
}

func TestBinStockInvariant(t *testing.T) {
	e := setup(t)
	b1, b2 := e.bin("B1", BinBulk, 1), e.bin("B2", BinBulk, 2)
	it := e.item("INV", 10)
	e.stockIn(it, uuid.Nil, "50", "500", b1.ID) // all 50 in B1
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "0")

	// Bins can never hold more than the ledger.
	err := e.s.tx(e.f.Ctx, func(ctx context.Context, tx pgx.Tx) error {
		return ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: e.f.CompanyID, BinID: b2.ID, ItemID: it.ID, Qty: d("1")})
	})
	wantCode(t, err, "bin_exceeds_ledger")
	testkit.Eq(t, "B2 after rollback", e.inBin(b2.ID, it.ID, "available"), "0")

	// A bin cannot go negative.
	err = e.s.tx(e.f.Ctx, func(ctx context.Context, tx pgx.Tx) error {
		return ReleaseFromBin(ctx, tx, PlaceInput{CompanyID: e.f.CompanyID, BinID: b1.ID, ItemID: it.ID, Qty: d("51")})
	})
	wantCode(t, err, "bin_stock_short")

	// A state change that does not say which bin the stock is in is refused when the stock is in bins.
	err = e.s.tx(e.f.Ctx, func(ctx context.Context, tx pgx.Tx) error {
		return ChangeState(ctx, tx, StateChange{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(2), ItemID: it.ID,
			From: "available", To: "damaged", Qty: d("5"), SourceType: "test", SourceID: ids.New()})
	})
	wantCode(t, err, "bin_exceeds_ledger")
	testkit.Eq(t, "available after rollback", e.f.StockQtyState(it.ID, "available"), "50")

	// With the bin it moves both the ledger and the bin.
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return ChangeState(ctx, tx, StateChange{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(2), ItemID: it.ID, BinID: b1.ID,
			From: "available", To: "damaged", Qty: d("5"), SourceType: "test", SourceID: ids.New()})
	})
	testkit.Eq(t, "ledger available", e.f.StockQtyState(it.ID, "available"), "45")
	testkit.Eq(t, "ledger damaged", e.f.StockQtyState(it.ID, "damaged"), "5")
	testkit.Eq(t, "B1 available", e.inBin(b1.ID, it.ID, "available"), "45")
	testkit.Eq(t, "B1 damaged", e.inBin(b1.ID, it.ID, "damaged"), "5")

	// More stock arrives: it is unassigned until put away; bins + unassigned = ledger.
	e.f.Stock(it.ID, uuid.Nil, d("20"), dec.Zero, d("200"))
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "20")
	tasks, err := e.s.CreatePutawayTasks(e.f.Ctx, PutawayInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Lines: []PutawayLine{{ItemID: it.ID, Qty: d("12")}}})
	if err != nil {
		t.Fatal(err)
	}
	e.confirm(tasks[0].ID, "12")
	binned := e.scalar(`SELECT sum(qty) FROM wms.bin_stock WHERE item_id = $1 AND state = 'available'`, it.ID)
	testkit.Eq(t, "binned", binned, "57")
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "8")
	testkit.Eq(t, "bins + unassigned = ledger", binned.Add(e.unassigned(it.ID, uuid.Nil)), e.f.StockQtyState(it.ID, "available").String())
	// No more putaway than is waiting.
	_, err = e.s.CreatePutawayTasks(e.f.Ctx, PutawayInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Lines: []PutawayLine{{ItemID: it.ID, Qty: d("9")}}})
	wantCode(t, err, "nothing_to_put_away")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

// ---------- inbound ----------

func TestASNGateAndReceivingTolerance(t *testing.T) {
	e := setup(t)
	it := e.item("ASN", 10)
	vendor := e.f.Vendor("Acme Supplies")
	asn, err := e.s.CreateASN(e.f.Ctx, ASNInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(2), VendorID: vendor,
		ExpectedDate: testkit.Day(5), OverPct: d("10"), UnderPct: d("5"), Lines: []ASNLineInput{{ItemID: it.ID, Qty: d("100")}}})
	if err != nil {
		t.Fatal(err)
	}
	if asn.DocNo != "ASN-000001" {
		t.Errorf("doc no = %s", asn.DocNo)
	}
	gate, err := e.s.GateIn(e.f.Ctx, GateInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ASNID: asn.ID, VehicleNo: "LEA-1234", DriverName: "Imran"})
	if err != nil {
		t.Fatal(err)
	}
	if got := e.text(`SELECT status FROM wms.asns WHERE id = $1`, asn.ID); got != "arrived" {
		t.Errorf("status after gate in = %s", got)
	}
	_, err = e.s.GateIn(e.f.Ctx, GateInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID})
	wantCode(t, err, "vehicle_required")

	list, err := e.s.ReceivingList(e.f.Ctx, asn.ID)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "remaining", list[0].Remaining, "100")
	testkit.Eq(t, "max receivable", list[0].MaxReceivable, "110")

	status, err := e.s.RecordReceipt(e.f.Ctx, ReceiptInput{ASNID: asn.ID, Lines: []ReceiptLine{{LineID: asn.LineIDs[0], Qty: d("50")}}})
	if err != nil || status != "receiving" {
		t.Fatalf("status = %s, err = %v", status, err)
	}
	// 50 + 61 = 111 > 110: beyond the over-receipt tolerance.
	_, err = e.s.RecordReceipt(e.f.Ctx, ReceiptInput{ASNID: asn.ID, Lines: []ReceiptLine{{LineID: asn.LineIDs[0], Qty: d("61")}}})
	wantCode(t, err, "over_receipt")
	// 50 + 44 = 94 < 95: still short.
	status, _ = e.s.RecordReceipt(e.f.Ctx, ReceiptInput{ASNID: asn.ID, Lines: []ReceiptLine{{LineID: asn.LineIDs[0], Qty: d("44")}}})
	if status != "receiving" {
		t.Errorf("status at 94 = %s", status)
	}
	// 95 is within the 5% under tolerance: complete.
	status, _ = e.s.RecordReceipt(e.f.Ctx, ReceiptInput{ASNID: asn.ID, Lines: []ReceiptLine{{LineID: asn.LineIDs[0], Qty: d("1")}}})
	if status != "received" {
		t.Errorf("status at 95 = %s", status)
	}
	list, _ = e.s.ReceivingList(e.f.Ctx, asn.ID)
	testkit.Eq(t, "received", list[0].Received, "95")
	testkit.Eq(t, "max receivable", list[0].MaxReceivable, "15")
	if !list[0].Complete {
		t.Error("line should be complete")
	}
	_, err = e.s.RecordReceipt(e.f.Ctx, ReceiptInput{ASNID: asn.ID, Lines: []ReceiptLine{{LineID: asn.LineIDs[0], Qty: d("1")}}})
	wantCode(t, err, "asn_not_open")

	// The vendor will not deliver the rest: short close.
	asn2, _ := e.s.CreateASN(e.f.Ctx, ASNInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(2),
		Lines: []ASNLineInput{{ItemID: it.ID, Qty: d("40")}, {ItemID: it.ID, Qty: d("10")}}})
	_, err = e.s.RecordReceipt(e.f.Ctx, ReceiptInput{ASNID: asn2.ID, Lines: []ReceiptLine{{LineID: asn2.LineIDs[0], Qty: d("41")}}})
	wantCode(t, err, "over_receipt") // no tolerance on this ASN
	status, _ = e.s.RecordReceipt(e.f.Ctx, ReceiptInput{ASNID: asn2.ID, Lines: []ReceiptLine{{LineID: asn2.LineIDs[0], Qty: d("40")}}, Close: true})
	if status != "short_closed" {
		t.Errorf("status = %s, want short_closed", status)
	}

	if err := e.s.GateOut(e.f.Ctx, gate.ID); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.s.GateOut(e.f.Ctx, gate.ID), "already_out")
}

func TestQCInspectionStates(t *testing.T) {
	e := setup(t)
	qc, dmg := e.bin("QC-01", BinQC, 1), e.bin("DMG-01", BinDamaged, 2)
	it := e.f.Item(inventory.ItemInput{Code: "QCI", Name: "Inspected item", Uom: "pcs", CostPrice: dec.I(10), Lots: true})
	lot := e.f.Lot(it.ID, "L-1", dec.Zero)
	e.f.Stock(it.ID, lot, d("100"), dec.Zero, d("1000"))
	// The goods are received into the qc state and the QC bin.
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := ChangeState(ctx, tx, StateChange{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(2), ItemID: it.ID, LotID: lot,
			From: "available", To: "qc", Qty: d("100"), SourceType: "test", SourceID: ids.New()}); err != nil {
			return err
		}
		return ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: e.f.CompanyID, BinID: qc.ID, ItemID: it.ID, LotID: lot, State: "qc", Qty: d("100")})
	})
	testkit.Eq(t, "qc", e.f.StockQtyState(it.ID, "qc"), "100")
	testkit.Eq(t, "available", e.f.StockQtyState(it.ID, "available"), "0")

	// A rejection needs a reason.
	_, err := e.s.Inspect(e.f.Ctx, QCInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(3),
		Lines: []QCLine{{ItemID: it.ID, LotID: lot, BinID: qc.ID, Rejected: d("20")}}})
	wantCode(t, err, "reason_required")

	res, err := e.s.Inspect(e.f.Ctx, QCInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(3), Lines: []QCLine{
		{ItemID: it.ID, LotID: lot, BinID: qc.ID, Accepted: d("70"), Rejected: d("20"), Quarantined: d("10"), RejectBinID: dmg.ID, Reason: "torn packaging"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.DocNo != "QC-000001" {
		t.Errorf("doc no = %s", res.DocNo)
	}
	testkit.Eq(t, "available", e.f.StockQtyState(it.ID, "available"), "70")
	testkit.Eq(t, "damaged", e.f.StockQtyState(it.ID, "damaged"), "20")
	testkit.Eq(t, "qc", e.f.StockQtyState(it.ID, "qc"), "10")
	testkit.Eq(t, "QC bin available", e.inBin(qc.ID, it.ID, "available"), "70")
	testkit.Eq(t, "QC bin qc", e.inBin(qc.ID, it.ID, "qc"), "10")
	testkit.Eq(t, "damaged bin", e.inBin(dmg.ID, it.ID, "damaged"), "20")
	if got := e.text(`SELECT status FROM inventory.lots WHERE id = $1`, lot); got != "quarantine" {
		t.Errorf("lot status = %s, want quarantine", got)
	}
	// State changes are cost neutral: quantity and value of the item are unchanged, no journal.
	testkit.Eq(t, "total qty", e.f.StockQty(it.ID), "100")
	testkit.Eq(t, "stock value", e.f.StockValue(it.ID), "1000")
	testkit.Eq(t, "inventory account", e.f.AccountBalance("1400"), "1000")

	// A quarantined lot is not offered to pickers even where it is available.
	pickBin := e.bin("P-01", BinPick, 3)
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return ChangeState(ctx, tx, StateChange{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(3), ItemID: it.ID, LotID: lot,
			BinID: qc.ID, ToBinID: pickBin.ID, From: "available", To: "available", Qty: d("70")})
	})
	plan, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID,
		Orders: []PickOrder{{SourceType: "sales.order", SourceID: ids.New(), Lines: []PickLine{{ItemID: it.ID, Qty: d("5")}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Tasks) != 0 || len(plan.Shortages) != 1 {
		t.Errorf("quarantined lot was offered for picking: %+v", plan)
	}

	// More than is waiting cannot be inspected.
	_, err = e.s.Inspect(e.f.Ctx, QCInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(4),
		Lines: []QCLine{{ItemID: it.ID, LotID: lot, BinID: qc.ID, Accepted: d("11")}}})
	wantCode(t, err, "insufficient_stock")

	// The quarantined rest passes a second inspection: the lot is released.
	if _, err := e.s.Inspect(e.f.Ctx, QCInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(4),
		Lines: []QCLine{{ItemID: it.ID, LotID: lot, BinID: qc.ID, Accepted: d("10")}}}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "available", e.f.StockQtyState(it.ID, "available"), "80")
	testkit.Eq(t, "qc", e.f.StockQtyState(it.ID, "qc"), "0")
	if got := e.text(`SELECT status FROM inventory.lots WHERE id = $1`, lot); got != "ok" {
		t.Errorf("lot status = %s, want ok", got)
	}
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

// ---------- putaway ----------

func TestPutawayRulesPerStrategy(t *testing.T) {
	e := setup(t)
	rcv := e.bin("RCV", BinReceiving, 0)
	near := e.bin("N-01", BinBulk, 1)
	far := e.bin("N-02", BinBulk, 2)
	fixed := e.bin("FIX", BinPick, 50)
	small := e.node(uuid.Nil, "bin", "SML", BinBulk, 60, dp("6"))
	zone := e.node(uuid.Nil, "zone", "ZC", "", 0, nil)
	c1 := e.node(zone.ID, "bin", "ZC-01", BinBulk, 71, nil)
	c2 := e.node(zone.ID, "bin", "ZC-02", BinBulk, 70, nil)

	catID := ids.New()
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO inventory.item_categories (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, 'CHEM', 'Chemicals')`,
			catID, e.f.TenantID, e.f.CompanyID)
		return err
	})
	putaway := func(it inventory.Item, qty string) []Task {
		t.Helper()
		tasks, err := e.s.CreatePutawayTasks(e.f.Ctx, PutawayInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, FromBinID: rcv.ID,
			SourceType: "purchase.grn", SourceID: ids.New(), Lines: []PutawayLine{{ItemID: it.ID, Qty: d(qty)}}})
		if err != nil {
			t.Fatalf("putaway %s: %v", it.Code, err)
		}
		return tasks
	}

	// Nearest empty (no rule): the first empty storage bin in walking order.
	a := e.item("PA", 10)
	e.stockIn(a, uuid.Nil, "30", "300", rcv.ID)
	ta := putaway(a, "10")
	if len(ta) != 1 || ta[0].ToBinID != near.ID {
		t.Fatalf("nearest empty: got %+v, want bin N-01", ta)
	}
	// The suggestion is only a suggestion: the worker puts it in N-02 instead.
	if _, err := e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: ta[0].ID, Qty: d("10"), BinID: far.ID}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "RCV after putaway", e.inBin(rcv.ID, a.ID, "available"), "20")
	testkit.Eq(t, "N-02", e.inBin(far.ID, a.ID, "available"), "10")

	// Consolidation (no rule): the next putaway of the same item joins it in N-02, not the nearer empty N-01.
	ta = putaway(a, "5")
	if ta[0].ToBinID != far.ID {
		t.Fatalf("consolidate: got bin %s, want N-02", ta[0].ToBinID)
	}
	e.confirm(ta[0].ID, "5")
	testkit.Eq(t, "N-02", e.inBin(far.ID, a.ID, "available"), "15")

	// Explicit nearest_empty rule for this item beats consolidation.
	if _, err := e.s.AddPutawayRule(e.f.Ctx, PutawayRuleInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ItemID: a.ID, Strategy: PutawayNearestEmpty}); err != nil {
		t.Fatal(err)
	}
	ta = putaway(a, "5")
	if ta[0].ToBinID != near.ID {
		t.Fatalf("nearest_empty rule: got bin %s, want N-01", ta[0].ToBinID)
	}
	e.confirm(ta[0].ID, "5")

	// Fixed bin.
	b := e.item("PB", 10)
	e.stockIn(b, uuid.Nil, "10", "100", rcv.ID)
	if _, err := e.s.AddPutawayRule(e.f.Ctx, PutawayRuleInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ItemID: b.ID, Strategy: PutawayFixedBin, BinID: fixed.ID}); err != nil {
		t.Fatal(err)
	}
	tb := putaway(b, "10")
	if len(tb) != 1 || tb[0].ToBinID != fixed.ID {
		t.Fatalf("fixed bin: got %+v, want FIX", tb)
	}

	// By category: the zone reserved for chemicals, in walking order (ZC-02 has sequence 70).
	c := e.f.Item(inventory.ItemInput{Code: "PC", Name: "Solvent", Uom: "pcs", CostPrice: dec.I(10), CategoryID: catID})
	e.stockIn(c, uuid.Nil, "10", "100", rcv.ID)
	if _, err := e.s.AddPutawayRule(e.f.Ctx, PutawayRuleInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, CategoryID: catID, Strategy: PutawayByCategory, BinID: zone.ID}); err != nil {
		t.Fatal(err)
	}
	tc := putaway(c, "4")
	if tc[0].ToBinID != c2.ID {
		t.Fatalf("by category: got bin %s, want ZC-02", tc[0].ToBinID)
	}
	e.confirm(tc[0].ID, "4")
	// A second lot of the category item joins the bin that already holds it.
	tc = putaway(c, "3")
	if tc[0].ToBinID != c2.ID {
		t.Fatalf("by category, second putaway: got bin %s, want ZC-02", tc[0].ToBinID)
	}
	_ = c1

	// Capacity: the fixed bin of item D holds 6, so 10 is split: 6 there, the rest to the next bin with room.
	dd := e.item("PD", 10)
	e.stockIn(dd, uuid.Nil, "10", "100", rcv.ID)
	if _, err := e.s.AddPutawayRule(e.f.Ctx, PutawayRuleInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ItemID: dd.ID, Strategy: PutawayFixedBin, BinID: small.ID}); err != nil {
		t.Fatal(err)
	}
	td := putaway(dd, "10")
	if len(td) != 2 || td[0].ToBinID != small.ID || !td[0].Qty.Equal(d("6")) || !td[1].Qty.Equal(d("4")) || td[1].ToBinID == small.ID {
		t.Fatalf("capacity split: got %+v", td)
	}
	// The worker cannot overfill the small bin either.
	_, err := e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: td[1].ID, Qty: d("4"), BinID: small.ID})
	wantCode(t, err, "bin_full")
	e.confirm(td[0].ID, "6")
	e.confirm(td[1].ID, "4")
	testkit.Eq(t, "SML", e.inBin(small.ID, dd.ID, "available"), "6")
	testkit.Eq(t, "RCV item D", e.inBin(rcv.ID, dd.ID, "available"), "0")

	// A bad rule is refused.
	_, err = e.s.AddPutawayRule(e.f.Ctx, PutawayRuleInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Strategy: PutawayFixedBin, BinID: zone.ID})
	wantCode(t, err, "bad_rule")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

func TestConcurrentConfirmOnlyOneWins(t *testing.T) {
	e := setup(t)
	rcv, dst := e.bin("RCV", BinReceiving, 0), e.bin("D-01", BinBulk, 1)
	it := e.item("CC", 10)
	e.stockIn(it, uuid.Nil, "10", "100", rcv.ID)
	tasks, err := e.s.CreatePutawayTasks(e.f.Ctx, PutawayInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, FromBinID: rcv.ID, Lines: []PutawayLine{{ItemID: it.ID, Qty: d("10")}}})
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	errs := make(chan error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		go func() {
			<-start
			_, err := e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: tasks[0].ID, Qty: d("10")})
			errs <- err
		}()
	}
	close(start)
	won := 0
	for i := 0; i < workers; i++ {
		if err := <-errs; err == nil {
			won++
		} else if apperr.Code(err) != "task_not_open" {
			t.Errorf("loser got %v, want task_not_open", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d confirmations succeeded, want exactly 1", won)
	}
	testkit.Eq(t, "destination", e.inBin(dst.ID, it.ID, "available"), "10")
	testkit.Eq(t, "receiving", e.inBin(rcv.ID, it.ID, "available"), "0")
	if got := e.text(`SELECT status FROM wms.tasks WHERE id = $1`, tasks[0].ID); got != "done" {
		t.Errorf("task status = %s", got)
	}
	e.assertBinInvariant()
}
