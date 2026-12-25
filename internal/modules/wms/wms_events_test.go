package wms

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// ---------- event consumers (doc 05 §3) and shipments that post the sales delivery ----------

// outbox returns this tenant's events of a type, oldest first.
func (e *env) outbox(eventType string) []events.Event {
	e.t.Helper()
	var out []events.Event
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, tenant_id, event_type, aggregate_type, aggregate_id, payload, occurred_at
			FROM core.outbox WHERE event_type = $1 ORDER BY occurred_at, id`, eventType)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ev events.Event
			var payload []byte
			if err := rows.Scan(&ev.ID, &ev.TenantID, &ev.Type, &ev.AggregateType, &ev.AggregateID, &payload, &ev.OccurredAt); err != nil {
				return err
			}
			ev.Payload = payload
			out = append(out, ev)
		}
		return rows.Err()
	})
	return out
}

// publish hands this tenant's events of a type to the warehouse consumers the way the outbox
// dispatcher does: through a bus, inside a transaction that knows only the tenant. (The
// dispatcher itself is not used: it would also publish the other tests' tenants.)
func (e *env) publish(eventType string) int {
	e.t.Helper()
	bus := events.NewInProcess()
	e.s.Subscribe(bus)
	evs := e.outbox(eventType)
	ctx := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: e.f.TenantID})
	for _, ev := range evs {
		if err := tenancy.WithTx(ctx, e.f.Pool, func(ctx context.Context, tx pgx.Tx) error { return bus.Publish(ctx, ev) }); err != nil {
			e.t.Fatalf("publish %s: %v", eventType, err)
		}
	}
	return len(evs)
}

// tasksOf returns the tasks of a source document; and adds a condition on alias t.
func (e *env) tasksOf(srcType string, srcID uuid.UUID, and string) []Task {
	e.t.Helper()
	var out []Task
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = tasksWhere(ctx, tx, `t.source_type = $1 AND t.source_id = $2`+and, srcType, srcID)
		return err
	})
	return out
}

// live sums the quantity of the tasks that are not cancelled.
func live(ts []Task) dec.Decimal {
	sum := dec.Zero
	for _, t := range ts {
		if t.Status != "cancelled" {
			sum = sum.Add(t.Qty)
		}
	}
	return sum
}

// note returns what a consumer noted on the events it processed.
func (e *env) note(consumer string) string {
	e.t.Helper()
	return e.text(`SELECT coalesce(string_agg(note, E'\n'), '') FROM wms.processed_events WHERE consumer = $1`, consumer)
}

func (e *env) warehouse(code string) uuid.UUID {
	e.t.Helper()
	id := ids.New()
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO core.warehouses (id, tenant_id, company_id, branch_id, code, name) VALUES ($1, $2, $3, $4, $5, $5)`,
			id, e.f.TenantID, e.f.CompanyID, e.f.BranchID, code)
		return err
	})
	return id
}

// receive orders qty of an item from a new vendor and receives it in the MAIN warehouse.
func (e *env) receive(itemID uuid.UUID, qty int64, qc bool) purchase.GRN {
	e.t.Helper()
	ps := &purchase.Service{Pool: e.f.Pool}
	po, err := ps.CreateOrder(e.f.Ctx, purchase.OrderInput{CompanyID: e.f.CompanyID, VendorID: e.f.Vendor("Vendor " + ids.New().String()[:8]),
		WarehouseID: e.f.WarehouseID, Date: testkit.Day(1), Lines: []purchase.OrderLineInput{{ItemID: itemID, Qty: dec.I(qty), UnitPrice: dec.I(20)}}})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := ps.SetOrderStatus(e.f.Ctx, po.ID, purchase.ActionApprove, 0, ""); err != nil {
		e.t.Fatal(err)
	}
	g, err := ps.ReceiveGoods(e.f.Ctx, purchase.ReceiveInput{CompanyID: e.f.CompanyID, OrderID: po.ID, Date: testkit.Day(2), QCRequired: qc})
	if err != nil {
		e.t.Fatal(err)
	}
	return g
}

