package mfg_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

var eq = testkit.Eq

func d(s string) dec.Decimal { return dec.S(s) }

// cur is the running test: svc sets it, ok fails it. Tests in this package do not run in parallel.
var cur testing.TB

// ok unwraps a (value, error) result and stops the test on an error.
func ok[T any](v T, err error) T {
	cur.Helper()
	if err != nil {
		cur.Fatal(err)
	}
	return v
}

func svc(f *testkit.Fixture) *mfg.Service {
	cur = f.T
	return &mfg.Service{Pool: f.Pool}
}

// stocked creates a simple item with opening stock.
func stocked(f *testkit.Fixture, name, uom, qty, value string) inventory.Item {
	it := f.Item(inventory.ItemInput{Name: name, Uom: uom})
	if qty != "" {
		f.Stock(it.ID, uuid.Nil, d(qty), dec.Zero, d(value))
	}
	return it
}

// lotWithVendor creates a lot bought from a vendor.
func lotWithVendor(f *testkit.Fixture, itemID uuid.UUID, lotNo string, vendor uuid.UUID, avg dec.Decimal) uuid.UUID {
	var lotID uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		lotID, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: f.CompanyID, ItemID: itemID, LotNo: lotNo, VendorID: vendor, AvgQty2PerQty: avg})
		return err
	})
	return lotID
}

type giftSet struct {
	set                                   inventory.Item
	necklace, earrings, ring, box, ribbon inventory.Item
}

// newGiftSet is Scenario 1 steps 1–5: the components in stock at their purchase cost and the recipe.
func newGiftSet(t *testing.T, f *testkit.Fixture) giftSet {
	t.Helper()
	g := giftSet{
		necklace: stocked(f, "Necklace", "pcs", "10", "12000"),
		earrings: stocked(f, "Earrings", "pair", "10", "4000"),
		ring:     stocked(f, "Ring", "pcs", "10", "6000"),
		box:      stocked(f, "Gift Box", "pcs", "10", "500"),
		ribbon:   stocked(f, "Ribbon", "pcs", "10", "100"),
	}
	g.set = f.Item(inventory.ItemInput{Name: "Bridal Gift Set", ItemType: "kit", SalePrice: d("3500")})
	bom := ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: g.set.ID,
		Lines: []mfg.BomLineInput{
			{ItemID: g.necklace.ID, Qty: d("1")}, {ItemID: g.earrings.ID, Qty: d("1"), Uom: "pair"}, {ItemID: g.ring.ID, Qty: d("1")},
			{ItemID: g.box.ID, Qty: d("1"), IsPacking: true}, {ItemID: g.ribbon.ID, Qty: d("1"), IsPacking: true},
		},
		Charges: []mfg.BomChargeInput{{Type: "labor", Description: "Packing labor", AmountPerUnit: d("40")}},
	}))
	if bom.Version != 1 || len(bom.Lines) != 5 || bom.Charges[0].CreditRole != "wages_payable" {
		t.Fatalf("unexpected recipe: %+v", bom)
	}
	f.AssertInvariants()
	return g
}

func (g giftSet) assemble(t *testing.T, f *testkit.Fixture, qty string) mfg.Result {
	t.Helper()
	return ok(svc(f).Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), ItemID: g.set.ID, Qty: d(qty)}))
}

// Scenario 1, steps 5–6: assemble 10 Bridal Gift Sets.
func TestScenario1AssembleGiftSets(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	card := ok(svc(f).CostingCard(f.Ctx, f.CompanyID, g.set.ID))
	eq(t, "costing card unit cost", card.UnitCost, "2300")
	eq(t, "costing card margin", card.Margin, "1200")

	res := g.assemble(t, f, "10")
	f.AssertInvariants()
	eq(t, "input cost", res.InputCost, "22600")
	eq(t, "charges", res.ChargeCost, "400")
	eq(t, "output cost", res.OutputCost, "23000")
	eq(t, "cost per set", res.Outputs[0].UnitCost, "2300")
	eq(t, "gift set stock", f.StockQty(g.set.ID), "10")
	eq(t, "gift set value", f.StockValue(g.set.ID), "23000")
	for _, c := range []inventory.Item{g.necklace, g.earrings, g.ring, g.box, g.ribbon} {
		eq(t, c.Name+" stock", f.StockQty(c.ID), "0")
		eq(t, c.Name+" value", f.StockValue(c.ID), "0")
	}
	eq(t, "wages payable", f.AccountBalance("2200"), "-400")
	eq(t, "inventory account", f.AccountBalance("1400"), "23000")

	// Not enough components: nothing is posted.
	_, err := svc(f).Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(6), ItemID: g.set.ID, Qty: d("1")})
	if apperr.Code(err) != "insufficient_stock" {
		t.Fatalf("assemble without components: got %v, want insufficient_stock", err)
	}
	eq(t, "gift set stock after failed assembly", f.StockQty(g.set.ID), "10")
	eq(t, "wages payable after failed assembly", f.AccountBalance("2200"), "-400")
	f.AssertInvariants()

	// One audit row and one outbox event for the posted assembly; none for the failed one.
	var audits, events int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit.audit_log WHERE entity = 'mfg.transformation' AND entity_id = $1 AND action = 'post'`, res.ID).Scan(&audits); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM core.outbox WHERE event_type = 'mfg.transformation.posted'`).Scan(&events)
	})
	if audits != 1 || events != 1 {
		t.Errorf("audit rows %d, outbox events %d; want 1 and 1", audits, events)
	}
}

