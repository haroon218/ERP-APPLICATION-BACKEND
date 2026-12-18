package mfg_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// wantErr fails the test unless err carries the code.
func wantErr(t *testing.T, what string, err error, code string) {
	t.Helper()
	if got := apperr.Code(err); got != code {
		t.Fatalf("%s: got %v (code %q), want %s", what, err, got, code)
	}
}

// Recipe mode (ADR-0015): a menu item (a combo) with a recipe BOM deducts its ingredients when it
// is sold, scrap included.
func TestRecipeModeSaleDeductsIngredients(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour := stocked(f, "Pizza Flour", "kg", "10", "1000") // 100 per kg
	cheese := stocked(f, "Mozzarella", "kg", "5", "2000")  // 400 per kg
	pizza := f.Item(inventory.ItemInput{Name: "Pizza Margherita", ItemType: "combo", SalePrice: d("500")})
	bom := ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: pizza.ID, Kind: "recipe",
		Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("0.25")}, {ItemID: cheese.ID, Qty: d("0.1"), ScrapPct: d("10")}}}))
	if bom.Kind != "recipe" || len(bom.Lines) != 2 {
		t.Fatalf("recipe: %+v", bom)
	}

	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		comps, isCombo, err := mfg.ComboComponents(ctx, tx, pizza.ID)
		if err != nil {
			return err
		}
		if !isCombo || len(comps) != 2 {
			t.Fatalf("recipe components: %v %+v", isCombo, comps)
		}
		eq(t, "flour per pizza", comps[0].Qty, "0.25")
		eq(t, "cheese per pizza (10% scrap)", comps[1].Qty, "0.11")
		return nil
	})

	// Selling 4 pizzas takes 1 kg flour (100) and 0.44 kg cheese (176).
	ss := &sales.Service{Pool: f.Pool, Combos: sales.MfgCombos}
	res, err := ss.CreateSale(f.Ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Kind: "pos", Date: testkit.Day(2),
		Lines: []sales.SaleLine{{ItemID: pizza.ID, Qty: d("4")}}, Payments: []sales.Tender{{Method: "cash", Amount: d("2000")}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	eq(t, "revenue", res.Total, "2000")
	eq(t, "cost of the ingredients", res.CostTotal, "276")
	eq(t, "flour left", f.StockQty(flour.ID), "9")
	eq(t, "cheese left", f.StockQty(cheese.ID), "4.56")
	eq(t, "cogs", f.AccountBalance("5100"), "276")

	// A recipe on a non-stocked item that is not a combo cannot be sold through the combo path.
	svcItem := f.Item(inventory.ItemInput{Name: "Delivery", ItemType: "service"})
	_, err = s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: svcItem.ID, Kind: "recipe",
		Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("1")}}})
	wantErr(t, "recipe on a service", err, "recipe_needs_combo")

	// A recipe on a stocked item is made to stock like an assembly; it is not a combo.
	dough := f.Item(inventory.ItemInput{Name: "Dough Ball", Uom: "pcs"})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: dough.ID, Kind: "recipe", Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("0.2")}}}))
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, isCombo, err := mfg.ComboComponents(ctx, tx, dough.ID); err != nil || isCombo {
			t.Errorf("a stocked recipe item is not a combo: %v %v", isCombo, err)
		}
		return nil
	})
	r := ok(s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3), ItemID: dough.ID, Qty: d("5")}))
	f.AssertInvariants()
	eq(t, "dough cost", r.OutputCost, "100") // 1 kg flour
}