// order books a sales order from the MAIN warehouse.
func (e *env) order(customer uuid.UUID, lines ...sales.OrderLine) sales.OrderResult {
	e.t.Helper()
	so, err := (&sales.Service{Pool: e.f.Pool}).CreateSalesOrder(e.f.Ctx, sales.OrderInput{CompanyID: e.f.CompanyID, CustomerID: customer,
		WarehouseID: e.f.WarehouseID, Date: testkit.Day(3), Lines: lines})
	if err != nil {
		e.t.Fatal(err)
	}
	return so
}

// ---------- purchase ----------

func TestReceiptCreatesPutawayTasksOnce(t *testing.T) {
	e := setup(t)
	p1, b1 := e.bin("P-01", BinPick, 1), e.bin("B-01", BinBulk, 5)
	it := e.item("GRN", 20)
	g := e.receive(it.ID, 100, false)

	if n := e.publish(purchase.EventGRNPosted); n != 1 {
		t.Fatalf("grn.posted events = %d, want 1", n)
	}
	ts := e.tasksOf(SourceGRN, g.ID, "")
	testkit.Eq(t, "putaway qty", live(ts), "100")
	for _, tk := range ts {
		if tk.Type != TaskPutaway || tk.State != inventory.StateAvailable || tk.FromBinID != uuid.Nil || tk.SourceLineID != g.Lines[0].ID ||
			(tk.ToBinID == uuid.Nil && tk.SuggestedBinID == uuid.Nil) {
			t.Errorf("task = %+v", tk)
		}
	}

	// The same event again (a redelivery, a second dispatcher, a direct call) creates nothing.
	e.publish(purchase.EventGRNPosted)
	ev := e.outbox(purchase.EventGRNPosted)[0]
	if err := e.s.OnGRNPosted(e.f.Ctx, ev); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "putaway qty after redelivery", live(e.tasksOf(SourceGRN, g.ID, "")), "100")
	testkit.Eq(t, "processed once", e.scalar(`SELECT count(*) FROM wms.processed_events WHERE event_id = $1`, ev.ID), "1")

	// Putting the goods away empties the dock.
	for _, tk := range ts {
		e.confirm(tk.ID, tk.Qty.String())
	}
	testkit.Eq(t, "dock", e.unassigned(it.ID, uuid.Nil), "0")
	testkit.Eq(t, "bins", e.inBin(p1.ID, it.ID, "available").Add(e.inBin(b1.ID, it.ID, "available")), "100")

	// A second receipt is cancelled before it is put away: its open tasks are cancelled, the
	// first receipt's work stays done.
	g2 := e.receive(it.ID, 10, false)
	e.publish(purchase.EventGRNPosted)
	testkit.Eq(t, "second receipt putaway", live(e.tasksOf(SourceGRN, g2.ID, "")), "10")
	if _, err := (&purchase.Service{Pool: e.f.Pool}).CancelGRN(e.f.Ctx, purchase.CancelInput{ID: g2.ID, Reason: "wrong delivery"}); err != nil {
		t.Fatal(err)
	}
	e.publish(purchase.EventGRNCancelled)
	for _, tk := range e.tasksOf(SourceGRN, g2.ID, "") {
		if tk.Status != "cancelled" {
			t.Errorf("task of the cancelled receipt is %s", tk.Status)
		}
	}
	for _, tk := range e.tasksOf(SourceGRN, g.ID, "") {
		if tk.Status != "done" {
			t.Errorf("task of the first receipt is %s", tk.Status)
		}
	}
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

func TestEventsSkipWarehousesWithoutBins(t *testing.T) {
	e := setup(t)
	it := e.item("NB", 20)
	e.receive(it.ID, 10, false)
	c := e.f.Customer("Shop", dec.I(1000000), 30)
	e.order(c, sales.OrderLine{ItemID: it.ID, Qty: d("4")})

	// A tenant without bins writes nothing, not even the processed mark.
	e.publish(purchase.EventGRNPosted)
	e.publish(EventSalesOrderConfirmed)
	testkit.Eq(t, "processed without bins", e.scalar(`SELECT count(*) FROM wms.processed_events`), "0")

	// Bins in another warehouse only: the documents of MAIN are still skipped.
	wh2 := e.warehouse("WH2")
	if _, err := e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: wh2, Level: "bin", Code: "D-01", BinType: BinBulk}); err != nil {
		t.Fatal(err)
	}
	e.publish(purchase.EventGRNPosted)
	e.publish(EventSalesOrderConfirmed)
	testkit.Eq(t, "processed", e.scalar(`SELECT count(*) FROM wms.processed_events`), "2")
	testkit.Eq(t, "tasks", e.scalar(`SELECT count(*) FROM wms.tasks`), "0")
}