// A partly available recipe rolls back completely.
func TestAssembleInsufficientRollsBack(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	_, err := svc(f).Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: g.set.ID, Qty: d("11")})
	if apperr.Code(err) != "insufficient_stock" {
		t.Fatalf("got %v, want insufficient_stock", err)
	}
	eq(t, "necklace stock", f.StockQty(g.necklace.ID), "10")
	eq(t, "gift set stock", f.StockQty(g.set.ID), "0")
	eq(t, "wages payable", f.AccountBalance("2200"), "0")
	f.AssertInvariants()
}

// Scenario 5: unpack 1 Bridal Gift Set; the labor share is a loss.
func TestScenario5UnpackLaborToLoss(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	g.assemble(t, f, "10")
	res := ok(svc(f).Unpack(f.Ctx, mfg.UnpackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(8), ItemID: g.set.ID, Qty: d("1")}))
	f.AssertInvariants()
	eq(t, "kit cost consumed", res.InputCost, "2300")
	eq(t, "loss", res.LossCost, "40")
	eq(t, "loss on unpack account", f.AccountBalance("5230"), "40")
	eq(t, "gift set stock", f.StockQty(g.set.ID), "9")
	eq(t, "gift set value", f.StockValue(g.set.ID), "20700")
	for name, want := range map[string][2]any{"Necklace": {g.necklace, "1200"}, "Earrings": {g.earrings, "400"}, "Ring": {g.ring, "600"}, "Gift Box": {g.box, "50"}, "Ribbon": {g.ribbon, "10"}} {
		it := want[0].(inventory.Item)
		eq(t, name+" stock", f.StockQty(it.ID), "1")
		eq(t, name+" value", f.StockValue(it.ID), want[1].(string))
	}
	eq(t, "wages payable unchanged", f.AccountBalance("2200"), "-400")
}

// Scenario 5 with the company setting unpack_labor = spread: the labor goes back into the components.
func TestScenario5UnpackLaborSpread(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{UnpackLabor: "spread"})
	g := newGiftSet(t, f)
	g.assemble(t, f, "10")
	res := ok(svc(f).Unpack(f.Ctx, mfg.UnpackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(8), ItemID: g.set.ID, Qty: d("1")}))
	f.AssertInvariants()
	eq(t, "loss", res.LossCost, "0")
	eq(t, "loss on unpack account", f.AccountBalance("5230"), "0")
	eq(t, "necklace value", f.StockValue(g.necklace.ID), "1221.2389")
	eq(t, "earrings value", f.StockValue(g.earrings.ID), "407.0796")
	eq(t, "ring value", f.StockValue(g.ring.ID), "610.6195")
	eq(t, "box value", f.StockValue(g.box.ID), "50.885")
	eq(t, "ribbon value", f.StockValue(g.ribbon.ID), "10.177")
	eq(t, "components total", res.OutputCost, "2300")
}

// A kit that was never assembled here (opening stock) is unpacked from its recipe at current costs.
func TestUnpackFallsBackToRecipe(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	a := stocked(f, "Part A", "pcs", "10", "300")
	b := stocked(f, "Part B", "pcs", "10", "600")
	kit := f.Item(inventory.ItemInput{Name: "Old Kit", ItemType: "kit"})
	f.Stock(kit.ID, uuid.Nil, d("2"), dec.Zero, d("2000"))
	ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: kit.ID,
		Lines:   []mfg.BomLineInput{{ItemID: a.ID, Qty: d("1")}, {ItemID: b.ID, Qty: d("1")}},
		Charges: []mfg.BomChargeInput{{AmountPerUnit: d("100")}}}))
	res := ok(svc(f).Unpack(f.Ctx, mfg.UnpackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: kit.ID, Qty: d("1")}))
	f.AssertInvariants()
	eq(t, "part A share", res.Outputs[0].Cost, "157.8947")
	eq(t, "part B share", res.Outputs[1].Cost, "315.7895")
	eq(t, "loss", res.LossCost, "526.3158")
	eq(t, "part A stock", f.StockQty(a.ID), "11")
	eq(t, "kit value left", f.StockValue(kit.ID), "1000")
}

type bulk struct {
	vendorA, vendorB uuid.UUID
	jewelry, beads   inventory.Item
	j1, b1           uuid.UUID
}

// newBulk is Scenario 10 step 1 without freight: 10 kg mixed jewelry for 10,000 and 20 kg beads for 30,000.
func newBulk(f *testkit.Fixture) bulk {
	s := bulk{vendorA: f.Vendor("Vendor A"), vendorB: f.Vendor("Vendor B")}
	s.jewelry = f.Item(inventory.ItemInput{Name: "Mixed Jewelry", Uom: "kg", Lots: true})
	s.beads = f.Item(inventory.ItemInput{Name: "Beads", Uom: "kg", Lots: true})
	s.j1 = lotWithVendor(f, s.jewelry.ID, "J1", s.vendorA, dec.Zero)
	s.b1 = lotWithVendor(f, s.beads.ID, "B1", s.vendorB, dec.Zero)
	f.Stock(s.jewelry.ID, s.j1, d("10"), dec.Zero, d("10000"))
	f.Stock(s.beads.ID, s.b1, d("20"), dec.Zero, d("30000"))
	f.AssertInvariants()
	return s
}

var wasteLine = mfg.OutputLine{IsWaste: true, Qty: dec.S("0.4"), Uom: "kg", ReasonCode: "WASTE"}

