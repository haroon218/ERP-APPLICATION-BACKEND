package wms

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// ---------- an order is never planned to be picked twice ----------

// handPick asks for picks of an order by hand, the way POST /wms/picks does.
func (e *env) handPick(order, staging uuid.UUID, lines ...PickLine) (PickPlan, error) {
	e.t.Helper()
	return e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, StagingBinID: staging,
		Orders: []PickOrder{{SourceType: SourceSalesOrder, SourceID: order, Lines: lines}}})
}

func (e *env) orderPicks(order uuid.UUID) []Task {
	e.t.Helper()
	return e.tasksOf(SourceSalesOrder, order, ` AND t.task_type = 'pick'`)
}

func (e *env) confirmAll(ts []Task) {
	e.t.Helper()
	for _, tk := range ts {
		if tk.Status == "open" || tk.Status == "assigned" || tk.Status == "in_progress" {
			e.confirm(tk.ID, tk.Remaining().String())
		}
	}
}

// confirmedAgain runs the order-confirmed consumer for a new event of the same order.
func (e *env) confirmedAgain(order uuid.UUID) {
	e.t.Helper()
	for _, ev := range e.outbox(EventSalesOrderConfirmed) {
		if orderID(ev) == order {
			ev.ID = ids.New()
			if err := e.s.OnSalesOrderConfirmed(e.f.Ctx, ev); err != nil {
				e.t.Fatal(err)
			}
			return
		}
	}
	e.t.Fatal("the order has no confirmed event")
}

func TestHandPicksBeforeAutomaticPicks(t *testing.T) {
	e := setup(t)
	p1, stg := e.bin("P-01", BinPick, 1), e.bin("STG", BinStaging, 99)
	it := e.item("HB", 10)
	e.stockIn(it, uuid.Nil, "50", "500", p1.ID)
	so := e.order(e.f.Customer("Shop", dec.I(1000000), 30), sales.OrderLine{ItemID: it.ID, Qty: d("6")}, sales.OrderLine{ItemID: it.ID, Qty: d("4")})

	// Picks made by hand without naming the order line; then the automatic ones arrive.
	if _, err := e.handPick(so.ID, stg.ID, PickLine{ItemID: it.ID, Qty: d("7")}); err != nil {
		t.Fatal(err)
	}
	e.publish(EventSalesOrderConfirmed)
	testkit.Eq(t, "planned", live(e.orderPicks(so.ID)), "10")
	// Each task names the line it serves.
	per := map[uuid.UUID]dec.Decimal{}
	for _, tk := range e.orderPicks(so.ID) {
		per[tk.SourceLineID] = per[tk.SourceLineID].Add(tk.Qty)
	}
	testkit.Eq(t, "line 1", per[so.Lines[0].ID], "6")
	testkit.Eq(t, "line 2", per[so.Lines[1].ID], "4")
	e.assertBinInvariant()
}

