package scenarios

import (
	"testing"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 11 — buy by kg with sample counts, make sets by pieces, sell per set and per kg.
func TestS11KgPiecesSets(t *testing.T) {
	w := newWorld(t, testkit.Options{})
	f := w.f
	jewelry := w.item(inventory.ItemInput{Name: "Jewelry", Uom: "g", SecondaryUom: "pcs", StdQty2PerQty: d("0.1"), Lots: true, CountMethod: "sample"})
	rings := w.item(inventory.ItemInput{Name: "Rings", Uom: "g", SecondaryUom: "pcs", StdQty2PerQty: d("0.2"), Lots: true, SalePrice: d("4")})
	other := w.item(inventory.ItemInput{Name: "Other Product", Uom: "g"})
	box := w.item(inventory.ItemInput{Name: "Box", Uom: "pcs"})
	set := w.item(inventory.ItemInput{Name: "Mixed Set", Uom: "set", ItemType: "kit", SecondaryUom: "g", StdQty2PerQty: d("100"), SalePrice: d("300"),
		AltUoms: []inventory.AltUom{{UomCode: "kg", Factor: d("10"), SalePrice: d("3000")}}})
	v := w.vendor("Bulk Vendor")

	// 1a: Jewelry 10 kg = 10,000; sample 20 pcs = 200 g → 10 g each → 1,000 pcs.
	r := w.purchase(purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: jewelry.ID, Qty: d("10"), Uom: "kg", LineTotal: d("10000"),
			Capture: purchase.Capture{SampleQty: d("20"), SampleWeight: d("200")}}}})
	w.eq("1a grams", r.Lines[0].Qty, "10000")
	w.eq("1a pieces", r.Lines[0].Qty2, "1000")
	// 1b: Rings 10 kg = 20,000; sample 20 pcs = 100 g → 5 g each → 2,000 pcs.
	r = w.purchase(purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: rings.ID, Qty: d("10"), Uom: "kg", LineTotal: d("20000"),
			Capture: purchase.Capture{CountMethod: "sample", SampleQty: d("20"), SampleWeight: d("100")}}}})
	w.eq("1b grams", r.Lines[0].Qty, "10000")
	w.eq("1b pieces", r.Lines[0].Qty2, "2000")
	// 1c: Other 20 kg = 30,000; Box 200 @ 20 = 4,000.
	r = w.purchase(purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: other.ID, Qty: d("20"), Uom: "kg", LineTotal: d("30000")}, {ItemID: box.ID, Qty: d("200"), UnitPrice: d("20")}}})
	w.eq("1c bill", r.Total, "34000")
	w.eq("inventory after purchases", w.acc("1400"), "64000")

	// 2: recipe — 2 Rings pcs, 4 Jewelry pcs, 50 g Other, 1 Box (packing, not in net weight), labor 10.
	ok(w.mfg.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: set.ID,
		Lines: []mfg.BomLineInput{
			{ItemID: rings.ID, Qty: d("2"), Uom: "pcs"}, {ItemID: jewelry.ID, Qty: d("4"), Uom: "pcs"},
			{ItemID: other.ID, Qty: d("50")}, {ItemID: box.ID, Qty: d("1"), IsPacking: true},
		},
		Charges: []mfg.BomChargeInput{{Type: "labor", AmountPerUnit: d("10")}}}))
	w.check()

	// Product Costing Card.
	card := ok(w.mfg.CostingCard(f.Ctx, f.CompanyID, set.ID))
	want := []struct{ name, grams, cost string }{{"Rings", "10", "20"}, {"Jewelry", "40", "40"}, {"Other Product", "50", "75"}, {"Box", "0", "20"}}
	if len(card.Lines) != len(want) {
		t.Fatalf("costing card lines: %+v", card.Lines)
	}
	for i, x := range want {
		if card.Lines[i].Name != x.name {
			t.Fatalf("costing card line %d is %s, want %s", i, card.Lines[i].Name, x.name)
		}
		w.eq(x.name+" grams", card.Lines[i].WeightG, x.grams)
		w.eq(x.name+" cost", card.Lines[i].Cost, x.cost)
	}
	w.eq("labor", card.ChargeCost, "10")
	w.eq("total per set", card.UnitCost, "165")
	w.eq("net weight g", card.NetWeightG, "100")
	w.eq("cost per kg", card.CostPerKg, "1650")
	w.eq("margin % per set", card.MarginPct, "45")
	w.eq("price per kg", card.SalePricePerKg, "3000")
	w.eq("margin % per kg", card.MarginPctPerKg, "45")

	// 3: assemble 200 Mixed Sets.
	asm := w.assemble(set.ID, "200", 2)
	w.eq("assembly cost", asm.OutputCost, "33000")
	w.eq("wages payable", w.cr("2200"), "2000")
	for _, x := range []struct {
		name          string
		it            inventory.Item
		qty, q2, val  string
		checkSecondry bool
	}{
		{"Rings", rings, "8000", "1600", "16000", true},
		{"Jewelry", jewelry, "2000", "200", "2000", true},
		{"Other Product", other, "10000", "0", "15000", false},
		{"Box", box, "0", "0", "0", false},
		{"Mixed Set", set, "200", "20000", "33000", true},
	} {
		w.eq(x.name+" qty", f.StockQty(x.it.ID), x.qty)
		if x.checkSecondry {
			w.eq(x.name+" secondary qty", f.StockQty2(x.it.ID), x.q2)
		}
		w.eq(x.name+" value", f.StockValue(x.it.ID), x.val)
	}

	// Sale A: 10 sets @ 300.
	a := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: set.ID, Qty: d("10"), UnitPrice: pd("300")}}, Payments: cashInFull()})
	w.eq("A revenue", a.Total, "3000")
	w.eq("A cost", a.CostTotal, "1650")
	w.eq("A profit", a.Profit, "1350")
	w.eq("A weight", a.Lines[0].Qty2, "1000")
	// Sale B: 25 sets, scale reads 2.530 kg @ 3,000 per kg.
	b := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: set.ID, Qty: d("25"), PriceBasis: "qty2", PriceUom: "kg",
		Qty2: d("2.530"), UnitPrice: pd("3000")}}, Payments: cashInFull()})
	w.eq("B revenue", b.Total, "7590")
	w.eq("B cost", b.CostTotal, "4125")
	w.eq("B profit", b.Profit, "3465")
	w.eq("B weight", b.Lines[0].Qty2, "2530")
	w.eq("weight variance expected", w.scalar(`SELECT expected_qty2 FROM inventory.weight_variances WHERE source_id = $1`, b.ID), "2500")
	w.eq("weight variance actual", w.scalar(`SELECT actual_qty2 FROM inventory.weight_variances WHERE source_id = $1`, b.ID), "2530")
	w.eq("weight variance diff", w.scalar(`SELECT diff_qty2 FROM inventory.weight_variances WHERE source_id = $1`, b.ID), "30")
	w.eq("weight variance value", w.scalar(`SELECT value FROM inventory.weight_variances WHERE source_id = $1`, b.ID), "0")
	// Sale C: Rings 1.5 kg @ 4,000.
	c := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: rings.ID, Qty: d("1.5"), Uom: "kg", UnitPrice: pd("4000")}}, Payments: cashInFull()})
	w.eq("C revenue", c.Total, "6000")
	w.eq("C cost", c.CostTotal, "3000")
	w.eq("C profit", c.Profit, "3000")
	w.eq("C grams", c.Lines[0].Qty, "1500")
	w.eq("C pieces", c.Lines[0].Qty2, "300")

	// Totals: revenue 16,590, cost 8,775, profit 7,815.
	rev, cost, profit := dec.Zero, dec.Zero, dec.Zero
	for _, p := range w.profitByProduct() {
		rev, cost, profit = rev.Add(p.Revenue), cost.Add(p.Cost), profit.Add(p.Profit)
	}
	w.eq("total revenue", rev, "16590")
	w.eq("total cost", cost, "8775")
	w.eq("total profit", profit, "7815")
	w.eq("sales account", w.cr("4100"), "16590")
	w.eq("COGS account", w.acc("5100"), "8775")

	// Final stock: Mixed Set 165 sets, 27,225, 16,470 g; Rings 6,500 g (1,300 pcs), 13,000.
	w.eq("Mixed Set", f.StockQty(set.ID), "165")
	w.eq("Mixed Set value", f.StockValue(set.ID), "27225")
	w.eq("Mixed Set weight", f.StockQty2(set.ID), "16470")
	w.eq("Rings g", f.StockQty(rings.ID), "6500")
	w.eq("Rings pcs", f.StockQty2(rings.ID), "1300")
	w.eq("Rings value", f.StockValue(rings.ID), "13000")

	// Item Story for Rings (the report is part of the reports engine; its numbers from the ledger):
	// bought 10,000 g → 2,000 g (400 pcs) into the Mixed Set assembly → 1,500 g sold → 6,500 g left.
	var used inventory.Item
	for _, in := range asm.Inputs {
		if in.ItemID == rings.ID {
			used = rings
			w.eq("story: rings used (g)", in.Qty, "2000")
			w.eq("story: rings used (pcs)", in.Qty2, "400")
		}
	}
	if used.ID != rings.ID {
		t.Errorf("story: the assembly did not use Rings: %+v", asm.Inputs)
	}
	w.check()
}
