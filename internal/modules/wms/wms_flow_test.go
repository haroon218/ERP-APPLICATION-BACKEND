package wms

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// ---------- picking ----------

func TestPickStrategiesAndPath(t *testing.T) {
	e := setup(t)
	za := e.node(uuid.Nil, "zone", "ZA", "", 0, nil)
	zb := e.node(uuid.Nil, "zone", "ZB", "", 0, nil)
	a1 := e.node(za.ID, "bin", "A-01", BinPick, 30, nil)
	a2 := e.node(za.ID, "bin", "A-02", BinPick, 10, nil)
	b1 := e.node(zb.ID, "bin", "B-01", BinPick, 20, nil)
	stg := e.bin("STG", BinStaging, 99)
	i1, i2, i3 := e.item("K1", 10), e.item("K2", 10), e.item("K3", 10)
	e.stockIn(i1, uuid.Nil, "50", "500", a1.ID)
	e.stockIn(i2, uuid.Nil, "50", "500", a2.ID)
	e.stockIn(i3, uuid.Nil, "50", "500", b1.ID)

	request := func(strategy string) (PickPlan, []PickOrder) {
		t.Helper()
		orders := []PickOrder{
			{SourceType: "sales.order", SourceID: ids.New(), Lines: []PickLine{{LineID: ids.New(), ItemID: i1.ID, Qty: d("5")}, {LineID: ids.New(), ItemID: i3.ID, Qty: d("2")}}},
			{SourceType: "sales.order", SourceID: ids.New(), Lines: []PickLine{{LineID: ids.New(), ItemID: i1.ID, Qty: d("3")}, {LineID: ids.New(), ItemID: i2.ID, Qty: d("4")}}},
		}
		plan, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Strategy: strategy, StagingBinID: stg.ID, Orders: orders})
		if err != nil {
			t.Fatalf("%s: %v", strategy, err)
		}
		if len(plan.Tasks) != 4 || len(plan.Shortages) != 0 {
			t.Fatalf("%s: %d tasks, %d shortages; want 4 and 0", strategy, len(plan.Tasks), len(plan.Shortages))
		}
		return plan, orders
	}

	// Single: one wave per order.
	plan, orders := request(PickSingle)
	if len(plan.Waves) != 2 {
		t.Fatalf("single: %d waves, want 2", len(plan.Waves))
	}
	for _, task := range plan.Tasks {
		want := plan.Waves[0].ID
		if task.SourceID == orders[1].SourceID {
			want = plan.Waves[1].ID
		}
		if task.WaveID != want || task.ToBinID != stg.ID {
			t.Errorf("single: task of order %s in wave %s, want %s", task.SourceID, task.WaveID, want)
		}
	}
	// Completing the tasks of a wave closes it.
	for _, task := range plan.Tasks {
		if task.WaveID == plan.Waves[0].ID {
			e.confirm(task.ID, task.Qty.String())
		}
	}
	if got := e.text(`SELECT status FROM wms.waves WHERE id = $1`, plan.Waves[0].ID); got != "done" {
		t.Errorf("wave status = %s, want done", got)
	}
	if got := e.text(`SELECT status FROM wms.waves WHERE id = $1`, plan.Waves[1].ID); got != "released" {
		t.Errorf("second wave status = %s, want released", got)
	}
	testkit.Eq(t, "staging K1", e.inBin(stg.ID, i1.ID, "available"), "5")
	testkit.Eq(t, "A-01 K1", e.inBin(a1.ID, i1.ID, "available"), "45")

	// Batch: one wave; the pick list walks the bins in pick_sequence order and merges the orders per bin.
	plan, _ = request(PickBatch)
	if len(plan.Waves) != 1 {
		t.Fatalf("batch: %d waves, want 1", len(plan.Waves))
	}
	stops, err := e.s.PickList(e.f.Ctx, plan.Waves[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stops) != 3 {
		t.Fatalf("batch: %d stops, want 3: %+v", len(stops), stops)
	}
	wantStops := []struct {
		bin  string
		item uuid.UUID
		qty  string
		n    int
	}{{"A-02", i2.ID, "4", 1}, {"B-01", i3.ID, "2", 1}, {"A-01", i1.ID, "8", 2}}
	for i, w := range wantStops {
		if stops[i].BinCode != w.bin || stops[i].ItemID != w.item || !stops[i].Qty.Equal(d(w.qty)) || len(stops[i].Parts) != w.n {
			t.Errorf("batch stop %d = %s %s x%d parts, want %s %s x%d", i, stops[i].BinCode, stops[i].Qty, len(stops[i].Parts), w.bin, w.qty, w.n)
		}
	}

	// The worker's task list follows the same walking order.
	mine, err := e.s.MyTasks(e.f.Ctx, e.f.WarehouseID)
	if err != nil {
		t.Fatal(err)
	}
	if len(mine) != 6 { // 2 left of the single run + 4 of the batch
		t.Fatalf("my tasks = %d, want 6", len(mine))
	}
	if mine[0].FromBinCode != "A-02" || mine[0].ToBinCode != "STG" || mine[0].ItemCode != "K2" {
		t.Errorf("first task = %s -> %s (%s), want A-02 -> STG (K2)", mine[0].FromBinCode, mine[0].ToBinCode, mine[0].ItemCode)
	}
	for i := 1; i < len(mine); i++ {
		if mine[i].PickSequence < mine[i-1].PickSequence {
			t.Errorf("tasks not in walking order at %d: %d after %d", i, mine[i].PickSequence, mine[i-1].PickSequence)
		}
	}

	// Wave: planned first; nothing is visible or confirmable until it is released.
	plan, _ = request(PickWave)
	if len(plan.Waves) != 1 || plan.Waves[0].Status != "planned" {
		t.Fatalf("wave: %+v", plan.Waves)
	}
	mine, _ = e.s.MyTasks(e.f.Ctx, e.f.WarehouseID)
	if len(mine) != 6 {
		t.Errorf("planned wave leaked into the task list: %d tasks", len(mine))
	}
	_, err = e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: plan.Tasks[0].ID, Qty: plan.Tasks[0].Qty})
	wantCode(t, err, "wave_not_released")
	if err := e.s.ReleaseWave(e.f.Ctx, plan.Waves[0].ID); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.s.ReleaseWave(e.f.Ctx, plan.Waves[0].ID), "wave_not_planned")
	mine, _ = e.s.MyTasks(e.f.Ctx, e.f.WarehouseID)
	if len(mine) != 10 {
		t.Errorf("after release: %d tasks, want 10", len(mine))
	}
	e.confirm(plan.Tasks[0].ID, plan.Tasks[0].Qty.String())

	// Zone: one wave per zone.
	plan, _ = request(PickZone)
	if len(plan.Waves) != 2 {
		t.Fatalf("zone: %d waves, want 2", len(plan.Waves))
	}
	zoneOf := map[uuid.UUID]uuid.UUID{}
	for _, w := range plan.Waves {
		zoneOf[w.ID] = w.ZoneBinID
	}
	for _, task := range plan.Tasks {
		want := za.ID
		if task.FromBinID == b1.ID {
			want = zb.ID
		}
		if zoneOf[task.WaveID] != want {
			t.Errorf("zone: task from bin %s is in the wave of zone %s, want %s", task.FromBinID, zoneOf[task.WaveID], want)
		}
	}

	// Cluster: one wave, one tote per order.
	plan, orders = request(PickCluster)
	if len(plan.Waves) != 1 {
		t.Fatalf("cluster: %d waves, want 1", len(plan.Waves))
	}
	for _, task := range plan.Tasks {
		want := "T1"
		if task.SourceID == orders[1].SourceID {
			want = "T2"
		}
		if task.Tote != want {
			t.Errorf("cluster: tote = %q, want %q", task.Tote, want)
		}
	}

	// Stock promised to open picks is not promised twice: K1 had 50, five runs took 8 each.
	short, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Strategy: PickSingle,
		Orders: []PickOrder{{SourceType: "sales.order", SourceID: ids.New(), Lines: []PickLine{{ItemID: i1.ID, Qty: d("15")}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(short.Tasks) != 1 || !short.Tasks[0].Qty.Equal(d("10")) || len(short.Shortages) != 1 || !short.Shortages[0].Qty.Equal(d("5")) {
		t.Errorf("over-demand: tasks %+v shortages %+v, want 10 picked and 5 short", short.Tasks, short.Shortages)
	}
	_, err = e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Strategy: "random", Orders: orders})
	wantCode(t, err, "bad_strategy")
	e.assertBinInvariant()
}