func TestQCReceiptGoesToTheQCBinThenToStorage(t *testing.T) {
	e := setup(t)
	q1, p1 := e.bin("Q-01", BinQC, 0), e.bin("P-01", BinPick, 1)
	it := e.item("QCV", 20)
	g := e.receive(it.ID, 100, true)
	gl := g.Lines[0]

	// The receipt waits for QC: one task takes it, in the qc state, to the QC bin.
	e.publish(purchase.EventGRNPosted)
	ts := e.tasksOf(SourceGRN, g.ID, "")
	if len(ts) != 1 || ts[0].State != inventory.StateQC || ts[0].ToBinID != q1.ID || !ts[0].Qty.Equal(d("100")) || ts[0].SourceLineID != gl.ID {
		t.Fatalf("QC tasks = %+v", ts)
	}
	e.confirm(ts[0].ID, "100")
	testkit.Eq(t, "Q-01 qc", e.inBin(q1.ID, it.ID, "qc"), "100")

	// QC accepts 70 and rejects 30; purchase records the decision and emits it.
	if _, err := e.s.Inspect(e.f.Ctx, QCInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(3), SourceType: SourceGRN, SourceID: g.ID,
		Lines: []QCLine{{GRNLineID: gl.ID, BinID: q1.ID, Accepted: d("70"), Rejected: d("30"), Reason: "dented"}}}); err != nil {
		t.Fatal(err)
	}
	if n := e.publish(purchase.EventGRNQCDecided); n != 1 {
		t.Fatalf("qc_decided events = %d, want 1", n)
	}
	e.publish(purchase.EventGRNQCDecided) // redelivered
	away := e.tasksOf(SourceGRN, g.ID, ` AND t.state = 'available'`)
	if len(away) != 1 || away[0].FromBinID != q1.ID || !away[0].Qty.Equal(d("70")) || away[0].SourceLineID != gl.ID {
		t.Fatalf("putaway after QC = %+v", away)
	}
	e.confirm(away[0].ID, "70")
	testkit.Eq(t, "Q-01 after putaway", e.inBin(q1.ID, it.ID, "available"), "0")
	testkit.Eq(t, "P-01", e.inBin(p1.ID, it.ID, "available"), "70")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

func TestQCDecidedAtTheDockCancelsTheQCTask(t *testing.T) {
	e := setup(t)
	e.bin("Q-01", BinQC, 0)
	p1 := e.bin("P-01", BinPick, 1)
	it := e.item("QCD", 20)
	g := e.receive(it.ID, 40, true)
	e.publish(purchase.EventGRNPosted)
	qcTask := e.tasksOf(SourceGRN, g.ID, "")[0]

	// QC inspects the goods where they were unloaded, before anyone took them to the QC bin.
	if _, err := e.s.Inspect(e.f.Ctx, QCInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(3), SourceType: SourceGRN, SourceID: g.ID,
		Lines: []QCLine{{GRNLineID: g.Lines[0].ID, Accepted: d("40")}}}); err != nil {
		t.Fatal(err)
	}
	e.publish(purchase.EventGRNQCDecided)
	var away []Task
	for _, tk := range e.tasksOf(SourceGRN, g.ID, "") {
		switch {
		case tk.ID == qcTask.ID:
			if tk.Status != "cancelled" {
				t.Errorf("QC task is %s, want cancelled", tk.Status)
			}
		default:
			away = append(away, tk)
		}
	}
	if len(away) != 1 || away[0].FromBinID != uuid.Nil || away[0].State != inventory.StateAvailable || !away[0].Qty.Equal(d("40")) {
		t.Fatalf("putaway after QC = %+v", away)
	}
	e.confirm(away[0].ID, "40")
	testkit.Eq(t, "P-01", e.inBin(p1.ID, it.ID, "available"), "40")
	testkit.Eq(t, "dock", e.unassigned(it.ID, uuid.Nil), "0")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