// Scenario 10 step 2: 10 kg → 480 pieces + 0.4 kg waste; 20.83 per piece; yield 96%.
func TestScenario10bBreakBulk(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := newBulk(f)
	piece := f.Item(inventory.ItemInput{Name: "Jewelry Piece", Lots: true})
	res := ok(svc(f).BreakBulk(f.Ctx, mfg.BreakBulkInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3),
		Input:   mfg.InputLine{ItemID: s.jewelry.ID, LotID: s.j1, Qty: d("10")},
		Outputs: []mfg.OutputLine{{ItemID: piece.ID, LotNo: "P1", Qty: d("480")}, wasteLine}}))
	f.AssertInvariants()
	eq(t, "pieces", f.StockQty(piece.ID), "480")
	eq(t, "pieces value", f.StockValue(piece.ID), "10000")
	eq(t, "cost per piece", res.Outputs[0].UnitCost.Round(4), "20.8333")
	eq(t, "waste cost", res.WasteCost, "0")
	eq(t, "yield", res.YieldPct, "96")
	eq(t, "bulk lot left", f.StockQty(s.jewelry.ID), "0")
	eq(t, "bulk value left", f.StockValue(s.jewelry.ID), "0")
	eq(t, "loss accounts untouched", f.AccountBalance("5220"), "0")

	// The trail from the pieces leads back to lot J1.
	back := ok(svc(f).TraceBackward(f.Ctx, f.CompanyID, piece.ID, res.Outputs[0].LotID))
	if len(back) != 1 || back[0].LotNo != "J1" || back[0].Kind != mfg.KindBreakBulk {
		t.Fatalf("backward trace: %+v", back)
	}
	eq(t, "trace cost", back[0].Cost, "10000")
}

func grade(f *testkit.Fixture, s bulk, method string, basisA, basisB string) (mfg.Result, inventory.Item, inventory.Item, error) {
	a := f.Item(inventory.ItemInput{Name: "Grade A Piece", Lots: true, SalePrice: d("100")})
	b := f.Item(inventory.ItemInput{Name: "Grade B Piece", Lots: true, SalePrice: d("50")})
	res, err := svc(f).BreakBulk(f.Ctx, mfg.BreakBulkInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3), AllocMethod: method,
		Input: mfg.InputLine{ItemID: s.jewelry.ID, LotID: s.j1, Qty: d("10")},
		Outputs: []mfg.OutputLine{
			{ItemID: a.ID, LotNo: "GA", Qty: d("300"), AllocBasis: d(basisA)},
			{ItemID: b.ID, LotNo: "GB", Qty: d("180"), AllocBasis: d(basisB)}, wasteLine}})
	return res, a, b, err
}

// Scenario 10 step 3: grading by sales value, and the other allocation methods.
func TestScenario10cGradingAllocation(t *testing.T) {
	cases := []struct {
		method, basisA, basisB string
		wantA, wantB           string
	}{
		{mfg.AllocSalesValue, "0", "0", "7692.3077", "2307.6923"}, // prices from the items: 100 and 50
		{mfg.AllocSalesValue, "100", "50", "7692.3077", "2307.6923"},
		{mfg.AllocWeight, "6", "3.6", "6250", "3750"}, // kg per grade
		{mfg.AllocQty, "0", "0", "6250", "3750"},      // by count: 300 and 180
		{mfg.AllocManual, "70", "30", "7000", "3000"},
	}
	for _, c := range cases {
		t.Run(c.method+"_"+c.basisA, func(t *testing.T) {
			f := testkit.NewCompany(t, testkit.Options{})
			s := newBulk(f)
			res, a, b, err := grade(f, s, c.method, c.basisA, c.basisB)
			if err != nil {
				t.Fatal(err)
			}
			f.AssertInvariants()
			eq(t, "grade A cost", f.StockValue(a.ID), c.wantA)
			eq(t, "grade B cost", f.StockValue(b.ID), c.wantB)
			eq(t, "total", res.Outputs[0].Cost.Add(res.Outputs[1].Cost), "10000")
			eq(t, "yield", res.YieldPct, "96")
			if c.method == mfg.AllocSalesValue {
				eq(t, "grade A share, 2 dp", res.Outputs[0].Cost.Round(2), "7692.31")
				eq(t, "grade B share, 2 dp", res.Outputs[1].Cost.Round(2), "2307.69")
				eq(t, "grade A per piece", res.Outputs[0].UnitCost.Round(2), "25.64")
				eq(t, "grade B per piece", res.Outputs[1].UnitCost.Round(2), "12.82")
			}
		})
	}
	t.Run("manual without percentages is rejected", func(t *testing.T) {
		f := testkit.NewCompany(t, testkit.Options{})
		s := newBulk(f)
		_, _, _, err := grade(f, s, mfg.AllocManual, "0", "0")
		if apperr.Code(err) != "alloc_basis_required" {
			t.Fatalf("got %v, want alloc_basis_required", err)
		}
		eq(t, "bulk lot untouched", f.StockQty(s.jewelry.ID), "10")
		f.AssertInvariants()
	})
}

