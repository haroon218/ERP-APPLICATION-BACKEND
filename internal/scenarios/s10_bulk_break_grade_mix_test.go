package scenarios

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/testkit"
)

// bulkShop is Scenario 10 step 1: mixed jewelry and beads bought by the kilo, stocked in grams.
type bulkShop struct {
	vendorA, vendorB uuid.UUID
	jewelry, beads   inventory.Item
	j1, b1           uuid.UUID
}

func (w *world) bulkItems() bulkShop {
	s := bulkShop{vendorA: w.vendor("Vendor A"), vendorB: w.vendor("Vendor B")}
	s.jewelry = w.item(inventory.ItemInput{Name: "Mixed Jewelry (bulk)", Uom: "g", Lots: true, CostByLot: true})
	s.beads = w.item(inventory.ItemInput{Name: "Beads", Uom: "g", Lots: true, CostByLot: true})
	return s
}

// bulkStep1 buys 10 kg mixed jewelry for 10,000 (lot J1) and 20 kg beads for 30,000 (lot B1), cash.
func (w *world) bulkStep1() bulkShop {
	w.t.Helper()
	s := w.bulkItems()
	rj := w.purchase(purchase.QuickPurchaseInput{VendorID: s.vendorA, Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: s.jewelry.ID, Qty: d("10"), Uom: "kg", LineTotal: d("10000"), LotNo: "J1"}}})
	rb := w.purchase(purchase.QuickPurchaseInput{VendorID: s.vendorB, Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: s.beads.ID, Qty: d("20"), Uom: "kg", LineTotal: d("30000"), LotNo: "B1"}}})
	s.j1, s.b1 = rj.Lines[0].LotID, rb.Lines[0].LotID
	w.eq("J1 grams", rj.Lines[0].Qty, "10000")
	w.eq("J1 cost per g", rj.Lines[0].UnitCost, "1")
	w.eq("B1 grams", rb.Lines[0].Qty, "20000")
	w.eq("B1 cost per g", rb.Lines[0].UnitCost, "1.5")
	return s
}

// balanceRule is spec step 6: what came in (purchases, freight, labor, packing) = stock value +
// cost of goods sold + losses.
func (w *world) balanceRule(costIn string) {
	w.t.Helper()
	losses := w.scalar(`SELECT coalesce(sum(l.debit - l.credit), 0) FROM acct.journal_lines l JOIN acct.accounts a ON a.id = l.account_id
		WHERE l.company_id = $1 AND a.code LIKE '52%'`, w.f.CompanyID)
	w.eq("balance rule: stock + COGS + losses", w.acc("1400").Add(w.acc("5100")).Add(losses), costIn)
}

var waste400g = mfg.OutputLine{IsWaste: true, Qty: d("400"), Uom: "g", ReasonCode: "WASTE"}

// grade is spec step 3: the 10 kg of lot J1 graded into 300 Grade A and 180 Grade B pieces plus
// 400 g waste, cost split by sales value.
func (w *world) grade(s bulkShop) (mfg.Result, inventory.Item, inventory.Item) {
	w.t.Helper()
	a := w.item(inventory.ItemInput{Name: "Jewelry Piece Grade A", Uom: "pcs", Lots: true, SalePrice: d("100")})
	b := w.item(inventory.ItemInput{Name: "Jewelry Piece Grade B", Uom: "pcs", Lots: true, SalePrice: d("50")})
	res := ok(w.mfg.BreakBulk(w.f.Ctx, mfg.BreakBulkInput{CompanyID: w.f.CompanyID, WarehouseID: w.f.WarehouseID, Date: testkit.Day(3), AllocMethod: mfg.AllocSalesValue,
		Input:   mfg.InputLine{ItemID: s.jewelry.ID, LotID: s.j1, Qty: d("10000")},
		Outputs: []mfg.OutputLine{{ItemID: a.ID, LotNo: "GA", Qty: d("300")}, {ItemID: b.ID, LotNo: "GB", Qty: d("180")}, waste400g}}))
	w.check()
	return res, a, b
}

