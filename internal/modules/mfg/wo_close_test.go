package mfg_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Closing a work order (doc 09 §11.2): unused material issued by hand returns to stock at the cost
// it was issued at, and whatever is left in work in progress goes to Production Variance.
//
// Cheese takes 10 l of milk (100 per l) and 0.1 kg of salt (lot S1, 20 per kg) per kg.
//
//   - Order A (5 kg): 60 l of milk and 0.5 kg of salt are issued (6,010). Only 4 kg are made, which
//     use 40 l and 0.4 kg (4,008); 2,002 waits in work in progress. On close 15 l of milk come back
//     (1,500); the other 5 l and the 0.1 kg of salt are gone: 502 to Production Variance.
//   - Order B (2 kg): 1 kg is made; closing without a list returns everything unused: 10 l of milk
//     and 0.1 kg of salt to lot S1 (1,002). Nothing goes to Production Variance.
//   - Order C (2 kg): 1 kg is made and the close writes the unused material off: 1,002 to
//     Production Variance, no stock comes back.
func TestCloseReturnsUnusedMaterialAndPostsVariance(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	milk := stocked(f, "Milk", "l", "100", "10000")
	salt := f.Item(inventory.ItemInput{Name: "Salt", Uom: "kg", Lots: true})
	s1 := f.Lot(salt.ID, "S1", dec.Zero)
	f.Stock(salt.ID, s1, d("10"), dec.Zero, d("200"))
	cheese := f.Item(inventory.ItemInput{Name: "Cheese", Uom: "kg", ItemType: "kit"})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: cheese.ID,
		Lines: []mfg.BomLineInput{{ItemID: milk.ID, Qty: d("10")}, {ItemID: salt.ID, Qty: d("0.1")}}}))
	newOrder := func(qty string) mfg.WorkOrder {
		t.Helper()
		wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: cheese.ID, Qty: d(qty), ManualIssue: true}))
		ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
		return ok(s.IssueMaterials(f.Ctx, mfg.IssueInput{WorkOrderID: wo.ID, Date: testkit.Day(2)}))
	}
	material := func(wo mfg.WorkOrder, itemID uuid.UUID) mfg.WorkOrderMaterial {
		t.Helper()
		for _, m := range wo.Materials {
			if m.ItemID == itemID {
				return m
			}
		}
		t.Fatalf("work order %s has no material %v", wo.DocNo, itemID)
		return mfg.WorkOrderMaterial{}
	}
	wantCode := func(err error, code string) {
		t.Helper()
		if apperr.Code(err) != code {
			t.Fatalf("got %v, want %s", err, code)
		}
	}

	// ---- Order A: a partial return; the rest is a variance ----
	a := newOrder("5")
	eq(t, "standard cost", a.StandardCost, "5010")
	a = ok(s.IssueMaterials(f.Ctx, mfg.IssueInput{WorkOrderID: a.ID, Date: testkit.Day(2), Lines: []mfg.IssueLine{{ItemID: milk.ID, Qty: d("10")}}}))
	f.AssertInvariants()
	eq(t, "work in progress after issues", f.AccountBalance("1410"), "6010")
	if _, err := s.CloseWorkOrder(f.Ctx, a.ID, testkit.Day(3)); apperr.Code(err) != "wrong_state" {
		t.Fatalf("closing an order in progress: got %v", err)
	}

	res := ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: a.ID, Date: testkit.Day(3), Qty: d("4"), Final: true}))
	f.AssertInvariants()
	eq(t, "cheese cost: 40 l of milk and 0.4 kg of salt", res.OutputCost, "4008")
	eq(t, "work in progress waiting for close", f.AccountBalance("1410"), "2002")
	a = ok(s.GetWorkOrder(f.Ctx, a.ID))
	if a.Status != "done" {
		t.Fatalf("status %s", a.Status)
	}
	eq(t, "milk used", material(a, milk.ID).QtyConsumed, "40")
	eq(t, "salt used", material(a, salt.ID).QtyConsumed, "0.4")

	_, err := s.CloseWorkOrderWith(f.Ctx, mfg.CloseInput{WorkOrderID: a.ID, Returns: []mfg.IssueLine{{ItemID: milk.ID, Qty: d("25")}}})
	wantCode(err, "return_exceeds_unused")
	_, err = s.CloseWorkOrderWith(f.Ctx, mfg.CloseInput{WorkOrderID: a.ID, WriteOff: true, Returns: []mfg.IssueLine{{ItemID: milk.ID, Qty: d("5")}}})
	wantCode(err, "returns_with_write_off")
	_, err = s.CloseWorkOrderWith(f.Ctx, mfg.CloseInput{WorkOrderID: a.ID, Returns: []mfg.IssueLine{{ItemID: cheese.ID, Qty: d("1")}}})
	wantCode(err, "nothing_to_return")
	eq(t, "nothing posted by the refused closes", f.AccountBalance("1410"), "2002")

	a = ok(s.CloseWorkOrderWith(f.Ctx, mfg.CloseInput{WorkOrderID: a.ID, Date: testkit.Day(4), Returns: []mfg.IssueLine{{ItemID: milk.ID, Qty: d("15")}}}))
	f.AssertInvariants()
	if a.Status != "closed" {
		t.Fatalf("status after close: %s", a.Status)
	}
	eq(t, "milk back in stock (100 − 60 + 15)", f.StockQty(milk.ID), "55")
	eq(t, "milk value", f.StockValue(milk.ID), "5500")
	eq(t, "salt not returned", f.StockQty(salt.ID), "9.5")
	eq(t, "work in progress after close", f.AccountBalance("1410"), "0")
	eq(t, "production variance: 5 l of milk and 0.1 kg of salt", f.AccountBalance("5120"), "502")
	eq(t, "returned", a.WipReturned, "1500")
	eq(t, "issued, net of the return", a.WipIssued, "4510")
	eq(t, "relieved", a.WipRelieved, "4510")
	eq(t, "actual cost", a.ActualCost, "4510")
	eq(t, "variance", a.Variance, "502")
	eq(t, "variance posted", a.VariancePosted, "502")
	m := material(a, milk.ID)
	eq(t, "milk issued, net", m.QtyIssued, "45")
	eq(t, "milk returned", m.QtyReturned, "15")
	eq(t, "milk returned cost", m.CostReturned, "1500")
	eq(t, "salt returned", material(a, salt.ID).QtyReturned, "0")
	if _, err := s.CloseWorkOrder(f.Ctx, a.ID, testkit.Day(5)); apperr.Code(err) != "wrong_state" {
		t.Fatalf("closing twice: got %v", err)
	}

	// ---- Order B: close without a list returns everything unused ----
	b := newOrder("2")
	ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: b.ID, Date: testkit.Day(5), Qty: d("1"), Final: true}))
	f.AssertInvariants()
	eq(t, "work in progress of order B", f.AccountBalance("1410"), "1002")
	b = ok(s.CloseWorkOrder(f.Ctx, b.ID, testkit.Day(6)))
	f.AssertInvariants()
	eq(t, "milk after order B (55 − 20 + 10)", f.StockQty(milk.ID), "45")
	eq(t, "milk value after order B", f.StockValue(milk.ID), "4500")
	eq(t, "salt after order B (9.5 − 0.2 + 0.1)", f.StockQty(salt.ID), "9.4")
	eq(t, "salt back in lot S1", woScalar(f, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances WHERE item_id = $1 AND lot_id = $2`, salt.ID, s1), "9.4")
	eq(t, "salt value after order B", f.StockValue(salt.ID), "188")
	eq(t, "work in progress after order B", f.AccountBalance("1410"), "0")
	eq(t, "no new variance", f.AccountBalance("5120"), "502")
	eq(t, "order B returned", b.WipReturned, "1002")
	eq(t, "order B variance", b.Variance, "0")
	eq(t, "return moves of order B", woScalar(f, `SELECT count(*) FROM inventory.stock_moves WHERE source_id = $1 AND move_type = 'consume' AND qty > 0`, b.ID), "2")

	// ---- Order C: write the unused material off ----
	c := newOrder("2")
	ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: c.ID, Date: testkit.Day(7), Qty: d("1"), Final: true}))
	c = ok(s.CloseWorkOrderWith(f.Ctx, mfg.CloseInput{WorkOrderID: c.ID, Date: testkit.Day(8), WriteOff: true}))
	f.AssertInvariants()
	eq(t, "milk after order C (45 − 20)", f.StockQty(milk.ID), "25")
	eq(t, "work in progress after order C", f.AccountBalance("1410"), "0")
	eq(t, "production variance after order C", f.AccountBalance("5120"), "1504")
	eq(t, "order C returned nothing", c.WipReturned, "0")
	eq(t, "order C variance", c.VariancePosted, "1002")
}