// Scenario 10 step 4 and 6: Bead Jewelry Set = 2 Grade A + 100 g beads + box 20 + labor 10 = 231.28,
// and the Lot Cost Breakdown leads back to lots J1 and B1 and their vendors.
func TestScenario10dBeadSetAndLotCostBreakdown(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := newBulk(f)
	graded, a, b, err := grade(f, s, mfg.AllocSalesValue, "100", "50")
	if err != nil {
		t.Fatal(err)
	}
	box := stocked(f, "Box", "pcs", "10", "200")
	set := f.Item(inventory.ItemInput{Name: "Bead Jewelry Set", ItemType: "kit", SalePrice: d("400")})
	ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: set.ID,
		Lines:   []mfg.BomLineInput{{ItemID: a.ID, Qty: d("2")}, {ItemID: s.beads.ID, Qty: d("100"), Uom: "g"}, {ItemID: box.ID, Qty: d("1"), IsPacking: true}},
		Charges: []mfg.BomChargeInput{{Type: "labor", AmountPerUnit: d("10")}}}))
	card := ok(svc(f).CostingCard(f.Ctx, f.CompanyID, set.ID))
	eq(t, "costing card", card.UnitCost, "231.2821")
	eq(t, "profit per set", card.Margin, "168.7179")

	res := ok(svc(f).Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4), ItemID: set.ID, Qty: d("1")}))
	f.AssertInvariants()
	eq(t, "set cost", res.Outputs[0].Cost, "231.2821")
	eq(t, "set value", f.StockValue(set.ID), "231.2821")
	eq(t, "grade A left", f.StockQty(a.ID), "298")
	eq(t, "beads left (kg)", f.StockQty(s.beads.ID), "19.9")
	eq(t, "beads value left", f.StockValue(s.beads.ID), "29850")

	bd := ok(svc(f).LotCostBreakdown(f.Ctx, f.CompanyID, set.ID, uuid.Nil, d("1")))
	eq(t, "breakdown total", bd.TotalCost, "231.2821")
	sum := dec.Zero
	got := map[string]mfg.CostSource{}
	for _, src := range bd.Sources {
		sum = sum.Add(src.Cost)
		key := src.Kind + ":" + src.ItemName + ":" + src.LotNo
		got[key] = src
	}
	eq(t, "breakdown sources add up", sum, "231.2821")
	j := got["material:Mixed Jewelry:J1"]
	eq(t, "from lot J1", j.Cost, "51.2821")
	if j.VendorName != "Vendor A" || j.VendorID != s.vendorA {
		t.Errorf("lot J1 vendor = %q", j.VendorName)
	}
	bb := got["material:Beads:B1"]
	eq(t, "from lot B1", bb.Cost, "150")
	eq(t, "beads from B1 (kg)", bb.Qty, "0.1")
	if bb.VendorName != "Vendor B" {
		t.Errorf("lot B1 vendor = %q", bb.VendorName)
	}
	eq(t, "box", got["material:Box:"].Cost, "20")
	eq(t, "labor", got["charge:Bead Jewelry Set:"].Cost, "10")
	if len(bd.Sources) != 4 {
		t.Errorf("breakdown has %d sources, want 4: %+v", len(bd.Sources), bd.Sources)
	}

	// Recall: where did lot J1 go? Both grades, and through Grade A into the set.
	fwd := ok(svc(f).TraceForward(f.Ctx, f.CompanyID, s.jewelry.ID, s.j1))
	seen := map[string]int{}
	for _, n := range fwd {
		seen[n.ItemName] = n.Depth
	}
	if seen["Grade A Piece"] != 1 || seen["Grade B Piece"] != 1 || seen["Bead Jewelry Set"] != 2 {
		t.Errorf("forward trace: %+v", fwd)
	}
	_ = graded
	_ = b
}

// Scenario 10 step 5: mix 10 kg + 20 kg → 30 kg at 1,333.33/kg; pack into 120 packets at 348.33.
func TestScenario10eMixAndRepack(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := newBulk(f)
	mix := f.Item(inventory.ItemInput{Name: "Jewelry Mix", Uom: "kg"})
	packet := stocked(f, "Empty Packet", "pcs", "120", "1800")
	packed := f.Item(inventory.ItemInput{Name: "Mix Packet 250 g"})

	res := ok(svc(f).Mix(f.Ctx, mfg.MixInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3),
		Inputs: []mfg.InputLine{{ItemID: s.jewelry.ID, Qty: d("10")}, {ItemID: s.beads.ID, Qty: d("20000"), Uom: "g"}},
		Output: mfg.OutputLine{ItemID: mix.ID, Qty: d("30")}}))
	f.AssertInvariants()
	eq(t, "mix cost", res.OutputCost, "40000")
	eq(t, "mix cost per kg", res.Outputs[0].UnitCost.Round(4), "1333.3333")
	eq(t, "mix stock", f.StockQty(mix.ID), "30")
	eq(t, "yield", res.YieldPct, "100")

	res = ok(svc(f).Repack(f.Ctx, mfg.RepackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4),
		Inputs:  []mfg.InputLine{{ItemID: mix.ID, Qty: d("30")}, {ItemID: packet.ID, Qty: d("120")}},
		Outputs: []mfg.OutputLine{{ItemID: packed.ID, Qty: d("120")}}}))
	f.AssertInvariants()
	eq(t, "packets value", f.StockValue(packed.ID), "41800")
	eq(t, "cost per packet", res.Outputs[0].UnitCost.Round(4), "348.3333")
	eq(t, "packets", f.StockQty(packed.ID), "120")
	eq(t, "mix left", f.StockValue(mix.ID), "0")
	eq(t, "inventory account", f.AccountBalance("1400"), "41800")
}

type mixedSet struct {
	jewelry, rings, other, box, set inventory.Item
}