// ---------- sales ----------

func TestConfirmedOrderCreatesPicksOnce(t *testing.T) {
	e := setup(t)
	p1, p2, stg := e.bin("P-01", BinPick, 1), e.bin("P-02", BinPick, 2), e.bin("STG", BinStaging, 99)
	it := e.item("SO", 10)
	svc := e.f.Item(inventory.ItemInput{Code: "FIT", Name: "Fitting service", Uom: "pcs", SalePrice: dec.I(50), ItemType: "service"})
	e.stockIn(it, uuid.Nil, "30", "300", uuid.Nil)
	e.place(p1.ID, it.ID, uuid.Nil, "10")
	e.place(p2.ID, it.ID, uuid.Nil, "10") // 10 more in no bin
	c := e.f.Customer("Shop", dec.I(1000000), 30)
	so := e.order(c, sales.OrderLine{ItemID: it.ID, Qty: d("25")}, sales.OrderLine{ItemID: svc.ID, Qty: d("1")})

	if n := e.publish(EventSalesOrderConfirmed); n != 1 {
		t.Fatalf("order.confirmed events = %d, want 1", n)
	}
	// The bins hold 20: P-01 then P-02, to the staging bin. 5 are short; the service is not picked.
	picks := e.tasksOf(SourceSalesOrder, so.ID, ` AND t.task_type = 'pick'`)
	testkit.Eq(t, "picked", live(picks), "20")
	if len(picks) != 2 || picks[0].FromBinID != p1.ID || picks[1].FromBinID != p2.ID {
		t.Fatalf("picks = %+v", picks)
	}
	for _, tk := range picks {
		if tk.ToBinID != stg.ID || tk.SourceLineID != so.Lines[0].ID || tk.ItemID != it.ID {
			t.Errorf("pick = %+v", tk)
		}
	}
	if n := e.note(ConsumerOrderPicks); !strings.Contains(n, "5 short") {
		t.Errorf("note = %q, want the shortage", n)
	}

	// Redelivery, and a later event for the same order, pick nothing more.
	e.publish(EventSalesOrderConfirmed)
	ev := e.outbox(EventSalesOrderConfirmed)[0]
	ev.ID = ids.New()
	if err := e.s.OnSalesOrderConfirmed(e.f.Ctx, ev); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "picked after redelivery", live(e.tasksOf(SourceSalesOrder, so.ID, ` AND t.task_type = 'pick'`)), "20")

	// One pick is done; cancelling the order cancels the other, the done pick stays done.
	e.confirm(picks[0].ID, "10")
	if err := (&sales.Service{Pool: e.f.Pool}).CancelOrder(e.f.Ctx, e.f.CompanyID, so.ID, "customer cancelled"); err != nil {
		t.Fatal(err)
	}
	e.publish(EventSalesOrderCancelled)
	for _, tk := range e.tasksOf(SourceSalesOrder, so.ID, "") {
		want := "cancelled"
		if tk.ID == picks[0].ID {
			want = "done"
		}
		if tk.Status != want {
			t.Errorf("pick from %s is %s, want %s", tk.FromBinID, tk.Status, want)
		}
	}
	testkit.Eq(t, "staging", e.inBin(stg.ID, it.ID, "available"), "10")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