func TestShortPickPackAndShip(t *testing.T) {
	e := setup(t)
	p1, stg := e.bin("P-01", BinPick, 1), e.bin("STG", BinStaging, 99)
	it, other := e.item("SP", 10), e.item("OTH", 10)
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inventory.items SET weight = 2 WHERE id = $1`, it.ID)
		return err
	})
	e.stockIn(it, uuid.Nil, "10", "100", p1.ID)
	order := ids.New()
	plan, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, StagingBinID: stg.ID,
		Orders: []PickOrder{{SourceType: "sales.order", SourceID: order, Lines: []PickLine{{LineID: ids.New(), ItemID: it.ID, Qty: d("12")}}}}})
	if err != nil {
		t.Fatal(err)
	}
	// Only 10 in stock: the task is for 10 and 2 are reported short.
	if len(plan.Tasks) != 1 || !plan.Tasks[0].Qty.Equal(d("10")) || len(plan.Shortages) != 1 || !plan.Shortages[0].Qty.Equal(d("2")) {
		t.Fatalf("plan = %+v", plan)
	}
	task := plan.Tasks[0]
	_, err = e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: task.ID, Qty: d("11")})
	wantCode(t, err, "over_confirm")
	_, err = e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: task.ID, Qty: d("7"), ItemID: other.ID})
	wantCode(t, err, "wrong_item")
	_, err = e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: task.ID, Qty: d("7"), BinID: stg.ID})
	wantCode(t, err, "wrong_bin")

	// The picker finds only 7 good units: short pick.
	done, err := e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: task.ID, Qty: d("7"), Short: true})
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != "short" || !done.QtyDone.Equal(d("7")) {
		t.Errorf("task = %s done %s, want short 7", done.Status, done.QtyDone)
	}
	testkit.Eq(t, "pick bin", e.inBin(p1.ID, it.ID, "available"), "3")
	testkit.Eq(t, "staging", e.inBin(stg.ID, it.ID, "available"), "7")
	_, err = e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: task.ID, Qty: d("1")})
	wantCode(t, err, "task_not_open")
	dash, err := e.s.GetDashboard(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID)
	if err != nil {
		t.Fatal(err)
	}
	if dash.ShortPicks != 1 || dash.OpenTasks[TaskPick] != 0 || dash.TasksDoneToday != 1 || dash.Bins != 2 || dash.BinsInUse != 2 {
		t.Errorf("dashboard = %+v", dash)
	}

	// Packing: never more than was picked.
	pack := func(qty string, weight *dec.Decimal) (Package, error) {
		return e.s.Pack(e.f.Ctx, PackInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, SourceType: "sales.order", SourceID: order, BinID: stg.ID,
			CartonType: "BOX-M", Weight: weight, Lines: []PackLine{{ItemID: it.ID, Qty: d(qty)}}})
	}
	_, err = pack("8", nil)
	wantCode(t, err, "pack_exceeds_pick")
	c1, err := pack("4", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c1.Weight == nil || !c1.Weight.Equal(d("8")) { // 4 units x 2 kg
		t.Errorf("carton 1 weight = %v, want 8", c1.Weight)
	}
	c2, err := pack("3", dp("7.5"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = pack("1", nil)
	wantCode(t, err, "pack_exceeds_pick")

	slip, err := e.s.GetPackingSlip(e.f.Ctx, order)
	if err != nil {
		t.Fatal(err)
	}
	if slip.CartonCount != 2 || slip.SourceType != "sales.order" || slip.Cartons[0].DocNo != "PKG-000001" || slip.Cartons[0].CartonType != "BOX-M" ||
		len(slip.Cartons[0].Lines) != 1 || slip.Cartons[0].Lines[0].ItemCode != "SP" {
		t.Errorf("packing slip = %+v", slip)
	}
	testkit.Eq(t, "slip qty", slip.TotalQty, "7")
	testkit.Eq(t, "slip weight", slip.TotalWeight, "15.5")
	testkit.Eq(t, "carton 2 qty", slip.Cartons[1].Lines[0].Qty, "3")

	// Shipping: the cartons leave the staging bin.
	ship := ShipInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(5), SourceType: "sales.order", SourceID: order,
		Carrier: "TCS", VehicleNo: "LEB-77", TrackingNo: "TRK-1001", PackageIDs: []uuid.UUID{c1.ID, c2.ID}}
	shp, err := e.s.Ship(e.f.Ctx, ship)
	if err != nil {
		t.Fatal(err)
	}
	if shp.DocNo != "SHP-000001" || shp.Status != "dispatched" {
		t.Errorf("shipment = %+v", shp)
	}
	testkit.Eq(t, "shipment weight", shp.TotalWeight, "15.5")
	testkit.Eq(t, "staging after ship", e.inBin(stg.ID, it.ID, "available"), "0")
	if got := e.text(`SELECT status || ' ' || tracking_no FROM wms.packages WHERE id = $1`, c1.ID); got != "shipped TRK-1001" {
		t.Errorf("package = %q", got)
	}
	_, err = e.s.Ship(e.f.Ctx, ship)
	wantCode(t, err, "package_not_packed")
	// The delivery note of the sales module posts the stock out; here the test does.
	testkit.Eq(t, "shipped, not yet invoiced: unassigned", e.unassigned(it.ID, uuid.Nil), "7")
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := inventory.Post(ctx, tx, e.f.CompanyID, []inventory.Move{{Date: testkit.Day(5), ItemID: it.ID, WarehouseID: e.f.WarehouseID, Qty: d("-7"),
			MoveType: "sale", SourceType: "sales.delivery", SourceID: order}})
		return err
	})
	testkit.Eq(t, "ledger", e.f.StockQty(it.ID), "3")
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "0")
	e.assertBinInvariant()

	// Proof of delivery.
	wantCode(t, e.s.ConfirmDelivery(e.f.Ctx, PODInput{ShipmentID: shp.ID}), "pod_required")
	if err := e.s.ConfirmDelivery(e.f.Ctx, PODInput{ShipmentID: shp.ID, PODRef: "POD-55", ReceivedBy: "Bilal"}); err != nil {
		t.Fatal(err)
	}
	got, err := e.s.GetShipment(e.f.Ctx, shp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "delivered" || got.PODRef != "POD-55" || got.ReceivedBy != "Bilal" || got.Carrier != "TCS" || got.TrackingNo != "TRK-1001" {
		t.Errorf("shipment = %+v", got)
	}
	wantCode(t, e.s.ConfirmDelivery(e.f.Ctx, PODInput{ShipmentID: shp.ID, ReceivedBy: "Bilal"}), "shipment_not_dispatched")
}

// ---------- replenishment, cross-dock, kitting ----------

func TestReplenishmentTriggerAndUniqueness(t *testing.T) {
	e := setup(t)
	p1 := e.node(uuid.Nil, "bin", "P-01", BinPick, 1, dp("50"))
	p2 := e.bin("P-02", BinPick, 2)
	bulk := e.bin("BLK-01", BinBulk, 10)
	it, jt := e.item("RP", 10), e.item("RJ", 10)
	e.stockIn(it, uuid.Nil, "5", "50", p1.ID)
	e.stockIn(it, uuid.Nil, "200", "2000", bulk.ID)
	e.stockIn(jt, uuid.Nil, "100", "1000", bulk.ID)

	rule := ReplenishRuleInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ItemID: it.ID, PickBinID: p1.ID, Min: d("10"), Max: d("60")}
	wantCode(t, e.s.SetReplenishmentRule(e.f.Ctx, rule), "max_over_capacity")
	rule.Max = d("10")
	wantCode(t, e.s.SetReplenishmentRule(e.f.Ctx, rule), "bad_min_max")
	rule.Max, rule.PickBinID = d("40"), bulk.ID
	wantCode(t, e.s.SetReplenishmentRule(e.f.Ctx, rule), "not_a_pick_bin")
	rule.PickBinID = p1.ID
	if err := e.s.SetReplenishmentRule(e.f.Ctx, rule); err != nil {
		t.Fatal(err)
	}
	dash, _ := e.s.GetDashboard(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID)
	if dash.PickFacesBelowMin != 1 {
		t.Errorf("pick faces below min = %d, want 1", dash.PickFacesBelowMin)
	}

	// 5 on the pick face, below min 10: fill up to max 40 from bulk.
	tasks, err := e.s.RunReplenishment(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].Type != TaskReplenish || tasks[0].FromBinID != bulk.ID || tasks[0].ToBinID != p1.ID || !tasks[0].Qty.Equal(d("35")) {
		t.Fatalf("replenishment tasks = %+v, want one of 35 from BLK-01 to P-01", tasks)
	}
	// Running again creates nothing: the open task already covers the need.
	again, err := e.s.RunReplenishment(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID)
	if err != nil || len(again) != 0 {
		t.Fatalf("second run created %d tasks (err %v), want 0", len(again), err)
	}
	// The database itself refuses a second open replenishment task for the same item and bin.
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		dup := Task{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Type: TaskReplenish, ItemID: it.ID, FromBinID: bulk.ID, ToBinID: p1.ID, Qty: d("1")}
		created, err := insertTask(ctx, tx, &dup)
		if err == nil && created {
			t.Error("a duplicate open replenishment task was created")
		}
		return err
	})

	e.confirm(tasks[0].ID, "35")
	testkit.Eq(t, "pick face", e.inBin(p1.ID, it.ID, "available"), "40")
	testkit.Eq(t, "bulk", e.inBin(bulk.ID, it.ID, "available"), "165")
	again, _ = e.s.RunReplenishment(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID)
	if len(again) != 0 {
		t.Fatalf("pick face is full but %d task(s) were created", len(again))
	}

	// Picking empties the pick face (pick faces are picked before bulk): the next run refills it.
	plan, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID,
		Orders: []PickOrder{{SourceType: "sales.order", SourceID: ids.New(), Lines: []PickLine{{ItemID: it.ID, Qty: d("32")}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Tasks) != 1 || plan.Tasks[0].FromBinID != p1.ID {
		t.Fatalf("pick did not come from the pick face: %+v", plan.Tasks)
	}
	e.confirm(plan.Tasks[0].ID, "32")
	testkit.Eq(t, "pick face after pick", e.inBin(p1.ID, it.ID, "available"), "8")
	tasks, _ = e.s.RunReplenishment(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID)
	if len(tasks) != 1 || !tasks[0].Qty.Equal(d("32")) {
		t.Fatalf("refill = %+v, want one task of 32", tasks)
	}

	// Concurrent runs for a new rule create exactly one task.
	if err := e.s.SetReplenishmentRule(e.f.Ctx, ReplenishRuleInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, ItemID: jt.ID, PickBinID: p2.ID, Min: d("5"), Max: d("20")}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.s.RunReplenishment(e.f.Ctx, e.f.CompanyID, e.f.WarehouseID); err != nil {
				t.Errorf("concurrent run: %v", err)
			}
		}()
	}
	wg.Wait()
	testkit.Eq(t, "open replenishment tasks for P-02", e.scalar(`SELECT count(*) FROM wms.tasks WHERE task_type = 'replenish' AND to_bin_id = $1 AND status = 'open'`, p2.ID), "1")
	testkit.Eq(t, "its quantity", e.scalar(`SELECT sum(qty) FROM wms.tasks WHERE task_type = 'replenish' AND to_bin_id = $1`, p2.ID), "20")
	e.assertBinInvariant()
}

func TestCrossDock(t *testing.T) {
	e := setup(t)
	rcv, stg, p1 := e.bin("RCV", BinReceiving, 0), e.bin("STG", BinStaging, 99), e.bin("P-01", BinPick, 1)
	it := e.item("XD", 10)
	e.stockIn(it, uuid.Nil, "20", "200", rcv.ID)
	order := ids.New()
	in := CrossDockInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, FromBinID: p1.ID, StagingBinID: stg.ID, ItemID: it.ID, Qty: d("8"),
		SourceType: "sales.order", SourceID: order}
	_, err := e.s.CrossDock(e.f.Ctx, in)
	wantCode(t, err, "not_a_receiving_bin")
	in.FromBinID = rcv.ID
	task, err := e.s.CrossDock(e.f.Ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !task.CrossDock || task.Type != TaskPick || task.Priority != 10 {
		t.Errorf("cross-dock task = %+v", task)
	}
	in.Qty = d("13") // only 12 of the 20 are still free
	_, err = e.s.CrossDock(e.f.Ctx, in)
	wantCode(t, err, "bin_stock_short")
	// Cross-dock work is at the top of the list.
	mine, _ := e.s.MyTasks(e.f.Ctx, e.f.WarehouseID)
	if len(mine) != 1 || mine[0].ID != task.ID {
		t.Fatalf("my tasks = %+v", mine)
	}
	e.confirm(task.ID, "8")
	testkit.Eq(t, "receiving", e.inBin(rcv.ID, it.ID, "available"), "12")
	testkit.Eq(t, "staging", e.inBin(stg.ID, it.ID, "available"), "8")
	// It counts as picked for the order: it can be packed straight away.
	if _, err := e.s.Pack(e.f.Ctx, PackInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, SourceType: "sales.order", SourceID: order, BinID: stg.ID,
		Lines: []PackLine{{ItemID: it.ID, Qty: d("8")}}}); err != nil {
		t.Fatal(err)
	}

	e.assertBinInvariant()
}

func TestKittingWithManufacturing(t *testing.T) {
	e := setup(t)
	stg, p1 := e.bin("STG", BinStaging, 99), e.bin("P-01", BinPick, 1)
	c1, c2 := e.item("KC1", 5), e.item("KC2", 5)
	kit := e.f.Item(inventory.ItemInput{Code: "KIT", Name: "Gift kit", Uom: "pcs", ItemType: "kit"})
	if _, err := (&mfg.Service{Pool: e.f.Pool}).CreateBom(e.f.Ctx, mfg.BomInput{CompanyID: e.f.CompanyID, ItemID: kit.ID,
		Lines: []mfg.BomLineInput{{ItemID: c1.ID, Qty: d("2")}, {ItemID: c2.ID, Qty: d("2")}}}); err != nil {
		t.Fatal(err)
	}
	e.stockIn(c1, uuid.Nil, "10", "50", p1.ID)
	e.stockIn(c2, uuid.Nil, "8", "40", p1.ID)

	// Pick the components of 2 kits to the staging bin.
	kin := KitInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, KitItemID: kit.ID, Qty: d("2"), StagingBinID: stg.ID,
		Components: []PickLine{{ItemID: c1.ID, Qty: d("4")}, {ItemID: c2.ID, Qty: d("9")}}}
	_, _, err := e.s.CreateKitPicks(e.f.Ctx, kin)
	wantCode(t, err, "kit_components_short") // only 8 of component 2
	kin.Components[1].Qty = d("4")
	k1, plan, err := e.s.CreateKitPicks(e.f.Ctx, kin)
	if err != nil {
		t.Fatal(err)
	}
	if k1.DocNo != "KIT-000001" || k1.Status != "picking" || len(plan.Tasks) != 2 {
		t.Fatalf("kit = %+v, picks = %d", k1, len(plan.Tasks))
	}
	_, err = e.s.CompleteKit(e.f.Ctx, nil, k1.ID, testkit.Day(5))
	wantCode(t, err, "kitting_not_configured")
	_, err = e.s.CompleteKit(e.f.Ctx, MfgKitter{}, k1.ID, testkit.Day(5))
	wantCode(t, err, "kit_not_picked")
	for _, pt := range plan.Tasks {
		e.confirm(pt.ID, "4")
	}
	testkit.Eq(t, "component in staging", e.inBin(stg.ID, c1.ID, "available"), "4")

	// Assemble: the components are consumed, the kits appear in the staging bin.
	done, err := e.s.CompleteKit(e.f.Ctx, MfgKitter{}, k1.ID, testkit.Day(5))
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != "done" || done.AssemblyID == uuid.Nil || done.AssemblyDocNo == "" {
		t.Errorf("kit = %+v", done)
	}
	testkit.Eq(t, "component 1 left staging", e.inBin(stg.ID, c1.ID, "available"), "0")
	testkit.Eq(t, "component 2 left staging", e.inBin(stg.ID, c2.ID, "available"), "0")
	testkit.Eq(t, "kits in staging", e.inBin(stg.ID, kit.ID, "available"), "2")
	testkit.Eq(t, "component 1 ledger", e.f.StockQty(c1.ID), "6")
	testkit.Eq(t, "component 2 ledger", e.f.StockQty(c2.ID), "4")
	testkit.Eq(t, "kit ledger", e.f.StockQty(kit.ID), "2")
	testkit.Eq(t, "kit value", e.f.StockValue(kit.ID), "40")
	_, err = e.s.CompleteKit(e.f.Ctx, MfgKitter{}, k1.ID, testkit.Day(5))
	wantCode(t, err, "kit_done")
	if n := e.scalar(`SELECT count(*) FROM core.outbox WHERE event_type = $1 AND aggregate_id = $2`, EventKitCompleted, k1.ID); !n.Equal(d("1")) {
		t.Errorf("kit completed events = %s, want 1", n)
	}

	// A second kit picked with 1 component 1 too many and 1 component 2 too few: the extra unit goes
	// back to the staging bin, the missing one is released from P-01 by the bin sync hook.
	k2, plan, err := e.s.CreateKitPicks(e.f.Ctx, KitInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, KitItemID: kit.ID, Qty: d("1"),
		StagingBinID: stg.ID, Components: []PickLine{{ItemID: c1.ID, Qty: d("3")}, {ItemID: c2.ID, Qty: d("1")}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, pt := range plan.Tasks {
		e.confirm(pt.ID, pt.Qty.String())
	}
	if _, err := e.s.CompleteKit(e.f.Ctx, MfgKitter{}, k2.ID, testkit.Day(6)); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "component 1 back in staging", e.inBin(stg.ID, c1.ID, "available"), "1")
	testkit.Eq(t, "component 1 in P-01", e.inBin(p1.ID, c1.ID, "available"), "3")
	testkit.Eq(t, "component 1 ledger", e.f.StockQty(c1.ID), "4")
	testkit.Eq(t, "component 2 in P-01", e.inBin(p1.ID, c2.ID, "available"), "2")
	testkit.Eq(t, "component 2 ledger", e.f.StockQty(c2.ID), "2")
	testkit.Eq(t, "kits in staging", e.inBin(stg.ID, kit.ID, "available"), "3")
	testkit.Eq(t, "kit value", e.f.StockValue(kit.ID), "60")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

// ---------- counting ----------

func TestCycleCountVariancePosting(t *testing.T) {
	e := setup(t)
	b1, b2, b3 := e.bin("B-01", BinBulk, 1), e.bin("B-02", BinBulk, 2), e.bin("B-03", BinBulk, 3)
	a, b := e.item("CA", 10), e.item("CB", 4)
	e.f.Stock(a.ID, uuid.Nil, d("100"), dec.Zero, d("1000"))
	e.place(b1.ID, a.ID, uuid.Nil, "60")
	e.place(b2.ID, a.ID, uuid.Nil, "40")
	e.stockIn(b, uuid.Nil, "50", "200", b3.ID)

	// ABC by stock value: item A holds 1000 of 1200 (class A), item B the rest (class B).
	cnt, err := e.s.CreateCount(e.f.Ctx, CountInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(10), Kind: "cycle",
		Blind: true, Freeze: true, TolerancePct: d("5")})
	if err != nil {
		t.Fatal(err)
	}
	if cnt.Lines != 3 || cnt.Status != "counting" || cnt.DocNo != "CNT-000001" {
		t.Fatalf("count = %+v", cnt)
	}
	abc, err := e.s.CreateCount(e.f.Ctx, CountInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(10), Kind: "cycle", ABCClass: "A"})
	if err != nil {
		t.Fatal(err)
	}
	if abc.Lines != 2 {
		t.Errorf("class A count has %d lines, want the 2 bins of item CA", abc.Lines)
	}
	_, err = e.s.CreateCount(e.f.Ctx, CountInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(10), Kind: "cycle", ABCClass: "C"})
	wantCode(t, err, "nothing_to_count")
	// Cancelling the other count does not release bins the first count still holds frozen.
	if err := e.s.CancelCount(e.f.Ctx, abc.ID); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "frozen bins", e.scalar(`SELECT count(*) FROM wms.bins WHERE warehouse_id = $1 AND frozen`, e.f.WarehouseID), "3")

	// Scheduled count: a draft until its day.
	sched, err := e.s.CreateCount(e.f.Ctx, CountInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(10), ScheduledDate: testkit.Day(20),
		Kind: "cycle", BinIDs: []uuid.UUID{b3.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if sched.Status != "draft" || sched.Lines != 1 {
		t.Errorf("scheduled count = %+v", sched)
	}
	due, _ := e.s.DueCounts(e.f.Ctx, e.f.CompanyID, testkit.Day(15))
	if len(due) != 1 || due[0].ID != cnt.ID {
		t.Errorf("due on day 15 = %+v, want only the running count", due)
	}
	due, _ = e.s.DueCounts(e.f.Ctx, e.f.CompanyID, testkit.Day(20))
	if len(due) != 2 {
		t.Errorf("due on day 20 = %d counts, want 2", len(due))
	}
	if err := e.s.StartCount(e.f.Ctx, sched.ID); err != nil {
		t.Fatal(err)
	}
	wantCode(t, e.s.StartCount(e.f.Ctx, sched.ID), "count_not_draft")
	if err := e.s.CancelCount(e.f.Ctx, sched.ID); err != nil {
		t.Fatal(err)
	}

	// Blind: the sheet does not show what the system expects.
	sheet, err := e.s.CountSheet(e.f.Ctx, cnt.ID)
	if err != nil {
		t.Fatal(err)
	}
	line := map[string]uuid.UUID{}
	for _, l := range sheet {
		if l.SystemQty != nil {
			t.Errorf("blind sheet shows system quantity for %s", l.BinCode)
		}
		line[l.BinCode] = l.LineID
	}
	if len(sheet) != 3 || sheet[0].BinCode != "B-01" || sheet[2].BinCode != "B-03" {
		t.Fatalf("sheet = %+v", sheet)
	}
	record := func(bin, qty, want string) {
		t.Helper()
		status, err := e.s.RecordCount(e.f.Ctx, CountEntry{CountID: cnt.ID, LineID: line[bin], Qty: d(qty)})
		if err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Errorf("count %s = %s: status %s, want %s", bin, qty, status, want)
		}
	}
	record("B-01", "58", "counted") // -2 of 60 = 3.3%, within 5%
	record("B-02", "30", "recount") // -10 of 40 = 25%
	record("B-03", "53", "recount") // +3 of 50 = 6%
	_, err = e.s.PostCount(e.f.Ctx, cnt.ID, testkit.Day(11))
	wantCode(t, err, "count_incomplete")
	record("B-02", "35", "final") // the second count stands: -5
	record("B-03", "53", "final") // confirmed: +3
	_, err = e.s.RecordCount(e.f.Ctx, CountEntry{CountID: cnt.ID, LineID: line["B-03"], Qty: d("50")})
	wantCode(t, err, "line_final")
	if got := e.text(`SELECT status FROM wms.counts WHERE id = $1`, cnt.ID); got != "review" {
		t.Errorf("count status = %s, want review", got)
	}

	res, err := e.s.PostCount(e.f.Ctx, cnt.ID, testkit.Day(11))
	if err != nil {
		t.Fatal(err)
	}
	// Loss: 7 units of CA at 10 = 70. Gain: 3 units of CB at 4 = 12.
	testkit.Eq(t, "loss qty", res.LossQty, "7")
	testkit.Eq(t, "loss value", res.LossValue, "70")
	testkit.Eq(t, "gain qty", res.GainQty, "3")
	testkit.Eq(t, "gain value", res.GainValue, "12")
	if res.Adjusted != 3 || res.JournalID == uuid.Nil {
		t.Errorf("posting = %+v", res)
	}
	testkit.Eq(t, "CA qty", e.f.StockQty(a.ID), "93")
	testkit.Eq(t, "CB qty", e.f.StockQty(b.ID), "53")
	testkit.Eq(t, "CA value", e.f.StockValue(a.ID), "930")
	testkit.Eq(t, "CB value", e.f.StockValue(b.ID), "212")
	testkit.Eq(t, "B-01", e.inBin(b1.ID, a.ID, "available"), "58")
	testkit.Eq(t, "B-02", e.inBin(b2.ID, a.ID, "available"), "35")
	testkit.Eq(t, "B-03", e.inBin(b3.ID, b.ID, "available"), "53")
	testkit.Eq(t, "Inventory 1400", e.f.AccountBalance("1400"), "1142")      // 1200 - 70 + 12
	testkit.Eq(t, "Loss - shrinkage 5250", e.f.AccountBalance("5250"), "70") // debit
	testkit.Eq(t, "Inventory gain 4210", e.f.AccountBalance("4210"), "-12")  // credit
	testkit.Eq(t, "line variance value", e.scalar(`SELECT variance_value FROM wms.count_lines WHERE id = $1`, line["B-02"]), "-50")
	testkit.Eq(t, "frozen bins after posting", e.scalar(`SELECT count(*) FROM wms.bins WHERE warehouse_id = $1 AND frozen`, e.f.WarehouseID), "0")
	_, err = e.s.PostCount(e.f.Ctx, cnt.ID, testkit.Day(11))
	wantCode(t, err, "count_not_open")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

func TestStockTakeFreezeBlocksMoves(t *testing.T) {
	e := setup(t)
	b1, b3 := e.bin("B-01", BinBulk, 1), e.bin("B-03", BinBulk, 3)
	it := e.item("ST", 10)
	e.f.Stock(it.ID, uuid.Nil, d("100"), dec.Zero, d("1000"))
	e.place(b1.ID, it.ID, uuid.Nil, "60") // 40 are in no bin yet

	// Work that is open when the stock take starts.
	put, err := e.s.CreatePutawayTasks(e.f.Ctx, PutawayInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Lines: []PutawayLine{{ItemID: it.ID, Qty: d("40")}}})
	if err != nil {
		t.Fatal(err)
	}
	if put[0].ToBinID != b1.ID {
		t.Fatalf("putaway goes to %s, want B-01 (consolidation)", put[0].ToBinID)
	}
	picks, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID,
		Orders: []PickOrder{{SourceType: "sales.order", SourceID: ids.New(), Lines: []PickLine{{ItemID: it.ID, Qty: d("5")}}}}})
	if err != nil || len(picks.Tasks) != 1 {
		t.Fatalf("picks = %+v, err %v", picks, err)
	}

	// Full stock take with freeze: every bin, plus the stock that is in no bin.
	cnt, err := e.s.CreateCount(e.f.Ctx, CountInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(10), Kind: "full", Freeze: true, TolerancePct: d("10")})
	if err != nil {
		t.Fatal(err)
	}
	if cnt.Lines != 2 {
		t.Fatalf("lines = %d, want 2 (B-01 and unassigned)", cnt.Lines)
	}
	testkit.Eq(t, "frozen bins", e.scalar(`SELECT count(*) FROM wms.bins WHERE warehouse_id = $1 AND frozen`, e.f.WarehouseID), "2")

	// Frozen bins block every confirmation and placement.
	_, err = e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: put[0].ID, Qty: d("40")})
	wantCode(t, err, "bin_frozen")
	_, err = e.s.ConfirmTask(e.f.Ctx, ConfirmInput{TaskID: picks.Tasks[0].ID, Qty: d("5")})
	wantCode(t, err, "bin_frozen")
	err = e.s.tx(e.f.Ctx, func(ctx context.Context, tx pgx.Tx) error {
		return ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: e.f.CompanyID, BinID: b3.ID, ItemID: it.ID, Qty: d("1")})
	})
	wantCode(t, err, "bin_frozen")
	// Frozen stock is not offered to new picks.
	plan, err := e.s.CreatePicks(e.f.Ctx, PickRequest{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID,
		Orders: []PickOrder{{SourceType: "sales.order", SourceID: ids.New(), Lines: []PickLine{{ItemID: it.ID, Qty: d("5")}}}}})
	if err != nil || len(plan.Tasks) != 0 || len(plan.Shortages) != 1 {
		t.Fatalf("pick during freeze = %+v, err %v", plan, err)
	}
	testkit.Eq(t, "nothing moved", e.inBin(b1.ID, it.ID, "available"), "60")

	sheet, err := e.s.CountSheet(e.f.Ctx, cnt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sheet) != 2 || sheet[0].BinCode != "B-01" || sheet[1].BinID != uuid.Nil || sheet[0].SystemQty == nil || !sheet[1].SystemQty.Equal(d("40")) {
		t.Fatalf("sheet = %+v", sheet)
	}
	if s, _ := e.s.RecordCount(e.f.Ctx, CountEntry{CountID: cnt.ID, LineID: sheet[0].LineID, Qty: d("60")}); s != "counted" {
		t.Errorf("B-01 status = %s", s)
	}
	if s, _ := e.s.RecordCount(e.f.Ctx, CountEntry{CountID: cnt.ID, LineID: sheet[1].LineID, Qty: d("42")}); s != "counted" { // +2 of 40 = 5%
		t.Errorf("unassigned status = %s", s)
	}
	// One unit is found in a bin the system thought empty: a new line, counted twice.
	if s, err := e.s.RecordCount(e.f.Ctx, CountEntry{CountID: cnt.ID, BinID: b3.ID, ItemID: it.ID, Qty: d("1")}); err != nil || s != "recount" {
		t.Fatalf("found stock: status %s, err %v", s, err)
	}
	if s, _ := e.s.RecordCount(e.f.Ctx, CountEntry{CountID: cnt.ID, BinID: b3.ID, ItemID: it.ID, Qty: d("1")}); s != "final" {
		t.Errorf("found stock recount status = %s", s)
	}
	res, err := e.s.PostCount(e.f.Ctx, cnt.ID, testkit.Day(12))
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "gain qty", res.GainQty, "3")
	testkit.Eq(t, "gain value", res.GainValue, "30")
	testkit.Eq(t, "loss value", res.LossValue, "0")
	testkit.Eq(t, "ledger", e.f.StockQty(it.ID), "103")
	testkit.Eq(t, "B-03", e.inBin(b3.ID, it.ID, "available"), "1")
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "42")
	testkit.Eq(t, "Inventory 1400", e.f.AccountBalance("1400"), "1030")
	testkit.Eq(t, "Inventory gain 4210", e.f.AccountBalance("4210"), "-30")

	// Unfrozen: the waiting work goes through.
	testkit.Eq(t, "frozen bins", e.scalar(`SELECT count(*) FROM wms.bins WHERE warehouse_id = $1 AND frozen`, e.f.WarehouseID), "0")
	e.confirm(put[0].ID, "40")
	e.confirm(picks.Tasks[0].ID, "5")
	testkit.Eq(t, "B-01", e.inBin(b1.ID, it.ID, "available"), "95")
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "7") // 2 never put away + 5 picked to no bin
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

// ---------- transfers ----------

func TestTransferShipAndPartialReceive(t *testing.T) {
	e := setup(t)
	wh2 := ids.New()
	e.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO core.warehouses (id, tenant_id, company_id, branch_id, code, name) VALUES ($1, $2, $3, $4, 'WH2', 'Second Warehouse')`,
			wh2, e.f.TenantID, e.f.CompanyID, e.f.BranchID)
		return err
	})
	b1 := e.bin("B-01", BinBulk, 1)
	d1, err := e.s.CreateBin(e.f.Ctx, BinInput{CompanyID: e.f.CompanyID, WarehouseID: wh2, Level: "bin", Code: "D-01", BinType: BinBulk})
	if err != nil {
		t.Fatal(err)
	}
	it := e.item("TR", 5)
	e.f.Stock(it.ID, uuid.Nil, d("100"), dec.Zero, d("500"))
	e.place(b1.ID, it.ID, uuid.Nil, "30") // 70 in no bin

	_, err = e.s.CreateTransfer(e.f.Ctx, TransferInput{CompanyID: e.f.CompanyID, Date: testkit.Day(3), FromWarehouseID: wh2, ToWarehouseID: wh2,
		Lines: []TransferLineInput{{ItemID: it.ID, Qty: d("1")}}})
	wantCode(t, err, "same_warehouse")
	tr, err := e.s.CreateTransfer(e.f.Ctx, TransferInput{CompanyID: e.f.CompanyID, Date: testkit.Day(3), FromWarehouseID: e.f.WarehouseID, ToWarehouseID: wh2,
		Lines: []TransferLineInput{{ItemID: it.ID, Qty: d("20")}, {ItemID: it.ID, Qty: d("20")}}})
	if err != nil {
		t.Fatal(err)
	}
	if tr.DocNo != "TRF-000001" || tr.Status != "draft" {
		t.Errorf("transfer = %+v", tr)
	}
	// Nothing can be received before it is shipped.
	_, err = e.s.ReceiveTransfer(e.f.Ctx, ReceiveTransferInput{TransferID: tr.ID, Date: testkit.Day(4), Lines: []TransferReceiptLine{{LineID: tr.LineIDs[0], Qty: d("1")}}})
	wantCode(t, err, "transfer_not_shipped")

	// Ship: line 1 from bin B-01, line 2 from stock in no bin.
	ship := ShipTransferInput{TransferID: tr.ID, Date: testkit.Day(4), FromBins: map[uuid.UUID]uuid.UUID{tr.LineIDs[0]: b1.ID}}
	if err := e.s.ShipTransfer(e.f.Ctx, ship); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "source available", e.whQty(e.f.WarehouseID, it.ID, "available"), "60")
	testkit.Eq(t, "in transit", e.whQty(wh2, it.ID, "in_transit"), "40")
	testkit.Eq(t, "destination available", e.whQty(wh2, it.ID, "available"), "0")
	testkit.Eq(t, "B-01", e.inBin(b1.ID, it.ID, "available"), "10")
	testkit.Eq(t, "total qty", e.f.StockQty(it.ID), "100")
	testkit.Eq(t, "value unchanged", e.f.StockValue(it.ID), "500")
	wantCode(t, e.s.ShipTransfer(e.f.Ctx, ship), "transfer_not_draft")

	// Partial receipt.
	status, err := e.s.ReceiveTransfer(e.f.Ctx, ReceiveTransferInput{TransferID: tr.ID, Date: testkit.Day(6),
		Lines: []TransferReceiptLine{{LineID: tr.LineIDs[0], Qty: d("12"), ToBinID: d1.ID}}})
	if err != nil || status != "partially_received" {
		t.Fatalf("status = %s, err = %v", status, err)
	}
	testkit.Eq(t, "in transit", e.whQty(wh2, it.ID, "in_transit"), "28")
	testkit.Eq(t, "destination available", e.whQty(wh2, it.ID, "available"), "12")
	testkit.Eq(t, "D-01", e.inBin(d1.ID, it.ID, "available"), "12")
	// No more than was shipped on the line.
	_, err = e.s.ReceiveTransfer(e.f.Ctx, ReceiveTransferInput{TransferID: tr.ID, Date: testkit.Day(6), Lines: []TransferReceiptLine{{LineID: tr.LineIDs[0], Qty: d("9")}}})
	wantCode(t, err, "over_receipt")
	// A bin of the wrong warehouse is refused.
	_, err = e.s.ReceiveTransfer(e.f.Ctx, ReceiveTransferInput{TransferID: tr.ID, Date: testkit.Day(6), Lines: []TransferReceiptLine{{LineID: tr.LineIDs[0], Qty: d("1"), ToBinID: b1.ID}}})
	wantCode(t, err, "wrong_bin")
	testkit.Eq(t, "in transit after failed receipts", e.whQty(wh2, it.ID, "in_transit"), "28")

	// The rest arrives.
	status, err = e.s.ReceiveTransfer(e.f.Ctx, ReceiveTransferInput{TransferID: tr.ID, Date: testkit.Day(7), Lines: []TransferReceiptLine{
		{LineID: tr.LineIDs[0], Qty: d("8")}, {LineID: tr.LineIDs[1], Qty: d("20"), ToBinID: d1.ID}}})
	if err != nil || status != "received" {
		t.Fatalf("status = %s, err = %v", status, err)
	}
	testkit.Eq(t, "in transit", e.whQty(wh2, it.ID, "in_transit"), "0")
	testkit.Eq(t, "destination available", e.whQty(wh2, it.ID, "available"), "40")
	testkit.Eq(t, "D-01", e.inBin(d1.ID, it.ID, "available"), "32")
	testkit.Eq(t, "value unchanged", e.f.StockValue(it.ID), "500")
	_, err = e.s.ReceiveTransfer(e.f.Ctx, ReceiveTransferInput{TransferID: tr.ID, Date: testkit.Day(8), Lines: []TransferReceiptLine{{LineID: tr.LineIDs[1], Qty: d("1")}}})
	wantCode(t, err, "transfer_not_shipped")

	// A line without a bin first takes the stock that is in no bin (50 of the 60 left); the other 5
	// are released from B-01 by the bin sync hook.
	tr2, _ := e.s.CreateTransfer(e.f.Ctx, TransferInput{CompanyID: e.f.CompanyID, Date: testkit.Day(8), FromWarehouseID: e.f.WarehouseID, ToWarehouseID: wh2,
		Lines: []TransferLineInput{{ItemID: it.ID, Qty: d("55")}}})
	if err := e.s.ShipTransfer(e.f.Ctx, ShipTransferInput{TransferID: tr2.ID, Date: testkit.Day(8)}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "source available", e.whQty(e.f.WarehouseID, it.ID, "available"), "5")
	testkit.Eq(t, "B-01 after unbinned ship", e.inBin(b1.ID, it.ID, "available"), "5")
	testkit.Eq(t, "unassigned", e.unassigned(it.ID, uuid.Nil), "0")
	// One line names B-01, the other does not: the named line is not counted twice by the hook.
	tr4, _ := e.s.CreateTransfer(e.f.Ctx, TransferInput{CompanyID: e.f.CompanyID, Date: testkit.Day(8), FromWarehouseID: e.f.WarehouseID, ToWarehouseID: wh2,
		Lines: []TransferLineInput{{ItemID: it.ID, Qty: d("2")}, {ItemID: it.ID, Qty: d("2")}}})
	if err := e.s.ShipTransfer(e.f.Ctx, ShipTransferInput{TransferID: tr4.ID, Date: testkit.Day(8), FromBins: map[uuid.UUID]uuid.UUID{tr4.LineIDs[0]: b1.ID}}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "B-01 after mixed ship", e.inBin(b1.ID, it.ID, "available"), "1")
	testkit.Eq(t, "source available", e.whQty(e.f.WarehouseID, it.ID, "available"), "1")
	// More than the warehouse has is refused by the ledger.
	tr3, _ := e.s.CreateTransfer(e.f.Ctx, TransferInput{CompanyID: e.f.CompanyID, Date: testkit.Day(8), FromWarehouseID: e.f.WarehouseID, ToWarehouseID: wh2,
		Lines: []TransferLineInput{{ItemID: it.ID, Qty: d("6")}}})
	wantCode(t, e.s.ShipTransfer(e.f.Ctx, ShipTransferInput{TransferID: tr3.ID, Date: testkit.Day(8)}), "insufficient_stock")
	testkit.Eq(t, "B-01 after refusal", e.inBin(b1.ID, it.ID, "available"), "1")
	dash, _ := e.s.GetDashboard(e.f.Ctx, e.f.CompanyID, wh2)
	if dash.InboundTransfers != 2 || dash.BinsInUse != 1 {
		t.Errorf("dashboard of WH2 = %+v", dash)
	}
	e.assertBinInvariant()
	e.f.AssertInvariants()
}