// newMixedSet is Scenario 11 steps 1–2: lots tracked in grams and pieces, and the Mixed Set recipe.
func newMixedSet(t *testing.T, f *testkit.Fixture) mixedSet {
	t.Helper()
	m := mixedSet{
		jewelry: f.Item(inventory.ItemInput{Name: "Jewelry", Uom: "g", SecondaryUom: "pcs", StdQty2PerQty: d("0.1"), Lots: true}),
		rings:   f.Item(inventory.ItemInput{Name: "Rings", Uom: "g", SecondaryUom: "pcs", StdQty2PerQty: d("0.2"), Lots: true}),
		other:   stocked(f, "Other Product", "g", "20000", "30000"),
		box:     stocked(f, "Set Box", "pcs", "200", "4000"),
	}
	f.Stock(m.jewelry.ID, f.Lot(m.jewelry.ID, "JW-1", d("0.1")), d("10000"), d("1000"), d("10000"))
	f.Stock(m.rings.ID, f.Lot(m.rings.ID, "RG-1", d("0.2")), d("10000"), d("2000"), d("20000"))
	m.set = f.Item(inventory.ItemInput{Name: "Mixed Set", Uom: "set", ItemType: "kit", SalePrice: d("300"), SecondaryUom: "g", StdQty2PerQty: d("100"),
		AltUoms: []inventory.AltUom{{UomCode: "kg", Factor: d("10"), SalePrice: d("3000")}}})
	ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: m.set.ID,
		Lines: []mfg.BomLineInput{
			{ItemID: m.rings.ID, Qty: d("2"), Uom: "pcs"}, {ItemID: m.jewelry.ID, Qty: d("4"), Uom: "pcs"},
			{ItemID: m.other.ID, Qty: d("50")}, {ItemID: m.box.ID, Qty: d("1"), IsPacking: true},
		},
		Charges: []mfg.BomChargeInput{{Type: "labor", AmountPerUnit: d("10")}}}))
	f.AssertInvariants()
	return m
}

// Scenario 11 step 2: costing card — 165 per set, 100 g net, 1,650 per kg, 45% margin both ways.
func TestScenario11CostingCard(t *testing.T) {
	f := testkit.StandardCompany(t)
	m := newMixedSet(t, f)
	card := ok(svc(f).CostingCard(f.Ctx, f.CompanyID, m.set.ID))
	want := []struct{ name, baseQty, cost, grams string }{
		{"Rings", "10", "20", "10"}, {"Jewelry", "40", "40", "40"}, {"Other Product", "50", "75", "50"}, {"Set Box", "1", "20", "0"},
	}
	for i, w := range want {
		l := card.Lines[i]
		if l.Name != w.name {
			t.Fatalf("line %d is %s, want %s", i, l.Name, w.name)
		}
		eq(t, w.name+" base qty", l.BaseQty, w.baseQty)
		eq(t, w.name+" cost", l.Cost, w.cost)
		eq(t, w.name+" weight", l.WeightG, w.grams)
	}
	eq(t, "material cost", card.MaterialCost, "155")
	eq(t, "charges", card.ChargeCost, "10")
	eq(t, "cost per set", card.UnitCost, "165")
	eq(t, "net weight (g)", card.NetWeightG, "100")
	eq(t, "cost per kg", card.CostPerKg, "1650")
	eq(t, "price per set", card.SalePrice, "300")
	eq(t, "margin per set", card.Margin, "135")
	eq(t, "margin % per set", card.MarginPct, "45")
	eq(t, "price per kg", card.SalePricePerKg, "3000")
	eq(t, "margin per kg", card.MarginPerKg, "1350")
	eq(t, "margin % per kg", card.MarginPctPerKg, "45")
}

// Scenario 11 step 3: assemble 200 Mixed Sets from pieces of gram-tracked lots.
func TestScenario11AssembleMixedSets(t *testing.T) {
	f := testkit.StandardCompany(t)
	m := newMixedSet(t, f)
	res := ok(svc(f).Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: m.set.ID, Qty: d("200")}))
	f.AssertInvariants()
	eq(t, "total cost", res.OutputCost, "33000")
	eq(t, "cost per set", res.Outputs[0].UnitCost, "165")
	eq(t, "sets", f.StockQty(m.set.ID), "200")
	eq(t, "sets weight (g)", f.StockQty2(m.set.ID), "20000")
	eq(t, "sets value", f.StockValue(m.set.ID), "33000")
	eq(t, "rings used (g)", res.Inputs[0].Qty, "2000")
	eq(t, "rings used (pcs)", res.Inputs[0].Qty2, "400")
	eq(t, "rings left (g)", f.StockQty(m.rings.ID), "8000")
	eq(t, "rings left (pcs)", f.StockQty2(m.rings.ID), "1600")
	eq(t, "rings value", f.StockValue(m.rings.ID), "16000")
	eq(t, "jewelry left (g)", f.StockQty(m.jewelry.ID), "2000")
	eq(t, "jewelry left (pcs)", f.StockQty2(m.jewelry.ID), "200")
	eq(t, "jewelry value", f.StockValue(m.jewelry.ID), "2000")
	eq(t, "other left (g)", f.StockQty(m.other.ID), "10000")
	eq(t, "other value", f.StockValue(m.other.ID), "15000")
	eq(t, "boxes left", f.StockQty(m.box.ID), "0")
	eq(t, "wages payable", f.AccountBalance("2200"), "-2000")
	card := ok(svc(f).CostingCard(f.Ctx, f.CompanyID, m.set.ID))
	eq(t, "stock average cost", card.CurrentAvgCost, "165")
}

