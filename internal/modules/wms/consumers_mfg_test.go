package wms

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// A released work order gets pick tasks that stage its materials (once, however often the event
// arrives); cancelling a work order cancels its open picks; each output report gets a putaway task
// for what came into stock.
func TestWorkOrderEventsCreatePicksAndPutaway(t *testing.T) {
	e := setup(t)
	p1, stg := e.bin("P-01", BinPick, 1), e.bin("STG", BinStaging, 99)
	e.bin("B-01", BinBulk, 2)
	flour := e.item("FLR", 5)
	e.stockIn(flour, uuid.Nil, "100", "500", p1.ID)
	bread := e.f.Item(inventory.ItemInput{Code: "BRD", Name: "Bread", Uom: "pcs", ItemType: "kit"})
	ms := &mfg.Service{Pool: e.f.Pool}
	if _, err := ms.CreateBom(e.f.Ctx, mfg.BomInput{CompanyID: e.f.CompanyID, ItemID: bread.ID, Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2")}}}); err != nil {
		t.Fatal(err)
	}
	newWO := func(qty string) mfg.WorkOrder {
		t.Helper()
		wo, err := ms.CreateWorkOrder(e.f.Ctx, mfg.WorkOrderInput{CompanyID: e.f.CompanyID, WarehouseID: e.f.WarehouseID, Date: testkit.Day(2),
			ItemID: bread.ID, Qty: d(qty), ManualIssue: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ms.ReleaseWorkOrder(e.f.Ctx, wo.ID); err != nil {
			t.Fatal(err)
		}
		return wo
	}

	// Work order 1 needs 20 kg; picked from P-01 to the staging bin, once.
	wo1 := newWO("10")
	if n := e.publish(mfg.EventWorkOrderReleased); n != 1 {
		t.Fatalf("released events = %d, want 1", n)
	}
	e.publish(mfg.EventWorkOrderReleased) // redelivered
	picks := e.tasksOf(SourceWorkOrder, wo1.ID, ` AND t.task_type = 'pick'`)
	testkit.Eq(t, "picked for WO 1", live(picks), "20")
	for _, tk := range picks {
		if tk.FromBinID != p1.ID || tk.ToBinID != stg.ID || tk.ItemID != flour.ID || tk.SourceLineID == uuid.Nil {
			t.Errorf("pick = %+v", tk)
		}
	}

	// Work order 2 is released and cancelled: its picks are cancelled.
	wo2 := newWO("5")
	e.publish(mfg.EventWorkOrderReleased)
	testkit.Eq(t, "picked for WO 2", live(e.tasksOf(SourceWorkOrder, wo2.ID, ` AND t.task_type = 'pick'`)), "10")
	if _, err := ms.CancelWorkOrder(e.f.Ctx, wo2.ID); err != nil {
		t.Fatal(err)
	}
	e.publish(EventWorkOrderCancelled)
	testkit.Eq(t, "WO 2 picks after cancel", live(e.tasksOf(SourceWorkOrder, wo2.ID, ` AND t.task_type = 'pick'`)), "0")
	testkit.Eq(t, "WO 1 picks untouched", live(e.tasksOf(SourceWorkOrder, wo1.ID, ` AND t.task_type = 'pick'`)), "20")

	// Output of work order 1: 4 then 6 loaves, one putaway task per report.
	for _, q := range []string{"4", "6"} {
		if _, err := ms.CompleteWorkOrder(e.f.Ctx, mfg.CompleteInput{WorkOrderID: wo1.ID, Date: testkit.Day(3), Qty: d(q)}); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.publish(mfg.EventWorkOrderCompleted); n != 2 {
		t.Fatalf("completed events = %d, want 2", n)
	}
	e.publish(mfg.EventWorkOrderCompleted) // redelivered
	puts := e.tasksOf(SourceWorkOrder, wo1.ID, ` AND t.task_type = 'putaway'`)
	if len(puts) != 2 {
		t.Fatalf("putaway tasks = %+v, want 2", puts)
	}
	total := dec.Zero
	for _, tk := range puts {
		if tk.ItemID != bread.ID || tk.FromBinID != uuid.Nil {
			t.Errorf("putaway = %+v", tk)
		}
		total = total.Add(tk.Qty)
	}
	testkit.Eq(t, "put away", total, "10")
	e.assertBinInvariant()
	e.f.AssertInvariants()
}