func TestHandPicksAfterAutomaticPicks(t *testing.T) {
	e := setup(t)
	p1, stg := e.bin("P-01", BinPick, 1), e.bin("STG", BinStaging, 99)
	it, other := e.item("HA", 10), e.item("HX", 10)
	e.stockIn(it, uuid.Nil, "28", "280", uuid.Nil)
	e.place(p1.ID, it.ID, uuid.Nil, "8")
	so := e.order(e.f.Customer("Shop", dec.I(1000000), 30), sales.OrderLine{ItemID: it.ID, Qty: d("10")})
	e.publish(EventSalesOrderConfirmed)
	testkit.Eq(t, "automatic", live(e.orderPicks(so.ID)), "8") // 2 short

	e.place(p1.ID, it.ID, uuid.Nil, "20")
	refused := func(code string, l PickLine) {
		t.Helper()
		_, err := e.handPick(so.ID, stg.ID, l)
		wantCode(t, err, code)
	}
	refused("pick_exceeds_order", PickLine{ItemID: it.ID, Qty: d("3")})
	refused("pick_exceeds_order", PickLine{LineID: so.Lines[0].ID, ItemID: it.ID, Qty: d("2.5")})
	refused("item_not_on_order", PickLine{ItemID: other.ID, Qty: d("1")})
	refused("line_not_found", PickLine{LineID: ids.New(), ItemID: it.ID, Qty: d("1")})
	// Two lines of one request count together, and the source type cannot be used to get around it.
	if _, err := e.handPick(so.ID, stg.ID, PickLine{ItemID: it.ID, Qty: d("1")}, PickLine{ItemID: it.ID, Qty: d("2")}); err == nil {
		t.Fatal("two lines of one request took more than the order has left")
	}
	_, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, StagingBinID: stg.ID,
		Orders: []PickOrder{{SourceType: "other", SourceID: so.ID, Lines: []PickLine{{ItemID: it.ID, Qty: d("3")}}}}})
	wantCode(t, err, "pick_exceeds_order")
	rcv := e.bin("RCV", BinReceiving, 0)
	e.stockIn(it, uuid.Nil, "5", "50", rcv.ID)
	_, err = e.s.CrossDock(e.f.Ctx, CrossDockInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, FromBinID: rcv.ID, StagingBinID: stg.ID,
		ItemID: it.ID, Qty: d("3"), SourceType: SourceSalesOrder, SourceID: so.ID})
	wantCode(t, err, "pick_exceeds_order")

	// The two that were short can be picked, once.
	if _, err := e.handPick(so.ID, stg.ID, PickLine{ItemID: it.ID, Qty: d("2")}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "planned", live(e.orderPicks(so.ID)), "10")
	refused("pick_exceeds_order", PickLine{ItemID: it.ID, Qty: d("0.001")})

	// A picker who finds less gives the rest back to the order.
	ts := e.orderPicks(so.ID)
	if _, err := e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: ts[0].ID, Qty: d("5"), Short: true}); err != nil {
		t.Fatal(err)
	}
	refused("pick_exceeds_order", PickLine{ItemID: it.ID, Qty: d("4")})
	if _, err := e.handPick(so.ID, stg.ID, PickLine{ItemID: it.ID, Qty: d("3")}); err != nil {
		t.Fatal(err)
	}

	// Another warehouse, and an order that is no longer open.
	wh2 := e.warehouse("WH2")
	_, err = e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: wh2,
		Orders: []PickOrder{{SourceType: SourceSalesOrder, SourceID: so.ID, Lines: []PickLine{{ItemID: it.ID, Qty: d("1")}}}}})
	wantCode(t, err, "wrong_warehouse")
	if err := (&sales.Service{Pool: e.f.Pool}).CancelOrder(e.f.Ctx, e.f.CompanyID, so.ID, "customer cancelled"); err != nil {
		t.Fatal(err)
	}
	refused("order_not_open", PickLine{ItemID: it.ID, Qty: d("1")})
}

// Goods picked, packed and shipped earlier count once, whichever way they left.
func TestPicksOfAPartlyShippedOrder(t *testing.T) {
	e := setup(t)
	p1, stg := e.bin("P-01", BinPick, 1), e.bin("STG", BinStaging, 99)
	it := e.item("PS", 10)
	e.stockIn(it, uuid.Nil, "44", "440", uuid.Nil)
	e.place(p1.ID, it.ID, uuid.Nil, "4")
	so := e.order(e.f.Customer("Shop", dec.I(1000000), 30), sales.OrderLine{ItemID: it.ID, Qty: d("10")})
	e.publish(EventSalesOrderConfirmed) // 4 picked, 6 short
	e.confirmAll(e.orderPicks(so.ID))
	e.place(p1.ID, it.ID, uuid.Nil, "40")

	pack := func(qty string) uuid.UUID {
		t.Helper()
		pkg, err := e.s.Pack(e.f.Ctx, PackInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, SourceType: SourceSalesOrder, SourceID: so.ID,
			BinID: stg.ID, Lines: []PackLine{{ItemID: it.ID, Qty: d(qty)}}})
		if err != nil {
			t.Fatal(err)
		}
		return pkg.ID
	}
	s := &Service{Pool: e.f.Pool, Deliverer: &testDeliverer{warehouseID: e.f.WarehouseID}}
	ship := func(pkg uuid.UUID) {
		t.Helper()
		if _, err := s.Ship(e.f.Ctx, ShipInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(5), SourceType: SourceSalesOrder,
			SourceID: so.ID, PackageIDs: []uuid.UUID{pkg}}); err != nil {
			t.Fatal(err)
		}
	}
	tooMany := func(qty string) {
		t.Helper()
		_, err := e.handPick(so.ID, stg.ID, PickLine{ItemID: it.ID, Qty: d(qty)})
		wantCode(t, err, "pick_exceeds_order")
	}
	// Picked and packed, not shipped: 6 left.
	pkg := pack("4")
	tooMany("7")
	// Shipped: still 6 left, not 2 (the 4 are delivered and picked, but the same goods).
	ship(pkg)
	tooMany("7")
	if _, err := e.handPick(so.ID, stg.ID, PickLine{ItemID: it.ID, Qty: d("1")}); err != nil {
		t.Fatal(err)
	}
	e.confirmedAgain(so.ID)
	testkit.Eq(t, "planned in all", live(e.orderPicks(so.ID)), "10")
	tooMany("1")
	if n := e.note(ConsumerOrderPicks); strings.Contains(n, "exceeds") {
		t.Errorf("note = %q", n)
	}
	e.confirmAll(e.orderPicks(so.ID))
	ship(pack("6")) // everything that was picked ships
	testkit.Eq(t, "delivered", e.scalar(`SELECT qty_delivered FROM sales.sales_order_lines WHERE id = $1`, so.Lines[0].ID), "10")
	testkit.Eq(t, "staging", e.inBin(stg.ID, it.ID, "available"), "0")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

