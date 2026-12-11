package mfg_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// outbox returns the payloads of an event type for one aggregate, oldest first.
func outbox(t *testing.T, f *testkit.Fixture, eventType string, aggregateID uuid.UUID) []json.RawMessage {
	t.Helper()
	rows, err := f.Owner.Query(context.Background(), `
		SELECT payload FROM core.outbox WHERE tenant_id = $1 AND event_type = $2 AND aggregate_id = $3 ORDER BY id`,
		f.TenantID, eventType, aggregateID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var p json.RawMessage
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Standard costing: bread valued at standard (90 a loaf) is made from 100 of flour a loaf. The
// loaves enter stock at 900 and the 100 above standard is posted to Production Variance in the
// completion's journal. A cake costed at standard by choice (130 a cake, 100 actual) gives a
// favourable variance of 150. A product valued at average cost stays at actual cost.
func TestWorkOrderStandardCostingPostsVariance(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour := stocked(f, "Flour", "kg", "100", "5000") // 50 a kg
	bread := f.Item(inventory.ItemInput{Name: "Bread", ItemType: "kit", Valuation: "standard", CostPrice: d("90")})
	cake := f.Item(inventory.ItemInput{Name: "Cake", ItemType: "kit", CostPrice: d("130")})
	bun := f.Item(inventory.ItemInput{Name: "Bun", ItemType: "kit"})
	for _, it := range []inventory.Item{bread, cake, bun} {
		ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: it.ID, Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2")}}}))
	}

	// Bread: standard from the item's valuation method.
	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: bread.ID, Qty: d("10")}))
	if wo.Costing != mfg.CostingStandard {
		t.Fatalf("bread costing %q", wo.Costing)
	}
	eq(t, "bread standard", wo.StandardCost, "900") // the item's standard cost, not the 1,000 recipe cost
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
	res := ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d("10")}))
	f.AssertInvariants()
	eq(t, "bread output at standard", res.OutputCost, "900")
	eq(t, "unfavourable variance", res.Variance, "100")
	eq(t, "bread value", f.StockValue(bread.ID), "900")
	eq(t, "flour value", f.StockValue(flour.ID), "4000")
	eq(t, "production variance", f.AccountBalance("5120"), "100")
	wo = ok(s.GetWorkOrder(f.Ctx, wo.ID))
	eq(t, "actual cost", wo.ActualCost, "1000")
	eq(t, "variance", wo.Variance, "100")
	eq(t, "variance posted", wo.VariancePosted, "100")
	var docVariance dec.Decimal
	if err := f.Owner.QueryRow(context.Background(), `SELECT variance FROM mfg.transformations WHERE id = $1`, res.ID).Scan(&docVariance); err != nil {
		t.Fatal(err)
	}
	eq(t, "document variance", docVariance, "100")

	// Cake: standard by choice although the cake is valued at average cost.
	wo = ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: cake.ID, Qty: d("5"),
		Costing: mfg.CostingStandard}))
	eq(t, "cake standard", wo.StandardCost, "650")
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
	res = ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d("5")}))
	f.AssertInvariants()
	eq(t, "cake output at standard", res.OutputCost, "650")
	eq(t, "favourable variance", res.Variance, "-150")
	eq(t, "cake value", f.StockValue(cake.ID), "650")
	eq(t, "production variance after the cakes", f.AccountBalance("5120"), "-50")

	// Bun: average cost, so actual costing and no variance posted.
	wo = ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: bun.ID, Qty: d("2")}))
	if wo.Costing != mfg.CostingActual {
		t.Fatalf("bun costing %q", wo.Costing)
	}
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
	res = ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d("2")}))
	f.AssertInvariants()
	eq(t, "bun output at actual", res.OutputCost, "200")
	eq(t, "no variance", res.Variance, "0")
	eq(t, "production variance unchanged", f.AccountBalance("5120"), "-50")

	if _, err := s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: bun.ID, Qty: d("1"), Costing: "fifo"}); apperr.Code(err) != "bad_costing" {
		t.Fatalf("costing fifo: got %v", err)
	}
}

