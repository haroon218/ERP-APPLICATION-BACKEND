package scenarios

import (
	"testing"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 8 — write-offs with reasons: damaged gift boxes and an expired lot of face cream.
func TestS08Losses(t *testing.T) {
	w := newWorld(t, testkit.Options{})
	f := w.f
	box := w.item(inventory.ItemInput{Name: "Gift Box", Uom: "pcs"})
	cream := w.item(inventory.ItemInput{Name: "Face Cream", Uom: "pcs", Lots: true, Expiry: true})

	// Step 1: Vendor D, 10 Gift Box @ 50 cash.
	w.purchase(purchase.QuickPurchaseInput{VendorID: w.vendor("Vendor D"), Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: box.ID, Qty: d("10"), UnitPrice: d("50")}}})
	// Step 2: Vendor F, 10 Face Cream @ 300, lot FC-01, expiry in 10 days, cash.
	expiry := testkit.Day(12)
	bill := w.purchase(purchase.QuickPurchaseInput{VendorID: w.vendor("Vendor F"), Date: testkit.Day(2), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: cream.ID, Qty: d("10"), UnitPrice: d("300"), LotNo: "FC-01", ExpiryDate: &expiry}}})
	fc01 := bill.Lines[0].LotID
	w.eq("inventory after purchases", w.acc("1400"), "3500")

	// The expiry report lists lot FC-01 before it is written off.
	listed := false
	for _, r := range ok(w.inv.ExpiryList(f.Ctx, f.CompanyID, testkit.Day(3), 30)) {
		if r.LotID == fc01 {
			listed = true
			w.eq("expiry report qty", r.Qty, "10")
			if !r.ExpiryDate.Equal(expiry) {
				t.Errorf("expiry report date %s, want day 12", r.ExpiryDate.Format("2006-01-02"))
			}
		}
	}
	if !listed {
		t.Errorf("lot FC-01 is missing from the expiry report")
	}

	// Step 3: Write-off 5 Gift Box, reason Damaged.
	wo := ok(w.inv.WriteOff(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), ReasonCode: "DAMAGED",
		Notes: "crushed in storage", Lines: []inventory.AdjustLine{{ItemID: box.ID, Qty: d("5"), Note: "crushed in storage"}}}))
	w.check()
	if wo.Status != "posted" {
		t.Fatalf("write-off status %s, want posted", wo.Status)
	}
	w.eq("damage write-off value", wo.TotalValue.Abs(), "250")

	// Step 4, day 12: Write-off 2 Face Cream lot FC-01, reason Expired.
	wo = ok(w.inv.WriteOff(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(12), ReasonCode: "EXPIRED",
		Lines: []inventory.AdjustLine{{ItemID: cream.ID, Qty: d("2"), LotID: fc01}}}))
	w.check()
	w.eq("expiry write-off value", wo.TotalValue.Abs(), "600")

	// Expected stock and the loss report: Damaged 250, Expired 600, total 850.
	w.eq("gift boxes", f.StockQty(box.ID), "5")
	w.eq("gift box value", f.StockValue(box.ID), "250")
	w.eq("face cream", f.StockQty(cream.ID), "8")
	w.eq("face cream value", f.StockValue(cream.ID), "2400")
	w.eq("loss – damage", w.acc("5200"), "250")
	w.eq("loss – expiry", w.acc("5210"), "600")
	w.eq("inventory losses", w.acc("5200").Add(w.acc("5210")), "850")
	w.eq("P&L net profit", w.profitLoss().net, "-850")
}