// BOM effective dates (ADR-0015): the version used is the one valid on the document date.
func TestBomEffectiveDates(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	part := stocked(f, "Bracket", "pcs", "100", "1000") // 10 each
	kit := f.Item(inventory.ItemInput{Name: "Shelf Kit", ItemType: "kit"})
	v1 := ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: kit.ID, Lines: []mfg.BomLineInput{{ItemID: part.ID, Qty: d("1")}}}))
	from := testkit.Day(10)
	v2 := ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: kit.ID, ValidFrom: &from,
		Lines: []mfg.BomLineInput{{ItemID: part.ID, Qty: d("2")}}}))
	if !v2.IsDefault || v2.ValidFrom == nil || !v2.ValidFrom.Equal(from) {
		t.Fatalf("v2: %+v", v2)
	}
	v1 = ok(s.GetBom(f.Ctx, v1.ID))
	if v1.IsDefault || v1.ValidTo == nil || !v1.ValidTo.Equal(testkit.Day(9)) {
		t.Fatalf("v1 should end the day before v2 starts: %+v", v1)
	}

	// Day 5 uses v1 (1 bracket), day 12 uses v2 (2 brackets).
	r := ok(s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), ItemID: kit.ID, Qty: d("1")}))
	eq(t, "day 5 cost", r.OutputCost, "10")
	r = ok(s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(12), ItemID: kit.ID, Qty: d("1")}))
	eq(t, "day 12 cost", r.OutputCost, "20")
	eq(t, "brackets left", f.StockQty(part.ID), "97")
	f.AssertInvariants()
	if b := ok(s.BomOn(f.Ctx, f.CompanyID, kit.ID, testkit.Day(9))); b.ID != v1.ID {
		t.Errorf("day 9: version %d, want 1", b.Version)
	}
	if b := ok(s.BomOn(f.Ctx, f.CompanyID, kit.ID, testkit.Day(10))); b.ID != v2.ID {
		t.Errorf("day 10: version %d, want 2", b.Version)
	}

	// Work orders pick the version of their date too.
	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(6), ItemID: kit.ID, Qty: d("3")}))
	if wo.BomID != v1.ID {
		t.Errorf("work order on day 6 uses version of %v, want v1", wo.BomID)
	}
	eq(t, "day 6 requirement", wo.Materials[0].QtyRequired, "3")
	wo = ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(15), ItemID: kit.ID, Qty: d("3")}))
	if wo.BomID != v2.ID {
		t.Errorf("work order on day 15 uses version of %v, want v2", wo.BomID)
	}
	eq(t, "day 15 requirement", wo.Materials[0].QtyRequired, "6")

	// A recipe that only starts later has nothing valid before it starts.
	later := f.Item(inventory.ItemInput{Name: "New Kit", ItemType: "kit"})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: later.ID, ValidFrom: &from, Lines: []mfg.BomLineInput{{ItemID: part.ID, Qty: d("1")}}}))
	_, err := s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3), ItemID: later.ID, Qty: d("1")})
	wantErr(t, "before the recipe starts", err, "no_recipe_on_date")
	to := testkit.Day(5)
	_, err = s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: later.ID, ValidFrom: &from, ValidTo: &to, Lines: []mfg.BomLineInput{{ItemID: part.ID, Qty: d("1")}}})
	wantErr(t, "ends before it starts", err, "bad_validity")
	f.AssertInvariants()
}

// Component substitutes (ADR-0015): used only when the primary is short, at their own cost.
func TestBomSubstitutes(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	butter := stocked(f, "Butter", "kg", "2", "1000")   // 500 per kg
	marg := stocked(f, "Margarine", "kg", "10", "2000") // 200 per kg
	cake := f.Item(inventory.ItemInput{Name: "Cake", ItemType: "kit"})
	_, err := s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: cake.ID,
		Lines: []mfg.BomLineInput{{ItemID: butter.ID, Qty: d("1"), SubstituteOfLine: 1}}})
	wantErr(t, "a line that substitutes itself", err, "bad_substitute")
	bom := ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: cake.ID,
		Lines: []mfg.BomLineInput{{ItemID: butter.ID, Qty: d("1")}, {ItemID: marg.ID, Qty: d("1.2"), SubstituteOfLine: 1}}}))
	if len(bom.Lines) != 1 || len(bom.Substitutes) != 1 || bom.Substitutes[0].SubstituteOf != bom.Lines[0].ID {
		t.Fatalf("recipe: lines %+v substitutes %+v", bom.Lines, bom.Substitutes)
	}

	// Enough butter for 1 cake: no substitute.
	r := ok(s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: cake.ID, Qty: d("1")}))
	eq(t, "one cake", r.OutputCost, "500")
	if len(r.Inputs) != 1 {
		t.Errorf("inputs %+v", r.Inputs)
	}
	// 5 cakes with 1 kg butter left: butter 1 kg (500) + margarine for the other 4/5: 1.2 × 5 × 0.8 = 4.8 kg (960).
	r = ok(s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3), ItemID: cake.ID, Qty: d("5")}))
	f.AssertInvariants()
	if len(r.Inputs) != 2 || r.Inputs[0].ItemID != butter.ID || r.Inputs[1].ItemID != marg.ID {
		t.Fatalf("inputs %+v", r.Inputs)
	}
	eq(t, "butter used", r.Inputs[0].Qty, "1")
	eq(t, "margarine used", r.Inputs[1].Qty, "4.8")
	eq(t, "margarine at its own cost", r.Inputs[1].Cost, "960")
	eq(t, "five cakes", r.OutputCost, "1460")
	eq(t, "butter left", f.StockQty(butter.ID), "0")
	eq(t, "margarine left", f.StockQty(marg.ID), "5.2")

	// 5 more cakes need 6 kg margarine; 5.2 kg cover 13/15 of the butter, the rest falls on butter,
	// which has none: the shortage is reported and nothing is posted.
	_, err = s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4), ItemID: cake.ID, Qty: d("5")})
	wantErr(t, "substitute short too", err, "insufficient_stock")
	eq(t, "margarine untouched", f.StockQty(marg.ID), "5.2")

	// A backflushed work order substitutes the same way: 2 cakes take 2.4 kg margarine.
	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), ItemID: cake.ID, Qty: d("2")}))
	if len(wo.Materials) != 1 {
		t.Fatalf("a substitute is not planned: %+v", wo.Materials)
	}
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
	res := ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(5), Qty: d("2")}))
	f.AssertInvariants()
	eq(t, "work order output", res.OutputCost, "480")
	eq(t, "margarine after the work order", f.StockQty(marg.ID), "2.8")
	wo = ok(s.GetWorkOrder(f.Ctx, wo.ID))
	if len(wo.Materials) != 2 || wo.Materials[1].ItemID != marg.ID {
		t.Fatalf("materials %+v", wo.Materials)
	}
	eq(t, "butter requirement counts as issued", wo.Materials[0].QtyIssued, "2")
	eq(t, "margarine issued", wo.Materials[1].QtyIssued, "2.4")
	eq(t, "margarine was not required", wo.Materials[1].QtyRequired, "0")
}

