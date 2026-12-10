package scenarios

import (
	"testing"

	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 5 — unpack one Bridal Gift Set made in Scenario 1 step 6; the labor share is a loss.
func TestS05UnpackKit(t *testing.T) {
	w := newWorld(t, testkit.Options{UnpackLabor: "loss"})
	f := w.f
	g := w.giftSetSteps1to6()
	w.eq("gift sets before", f.StockQty(g.set.ID), "10")
	w.eq("inventory before", w.acc("1400"), "23000")

	// Step 1: Unpack 1; components load from the assembly that made it; labor booked as loss.
	res := ok(w.mfg.Unpack(f.Ctx, mfg.UnpackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4), ItemID: g.set.ID, Qty: d("1")}))
	w.check()
	w.eq("kit cost taken out", res.InputCost, "2300")
	w.eq("components back", res.OutputCost, "2260")
	w.eq("loss on unpack", res.LossCost, "40")

	w.eq("gift sets", f.StockQty(g.set.ID), "9")
	w.eq("gift set value", f.StockValue(g.set.ID), "20700")
	w.eq("Necklace", f.StockQty(g.necklace.ID), "1")
	w.eq("Necklace value", f.StockValue(g.necklace.ID), "1200")
	w.eq("Earrings", f.StockQty(g.earrings.ID), "1")
	w.eq("Earrings value", f.StockValue(g.earrings.ID), "400")
	w.eq("Ring", f.StockQty(g.ring.ID), "1")
	w.eq("Ring value", f.StockValue(g.ring.ID), "600")
	w.eq("Gift Box", f.StockQty(g.box.ID), "1")
	w.eq("Gift Box value", f.StockValue(g.box.ID), "50")
	w.eq("Ribbon", f.StockQty(g.ribbon.ID), "1")
	w.eq("Ribbon value", f.StockValue(g.ribbon.ID), "10")

	// Inventory account 22,960; loss report "Unpack labor" 40; P&L loss 40.
	w.eq("inventory account", w.acc("1400"), "22960")
	w.eq("loss on unpack account", w.acc("5230"), "40")
	w.eq("P&L", w.profitLoss().net, "-40")
	w.eq("wages payable unchanged", w.cr("2200"), "400")
}