// A delivery posted in Sales takes its goods from the bins: goods staged for the order that left
// this way no longer count as picked.
func TestPicksAfterADeliveryPostedInSales(t *testing.T) {
	e := setup(t)
	p1, stg := e.bin("P-01", BinPick, 5), e.bin("STG", BinStaging, 1)
	it := e.item("DS", 10)
	e.stockIn(it, uuid.Nil, "6", "60", e.bin("RCV", BinReceiving, 99).ID) // still at the dock
	e.stockIn(it, uuid.Nil, "4", "40", p1.ID)
	so := e.order(e.f.Customer("Shop", dec.I(1000000), 30), sales.OrderLine{ItemID: it.ID, Qty: d("10")})
	e.publish(EventSalesOrderConfirmed)
	e.confirmAll(e.orderPicks(so.ID))
	if _, err := (&sales.Service{Pool: e.f.Pool}).DeliverOrder(e.f.Ctx, sales.DeliveryInput{CompanyID: e.f.CompanyID, OrderID: so.ID, Date: testkit.Day(4),
		Lines: []sales.DeliveryLine{{OrderLineID: so.Lines[0].ID, Qty: d("4")}}}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "staging", e.inBin(stg.ID, it.ID, "available"), "0")
	e.stockIn(it, uuid.Nil, "40", "400", p1.ID)
	_, err := e.handPick(so.ID, stg.ID, PickLine{ItemID: it.ID, Qty: d("7")})
	wantCode(t, err, "pick_exceeds_order")
	if _, err := e.handPick(so.ID, stg.ID, PickLine{ItemID: it.ID, Qty: d("6")}); err != nil {
		t.Fatal(err)
	}
	e.assertBinInvariant()
}

func TestConcurrentHandPicksOfOneOrder(t *testing.T) {
	e := setup(t)
	p1, stg := e.bin("P-01", BinPick, 1), e.bin("STG", BinStaging, 99)
	it := e.item("CC", 10)
	e.stockIn(it, uuid.Nil, "100", "1000", p1.ID)
	so := e.order(e.f.Customer("Shop", dec.I(1000000), 30), sales.OrderLine{ItemID: it.ID, Qty: d("10")})
	errs := make(chan error, 5)
	for range 5 {
		go func() {
			_, err := e.handPick(so.ID, stg.ID, PickLine{ItemID: it.ID, Qty: d("10")})
			errs <- err
		}()
	}
	won := 0
	for range 5 {
		if err := <-errs; err == nil {
			won++
		} else {
			wantCode(t, err, "pick_exceeds_order")
		}
	}
	if won != 1 {
		t.Errorf("%d requests picked the whole order, want 1", won)
	}
	testkit.Eq(t, "planned", live(e.orderPicks(so.ID)), "10")
}