// A kit made of kits: missing sub-kits are assembled first when asked.
func TestMultiLevelKit(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	soap := stocked(f, "Soap", "pcs", "10", "100")
	towel := stocked(f, "Towel", "pcs", "10", "200")
	basket := stocked(f, "Basket", "pcs", "5", "250")
	pack := f.Item(inventory.ItemInput{Name: "Gift Pack", ItemType: "kit"})
	hamper := f.Item(inventory.ItemInput{Name: "Hamper", ItemType: "kit"})
	ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: pack.ID,
		Lines: []mfg.BomLineInput{{ItemID: soap.ID, Qty: d("1")}, {ItemID: towel.ID, Qty: d("1")}}, Charges: []mfg.BomChargeInput{{AmountPerUnit: d("5")}}}))
	ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: hamper.ID,
		Lines: []mfg.BomLineInput{{ItemID: pack.ID, Qty: d("2")}, {ItemID: basket.ID, Qty: d("1")}}, Charges: []mfg.BomChargeInput{{AmountPerUnit: d("10")}}}))

	in := mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: hamper.ID, Qty: d("2")}
	if _, err := svc(f).Assemble(f.Ctx, in); apperr.Code(err) != "insufficient_stock" {
		t.Fatalf("without sub-assembly: got %v, want insufficient_stock", err)
	}
	f.AssertInvariants()
	in.AutoSubAssemble = true
	res := ok(svc(f).Assemble(f.Ctx, in))
	f.AssertInvariants()
	eq(t, "hamper cost", res.OutputCost, "260") // 4 packs × 35 + 2 baskets × 50 + labor 20
	eq(t, "cost per hamper", res.Outputs[0].UnitCost, "130")
	eq(t, "packs left", f.StockQty(pack.ID), "0")
	eq(t, "soap left", f.StockQty(soap.ID), "6")
	eq(t, "wages payable", f.AccountBalance("2200"), "-40")
	card := ok(svc(f).CostingCard(f.Ctx, f.CompanyID, hamper.ID))
	eq(t, "hamper card with no packs in stock", card.Lines[1].Cost, "50")
}

// Scenario 4 support: a virtual combo holds no stock; sales asks for its components.
func TestVirtualCombo(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	tea := stocked(f, "Tea", "pcs", "7", "350")
	biscuit := stocked(f, "Biscuit", "pcs", "20", "400")
	combo := f.Item(inventory.ItemInput{Name: "Tea + Biscuit", ItemType: "combo", SalePrice: d("120")})
	ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: combo.ID, Kind: "virtual",
		Lines: []mfg.BomLineInput{{ItemID: tea.ID, Qty: d("1")}, {ItemID: biscuit.ID, Qty: d("2")}}}))
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		comps, isCombo, err := mfg.ComboComponents(ctx, tx, combo.ID)
		if err != nil {
			return err
		}
		if !isCombo || len(comps) != 2 || comps[0].ItemID != tea.ID || comps[1].ItemID != biscuit.ID {
			t.Errorf("combo components: %+v", comps)
		}
		eq(t, "tea per combo", comps[0].Qty, "1")
		eq(t, "biscuits per combo", comps[1].Qty, "2")
		avail, err := mfg.ComboAvailable(ctx, tx, f.CompanyID, combo.ID, f.WarehouseID)
		eq(t, "combos available", avail, "7")
		if _, isCombo, _ = mfg.ComboComponents(ctx, tx, tea.ID); isCombo {
			t.Error("a plain item is not a combo")
		}
		return err
	})
	if _, err := svc(f).Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: combo.ID, Qty: d("1")}); apperr.Code(err) != "virtual_combo" {
		t.Fatalf("assembling a virtual combo: got %v", err)
	}
	card := ok(svc(f).CostingCard(f.Ctx, f.CompanyID, combo.ID))
	eq(t, "combo cost", card.UnitCost, "90")
	eq(t, "combo margin", card.Margin, "30")
}

// Waste that takes its share of the cost goes to the loss account of its reason.
func TestWasteAbsorbingCost(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	rice := stocked(f, "Rice Sack", "kg", "100", "10000")
	clean := f.Item(inventory.ItemInput{Name: "Cleaned Rice", Uom: "kg"})
	res := ok(svc(f).BreakBulk(f.Ctx, mfg.BreakBulkInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, AllocMethod: mfg.AllocWeight,
		Input: mfg.InputLine{ItemID: rice.ID, Qty: d("100")},
		Outputs: []mfg.OutputLine{{ItemID: clean.ID, Qty: d("95")},
			{IsWaste: true, WasteAbsorbsCost: true, Qty: d("5"), Uom: "kg", ReasonCode: "WASTE"}},
		Charges: []mfg.ChargeLine{{Type: "labor", Amount: d("500")}}}))
	f.AssertInvariants()
	eq(t, "good output", res.OutputCost, "9975")
	eq(t, "waste cost", res.WasteCost, "525")
	eq(t, "loss – waste account", f.AccountBalance("5220"), "525")
	eq(t, "yield", res.YieldPct, "95")
	eq(t, "cleaned rice value", f.StockValue(clean.ID), "9975")
}