// Disassembly recipes (ADR-0015): one goat into meat and liver (main) and skin and bones
// (by-products), with the three by-product methods.
func TestDisassemblyByproductMethods(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	goat := f.Item(inventory.ItemInput{Name: "Goat", Uom: "pcs"})
	f.Stock(goat.ID, uuid.Nil, d("3"), dec.Zero, d("30000")) // 10,000 each
	meat := f.Item(inventory.ItemInput{Name: "Mutton", Uom: "kg", SalePrice: d("1140")})
	liver := f.Item(inventory.ItemInput{Name: "Liver", Uom: "kg", SalePrice: d("600")})
	skin := f.Item(inventory.ItemInput{Name: "Goat Skin", Uom: "pcs", SalePrice: d("800")})
	bones := f.Item(inventory.ItemInput{Name: "Bones", Uom: "kg", SalePrice: d("50")})
	lines := func() []mfg.BomLineInput {
		return []mfg.BomLineInput{
			{ItemID: meat.ID, Qty: d("10")}, {ItemID: liver.ID, Qty: d("1")},
			{ItemID: skin.ID, Qty: d("1"), IsByproduct: true, ByproductValue: d("300")},
			{ItemID: bones.ID, Qty: d("3"), IsByproduct: true, ByproductValue: d("0")},
		}
	}
	labor := []mfg.BomChargeInput{{Type: "labor", Description: "Butcher", AmountPerUnit: d("500")}}

	_, err := s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: goat.ID, Kind: "disassembly", ByproductMethod: mfg.ByproductShare, Lines: lines()})
	wantErr(t, "co-products on a disassembly", err, "bad_byproduct_method")
	_, err = s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: goat.ID, Kind: "disassembly", ByproductMethod: "fifo", Lines: lines()})
	wantErr(t, "unknown method", err, "bad_byproduct_method")

	cut := func(method string) mfg.Result {
		t.Helper()
		ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: goat.ID, Kind: "disassembly", ByproductMethod: method, Lines: lines(), Charges: labor}))
		r := ok(s.Disassemble(f.Ctx, mfg.DisassembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: goat.ID, Qty: d("1")}))
		f.AssertInvariants()
		if r.Kind != mfg.KindDisassemble || len(r.Outputs) != 4 {
			t.Fatalf("%s: %+v", method, r)
		}
		eq(t, method+" total", r.OutputCost, "10500") // goat 10,000 + labor 500
		return r
	}

	// Net realisable value: skin 800, bones 3 × 50 = 150; meat and liver share 9,550 by sales value
	// (11,400 : 600).
	r := cut(mfg.ByproductNRV)
	eq(t, "nrv meat", r.Outputs[0].Cost, "9072.5")
	eq(t, "nrv liver", r.Outputs[1].Cost, "477.5")
	eq(t, "nrv skin", r.Outputs[2].Cost, "800")
	eq(t, "nrv bones", r.Outputs[3].Cost, "150")

	// Manual (fixed value per unit): skin 300, bones 0; the main outputs share 10,200.
	r = cut(mfg.ByproductManual)
	eq(t, "manual meat", r.Outputs[0].Cost, "9690")
	eq(t, "manual liver", r.Outputs[1].Cost, "510")
	eq(t, "manual skin", r.Outputs[2].Cost, "300")
	eq(t, "manual bones", r.Outputs[3].Cost, "0")

	// None: the by-products come in at zero; the main outputs take everything.
	r = cut(mfg.ByproductNone)
	eq(t, "none meat", r.Outputs[0].Cost, "9975")
	eq(t, "none liver", r.Outputs[1].Cost, "525")
	eq(t, "none skin", r.Outputs[2].Cost, "0")

	eq(t, "goats left", f.StockQty(goat.ID), "0")
	eq(t, "mutton", f.StockQty(meat.ID), "30")
	eq(t, "skins", f.StockQty(skin.ID), "3")
	eq(t, "skin value", f.StockValue(skin.ID), "1100")
	eq(t, "wages payable", f.AccountBalance("2200"), "-1500")

	// A disassembly recipe does not assemble: the goat has no making recipe.
	_, err = s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3), ItemID: goat.ID, Qty: d("1")})
	wantErr(t, "assembling a disassembled item", err, "no_recipe")
}