// Scenario 10 — bulk by weight: freight, break bulk, grading, assembly from graded pieces, mixing
// and repacking. Each sub-test starts from a fresh company.
func TestS10BulkBreakGradeMix(t *testing.T) {
	t.Run("10a freight by weight", func(t *testing.T) {
		w := newWorld(t, testkit.Options{})
		s := w.bulkItems()
		carrier := w.vendor("Freight Vendor")
		res := w.purchase(purchase.QuickPurchaseInput{VendorID: s.vendorA, Date: testkit.Day(1), Payment: payCash(),
			Lines: []purchase.QuickPurchaseLine{
				{ItemID: s.jewelry.ID, Qty: d("10"), Uom: "kg", LineTotal: d("10000"), LotNo: "J1"},
				{ItemID: s.beads.ID, Qty: d("20"), Uom: "kg", LineTotal: d("30000"), LotNo: "B1"},
			},
			Charges: []purchase.ChargeInput{{ChargeType: "freight", Amount: d("3000"), AllocMethod: "weight", VendorID: carrier}}})
		w.eq("freight on jewelry", res.Lines[0].LandedCost, "1000")
		w.eq("freight on beads", res.Lines[1].LandedCost, "2000")
		_, jv := w.lot(s.jewelry.ID, res.Lines[0].LotID)
		_, bv := w.lot(s.beads.ID, res.Lines[1].LotID)
		w.eq("lot J1 value", jv, "11000")
		w.eq("lot B1 value", bv, "32000")
		w.eq("J1 cost per g", res.Lines[0].UnitCost, "1.1")
		w.eq("B1 cost per g", res.Lines[1].UnitCost, "1.6")
		w.eq("freight vendor is owed", w.f.PartyBalance(carrier, "ap").Neg(), "3000")
		w.balanceRule("43000")
	})

	t.Run("10b break bulk", func(t *testing.T) {
		w := newWorld(t, testkit.Options{})
		s := w.bulkStep1()
		piece := w.item(inventory.ItemInput{Name: "Jewelry Piece", Uom: "pcs", Lots: true, SecondaryUom: "g", StdQty2PerQty: d("20")})
		res := ok(w.mfg.BreakBulk(w.f.Ctx, mfg.BreakBulkInput{CompanyID: w.f.CompanyID, WarehouseID: w.f.WarehouseID, Date: testkit.Day(2), AllocMethod: mfg.AllocQty,
			Input:   mfg.InputLine{ItemID: s.jewelry.ID, LotID: s.j1, Qty: d("10000")},
			Outputs: []mfg.OutputLine{{ItemID: piece.ID, LotNo: "J1-P", Qty: d("480"), Qty2: d("9600")}, waste400g}}))
		w.check()
		w.eq("pieces", w.f.StockQty(piece.ID), "480")
		w.eq("pieces weight (g)", w.f.StockQty2(piece.ID), "9600")
		w.eq("pieces value", w.f.StockValue(piece.ID), "10000")
		w.eq("cost per piece", res.Outputs[0].UnitCost.Round(4), "20.8333")
		w.eq("cost per piece shown", res.Outputs[0].UnitCost.Round(2), "20.83")
		w.eq("yield %", res.YieldPct, "96")
		w.eq("waste cost", res.WasteCost, "0")
		w.eq("bulk left", w.f.StockQty(s.jewelry.ID), "0")
		if n := w.count(`SELECT count(*) FROM mfg.lot_genealogy WHERE company_id = $1 AND parent_lot_id = $2 AND child_lot_id = $3`,
			w.f.CompanyID, s.j1, res.Outputs[0].LotID); n != 1 {
			t.Errorf("lot genealogy J1 → J1-P: %d rows, want 1", n)
		}
		back := ok(w.mfg.TraceBackward(w.f.Ctx, w.f.CompanyID, piece.ID, res.Outputs[0].LotID))
		if len(back) == 0 || back[0].LotNo != "J1" {
			t.Errorf("backward trace from J1-P: %+v", back)
		}
		w.balanceRule("40000")
	})

	t.Run("10c grading by sales value", func(t *testing.T) {
		w := newWorld(t, testkit.Options{})
		s := w.bulkStep1()
		res, a, b := w.grade(s)
		w.eq("grade A cost", res.Outputs[0].Cost.Round(2), "7692.31")
		w.eq("grade B cost", res.Outputs[1].Cost.Round(2), "2307.69")
		w.eq("grade A per piece", res.Outputs[0].UnitCost.Round(2), "25.64")
		w.eq("grade B per piece", res.Outputs[1].UnitCost.Round(2), "12.82")
		w.eq("shares add up", w.f.StockValue(a.ID).Add(w.f.StockValue(b.ID)), "10000")
		var method string
		w.f.Tx(func(ctx ctxT, tx txT) error {
			return tx.QueryRow(ctx, `SELECT alloc_method FROM mfg.transformations WHERE id = $1`, res.ID).Scan(&method)
		})
		if method != "sales_value" {
			t.Errorf("stored alloc_method %q, want sales_value", method)
		}
		w.balanceRule("40000")
	})

	t.Run("10d assemble from graded pieces", func(t *testing.T) {
		w := newWorld(t, testkit.Options{})
		s := w.bulkStep1()
		_, gradeA, _ := w.grade(s)
		box := w.item(inventory.ItemInput{Name: "Gift Box", Uom: "pcs"})
		w.purchase(purchase.QuickPurchaseInput{VendorID: w.vendor("Box Vendor"), Date: testkit.Day(3), Payment: payCash(),
			Lines: []purchase.QuickPurchaseLine{{ItemID: box.ID, Qty: d("10"), UnitPrice: d("20")}}})
		set := w.item(inventory.ItemInput{Name: "Bead Jewelry Set", ItemType: "kit", Uom: "pcs", SalePrice: d("400")})
		ok(w.mfg.CreateBom(w.f.Ctx, mfg.BomInput{CompanyID: w.f.CompanyID, ItemID: set.ID,
			Lines:   []mfg.BomLineInput{{ItemID: gradeA.ID, Qty: d("2")}, {ItemID: s.beads.ID, Qty: d("100")}, {ItemID: box.ID, Qty: d("1"), IsPacking: true}},
			Charges: []mfg.BomChargeInput{{Type: "labor", AmountPerUnit: d("10")}}}))
		res := w.assemble(set.ID, "1", 4)
		w.eq("cost per set", res.Outputs[0].Cost, "231.2821")
		w.eq("cost per set shown", res.Outputs[0].Cost.Round(2), "231.28")
		w.eq("wages payable", w.cr("2200"), "10")

		// Lot Cost Breakdown for one set: checked while the set is in stock and again after it is sold
		// (doc 23 shows it after the sale).
		breakdown := func(when string) {
			bd := ok(w.mfg.LotCostBreakdown(w.f.Ctx, w.f.CompanyID, set.ID, uuid.Nil, d("1")))
			got := map[string]mfg.CostSource{}
			for _, src := range bd.Sources {
				got[src.Kind+":"+src.ItemName+":"+src.LotNo] = src
			}
			j := got["material:Mixed Jewelry (bulk):J1"]
			w.eq(when+" breakdown: lot J1", j.Cost.Round(2), "51.28")
			if j.VendorID != s.vendorA {
				t.Errorf("%s breakdown: lot J1 vendor %q, want Vendor A", when, j.VendorName)
			}
			bb := got["material:Beads:B1"]
			w.eq(when+" breakdown: lot B1", bb.Cost, "150")
			w.eq(when+" breakdown: lot B1 grams", bb.Qty, "100")
			if bb.VendorID != s.vendorB {
				t.Errorf("%s breakdown: lot B1 vendor %q, want Vendor B", when, bb.VendorName)
			}
			w.eq(when+" breakdown: gift box", got["material:Gift Box:"].Cost, "20")
			w.eq(when+" breakdown: labor", got["charge:Bead Jewelry Set:"].Cost, "10")
			w.eq(when+" breakdown total", bd.TotalCost, "231.2821")
		}
		breakdown("in stock:")

		sale := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(5), Lines: []sales.SaleLine{{ItemID: set.ID, Qty: d("1"), UnitPrice: pd("400")}}, Payments: cash("400")})
		w.eq("sale cost", sale.CostTotal, "231.2821")
		w.eq("sale profit", sale.Profit, "168.7179")
		w.eq("sale profit shown", sale.Profit.Round(2), "168.72")

		breakdown("after sale:")

		// 10,000 + 30,000 + 200 + 10 = 40,210 = stock 39,978.7179 + COGS 231.2821.
		w.eq("stock value", w.acc("1400"), "39978.7179")
		w.eq("COGS", w.acc("5100"), "231.2821")
		w.balanceRule("40210")
	})

	t.Run("10e mix and repack", func(t *testing.T) {
		w := newWorld(t, testkit.Options{})
		s := w.bulkStep1()
		packet := w.item(inventory.ItemInput{Name: "Packet", Uom: "pcs"})
		w.purchase(purchase.QuickPurchaseInput{VendorID: w.vendor("Packet Vendor"), Date: testkit.Day(1), Payment: payCash(),
			Lines: []purchase.QuickPurchaseLine{{ItemID: packet.ID, Qty: d("120"), UnitPrice: d("15")}}})
		mix := w.item(inventory.ItemInput{Name: "Jewelry Mix", Uom: "g", Lots: true})
		packed := w.item(inventory.ItemInput{Name: "Mix Packet 250 g", Uom: "pcs"})

		res := ok(w.mfg.Mix(w.f.Ctx, mfg.MixInput{CompanyID: w.f.CompanyID, WarehouseID: w.f.WarehouseID, Date: testkit.Day(2),
			Inputs: []mfg.InputLine{{ItemID: s.jewelry.ID, LotID: s.j1, Qty: d("10000")}, {ItemID: s.beads.ID, LotID: s.b1, Qty: d("20000")}},
			Output: mfg.OutputLine{ItemID: mix.ID, LotNo: "M1", Qty: d("30000")}}))
		w.check()
		w.eq("mix value", w.f.StockValue(mix.ID), "40000")
		w.eq("mix cost per g", res.Outputs[0].UnitCost.Round(4), "1.3333")
		w.eq("mix cost per kg", res.Outputs[0].UnitCost.Mul(d("1000")).Round(2), "1333.33")

		res = ok(w.mfg.Repack(w.f.Ctx, mfg.RepackInput{CompanyID: w.f.CompanyID, WarehouseID: w.f.WarehouseID, Date: testkit.Day(3),
			Inputs:  []mfg.InputLine{{ItemID: mix.ID, Qty: d("30000")}, {ItemID: packet.ID, Qty: d("120")}},
			Outputs: []mfg.OutputLine{{ItemID: packed.ID, Qty: d("120")}}}))
		w.check()
		w.eq("packets", w.f.StockQty(packed.ID), "120")
		w.eq("packets value", w.f.StockValue(packed.ID), "41800")
		w.eq("cost per packet", res.Outputs[0].UnitCost.Round(2), "348.33")
		w.eq("mix left", w.f.StockQty(mix.ID), "0")
		w.balanceRule("41800")
	})
}
