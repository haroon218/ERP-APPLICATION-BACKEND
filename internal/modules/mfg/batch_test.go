package mfg_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Co-products (ADR-0055): 100 kg milk (10,000) gives 10 kg cream (1,000 a kg) and 80 kg skimmed milk (125 a kg). With
// method share they split the cost by sales value, 10,000 : 10,000. A batch that reports no skimmed milk leaves it
// all on the cream; a co-product without a sale price is refused.
func TestBatchCoProducts(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	milk := f.Item(inventory.ItemInput{Name: "Milk", Uom: "kg"})
	f.Stock(milk.ID, uuid.Nil, d("300"), dec.Zero, d("30000"))
	cream := f.Item(inventory.ItemInput{Name: "Cream", Uom: "kg", SalePrice: d("1000")})
	skim := f.Item(inventory.ItemInput{Name: "Skimmed milk", Uom: "kg", SalePrice: d("125")})
	whey := f.Item(inventory.ItemInput{Name: "Whey", Uom: "kg"})
	formula := func(co inventory.Item) {
		t.Helper()
		ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: cream.ID, OutputQty: d("10"), ByproductMethod: mfg.ByproductShare,
			Lines: []mfg.BomLineInput{{ItemID: milk.ID, Qty: d("100")}, {ItemID: co.ID, Qty: d("80"), IsByproduct: true}}}))
	}
	batch := func(in mfg.AssembleInput) (mfg.Result, error) {
		in.CompanyID, in.WarehouseID, in.Date, in.ItemID, in.Qty = f.CompanyID, f.WarehouseID, testkit.Day(2), cream.ID, d("10")
		return s.Assemble(f.Ctx, in)
	}

	formula(skim)
	r := ok(batch(mfg.AssembleInput{}))
	f.AssertInvariants()
	if len(r.Outputs) != 2 {
		t.Fatalf("outputs = %+v", r.Outputs)
	}
	eq(t, "cream", r.Outputs[0].Cost, "5000")
	eq(t, "skimmed milk", r.Outputs[1].Cost, "5000")
	eq(t, "yield without an actual quantity", r.YieldPct, "100")

	r = ok(batch(mfg.AssembleInput{ActualQty: d("9"), Byproducts: []mfg.ByproductQty{{ItemID: skim.ID, Qty: dec.Zero}}}))
	f.AssertInvariants()
	if len(r.Outputs) != 1 {
		t.Fatalf("outputs = %+v", r.Outputs)
	}
	eq(t, "cream alone", r.Outputs[0].Cost, "10000")
	eq(t, "yield", r.YieldPct, "90")

	formula(whey)
	_, err := batch(mfg.AssembleInput{})
	wantErr(t, "co-product without a price", err, "no_sale_price")
	_, err = batch(mfg.AssembleInput{ActualQty: d("101")})
	wantErr(t, "made more than ten times the batch", err, "bad_qty")
}