// Full manufacturing: a backflush work order with a routing, partial completion and a variance.
func TestWorkOrderBackflushAndVariance(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour := stocked(f, "Flour", "kg", "100", "5000")
	bread := f.Item(inventory.ItemInput{Name: "Bread", ItemType: "kit"})
	wc := ok(s.CreateWorkCenter(f.Ctx, mfg.WorkCenterInput{CompanyID: f.CompanyID, Code: "OVEN", Name: "Oven", LaborRate: d("120"), OverheadRate: d("40")}))
	routing := ok(s.CreateRouting(f.Ctx, mfg.RoutingInput{CompanyID: f.CompanyID, ItemID: bread.ID, Code: "R-BREAD",
		Operations: []mfg.RoutingOpInput{{WorkCenterID: wc, Description: "Bake", RunMinutesPerUnit: d("30")}}}))
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: bread.ID, RoutingID: routing,
		Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2")}}}))

	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: bread.ID, Qty: d("10")}))
	if wo.Status != "planned" || !wo.Backflush || len(wo.Operations) != 1 {
		t.Fatalf("work order: %+v", wo)
	}
	eq(t, "standard cost", wo.StandardCost, "1800") // flour 1,000 + 300 min × (120 + 40)/h
	eq(t, "flour required", wo.Materials[0].QtyRequired, "20")
	eq(t, "planned minutes", wo.Operations[0].PlannedMinutes, "300")

	if _, err := s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Qty: d("1")}); apperr.Code(err) != "wrong_state" {
		t.Fatalf("completing a planned order: got %v", err)
	}
	wo = ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
	wo = ok(s.RecordOperation(f.Ctx, mfg.OperationInput{WorkOrderID: wo.ID, Seq: 10, Minutes: d("330")}))
	if wo.Status != "in_progress" {
		t.Fatalf("status %s", wo.Status)
	}

	res := ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d("4")}))
	f.AssertInvariants()
	eq(t, "first batch cost", res.OutputCost, "720") // flour 400 + labor 240 + overhead 80
	eq(t, "flour left", f.StockQty(flour.ID), "92")
	wo = ok(s.GetWorkOrder(f.Ctx, wo.ID))
	if wo.Status != "in_progress" {
		t.Fatalf("status after partial completion: %s", wo.Status)
	}
	eq(t, "done so far", wo.QtyDone, "4")

	res = ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(4), Qty: d("6")}))
	f.AssertInvariants()
	eq(t, "second batch cost", res.OutputCost, "1160") // flour 600 + the remaining 210 minutes
	wo = ok(s.GetWorkOrder(f.Ctx, wo.ID))
	if wo.Status != "done" {
		t.Fatalf("status after completion: %s", wo.Status)
	}
	eq(t, "actual cost", wo.ActualCost, "1880")
	eq(t, "variance", wo.Variance, "80")
	eq(t, "bread stock", f.StockQty(bread.ID), "10")
	eq(t, "bread value", f.StockValue(bread.ID), "1880")
	eq(t, "flour value", f.StockValue(flour.ID), "4000")
	eq(t, "wages payable", f.AccountBalance("2200"), "-660")
	eq(t, "overhead absorbed", f.AccountBalance("5120"), "-220")

	wo = ok(s.CloseWorkOrder(f.Ctx, wo.ID, testkit.Day(5)))
	if wo.Status != "closed" {
		t.Fatalf("status after close: %s", wo.Status)
	}
	if _, err := s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Qty: d("1")}); apperr.Code(err) != "wrong_state" {
		t.Fatalf("completing a closed order: got %v", err)
	}
	f.AssertInvariants()
}

// Manual issue: materials go to work in progress first; scrap and a by-product come out with the output.
func TestWorkOrderManualIssueScrapAndByProduct(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	milk := stocked(f, "Milk", "l", "100", "10000")
	cheese := f.Item(inventory.ItemInput{Name: "Cheese", Uom: "kg", ItemType: "kit", SalePrice: d("1500")})
	whey := f.Item(inventory.ItemInput{Name: "Whey", Uom: "l", SalePrice: d("10")})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: cheese.ID, Lines: []mfg.BomLineInput{{ItemID: milk.ID, Qty: d("10")}}}))
	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: cheese.ID, Qty: d("5"), ManualIssue: true}))
	eq(t, "standard cost", wo.StandardCost, "5000")
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))

	wo = ok(s.IssueMaterials(f.Ctx, mfg.IssueInput{WorkOrderID: wo.ID, Date: testkit.Day(2)}))
	f.AssertInvariants()
	eq(t, "work in progress", f.AccountBalance("1410"), "5000")
	eq(t, "milk left", f.StockQty(milk.ID), "50")
	eq(t, "issued", wo.WipIssued, "5000")
	if _, err := s.IssueMaterials(f.Ctx, mfg.IssueInput{WorkOrderID: wo.ID}); apperr.Code(err) != "nothing_to_issue" {
		t.Fatalf("issuing twice: got %v", err)
	}

	// 4 kg good, 1 kg scrapped, 20 l whey as a by-product; cost split by sales value.
	res := ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d("4"), ScrapQty: d("1"),
		AllocMethod: mfg.AllocSalesValue, ByProducts: []mfg.OutputLine{{ItemID: whey.ID, Qty: d("20")}}}))
	f.AssertInvariants()
	eq(t, "work in progress after output", f.AccountBalance("1410"), "0")
	eq(t, "cheese value", f.StockValue(cheese.ID), "4838.7097") // 5,000 × 6,000 / 6,200
	eq(t, "whey value", f.StockValue(whey.ID), "161.2903")
	eq(t, "cheese stock", f.StockQty(cheese.ID), "4")
	eq(t, "all cost on outputs", res.OutputCost, "5000")
	wo = ok(s.GetWorkOrder(f.Ctx, wo.ID))
	if wo.Status != "done" {
		t.Fatalf("status: %s", wo.Status)
	}
	eq(t, "scrap", wo.QtyScrap, "1")
	eq(t, "variance", wo.Variance, "1000") // 5,000 actual against 4,000 standard for 4 kg
}