func TestPicksTakeTheEarliestExpiryFirst(t *testing.T) {
	e := setup(t)
	p1, p2, b1, stg := e.bin("P-01", BinPick, 1), e.bin("P-02", BinPick, 2), e.bin("B-01", BinBulk, 5), e.bin("STG", BinStaging, 99)
	it := e.f.Item(inventory.ItemInput{Code: "MED", Name: "Syrup", Uom: "pcs", CostPrice: dec.I(10), SalePrice: dec.I(20), Lots: true, Expiry: true})
	lot := func(no string, days int) uuid.UUID {
		exp := time.Now().AddDate(0, 0, days)
		var id uuid.UUID
		e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			id, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: e.f.CompanyID, ItemID: it.ID, LotNo: no, ExpiryDate: &exp})
			return err
		})
		return id
	}
	late, soon, expired, held := lot("L-LATE", 90), lot("L-SOON", 20), lot("L-EXP", 30), lot("L-HELD", 5)
	e.stockIn(it, late, "10", "100", p1.ID) // on the first pick face
	e.stockIn(it, soon, "10", "100", b1.ID) // in bulk, but it expires first
	e.stockIn(it, expired, "10", "100", p2.ID)
	e.stockIn(it, held, "10", "100", p2.ID)
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE inventory.lots SET expiry_date = CURRENT_DATE - 1 WHERE id = $1`, expired); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE inventory.lots SET status = 'quarantine' WHERE id = $1`, held)
		return err
	})
	pick := func(qty string) PickPlan {
		t.Helper()
		plan, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, StagingBinID: stg.ID,
			Orders: []PickOrder{{SourceType: SourceSalesOrder, SourceID: ids.New(), Lines: []PickLine{{LineID: ids.New(), ItemID: it.ID, Qty: d(qty)}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	byLot := func(plan PickPlan) map[uuid.UUID]Task {
		m := map[uuid.UUID]Task{}
		for _, tk := range plan.Tasks {
			m[tk.LotID] = tk
		}
		return m
	}

	// 15: all 10 of the earliest lot (from bulk), then 5 of the next; never the expired or the held lot.
	got := byLot(pick("15"))
	if len(got) != 2 || got[soon].FromBinID != b1.ID || !got[soon].Qty.Equal(d("10")) || got[late].FromBinID != p1.ID || !got[late].Qty.Equal(d("5")) {
		t.Fatalf("FEFO picks = %+v", got)
	}
	// 10 more: the last 5 of L-LATE, and 5 short rather than an expired or quarantined lot.
	plan := pick("10")
	got = byLot(plan)
	if len(got) != 1 || !got[late].Qty.Equal(d("5")) || len(plan.Shortages) != 1 || !plan.Shortages[0].Qty.Equal(d("5")) {
		t.Fatalf("second picks = %+v, shortages %+v", got, plan.Shortages)
	}
}

// testDeliverer posts what the sales delivery of a shipment posts, in the shipment's
// transaction: the shipped lots leave at cost (Dr COGS / Cr Inventory) with BinsHandled set, and
// the order lines are delivered. It stands in for sales.DeliverOrderTx.
type testDeliverer struct {
	warehouseID uuid.UUID
	fail        error
	calls       []ShipmentDelivery
}

func (d *testDeliverer) DeliverShipment(ctx context.Context, tx pgx.Tx, in ShipmentDelivery) (DeliveryRef, error) {
	d.calls = append(d.calls, in)
	if d.fail != nil {
		return DeliveryRef{}, d.fail
	}
	ref := DeliveryRef{ID: ids.New(), DocNo: "DN-" + in.ShipmentNo}
	var moves []inventory.Move
	for _, l := range in.Lines {
		moves = append(moves, inventory.Move{Date: in.Date, ItemID: l.ItemID, LotID: l.LotID, WarehouseID: d.warehouseID, State: inventory.StateAvailable,
			Qty: l.Qty.Neg(), Qty2: l.Qty2.Neg(), MoveType: "sale", SourceType: "sales.delivery", SourceID: ref.ID, SourceLineID: l.OrderLineID, BinsHandled: true})
	}
	posted, err := inventory.Post(ctx, tx, in.CompanyID, moves)
	if err != nil {
		return ref, err
	}
	var jl []acct.Line
	for _, p := range posted {
		jl = append(jl, acct.Dr(acct.RoleCOGS, p.Cost()).WithItem(p.Move.ItemID, uuid.Nil), acct.Cr(acct.RoleInventory, p.Cost()).WithItem(p.Move.ItemID, uuid.Nil))
	}
	if _, err := acct.Post(ctx, tx, acct.Journal{CompanyID: in.CompanyID, Date: in.Date, SourceType: "sales.delivery", SourceID: ref.ID,
		Memo: "Delivery " + ref.DocNo, Lines: jl}); err != nil {
		return ref, err
	}
	for _, l := range in.Lines {
		if _, err := tx.Exec(ctx, `UPDATE sales.sales_order_lines SET qty_delivered = qty_delivered + $2 WHERE id = $1`, l.OrderLineID, l.Qty); err != nil {
			return ref, err
		}
	}
	return ref, nil
}

func TestShipmentPostsTheSalesDelivery(t *testing.T) {
	e := setup(t)
	p1, stg := e.bin("P-01", BinPick, 1), e.bin("STG", BinStaging, 99)
	it := e.f.Item(inventory.ItemInput{Code: "LOT", Name: "Lot item", Uom: "pcs", CostPrice: dec.I(10), SalePrice: dec.I(20), Lots: true})
	lot := e.f.Lot(it.ID, "L-1", dec.Zero)
	e.stockIn(it, lot, "30", "300", p1.ID)
	c := e.f.Customer("Shop", dec.I(1000000), 30)
	so := e.order(c, sales.OrderLine{ItemID: it.ID, Qty: d("12")})

	// The confirmed order is picked to staging and packed.
	e.publish(EventSalesOrderConfirmed)
	for _, tk := range e.tasksOf(SourceSalesOrder, so.ID, ` AND t.task_type = 'pick'`) {
		e.confirm(tk.ID, tk.Qty.String())
	}
	pack := func(qty string) uuid.UUID {
		t.Helper()
		pkg, err := e.s.Pack(e.f.Ctx, PackInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, SourceType: SourceSalesOrder, SourceID: so.ID,
			BinID: stg.ID, Lines: []PackLine{{ItemID: it.ID, LotID: lot, Qty: d(qty)}}})
		if err != nil {
			t.Fatal(err)
		}
		return pkg.ID
	}
	pkg := pack("12")
	dl := &testDeliverer{warehouseID: e.f.WarehouseID}
	s := &Service{Pool: e.f.Pool, Deliverer: dl}
	ship := func(pkgID uuid.UUID) (Shipment, error) {
		return s.Ship(e.f.Ctx, ShipInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(5), SourceType: SourceSalesOrder,
			SourceID: so.ID, PackageIDs: []uuid.UUID{pkgID}})
	}

	// A delivery that is refused takes the whole shipment back: nothing left staging.
	dl.fail = &apperr.Error{Status: 409, Code: "credit_hold", Title: "Customer on credit hold"}
	_, err := ship(pkg)
	wantCode(t, err, "credit_hold")
	testkit.Eq(t, "staging after refusal", e.inBin(stg.ID, it.ID, "available"), "12")
	testkit.Eq(t, "shipments after refusal", e.scalar(`SELECT count(*) FROM wms.shipments`), "0")
	if st := e.text(`SELECT status FROM wms.packages WHERE id = $1`, pkg); st != "packed" {
		t.Errorf("carton after refusal is %s", st)
	}

	// The shipment posts the delivery of exactly the lot that left, in the same transaction.
	dl.fail = nil
	shp, err := ship(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if shp.DeliveryID == uuid.Nil || shp.DeliveryDocNo != "DN-"+shp.DocNo {
		t.Errorf("shipment = %+v", shp)
	}
	if got, err := e.s.GetShipment(e.f.Ctx, shp.ID); err != nil || got.DeliveryID != shp.DeliveryID {
		t.Errorf("stored delivery = %v, err %v", got.DeliveryID, err)
	}
	last := dl.calls[len(dl.calls)-1]
	if last.OrderID != so.ID || last.ShipmentID != shp.ID || len(last.Lines) != 1 || last.Lines[0].OrderLineID != so.Lines[0].ID ||
		last.Lines[0].LotID != lot || !last.Lines[0].Qty.Equal(d("12")) {
		t.Errorf("delivery = %+v", last)
	}
	testkit.Eq(t, "ledger", e.f.StockQty(it.ID), "18")
	testkit.Eq(t, "staging", e.inBin(stg.ID, it.ID, "available"), "0")
	testkit.Eq(t, "P-01", e.inBin(p1.ID, it.ID, "available"), "18")
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, lot), "0")
	testkit.Eq(t, "COGS", e.f.AccountBalance("5100"), "120")
	testkit.Eq(t, "delivered", e.scalar(`SELECT qty_delivered FROM sales.sales_order_lines WHERE id = $1`, so.Lines[0].ID), "12")

	// The order has nothing left: no more can be picked for it. A pick task that exists all the same
	// (made before the order was delivered some other way) cannot ship.
	_, err = e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, StagingBinID: stg.ID,
		Orders: []PickOrder{{SourceType: SourceSalesOrder, SourceID: so.ID, Lines: []PickLine{{ItemID: it.ID, LotID: lot, Qty: d("1")}}}}})
	wantCode(t, err, "pick_exceeds_order")
	extra := Task{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Type: TaskPick, ItemID: it.ID, LotID: lot, FromBinID: p1.ID, ToBinID: stg.ID,
		Qty: d("1"), SourceType: SourceSalesOrder, SourceID: so.ID}
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := insertTask(ctx, tx, &extra)
		return err
	})
	e.confirm(extra.ID, "1")
	_, err = ship(pack("1"))
	wantCode(t, err, "ship_exceeds_order")
	testkit.Eq(t, "staging after refusal", e.inBin(stg.ID, it.ID, "available"), "1")
	testkit.Eq(t, "ledger after refusal", e.f.StockQty(it.ID), "18")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