// QC on production output: a recipe that needs QC receives work-order output into stock state
// "qc"; inspection moves it to available or damaged.
func TestWorkOrderOutputQC(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour := stocked(f, "Flour", "kg", "100", "5000") // 50 per kg
	bread := f.Item(inventory.ItemInput{Name: "Bread", ItemType: "kit"})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: bread.ID, QCRequired: true, Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2")}}}))

	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), ItemID: bread.ID, Qty: d("4")}))
	if !wo.QCRequired {
		t.Fatal("the work order should take qc_required from the recipe")
	}
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
	_, err := s.InspectOutput(f.Ctx, mfg.InspectInput{WorkOrderID: wo.ID, AcceptQty: d("1")})
	wantErr(t, "nothing made yet", err, "over_inspection")
	res := ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(3), Qty: d("4")}))
	f.AssertInvariants()
	eq(t, "output cost", res.OutputCost, "400")
	eq(t, "bread in qc", f.StockQtyState(bread.ID, inventory.StateQC), "4")
	eq(t, "bread available", f.StockQtyState(bread.ID, inventory.StateAvailable), "0")
	eq(t, "bread value", f.StockValue(bread.ID), "400")
	wo = ok(s.GetWorkOrder(f.Ctx, wo.ID))
	eq(t, "pending inspection", wo.QtyQCPending, "4")

	_, err = s.InspectOutput(f.Ctx, mfg.InspectInput{WorkOrderID: wo.ID, AcceptQty: d("4"), RejectQty: d("1")})
	wantErr(t, "more than is waiting", err, "over_inspection")
	wo = ok(s.InspectOutput(f.Ctx, mfg.InspectInput{WorkOrderID: wo.ID, Date: testkit.Day(4), AcceptQty: d("3"), RejectQty: d("1")}))
	f.AssertInvariants()
	eq(t, "pending after inspection", wo.QtyQCPending, "0")
	eq(t, "accepted", wo.QtyQCAccepted, "3")
	eq(t, "rejected", wo.QtyQCRejected, "1")
	eq(t, "bread available after", f.StockQtyState(bread.ID, inventory.StateAvailable), "3")
	eq(t, "bread damaged", f.StockQtyState(bread.ID, inventory.StateDamaged), "1")
	eq(t, "bread in qc after", f.StockQtyState(bread.ID, inventory.StateQC), "0")
	eq(t, "value unchanged", f.StockValue(bread.ID), "400")

	// The order can skip QC; its output is available at once.
	no := false
	wo2 := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), ItemID: bread.ID, Qty: d("1"), QCRequired: &no}))
	ok(s.ReleaseWorkOrder(f.Ctx, wo2.ID))
	ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo2.ID, Date: testkit.Day(5), Qty: d("1")}))
	f.AssertInvariants()
	eq(t, "bread available with qc off", f.StockQtyState(bread.ID, inventory.StateAvailable), "4")
	_, err = s.InspectOutput(f.Ctx, mfg.InspectInput{WorkOrderID: wo2.ID, AcceptQty: d("1")})
	wantErr(t, "inspecting an order without qc", err, "qc_not_required")
}
