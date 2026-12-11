package mfg_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// heldBy is what a work order holds open in inventory.stock_reservations.
func heldBy(t *testing.T, f *testkit.Fixture, woID uuid.UUID) dec.Decimal {
	t.Helper()
	var q dec.Decimal
	if err := f.Owner.QueryRow(context.Background(), `
		SELECT coalesce(sum(qty), 0) FROM inventory.stock_reservations
		WHERE tenant_id = $1 AND source_type = $2 AND source_id = $3 AND released_at IS NULL`,
		f.TenantID, mfg.WorkOrderSource, woID).Scan(&q); err != nil {
		t.Fatal(err)
	}
	return q
}

// ADR-0014: a released work order reserves the materials it still needs, up to what is free.
// 100 kg of flour; two orders each need 60 kg. The first reserves 60, the second only the 40 left.
// Issuing 20 kg to the first leaves 40 held for it; cancelling the second gives its 40 back;
// finishing the first releases the rest.
func TestWorkOrderReservesMaterialsOnRelease(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour := stocked(f, "Flour", "kg", "100", "5000")
	bread := f.Item(inventory.ItemInput{Name: "Bread", ItemType: "kit"})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: bread.ID, Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2")}}}))

	a := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: bread.ID, Qty: d("30"), ManualIssue: true}))
	b := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: bread.ID, Qty: d("30"), ManualIssue: true}))
	eq(t, "planned order holds nothing", heldBy(t, f, a.ID), "0")

	ok(s.ReleaseWorkOrder(f.Ctx, a.ID))
	eq(t, "first order holds all it needs", heldBy(t, f, a.ID), "60")
	ok(s.ReleaseWorkOrder(f.Ctx, b.ID))
	eq(t, "second order holds what is left", heldBy(t, f, b.ID), "40")

	ok(s.IssueMaterials(f.Ctx, mfg.IssueInput{WorkOrderID: a.ID, Date: testkit.Day(2), Lines: []mfg.IssueLine{{ItemID: flour.ID, Qty: d("20")}}}))
	eq(t, "first order after issuing 20", heldBy(t, f, a.ID), "40")
	eq(t, "second order unchanged", heldBy(t, f, b.ID), "40")

	ok(s.CancelWorkOrder(f.Ctx, b.ID))
	eq(t, "cancelled order holds nothing", heldBy(t, f, b.ID), "0")

	ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: a.ID, Date: testkit.Day(3), Qty: d("30"), Final: true}))
	eq(t, "finished order holds nothing", heldBy(t, f, a.ID), "0")
	f.AssertInvariants()
}