// ---------- scanner API ----------

func TestScannerHTTP(t *testing.T) {
	e := setup(t)
	rcv, dst := e.bin("RCV", BinReceiving, 0), e.bin("D-01", BinBulk, 1)
	it := e.f.Item(inventory.ItemInput{Code: "SC", Name: "Scanned item", Uom: "pcs", CostPrice: dec.I(10), Barcode: "8964000123456"})
	other := e.f.Item(inventory.ItemInput{Code: "SC2", Name: "Other item", Uom: "pcs", CostPrice: dec.I(10), Barcode: "8964000999999"})
	e.stockIn(it, uuid.Nil, "10", "100", rcv.ID)
	tasks, err := e.s.CreatePutawayTasks(e.f.Ctx, PutawayInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, FromBinID: rcv.ID, Lines: []PutawayLine{{ItemID: it.ID, Qty: d("10")}}})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Mount("/wms", e.s.Routes())
	wh := e.f.WarehouseID.String()
	call := func(ctx context.Context, method, path, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		out := map[string]any{}
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s %s: bad JSON %q", method, path, rec.Body.String())
			}
		}
		return rec.Code, out
	}

	code, body := call(e.f.Ctx, "GET", "/wms/tasks/mine?warehouse_id="+wh, "")
	if list, _ := body["data"].([]any); code != 200 || len(list) != 1 || list[0].(map[string]any)["from_bin_code"] != "RCV" || list[0].(map[string]any)["to_bin_code"] != "D-01" {
		t.Fatalf("my tasks: %d %v", code, body)
	}
	if code, body = call(e.f.Ctx, "GET", "/wms/tasks/mine", ""); code != 422 || body["code"] != "warehouse_required" {
		t.Errorf("missing warehouse: %d %v", code, body)
	}
	code, body = call(e.f.Ctx, "GET", "/wms/scan/bin?warehouse_id="+wh+"&code=RCV", "")
	if contents, _ := body["contents"].([]any); code != 200 || len(contents) != 1 || body["bin"].(map[string]any)["bin_type"] != "receiving" {
		t.Errorf("scan bin: %d %v", code, body)
	}
	if code, body = call(e.f.Ctx, "GET", "/wms/scan/bin?warehouse_id="+wh+"&code=NOPE", ""); code != 404 {
		t.Errorf("scan unknown bin: %d %v", code, body)
	}
	code, body = call(e.f.Ctx, "GET", "/wms/scan/item?warehouse_id="+wh+"&barcode=8964000123456", "")
	if locs, _ := body["locations"].([]any); code != 200 || body["item_id"] != it.ID.String() || body["code"] != "SC" || len(locs) != 1 {
		t.Errorf("scan item: %d %v", code, body)
	}
	if code, _ = call(e.f.Ctx, "GET", "/wms/scan/item?warehouse_id="+wh+"&barcode=000", ""); code != 404 {
		t.Errorf("scan unknown barcode: %d", code)
	}

	taskPath := "/wms/tasks/" + tasks[0].ID.String()
	if code, body = call(e.f.Ctx, "POST", taskPath+"/start", ""); code != 200 || body["status"] != "in_progress" {
		t.Errorf("start: %d %v", code, body)
	}
	// Scanning the wrong item is refused.
	if code, body = call(e.f.Ctx, "POST", taskPath+"/confirm", `{"qty":"4","bin_code":"D-01","barcode":"8964000999999"}`); code != 422 || body["code"] != "wrong_item" {
		t.Errorf("wrong item: %d %v", code, body)
	}
	_ = other
	if code, body = call(e.f.Ctx, "POST", taskPath+"/confirm", `{"qty":"4","bin_code":"D-01","barcode":"8964000123456"}`); code != 200 || body["status"] != "in_progress" || body["qty_done"] != "4" {
		t.Errorf("confirm 4: %d %v", code, body)
	}
	if code, body = call(e.f.Ctx, "POST", taskPath+"/confirm", `{"qty":"6"}`); code != 200 || body["status"] != "done" {
		t.Errorf("confirm rest: %d %v", code, body)
	}
	if code, body = call(e.f.Ctx, "POST", taskPath+"/confirm", `{"qty":"1"}`); code != 409 || body["code"] != "task_not_open" {
		t.Errorf("confirm done task: %d %v", code, body)
	}
	testkit.Eq(t, "destination", e.inBin(dst.ID, it.ID, "available"), "10")

	code, body = call(e.f.Ctx, "GET", "/wms/dashboard?warehouse_id="+wh, "")
	if code != 200 || body["tasks_done_today"] != float64(1) || body["bins"] != float64(2) || body["bins_in_use"] != float64(1) {
		t.Errorf("dashboard: %d %v", code, body)
	}
	if code, body = call(e.f.Ctx, "GET", "/wms/bins?warehouse_id="+wh, ""); code != 200 || len(body["data"].([]any)) != 2 {
		t.Errorf("bins: %d %v", code, body)
	}
	// Supervisor endpoints: create a bin; the company comes from the identity, not the body.
	if code, body = call(e.f.Ctx, "POST", "/wms/bins", `{"warehouse_id":"`+wh+`","level":"bin","code":"P-09","bin_type":"pick","pick_sequence":9}`); code != 201 || body["path"] != "/P-09/" {
		t.Errorf("create bin: %d %v", code, body)
	}
	if code, body = call(e.f.Ctx, "POST", "/wms/bins", `{"warehouse_id":"`+wh+`","level":"bin","code":"P-10","company_id":"`+ids.New().String()+`"}`); code != 422 || body["code"] != "unknown_field" {
		t.Errorf("company in body: %d %v", code, body)
	}
	if code, body = call(e.f.Ctx, "POST", "/wms/picks", `{"warehouse_id":"`+wh+`","strategy":"batch","orders":[{"source_type":"sales.order","source_id":"`+ids.New().String()+`","lines":[{"item_id":"`+it.ID.String()+`","qty":"3"}]}]}`); code != 201 || len(body["tasks"].([]any)) != 1 {
		t.Errorf("create picks: %d %v", code, body)
	}

	// Lists: keyset pages, newest first.
	total := int(e.scalar(`SELECT count(*) FROM wms.tasks WHERE company_id = $1`, e.f.CompanyID).IntPart())
	if total < 2 {
		t.Fatalf("tasks = %d, want at least 2", total)
	}
	var seen []string
	cursor := ""
	for page := 0; page <= total; page++ {
		code, body = call(e.f.Ctx, "GET", "/wms/tasks?limit=1&warehouse_id="+wh+cursor, "")
		items, _ := body["items"].([]any)
		if code != 200 || len(items) != 1 {
			t.Fatalf("tasks page %d: %d %v", page, code, body)
		}
		seen = append(seen, items[0].(map[string]any)["id"].(string))
		next, _ := body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = "&cursor=" + next
	}
	if len(seen) != total {
		t.Errorf("paged %d tasks, want %d", len(seen), total)
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] >= seen[i-1] {
			t.Errorf("tasks not newest first: %v", seen)
		}
	}
	if code, body = call(e.f.Ctx, "GET", "/wms/tasks?type=pick&status=open", ""); code != 200 || len(body["items"].([]any)) != 1 || body["next_cursor"] != nil {
		t.Errorf("open picks: %d %v", code, body)
	}
	if code, body = call(e.f.Ctx, "GET", "/wms/tasks?cursor=@@", ""); code != 422 || body["code"] != "invalid_cursor" {
		t.Errorf("bad cursor: %d %v", code, body)
	}
	for _, path := range []string{"/wms/asns", "/wms/shipments", "/wms/counts", "/wms/transfers?warehouse_id=" + wh} {
		if code, body = call(e.f.Ctx, "GET", path, ""); code != 200 || body["items"] == nil {
			t.Errorf("%s: %d %v", path, code, body)
		}
	}

	// Every change is audited and the side-effect events are in the outbox, in the same transactions.
	testkit.Eq(t, "audit rows of the task", e.scalar(`SELECT count(*) FROM audit.audit_log WHERE entity = 'wms.task' AND entity_id = $1`, tasks[0].ID), "2")
	testkit.Eq(t, "task completed events", e.scalar(`SELECT count(*) FROM core.outbox WHERE event_type = $1 AND aggregate_id = $2`, EventTaskCompleted, tasks[0].ID), "1")
	testkit.Eq(t, "tasks created events", e.scalar(`SELECT count(*) FROM core.outbox WHERE event_type = $1`, EventTasksCreated), "2")
	testkit.Eq(t, "bin audit rows", e.scalar(`SELECT count(*) FROM audit.audit_log WHERE entity = 'wms.bin' AND action = 'create'`), "3")

	// Permissions: a user who may only read cannot confirm; no identity is a 401.
	reader := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: e.f.TenantID, CompanyID: e.f.CompanyID, UserID: ids.New(),
		Permissions: map[string]bool{PermTaskRead: true}})
	if code, _ = call(reader, "GET", "/wms/tasks/mine?warehouse_id="+wh, ""); code != 200 {
		t.Errorf("reader list: %d", code)
	}
	if code, body = call(reader, "POST", taskPath+"/confirm", `{"qty":"1"}`); code != 403 {
		t.Errorf("reader confirm: %d %v", code, body)
	}
	if code, _ = call(reader, "GET", "/wms/tasks", ""); code != 200 {
		t.Errorf("reader task list: %d", code)
	}
	if code, _ = call(reader, "GET", "/wms/asns", ""); code != 403 {
		t.Errorf("reader ASN list: %d", code)
	}
	if code, _ = call(reader, "GET", "/wms/dashboard?warehouse_id="+wh, ""); code != 403 {
		t.Errorf("reader dashboard: %d", code)
	}
	if code, _ = call(context.Background(), "GET", "/wms/tasks/mine?warehouse_id="+wh, ""); code != 401 {
		t.Errorf("anonymous: %d", code)
	}
	// Another tenant sees nothing of this warehouse.
	stranger := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: ids.New(), CompanyID: ids.New(), UserID: ids.New()})
	if code, body = call(stranger, "GET", "/wms/bins?warehouse_id="+wh, ""); code != 404 {
		t.Errorf("other tenant sees the warehouse: %d %v", code, body)
	}
	if code, _ = call(stranger, "POST", taskPath+"/confirm", `{"qty":"1"}`); code != 404 {
		t.Errorf("other tenant confirm: %d", code)
	}
}