// Release tells the warehouse what to pick (in base units); every output report tells it what
// came into stock, for putaway.
func TestWorkOrderReleasedAndCompletedEvents(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour := stocked(f, "Flour", "kg", "100", "5000")
	salt := stocked(f, "Salt", "kg", "10", "100")
	bread := f.Item(inventory.ItemInput{Name: "Bread", ItemType: "kit", Lots: true})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: bread.ID,
		Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2")}, {ItemID: salt.ID, Qty: d("0.1")}}}))
	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: bread.ID, Qty: d("10")}))
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))

	rel := outbox(t, f, mfg.EventWorkOrderReleased, wo.ID)
	if len(rel) != 1 {
		t.Fatalf("%d released events", len(rel))
	}
	var r mfg.WorkOrderReleased
	if err := json.Unmarshal(rel[0], &r); err != nil {
		t.Fatal(err)
	}
	if r.ID != wo.ID || r.WarehouseID != f.WarehouseID || r.Status != "released" || len(r.Picks) != 2 {
		t.Fatalf("released payload: %+v", r)
	}
	picks := map[uuid.UUID]mfg.MaterialPick{}
	for _, p := range r.Picks {
		picks[p.ItemID] = p
	}
	eq(t, "flour to pick", picks[flour.ID].Qty, "20")
	eq(t, "salt to pick", picks[salt.ID].Qty, "1")
	if picks[flour.ID].Uom != "kg" {
		t.Errorf("flour unit %q", picks[flour.ID].Uom)
	}

	ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d("4"), LotNo: "B-1"}))
	ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(4), Qty: d("5"), ScrapQty: d("1"), LotNo: "B-2"}))
	f.AssertInvariants()

	done := outbox(t, f, mfg.EventWorkOrderCompleted, wo.ID)
	if len(done) != 2 {
		t.Fatalf("%d completed events", len(done))
	}
	var c1, c2 mfg.WorkOrderCompleted
	if err := json.Unmarshal(done[0], &c1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(done[1], &c2); err != nil {
		t.Fatal(err)
	}
	if c1.Final || c1.Status != "in_progress" || len(c1.Outputs) != 1 || c1.WarehouseID != f.WarehouseID {
		t.Fatalf("first report: %+v", c1)
	}
	eq(t, "first report good", c1.QtyGood, "4")
	eq(t, "first report output", c1.Outputs[0].Qty, "4")
	if c1.Outputs[0].ItemID != bread.ID || c1.Outputs[0].LotID == uuid.Nil || c1.Outputs[0].IsByProduct {
		t.Errorf("first output: %+v", c1.Outputs[0])
	}
	if !c2.Final || c2.Status != "done" || len(c2.Outputs) != 1 {
		t.Fatalf("second report: %+v", c2)
	}
	eq(t, "second report scrap", c2.QtyScrap, "1")
	eq(t, "second report output (scrap left out)", c2.Outputs[0].Qty, "5")
	if c2.Outputs[0].LotID == c1.Outputs[0].LotID {
		t.Error("both reports went into the same lot")
	}
	if n := len(outbox(t, f, mfg.EventWorkOrderDone, wo.ID)); n != 1 {
		t.Errorf("%d done events", n)
	}
}