// ---------- transfers ----------

func TestTransferReceiptCreatesPutaway(t *testing.T) {
	e := setup(t)
	wh2 := e.warehouse("WH2")
	b1 := e.bin("B-01", BinBulk, 1)
	d1, err := e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: wh2, Level: "bin", Code: "D-01", BinType: BinBulk})
	if err != nil {
		t.Fatal(err)
	}
	it := e.item("TRP", 5)
	e.stockIn(it, uuid.Nil, "50", "250", b1.ID)
	tr, err := e.s.CreateTransfer(e.f.Ctx, TransferInput{CompanyID: e.f.CompanyID, Date: testkit.Day(3), FromWarehouseID: e.f.WarehouseID, ToWarehouseID: wh2,
		Lines: []TransferLineInput{{ItemID: it.ID, Qty: d("20")}, {ItemID: it.ID, Qty: d("10")}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.ShipTransfer(e.f.Ctx, ShipTransferInput{TransferID: tr.ID, Date: testkit.Day(4),
		FromBins: map[uuid.UUID]uuid.UUID{tr.LineIDs[0]: b1.ID, tr.LineIDs[1]: b1.ID}}); err != nil {
		t.Fatal(err)
	}
	// 12 of the first line go straight into D-01; the second line is received at the dock.
	if _, err := e.s.ReceiveTransfer(e.f.Ctx, ReceiveTransferInput{TransferID: tr.ID, Date: testkit.Day(5), Lines: []TransferReceiptLine{
		{LineID: tr.LineIDs[0], Qty: d("12"), ToBinID: d1.ID}, {LineID: tr.LineIDs[1], Qty: d("10")}}}); err != nil {
		t.Fatal(err)
	}
	if n := e.publish(EventTransferReceived); n != 1 {
		t.Fatalf("transfer.received events = %d, want 1", n)
	}
	e.publish(EventTransferReceived) // redelivered
	ts := e.tasksOf(SourceTransfer, tr.ID, ` AND t.task_type = 'putaway'`)
	if len(ts) != 1 || ts[0].WarehouseID != wh2 || ts[0].FromBinID != uuid.Nil || !ts[0].Qty.Equal(d("10")) || ts[0].SourceLineID != tr.LineIDs[1] {
		t.Fatalf("putaway = %+v", ts)
	}
	e.confirm(ts[0].ID, "10")
	testkit.Eq(t, "D-01", e.inBin(d1.ID, it.ID, "available"), "22")
	var dock dec.Decimal
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		dock, err = Unassigned(ctx, tx, e.f.CompanyID, wh2, it.ID, uuid.Nil, "available")
		return err
	})
	testkit.Eq(t, "WH2 dock", dock, "0")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}