// MRP: a shortage of a made item becomes a production suggestion and purchase suggestions for its parts.
func TestMRPSuggestions(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	ten := d("10")
	bolt := stocked(f, "Bolt", "pcs", "5", "50")
	plate := stocked(f, "Plate", "pcs", "50", "500")
	widget := f.Item(inventory.ItemInput{Name: "Widget", ItemType: "kit", ReorderLevel: &ten})
	f.Stock(widget.ID, uuid.Nil, d("4"), dec.Zero, d("400"))
	ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: widget.ID,
		Lines: []mfg.BomLineInput{{ItemID: bolt.ID, Qty: d("2")}, {ItemID: plate.ID, Qty: d("1")}}}))
	res := ok(svc(f).RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(1)}))
	if len(res.Suggestions) != 2 {
		t.Fatalf("suggestions: %+v", res.Suggestions)
	}
	p, b := res.Suggestions[0], res.Suggestions[1]
	if p.ItemID != widget.ID || p.Kind != "produce" || b.ItemID != bolt.ID || b.Kind != "purchase" {
		t.Fatalf("suggestions: %+v", res.Suggestions)
	}
	eq(t, "widgets to make", p.Qty, "6")
	eq(t, "bolts to buy", b.Qty, "7") // 12 needed, 5 in stock; plates are enough

	// An open work order for the widgets counts as incoming, and its materials as demand.
	ok(svc(f).CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: widget.ID, Qty: d("6")}))
	res = ok(svc(f).RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(1)}))
	if len(res.Suggestions) != 1 || res.Suggestions[0].ItemID != bolt.ID {
		t.Fatalf("suggestions with an open work order: %+v", res.Suggestions)
	}
	eq(t, "bolts to buy", res.Suggestions[0].Qty, "7")
	f.AssertInvariants()
}

// Subcontracting: materials stay ours while they are with the vendor; the fee is a bill.
func TestSubcontracting(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	tailor := f.Vendor("Tailor")
	fabric := stocked(f, "Fabric", "m", "10", "1000")
	shirt := f.Item(inventory.ItemInput{Name: "Shirt"})
	order := ok(s.SendSubcontract(f.Ctx, mfg.SubcontractInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2),
		VendorID: tailor, ItemID: shirt.ID, Qty: d("5"), FeePerUnit: d("50"), Materials: []mfg.InputLine{{ItemID: fabric.ID, Qty: d("10")}}}))
	f.AssertInvariants()
	eq(t, "fabric with the tailor", f.StockQtyState(fabric.ID, inventory.StateInTransit), "10")
	eq(t, "fabric available", f.StockQtyState(fabric.ID, inventory.StateAvailable), "0")
	eq(t, "fabric value unchanged", f.StockValue(fabric.ID), "1000")

	res := ok(s.ReceiveSubcontract(f.Ctx, mfg.SubcontractReceiveInput{OrderID: order.ID, Date: testkit.Day(6), Qty: d("2")}))
	f.AssertInvariants()
	eq(t, "first receipt", res.OutputCost, "500") // 4 m of fabric 400 + fee 100
	res = ok(s.ReceiveSubcontract(f.Ctx, mfg.SubcontractReceiveInput{OrderID: order.ID, Date: testkit.Day(7), Qty: d("3")}))
	f.AssertInvariants()
	eq(t, "second receipt", res.OutputCost, "750")
	eq(t, "shirts", f.StockQty(shirt.ID), "5")
	eq(t, "shirts value", f.StockValue(shirt.ID), "1250")
	eq(t, "fabric left", f.StockQty(fabric.ID), "0")
	eq(t, "we owe the tailor", f.PartyBalance(tailor, "ap"), "-250")
	eq(t, "accounts payable", f.AccountBalance("2100"), "-250")
	if _, err := s.ReceiveSubcontract(f.Ctx, mfg.SubcontractReceiveInput{OrderID: order.ID, Qty: d("1")}); apperr.Code(err) != "wrong_state" {
		t.Fatalf("receiving on a finished order: got %v", err)
	}
}

// The HTTP layer decodes, calls the service and encodes; errors come back as problem documents.
func TestHTTPAssembly(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	h := svc(f).Routes()
	call := func(method, path string, body any) (*httptest.ResponseRecorder, map[string]any) {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf).WithContext(f.Ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}
	rec, out := call(http.MethodPost, "/assemblies", map[string]any{"warehouse_id": f.WarehouseID, "item_id": g.set.ID, "qty": "10", "date": testkit.Day(5)})
	if rec.Code != http.StatusCreated || out["output_cost"] != "23000" {
		t.Fatalf("POST /assemblies: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
	rec, out = call(http.MethodPost, "/assemblies", map[string]any{"warehouse_id": f.WarehouseID, "item_id": g.set.ID, "qty": "1"})
	if rec.Code != http.StatusConflict || out["code"] != "insufficient_stock" {
		t.Fatalf("POST /assemblies without stock: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(http.MethodPost, "/unpacks", map[string]any{"warehouse_id": f.WarehouseID, "item_id": g.set.ID, "qty": "1"})
	if rec.Code != http.StatusCreated || out["loss_cost"] != "40" {
		t.Fatalf("POST /unpacks: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(http.MethodGet, "/items/"+g.set.ID.String()+"/costing-card", nil)
	if rec.Code != http.StatusOK || out["unit_cost"] != "2300" {
		t.Fatalf("GET costing card: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = call(http.MethodPost, "/assemblies", map[string]any{"item_id": g.set.ID, "qty": "1", "nonsense": true})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown field: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
}