// A two-level recipe with lots: chocolate mass is made by a work order with materials issued by
// hand (cocoa lot C1 and sugar, which has no lots), then bars are made from mass lot M1 by a
// backflushed work order. The bar lot traces back two levels to the cocoa lot, and the work order
// trace shows the material lots with where they came from.
func TestTwoLevelWorkOrderTrace(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	cocoa := f.Item(inventory.ItemInput{Name: "Cocoa", Uom: "kg", Lots: true})
	c1 := f.Lot(cocoa.ID, "C1", dec.Zero)
	f.Stock(cocoa.ID, c1, d("10"), dec.Zero, d("1000"))
	sugar := stocked(f, "Sugar", "kg", "50", "1000")
	mass := f.Item(inventory.ItemInput{Name: "Chocolate mass", Uom: "kg", ItemType: "kit", Lots: true})
	bar := f.Item(inventory.ItemInput{Name: "Chocolate bar", ItemType: "kit", Lots: true})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: mass.ID,
		Lines: []mfg.BomLineInput{{ItemID: cocoa.ID, Qty: d("1")}, {ItemID: sugar.ID, Qty: d("1")}}}))
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: bar.ID, Lines: []mfg.BomLineInput{{ItemID: mass.ID, Qty: d("1")}}}))

	// Level 1: 4 kg of mass, materials issued by hand.
	wo1 := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: mass.ID, Qty: d("4"), ManualIssue: true}))
	ok(s.ReleaseWorkOrder(f.Ctx, wo1.ID))
	ok(s.IssueMaterials(f.Ctx, mfg.IssueInput{WorkOrderID: wo1.ID, Date: testkit.Day(2)}))
	ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo1.ID, Date: testkit.Day(3), Qty: d("4"), LotNo: "M1"}))
	f.AssertInvariants()
	eq(t, "mass value", f.StockValue(mass.ID), "480") // 4 kg cocoa at 100 + 4 kg sugar at 20

	// Level 2: 4 bars from the mass, backflushed.
	wo2 := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4), ItemID: bar.ID, Qty: d("4")}))
	ok(s.ReleaseWorkOrder(f.Ctx, wo2.ID))
	ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo2.ID, Date: testkit.Day(5), Qty: d("4"), LotNo: "B1"}))
	f.AssertInvariants()
	eq(t, "bar value", f.StockValue(bar.ID), "480")

	tr := ok(s.TraceWorkOrder(f.Ctx, wo2.ID))
	if len(tr.Outputs) != 1 || tr.Outputs[0].ItemID != bar.ID || tr.Outputs[0].LotNo != "B1" {
		t.Fatalf("outputs: %+v", tr.Outputs)
	}
	eq(t, "bars made", tr.Outputs[0].Qty, "4")
	if len(tr.Materials) != 1 || tr.Materials[0].ItemID != mass.ID || tr.Materials[0].LotNo != "M1" {
		t.Fatalf("materials: %+v", tr.Materials)
	}
	m := tr.Materials[0]
	eq(t, "mass used", m.Qty, "4")
	eq(t, "mass cost", m.Cost, "480")
	from := map[uuid.UUID]mfg.TraceLot{}
	for _, l := range m.MadeFrom {
		from[l.ItemID] = l
	}
	if len(m.MadeFrom) != 2 || from[cocoa.ID].LotID != c1 || from[sugar.ID].LotID != uuid.Nil {
		t.Fatalf("mass made from: %+v", m.MadeFrom)
	}
	eq(t, "cocoa in the mass", from[cocoa.ID].Qty, "4")
	eq(t, "cocoa cost", from[cocoa.ID].Cost, "400")
	eq(t, "sugar cost", from[sugar.ID].Cost, "80")
	if len(m.Receipts) != 1 || m.Receipts[0].MoveType != "produce" {
		t.Fatalf("mass receipts: %+v", m.Receipts)
	}
	eq(t, "mass received", m.Receipts[0].Qty, "4")

	// The level-1 work order traces to the cocoa lot and its opening stock.
	tr1 := ok(s.TraceWorkOrder(f.Ctx, wo1.ID))
	var cocoaLine *mfg.TraceMaterial
	for i := range tr1.Materials {
		if tr1.Materials[i].ItemID == cocoa.ID {
			cocoaLine = &tr1.Materials[i]
		}
	}
	if len(tr1.Materials) != 2 || cocoaLine == nil || cocoaLine.LotID != c1 {
		t.Fatalf("mass materials: %+v", tr1.Materials)
	}
	eq(t, "cocoa issued", cocoaLine.Qty, "4")
	if len(cocoaLine.Receipts) != 1 {
		t.Fatalf("cocoa receipts: %+v", cocoaLine.Receipts)
	}
	eq(t, "cocoa received", cocoaLine.Receipts[0].Qty, "10")

	// The lot trace walks the same two levels.
	bar1 := tr.Outputs[0].LotID
	nodes := ok(s.TraceBackward(f.Ctx, f.CompanyID, bar.ID, bar1))
	var depth1Mass, depth2Cocoa bool
	for _, n := range nodes {
		depth1Mass = depth1Mass || (n.Depth == 1 && n.ItemID == mass.ID && n.LotNo == "M1")
		depth2Cocoa = depth2Cocoa || (n.Depth == 2 && n.ItemID == cocoa.ID && n.LotID == c1)
	}
	if !depth1Mass || !depth2Cocoa {
		t.Fatalf("backward trace: %+v", nodes)
	}
	// And forward from the cocoa lot to the bars (a recall).
	nodes = ok(s.TraceForward(f.Ctx, f.CompanyID, cocoa.ID, c1))
	var reachesBar bool
	for _, n := range nodes {
		reachesBar = reachesBar || (n.ItemID == bar.ID && n.LotID == bar1)
	}
	if !reachesBar {
		t.Fatalf("forward trace: %+v", nodes)
	}
}
