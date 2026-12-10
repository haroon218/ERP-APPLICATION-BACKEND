package purchase_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

func svc(f *testkit.Fixture) *purchase.Service { return &purchase.Service{Pool: f.Pool} }

func cash() *purchase.PaymentInput { return &purchase.PaymentInput{Method: "cash"} }
func bank() *purchase.PaymentInput { return &purchase.PaymentInput{Method: "bank"} }

// buy posts a Quick Purchase and fails the test on error.
func buy(t *testing.T, f *testkit.Fixture, in purchase.QuickPurchaseInput) purchase.PurchaseResult {
	t.Helper()
	res, err := svc(f).QuickPurchase(f.Ctx, in)
	if err != nil {
		t.Fatalf("quick purchase: %v", err)
	}
	f.AssertInvariants()
	return res
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if apperr.Code(err) != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

// issue takes stock out the way a sale does (Dr COGS / Cr Inventory) and returns its cost.
func issue(t *testing.T, f *testkit.Fixture, itemID, lotID uuid.UUID, qty dec.Decimal, day int) dec.Decimal {
	t.Helper()
	var cost dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		src := ids.New()
		posted, err := inventory.Post(ctx, tx, f.CompanyID, []inventory.Move{{
			Date: testkit.Day(day), ItemID: itemID, LotID: lotID, WarehouseID: f.WarehouseID, Qty: qty.Neg(),
			MoveType: "sale", SourceType: "sales.invoice", SourceID: src,
		}})
		if err != nil {
			return err
		}
		cost = posted[0].Cost()
		_, err = acct.Post(ctx, tx, acct.Journal{
			CompanyID: f.CompanyID, Date: testkit.Day(day), SourceType: "sales.invoice", SourceID: src, Memo: "issue",
			Lines: []acct.Line{acct.Dr(acct.RoleCOGS, cost).WithItem(itemID, uuid.Nil), acct.Cr(acct.RoleInventory, cost).WithItem(itemID, uuid.Nil)},
		})
		return err
	})
	f.AssertInvariants()
	return cost
}

func lotValue(f *testkit.Fixture, itemID, lotID uuid.UUID) (qty, value dec.Decimal) {
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT qty, value FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2 AND lot_id = $3`, f.CompanyID, itemID, lotID).Scan(&qty, &value)
	})
	return
}

// ---- Scenario 0 ----

func TestS0_SimpleProductQuickPurchase(t *testing.T) {
	f := testkit.StandardCompany(t)
	x := f.Vendor("Vendor X")
	shampoo := f.Item(inventory.ItemInput{Name: "Shampoo 200ml", Barcode: "8900000000017", Uom: "pcs", CostPrice: dec.I(250), SalePrice: dec.I(320)})

	res := buy(t, f, purchase.QuickPurchaseInput{
		VendorID: x, Date: testkit.Day(2), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: shampoo.ID, Qty: dec.I(100), UnitPrice: dec.I(250)}},
	})
	testkit.Eq(t, "bill total", res.Total, "25000")
	testkit.Eq(t, "paid", res.Paid, "25000")
	testkit.Eq(t, "open", res.Open, "0")
	testkit.Eq(t, "unit cost", res.Lines[0].UnitCost, "250")
	if res.Lines[0].LotID != uuid.Nil {
		t.Errorf("a simple item must not get a lot")
	}
	testkit.Eq(t, "stock qty", f.StockQty(shampoo.ID), "100")
	testkit.Eq(t, "stock value", f.StockValue(shampoo.ID), "25000")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "75000")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "25000")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "0")
	testkit.Eq(t, "vendor balance", f.PartyBalance(x, "ap"), "0")
	testkit.Eq(t, "vendor balance in result", res.VendorBalance, "0")

	// The same purchase on credit: the vendor is owed 25,000, due in 30 days.
	res = buy(t, f, purchase.QuickPurchaseInput{
		VendorID: x, Date: testkit.Day(3),
		Lines: []purchase.QuickPurchaseLine{{ItemID: shampoo.ID, Qty: dec.I(100), UnitPrice: dec.I(250)}},
	})
	testkit.Eq(t, "open on credit", res.Open, "25000")
	if !res.DueDate.Equal(testkit.Day(33)) {
		t.Errorf("due date = %s, want %s", res.DueDate, testkit.Day(33))
	}
	testkit.Eq(t, "stock qty", f.StockQty(shampoo.ID), "200")
	testkit.Eq(t, "cash unchanged", f.AccountBalance("1100"), "75000")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-25000")

	bill, err := svc(f).GetBill(f.Ctx, res.BillID)
	if err != nil {
		t.Fatal(err)
	}
	if bill.Status != "posted" || bill.Kind != "quick" || len(bill.Lines) != 1 {
		t.Errorf("bill = %+v", bill)
	}
	testkit.Eq(t, "bill open amount", bill.Open, "25000")
}

// ---- Scenario 1, steps 1–4 ----

func TestS1_FourVendorsCashCreditBank(t *testing.T) {
	f := testkit.StandardCompany(t)
	a, b, c, d := f.Vendor("Vendor A"), f.Vendor("Vendor B"), f.Vendor("Vendor C"), f.Vendor("Vendor D")
	necklace := f.Item(inventory.ItemInput{Name: "Necklace", Uom: "pcs"})
	earrings := f.Item(inventory.ItemInput{Name: "Earrings", Uom: "pair"})
	ring := f.Item(inventory.ItemInput{Name: "Ring", Uom: "pcs"})
	box := f.Item(inventory.ItemInput{Name: "Gift Box", Uom: "pcs"})
	ribbon := f.Item(inventory.ItemInput{Name: "Ribbon", Uom: "pcs"})

	r1 := buy(t, f, purchase.QuickPurchaseInput{VendorID: a, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: necklace.ID, Qty: dec.I(10), UnitPrice: dec.I(1200)}}})
	testkit.Eq(t, "A total", r1.Total, "12000")
	r2 := buy(t, f, purchase.QuickPurchaseInput{VendorID: b, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: earrings.ID, Qty: dec.I(10), UnitPrice: dec.I(400)}}})
	testkit.Eq(t, "B total", r2.Total, "4000")
	testkit.Eq(t, "B open", r2.Open, "4000")
	if !r2.DueDate.Equal(testkit.Day(31)) {
		t.Errorf("B due date = %s, want day 31", r2.DueDate)
	}
	r3 := buy(t, f, purchase.QuickPurchaseInput{VendorID: c, Date: testkit.Day(1), Payment: bank(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: ring.ID, Qty: dec.I(10), UnitPrice: dec.I(600)}}})
	testkit.Eq(t, "C total", r3.Total, "6000")
	r4 := buy(t, f, purchase.QuickPurchaseInput{VendorID: d, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{
			{ItemID: box.ID, Qty: dec.I(10), UnitPrice: dec.I(50)},
			{ItemID: ribbon.ID, Qty: dec.I(10), UnitPrice: dec.I(10)},
		}})
	testkit.Eq(t, "D total", r4.Total, "600")

	testkit.Eq(t, "cash", f.AccountBalance("1100"), "87400")
	testkit.Eq(t, "bank", f.AccountBalance("1200"), "94000")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "22600")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-4000")
	testkit.Eq(t, "we owe B", f.PartyBalance(b, "ap"), "-4000")
	for _, v := range []uuid.UUID{a, c, d} {
		testkit.Eq(t, "paid vendor balance", f.PartyBalance(v, "ap"), "0")
	}
	testkit.Eq(t, "necklace value", f.StockValue(necklace.ID), "12000")
	testkit.Eq(t, "ribbon value", f.StockValue(ribbon.ID), "100")

	// Payables: only B, not overdue on its due date, overdue the day after.
	all, err := svc(f).Payables(f.Ctx, purchase.PayablesFilter{AsOf: testkit.Day(31)})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Items) != 1 || all.Next != nil || all.Items[0].VendorID != b || all.Items[0].Overdue || !all.Items[0].DueDate.Equal(testkit.Day(31)) {
		t.Fatalf("payables on day 31 = %+v", all)
	}
	testkit.Eq(t, "payable open", all.Items[0].Open, "4000")
	over, err := svc(f).Payables(f.Ctx, purchase.PayablesFilter{AsOf: testkit.Day(31), OverdueOnly: true})
	if err != nil || len(over.Items) != 0 {
		t.Fatalf("overdue on day 31 = %+v, %v", over, err)
	}
	over, err = svc(f).Payables(f.Ctx, purchase.PayablesFilter{AsOf: testkit.Day(36), OverdueOnly: true})
	if err != nil || len(over.Items) != 1 || over.Items[0].DaysOverdue != 5 || !over.Items[0].Overdue {
		t.Fatalf("overdue on day 36 = %+v, %v", over, err)
	}

	// Pay B in full by bank: nothing owed, the bill shows as paid.
	pay, err := svc(f).PayVendor(f.Ctx, purchase.PayVendorInput{VendorID: b, Date: testkit.Day(20), Method: "bank", Amount: dec.I(4000)})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "unallocated", pay.Unallocated, "0")
	testkit.Eq(t, "we owe B after payment", f.PartyBalance(b, "ap"), "0")
	testkit.Eq(t, "bank after paying B", f.AccountBalance("1200"), "90000")
	bill, err := svc(f).GetBill(f.Ctx, r2.BillID)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "B bill paid", bill.Paid, "4000")
	testkit.Eq(t, "B bill open", bill.Open, "0")

	led, err := svc(f).VendorLedger(f.Ctx, purchase.LedgerFilter{VendorID: b})
	if err != nil {
		t.Fatal(err)
	}
	if len(led.Rows) != 2 || led.Next != nil {
		t.Fatalf("ledger rows = %+v", led.Rows)
	}
	// Newest first: the payment, then the bill.
	testkit.Eq(t, "ledger after payment", led.Rows[0].Balance, "0")
	testkit.Eq(t, "ledger after bill", led.Rows[1].Balance, "4000")
	testkit.Eq(t, "ledger closing", led.Closing, "0")
}

// ---- Scenario 2, step 1 ----

func TestS2_BuyInBagsStockInKg(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Rice Mill")
	rice := f.Item(inventory.ItemInput{Name: "Rice", Uom: "kg", SalePrice: dec.I(260),
		AltUoms: []inventory.AltUom{{UomCode: "bag", Factor: dec.I(25), PurchaseDefault: true}}})

	// No unit given: the item's purchase unit (bag) is used.
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: rice.ID, Qty: dec.I(10), UnitPrice: dec.I(5000)}}})
	testkit.Eq(t, "total", res.Total, "50000")
	testkit.Eq(t, "base qty", res.Lines[0].Qty, "250")
	testkit.Eq(t, "cost per kg", res.Lines[0].UnitCost, "200")
	testkit.Eq(t, "stock kg", f.StockQty(rice.ID), "250")
	testkit.Eq(t, "stock value", f.StockValue(rice.ID), "50000")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "50000")

	// Buying loose by kg works on the same item.
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(2),
		Lines: []purchase.QuickPurchaseLine{{ItemID: rice.ID, Qty: dec.S("12.5"), Uom: "kg", UnitPrice: dec.I(200)}}})
	testkit.Eq(t, "loose total", res.Total, "2500")
	testkit.Eq(t, "stock kg", f.StockQty(rice.ID), "262.5")
}

// ---- Scenario 3 ----

func TestS3_TwoVendorsLotsTaggedByVendor(t *testing.T) {
	f := testkit.StandardCompany(t)
	x, y := f.Vendor("Vendor X"), f.Vendor("Vendor Y")
	item := f.Item(inventory.ItemInput{Name: "Widget", Uom: "pcs", Lots: true, SalePrice: dec.I(80)})

	r1 := buy(t, f, purchase.QuickPurchaseInput{VendorID: x, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(100), UnitPrice: dec.I(50), LotNo: "X-1"}}})
	r2 := buy(t, f, purchase.QuickPurchaseInput{VendorID: y, Date: testkit.Day(2), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(100), UnitPrice: dec.I(60)}}})
	if r1.Lines[0].LotNo != "X-1" || r2.Lines[0].LotNo == "" || r1.Lines[0].LotID == r2.Lines[0].LotID {
		t.Fatalf("lots: %+v / %+v", r1.Lines[0], r2.Lines[0])
	}
	lotVendor := func(lotID uuid.UUID) (v uuid.UUID) {
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT vendor_id FROM inventory.lots WHERE id = $1`, lotID).Scan(&v)
		})
		return
	}
	if lotVendor(r1.Lines[0].LotID) != x || lotVendor(r2.Lines[0].LotID) != y {
		t.Errorf("lots are not tagged with their vendors")
	}
	testkit.Eq(t, "stock", f.StockQty(item.ID), "200")
	testkit.Eq(t, "value", f.StockValue(item.ID), "11000")
	var avg dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		avg, err = inventory.AvgCost(ctx, tx, f.CompanyID, item, r1.Lines[0].LotID)
		return
	})
	testkit.Eq(t, "average cost", avg, "55")
	// Weighted average: 50 sold cost 2,750 → profit at 80 is 1,250.
	testkit.Eq(t, "cost of 50 (WAVG)", issue(t, f, item.ID, r1.Lines[0].LotID, dec.I(50), 3), "2750")
}

func TestS3_FIFOCompany(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{Valuation: "fifo", OpeningCash: dec.I(100000)})
	x, y := f.Vendor("Vendor X"), f.Vendor("Vendor Y")
	item := f.Item(inventory.ItemInput{Name: "Widget", Uom: "pcs"})
	buy(t, f, purchase.QuickPurchaseInput{VendorID: x, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(100), UnitPrice: dec.I(50)}}})
	buy(t, f, purchase.QuickPurchaseInput{VendorID: y, Date: testkit.Day(2), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(100), UnitPrice: dec.I(60)}}})
	// FIFO: 50 sold cost 2,500 → profit at 80 is 1,500.
	testkit.Eq(t, "cost of 50 (FIFO)", issue(t, f, item.ID, uuid.Nil, dec.I(50), 3), "2500")
	testkit.Eq(t, "value left", f.StockValue(item.ID), "8500")
}

// ---- Scenario 10, step 1 and 10a ----

func s10Items(f *testkit.Fixture) (jewelry, beads inventory.Item) {
	jewelry = f.Item(inventory.ItemInput{Name: "Mixed Jewelry (bulk)", Uom: "g", Lots: true, CostByLot: true})
	beads = f.Item(inventory.ItemInput{Name: "Beads", Uom: "g", Lots: true, CostByLot: true})
	return
}

func TestS10_BulkPurchaseByWeight(t *testing.T) {
	f := testkit.StandardCompany(t)
	a, b := f.Vendor("Vendor A"), f.Vendor("Vendor B")
	jewelry, beads := s10Items(f)

	r1 := buy(t, f, purchase.QuickPurchaseInput{VendorID: a, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: jewelry.ID, Qty: dec.I(10), Uom: "kg", LineTotal: dec.I(10000), LotNo: "J1"}}})
	r2 := buy(t, f, purchase.QuickPurchaseInput{VendorID: b, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: beads.ID, Qty: dec.I(20), Uom: "kg", LineTotal: dec.I(30000), LotNo: "B1"}}})
	testkit.Eq(t, "jewelry grams", r1.Lines[0].Qty, "10000")
	testkit.Eq(t, "jewelry cost per g", r1.Lines[0].UnitCost, "1")
	testkit.Eq(t, "jewelry price per kg", r1.Lines[0].UnitPrice, "1000")
	testkit.Eq(t, "beads grams", r2.Lines[0].Qty, "20000")
	testkit.Eq(t, "beads cost per g", r2.Lines[0].UnitCost, "1.5")
	testkit.Eq(t, "jewelry stock g", f.StockQty(jewelry.ID), "10000")
	testkit.Eq(t, "beads stock value", f.StockValue(beads.ID), "30000")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "60000")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "40000")
}

func TestS10a_FreightSpreadByWeight(t *testing.T) {
	f := testkit.StandardCompany(t)
	a, carrier := f.Vendor("Vendor A"), f.Vendor("Fast Freight")
	jewelry, beads := s10Items(f)

	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: a, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{
			{ItemID: jewelry.ID, Qty: dec.I(10), Uom: "kg", LineTotal: dec.I(10000), LotNo: "J1"},
			{ItemID: beads.ID, Qty: dec.I(20), Uom: "kg", LineTotal: dec.I(30000), LotNo: "B1"},
		},
		Charges: []purchase.ChargeInput{{ChargeType: "freight", Amount: dec.I(3000), AllocMethod: "weight", VendorID: carrier}},
	})
	testkit.Eq(t, "bill total (goods only)", res.Total, "40000")
	testkit.Eq(t, "charges", res.Charges, "3000")
	testkit.Eq(t, "jewelry freight share", res.Lines[0].LandedCost, "1000")
	testkit.Eq(t, "beads freight share", res.Lines[1].LandedCost, "2000")
	testkit.Eq(t, "jewelry cost per g", res.Lines[0].UnitCost, "1.1")
	testkit.Eq(t, "beads cost per g", res.Lines[1].UnitCost, "1.6")
	_, jv := lotValue(f, jewelry.ID, res.Lines[0].LotID)
	_, bv := lotValue(f, beads.ID, res.Lines[1].LotID)
	testkit.Eq(t, "lot J1 value", jv, "11000")
	testkit.Eq(t, "lot B1 value", bv, "32000")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "43000")
	testkit.Eq(t, "cash (goods paid)", f.AccountBalance("1100"), "60000")
	testkit.Eq(t, "vendor A balance", f.PartyBalance(a, "ap"), "0")
	testkit.Eq(t, "freight vendor is owed", f.PartyBalance(carrier, "ap"), "-3000")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-3000")
	if len(res.LandedCosts) != 1 || res.LandedCosts[0].Method != "weight" {
		t.Errorf("landed costs = %+v", res.LandedCosts)
	}
}

func TestLandedCost_AddedLater_SplitsStockAndCOGS(t *testing.T) {
	f := testkit.StandardCompany(t)
	a := f.Vendor("Vendor A")
	jewelry, beads := s10Items(f)
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: a, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{
			{ItemID: jewelry.ID, Qty: dec.I(10), Uom: "kg", LineTotal: dec.I(10000), LotNo: "J1"},
			{ItemID: beads.ID, Qty: dec.I(20), Uom: "kg", LineTotal: dec.I(30000), LotNo: "B1"},
		}})
	// 4 kg of the jewelry is sold before the freight bill arrives.
	testkit.Eq(t, "cost of 4 kg", issue(t, f, jewelry.ID, res.Lines[0].LotID, dec.I(4000), 3), "4000")

	lcs, err := svc(f).AddLandedCost(f.Ctx, purchase.LandedCostInput{BillID: res.BillID, Date: testkit.Day(5),
		Charges: []purchase.ChargeInput{{ChargeType: "freight", Amount: dec.I(3000), AllocMethod: "weight", PayMethod: "cash"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	// Jewelry share 1,000: 6 of 10 kg still in stock → 600 to stock, 400 to COGS. Beads 2,000 to stock.
	testkit.Eq(t, "stock amount", lcs[0].StockAmount, "2600")
	testkit.Eq(t, "cogs amount", lcs[0].CogsAmount, "400")
	jq, jv := lotValue(f, jewelry.ID, res.Lines[0].LotID)
	testkit.Eq(t, "J1 qty", jq, "6000")
	testkit.Eq(t, "J1 value", jv, "6600")
	_, bv := lotValue(f, beads.ID, res.Lines[1].LotID)
	testkit.Eq(t, "B1 value", bv, "32000")
	testkit.Eq(t, "COGS", f.AccountBalance("5100"), "4400")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "38600")
	testkit.Eq(t, "cash (goods 40,000 + freight 3,000 paid)", f.AccountBalance("1100"), "57000")
	testkit.Eq(t, "stock qty unchanged", f.StockQty(jewelry.ID), "6000")

	// Everything of the jewelry sold: a later charge on it is all cost of sales, none stays in an empty pool.
	issue(t, f, jewelry.ID, res.Lines[0].LotID, dec.I(6000), 6)
	lcs, err = svc(f).AddLandedCost(f.Ctx, purchase.LandedCostInput{BillID: res.BillID, Date: testkit.Day(7),
		Charges: []purchase.ChargeInput{{ChargeType: "duty", Amount: dec.I(400), AllocMethod: "value"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	// By value 10,000 : 30,000 → 100 (all COGS) and 300 (stock). Owed to vendor A.
	testkit.Eq(t, "stock amount", lcs[0].StockAmount, "300")
	testkit.Eq(t, "cogs amount", lcs[0].CogsAmount, "100")
	testkit.Eq(t, "vendor A is owed the duty", f.PartyBalance(a, "ap"), "-400")
	bill, _ := svc(f).GetBill(f.Ctx, res.BillID)
	testkit.Eq(t, "bill line landed cost", bill.Lines[0].LandedCost, "1100")
}

func TestCharges_SameVendorAndCash(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	a := f.Item(inventory.ItemInput{Name: "A", Uom: "pcs"})
	b := f.Item(inventory.ItemInput{Name: "B", Uom: "pcs"})
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{
			{ItemID: a.ID, Qty: dec.I(10), UnitPrice: dec.I(100)}, // 1,000
			{ItemID: b.ID, Qty: dec.I(30), UnitPrice: dec.I(100)}, // 3,000
		},
		Charges: []purchase.ChargeInput{
			{ChargeType: "freight", Amount: dec.I(400), AllocMethod: "value"},                  // on the vendor's bill: 100 / 300
			{ChargeType: "loading", Amount: dec.I(100), AllocMethod: "qty", PayMethod: "cash"}, // paid to a porter: 25 / 75
		}})
	testkit.Eq(t, "bill total", res.Total, "4400")
	testkit.Eq(t, "A landed", res.Lines[0].LandedCost, "125")
	testkit.Eq(t, "B landed", res.Lines[1].LandedCost, "375")
	testkit.Eq(t, "A value", f.StockValue(a.ID), "1125")
	testkit.Eq(t, "B value", f.StockValue(b.ID), "3375")
	testkit.Eq(t, "vendor is owed", f.PartyBalance(v, "ap"), "-4400")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "99900")

	_, err := svc(f).QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines:   []purchase.QuickPurchaseLine{{ItemID: a.ID, Qty: dec.I(1), UnitPrice: dec.I(100)}},
		Charges: []purchase.ChargeInput{{Amount: dec.I(10), AllocMethod: "weight"}}})
	wantCode(t, err, "no_alloc_basis")
}

// ---- Scenario 11, step 1: dual-unit capture ----

func TestS11_SampleCountOnPurchase(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Bulk Vendor")
	jewelry := f.Item(inventory.ItemInput{Name: "Jewelry", Uom: "g", SecondaryUom: "pcs", StdQty2PerQty: dec.S("0.1"), Lots: true, CountMethod: "sample"})
	rings := f.Item(inventory.ItemInput{Name: "Rings", Uom: "g", SecondaryUom: "pcs", StdQty2PerQty: dec.S("0.25"), Lots: true, CountMethod: "sample"})
	other := f.Item(inventory.ItemInput{Name: "Other Product", Uom: "g"})
	box := f.Item(inventory.ItemInput{Name: "Box", Uom: "pcs"})

	// 1a: 20 pcs weigh 200 g → 10 g per piece → 1,000 pcs.
	r := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: jewelry.ID, Qty: dec.I(10), Uom: "kg", LineTotal: dec.I(10000),
			Capture: purchase.Capture{SampleQty: dec.I(20), SampleWeight: dec.I(200)}}}})
	testkit.Eq(t, "jewelry g", r.Lines[0].Qty, "10000")
	testkit.Eq(t, "jewelry pcs", r.Lines[0].Qty2, "1000")
	testkit.Eq(t, "jewelry cost per g", r.Lines[0].UnitCost, "1")
	testkit.Eq(t, "jewelry stock pcs", f.StockQty2(jewelry.ID), "1000")

	// 1b: 20 pcs weigh 100 g (weighed in kg) → 5 g per piece → 2,000 pcs. The lot keeps its own
	// average (0.2 pcs per g), not the item standard (0.25).
	r = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: rings.ID, Qty: dec.I(10), Uom: "kg", LineTotal: dec.I(20000),
			Capture: purchase.Capture{CountMethod: "sample", SampleQty: dec.I(20), SampleWeight: dec.S("0.1"), SampleWeightUom: "kg"}}}})
	testkit.Eq(t, "rings g", r.Lines[0].Qty, "10000")
	testkit.Eq(t, "rings pcs", r.Lines[0].Qty2, "2000")
	testkit.Eq(t, "rings cost per g", r.Lines[0].UnitCost, "2")
	var avg dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		avg, err = inventory.LotAvg(ctx, tx, rings, r.Lines[0].LotID)
		return
	})
	testkit.Eq(t, "ring lot average pcs per g", avg, "0.2")

	// 1c: weight-only item and a simple item on one bill.
	r = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{
			{ItemID: other.ID, Qty: dec.I(20), Uom: "kg", LineTotal: dec.I(30000)},
			{ItemID: box.ID, Qty: dec.I(200), UnitPrice: dec.I(20)},
		}})
	testkit.Eq(t, "other cost per g", r.Lines[0].UnitCost, "1.5")
	testkit.Eq(t, "other qty2", r.Lines[0].Qty2, "0")
	testkit.Eq(t, "total", r.Total, "34000")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "36000")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "64000")
}

func TestDualUnit_OtherCountMethods(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Charms", Uom: "g", SecondaryUom: "pcs", StdQty2PerQty: dec.S("0.5"), Lots: true})
	line := func(c purchase.Capture) purchase.PurchasedLine {
		t.Helper()
		r := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
			Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(1), Uom: "kg", LineTotal: dec.I(1000), Capture: c}}})
		return r.Lines[0]
	}
	lotAvg := func(lotID uuid.UUID) (avg dec.Decimal) {
		f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
			avg, err = inventory.LotAvg(ctx, tx, item, lotID)
			return
		})
		return
	}
	// Nothing given: the item's standard (0.5 pcs per g).
	l := line(purchase.Capture{})
	testkit.Eq(t, "item standard", l.Qty2, "500")
	// Vendor's own standard.
	l = line(purchase.Capture{CountMethod: "vendor_std", StdQty2PerQty: dec.S("0.4")})
	testkit.Eq(t, "vendor standard", l.Qty2, "400")
	testkit.Eq(t, "vendor standard lot avg", lotAvg(l.LotID), "0.4")
	// Everything counted.
	l = line(purchase.Capture{Qty2: dec.I(437)})
	testkit.Eq(t, "full count", l.Qty2, "437")
	testkit.Eq(t, "full count lot avg", lotAvg(l.LotID), "0.437")
	// Weight only: pieces are not tracked on this lot.
	l = line(purchase.Capture{CountMethod: "weight_only"})
	testkit.Eq(t, "weight only", l.Qty2, "0")
	testkit.Eq(t, "pieces in stock", f.StockQty2(item.ID), "1337")
	testkit.Eq(t, "grams in stock", f.StockQty(item.ID), "4000")

	_, err := svc(f).QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(1), Uom: "kg", LineTotal: dec.I(1000), Capture: purchase.Capture{CountMethod: "sample"}}}})
	wantCode(t, err, "sample_required")
}

// ---- payments, advances, vendor credit ----

func TestPartialPaymentThenPayVendor(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Item", Uom: "pcs"})
	due := testkit.Day(15)
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), DueDate: &due,
		Payment: &purchase.PaymentInput{Method: "cash", Amount: dec.I(4000)},
		Lines:   []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(100), UnitPrice: dec.I(100)}}})
	testkit.Eq(t, "paid", res.Paid, "4000")
	testkit.Eq(t, "open", res.Open, "6000")
	testkit.Eq(t, "vendor balance", res.VendorBalance, "6000")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "96000")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-6000")
	if !res.DueDate.Equal(due) {
		t.Errorf("due date = %s", res.DueDate)
	}

	// Paying more than the bill at purchase time is refused.
	_, err := svc(f).QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Payment: &purchase.PaymentInput{Method: "cash", Amount: dec.I(101)},
		Lines:   []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(1), UnitPrice: dec.I(100)}}})
	wantCode(t, err, "over_payment")
	f.AssertInvariants()
	testkit.Eq(t, "nothing posted by the refused purchase", f.StockQty(item.ID), "100")

	// Pay 2,500 against this bill, then 5,000: 3,500 settles it and 1,500 stays as an advance.
	if _, err := svc(f).PayVendor(f.Ctx, purchase.PayVendorInput{VendorID: v, Date: testkit.Day(5), Method: "bank", Amount: dec.I(2500),
		Allocations: []acct.Allocation{{OpenItemID: res.OpenItemID, Amount: dec.I(2500)}}}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	pay, err := svc(f).PayVendor(f.Ctx, purchase.PayVendorInput{VendorID: v, Date: testkit.Day(6), Method: "bank", Amount: dec.I(5000)})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "unallocated", pay.Unallocated, "1500")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "0")
	testkit.Eq(t, "vendor advances", f.AccountBalance("1320"), "1500")
	testkit.Eq(t, "vendor holds our advance", f.PartyBalance(v, "ap"), "1500")
	bill, _ := svc(f).GetBill(f.Ctx, res.BillID)
	testkit.Eq(t, "bill paid", bill.Paid, "10000")
	testkit.Eq(t, "bill open", bill.Open, "0")
}

func TestVendorAdvanceAppliedToNextBill(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Item", Uom: "pcs"})
	if _, err := svc(f).PayVendor(f.Ctx, purchase.PayVendorInput{VendorID: v, Date: testkit.Day(1), Method: "cash", Amount: dec.I(5000)}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "vendor advances", f.AccountBalance("1320"), "5000")

	// A bill of 8,000: the advance is used first, the rest (3,000) is paid in cash.
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(2), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(80), UnitPrice: dec.I(100)}}})
	testkit.Eq(t, "advance applied", res.AdvanceApplied, "5000")
	testkit.Eq(t, "paid now", res.Paid, "3000")
	testkit.Eq(t, "open", res.Open, "0")
	testkit.Eq(t, "vendor advances", f.AccountBalance("1320"), "0")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "0")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "92000")
	testkit.Eq(t, "vendor balance", f.PartyBalance(v, "ap"), "0")

	// A larger advance than the next bill: only what is needed is used, and no payment is taken.
	if _, err := svc(f).PayVendor(f.Ctx, purchase.PayVendorInput{VendorID: v, Date: testkit.Day(3), Method: "cash", Amount: dec.I(1000)}); err != nil {
		t.Fatal(err)
	}
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(4), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(4), UnitPrice: dec.I(100)}}})
	testkit.Eq(t, "advance applied", res.AdvanceApplied, "400")
	testkit.Eq(t, "paid now", res.Paid, "0")
	testkit.Eq(t, "advance left", f.AccountBalance("1320"), "600")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "91000")
}

// ---- purchase order → GRN → bill ----

func TestOrderReceiveBill_ThreeWayMatch(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Bolt", Uom: "pcs"})
	s := svc(f)

	po, err := s.CreateOrder(f.Ctx, purchase.OrderInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.OrderLineInput{{ItemID: item.ID, Qty: dec.I(100), UnitPrice: dec.I(50)}}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "order total", po.Total, "5000")
	if po.Status != "draft" {
		t.Fatalf("status = %s", po.Status)
	}
	// A draft cannot be received.
	_, err = s.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(2)})
	wantCode(t, err, "wrong_status")

	// Optimistic lock on the draft.
	upd := purchase.OrderInput{VendorID: v, Date: testkit.Day(1), Lines: []purchase.OrderLineInput{{ItemID: item.ID, Qty: dec.I(100), UnitPrice: dec.I(50)}}, Notes: "urgent"}
	po2, err := s.UpdateOrder(f.Ctx, po.ID, po.Version, upd)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateOrder(f.Ctx, po.ID, po.Version, upd) // stale version
	wantCode(t, err, "version_conflict")

	if _, err = s.SetOrderStatus(f.Ctx, po.ID, purchase.ActionSubmit, po2.Version, ""); err != nil {
		t.Fatal(err)
	}
	_, err = s.UpdateOrder(f.Ctx, po.ID, po2.Version+1, upd)
	wantCode(t, err, "wrong_status")
	po, err = s.SetOrderStatus(f.Ctx, po.ID, purchase.ActionApprove, 0, "")
	if err != nil || po.Status != "approved" {
		t.Fatalf("approve: %v %s", err, po.Status)
	}
	f.AssertInvariants()
	testkit.Eq(t, "an order posts nothing", f.AccountBalance("1400"), "0")

	// Partial receipt: 60 of 100.
	g1, err := s.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(3),
		Lines: []purchase.ReceiveLine{{OrderLineID: po.Lines[0].ID, Qty: dec.I(60)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if g1.OrderStatus != "partially_received" {
		t.Errorf("order status = %s", g1.OrderStatus)
	}
	testkit.Eq(t, "receipt value", g1.TotalValue, "3000")
	testkit.Eq(t, "stock", f.StockQty(item.ID), "60")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "3000")
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "-3000")
	testkit.Eq(t, "AP untouched", f.AccountBalance("2100"), "0")

	// Over-receipt is refused (tolerance 0%).
	_, err = s.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(4),
		Lines: []purchase.ReceiveLine{{OrderLineID: po.Lines[0].ID, Qty: dec.I(41)}}})
	wantCode(t, err, "over_receipt")

	// No lines: receive what is outstanding (40).
	g2, err := s.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(4)})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if g2.OrderStatus != "received" {
		t.Errorf("order status = %s", g2.OrderStatus)
	}
	testkit.Eq(t, "second receipt qty", g2.Lines[0].Qty, "40")
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "-5000")
	_, err = s.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(4)})
	wantCode(t, err, "wrong_status")

	// Bill for receipt 1 at 55 instead of 50: outside tolerance, refused until accepted.
	p55 := dec.I(55)
	billIn := purchase.BillGRNInput{GRNID: g1.ID, Date: testkit.Day(5), Lines: []purchase.BillGRNLine{{GRNLineID: g1.Lines[0].ID, UnitPrice: &p55}}}
	_, err = s.BillGRN(f.Ctx, billIn)
	wantCode(t, err, "match_out_of_tolerance")
	f.AssertInvariants()
	billIn.AcceptVariance = true
	b1, err := s.BillGRN(f.Ctx, billIn)
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	// Everything is still in stock: the 300 difference raises the stock value.
	testkit.Eq(t, "bill total", b1.Total, "3300")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-3300")
	testkit.Eq(t, "GRNI left for receipt 2", f.AccountBalance("2110"), "-2000")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "5300")
	testkit.Eq(t, "stock value", f.StockValue(item.ID), "5300")
	testkit.Eq(t, "no variance account", f.AccountBalance("5110"), "0")
	_, err = s.BillGRN(f.Ctx, billIn)
	wantCode(t, err, "wrong_status") // already billed

	m, err := s.MatchBill(f.Ctx, b1.BillID)
	if err != nil {
		t.Fatal(err)
	}
	if m.Matched || len(m.Rows) != 1 || m.Rows[0].Status != "variance" {
		t.Fatalf("match = %+v", m)
	}
	testkit.Eq(t, "match ordered", m.Rows[0].OrderedQty, "100")
	testkit.Eq(t, "match received", m.Rows[0].ReceivedQty, "60")
	testkit.Eq(t, "match billed", m.Rows[0].BilledQty, "60")
	testkit.Eq(t, "match order price", m.Rows[0].OrderPrice, "50")
	testkit.Eq(t, "match bill price", m.Rows[0].BillPrice, "55")
	testkit.Eq(t, "match variance", m.Rows[0].PriceVariance, "300")
	testkit.Eq(t, "match variance pct", m.Rows[0].VariancePct, "10")

	// 80 of the 100 are sold (cost 53 each = 4,240). Then receipt 2 is billed at 52: 80 more than
	// received. Only 20 of those 40 units are still in stock → 40 to stock, 40 to price variance.
	testkit.Eq(t, "cost of 80", issue(t, f, item.ID, uuid.Nil, dec.I(80), 6), "4240")
	p52 := dec.I(52)
	b2, err := s.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: g2.ID, Date: testkit.Day(7), AcceptVariance: true, Payment: bank(),
		Lines: []purchase.BillGRNLine{{GRNLineID: g2.Lines[0].ID, UnitPrice: &p52}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "bill 2 total", b2.Total, "2080")
	testkit.Eq(t, "bill 2 paid", b2.Paid, "2080")
	testkit.Eq(t, "GRNI cleared", f.AccountBalance("2110"), "0")
	testkit.Eq(t, "price variance", f.AccountBalance("5110"), "40")
	testkit.Eq(t, "stock value", f.StockValue(item.ID), "1100") // 20 × 53 + 40
	testkit.Eq(t, "AP (bill 1 unpaid)", f.AccountBalance("2100"), "-3300")
	testkit.Eq(t, "bank", f.AccountBalance("1200"), "97920")

	got, err := s.GetOrder(f.Ctx, po.ID)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "order line received", got.Lines[0].QtyReceived, "100")
	testkit.Eq(t, "order line billed", got.Lines[0].QtyBilled, "100")
}

func TestBillAsOrdered_ToleranceAndCancel(t *testing.T) {
	f := testkit.StandardCompany(t)
	// Company tolerances: 10% over-receipt, 2% price.
	if _, err := f.Owner.Exec(context.Background(), `UPDATE core.companies SET settings = settings || '{"purchase": {"receipt_over_pct": "10", "price_tolerance_pct": "2"}}'::jsonb WHERE id = $1`, f.CompanyID); err != nil {
		t.Fatal(err)
	}
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Nut", Uom: "pcs", AltUoms: []inventory.AltUom{{UomCode: "box", Factor: dec.I(10)}}})
	s := svc(f)
	po, err := s.CreateOrder(f.Ctx, purchase.OrderInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.OrderLineInput{{ItemID: item.ID, Qty: dec.I(10), Uom: "box", UnitPrice: dec.I(30)}}}) // 100 pcs, 300
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "order base qty", po.Lines[0].Qty, "100")
	if _, err := s.SetOrderStatus(f.Ctx, po.ID, purchase.ActionApprove, 0, ""); err != nil {
		t.Fatal(err)
	}
	// 11 boxes: 10% over, allowed. 12 would not be.
	_, err = s.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(2), Lines: []purchase.ReceiveLine{{OrderLineID: po.Lines[0].ID, Qty: dec.I(12)}}})
	wantCode(t, err, "over_receipt")
	g, err := s.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(2), Lines: []purchase.ReceiveLine{{OrderLineID: po.Lines[0].ID, Qty: dec.I(11)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "received pcs", f.StockQty(item.ID), "110")
	testkit.Eq(t, "receipt value", g.TotalValue, "330")

	// Billed at 30.50 per box: 1.67% off, inside the 2% tolerance → posts without a flag.
	p := dec.S("30.5")
	b, err := s.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: g.ID, Date: testkit.Day(3), Lines: []purchase.BillGRNLine{{GRNLineID: g.Lines[0].ID, UnitPrice: &p}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "bill", b.Total, "335.5")
	testkit.Eq(t, "stock value", f.StockValue(item.ID), "335.5")
	m, _ := s.MatchBill(f.Ctx, b.BillID)
	if !m.Matched || m.Rows[0].Status != "within_tolerance" {
		t.Errorf("match = %+v", m)
	}

	// Cancel the bill: the receipt is unbilled again, the price difference leaves the stock value.
	_, err = s.CancelBill(f.Ctx, purchase.CancelInput{ID: b.BillID})
	wantCode(t, err, "reason_required")
	cb, err := s.CancelBill(f.Ctx, purchase.CancelInput{ID: b.BillID, Reason: "wrong vendor invoice"})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if cb.Status != "cancelled" || cb.CancelReason != "wrong vendor invoice" {
		t.Errorf("bill = %+v", cb)
	}
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "0")
	testkit.Eq(t, "GRNI back", f.AccountBalance("2110"), "-330")
	testkit.Eq(t, "stock value back", f.StockValue(item.ID), "330")
	testkit.Eq(t, "vendor balance", f.PartyBalance(v, "ap"), "0")
	gg, _ := s.GetGRN(f.Ctx, g.ID)
	if gg.Status != "posted" {
		t.Errorf("receipt status = %s", gg.Status)
	}
	testkit.Eq(t, "receipt unbilled", gg.Lines[0].QtyBilled, "0")

	// Billed again as ordered (no lines given), then the receipt cannot be cancelled.
	b, err = s.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: g.ID, Date: testkit.Day(4)})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "bill as ordered", b.Total, "330")
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "0")
	_, err = s.CancelGRN(f.Ctx, purchase.CancelInput{ID: g.ID, Reason: "x"})
	wantCode(t, err, "wrong_status")
}

func TestCancelGRNAndOrder(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Washer", Uom: "pcs"})
	s := svc(f)
	po, err := s.CreateOrder(f.Ctx, purchase.OrderInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.OrderLineInput{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(7)}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetOrderStatus(f.Ctx, po.ID, purchase.ActionApprove, 0, ""); err != nil {
		t.Fatal(err)
	}
	g, err := s.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(2)})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	_, err = s.SetOrderStatus(f.Ctx, po.ID, purchase.ActionCancel, 0, "not needed")
	wantCode(t, err, "wrong_status") // goods were received

	cg, err := s.CancelGRN(f.Ctx, purchase.CancelInput{ID: g.ID, Reason: "wrong goods delivered"})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if cg.Status != "cancelled" {
		t.Errorf("receipt status = %s", cg.Status)
	}
	testkit.Eq(t, "stock", f.StockQty(item.ID), "0")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "0")
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "0")
	got, _ := s.GetOrder(f.Ctx, po.ID)
	if got.Status != "approved" {
		t.Errorf("order status = %s", got.Status)
	}
	testkit.Eq(t, "order line received", got.Lines[0].QtyReceived, "0")

	_, err = s.SetOrderStatus(f.Ctx, po.ID, purchase.ActionCancel, 0, "")
	wantCode(t, err, "reason_required")
	got, err = s.SetOrderStatus(f.Ctx, po.ID, purchase.ActionCancel, 0, "not needed")
	if err != nil || got.Status != "cancelled" {
		t.Fatalf("cancel order: %v %s", err, got.Status)
	}
	_, err = s.ReceiveGoods(f.Ctx, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(3)})
	wantCode(t, err, "wrong_status")
	f.AssertInvariants()
}

// ---- returns and cancellation ----

func TestPurchaseReturn(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Lamp", Uom: "pcs"})
	s := svc(f)

	// On credit: returning 4 of 10 lowers what is owed.
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(100)}}})
	ret, err := s.ReturnPurchase(f.Ctx, purchase.ReturnInput{BillID: res.BillID, Date: testkit.Day(2), Reason: "damaged",
		Lines: []purchase.ReturnLine{{BillLineID: res.Lines[0].ID, Qty: dec.I(4)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "return total", ret.Total, "400")
	testkit.Eq(t, "return cost", ret.CostTotal, "400")
	testkit.Eq(t, "stock", f.StockQty(item.ID), "6")
	testkit.Eq(t, "stock value", f.StockValue(item.ID), "600")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-600")
	testkit.Eq(t, "vendor balance", ret.VendorBalance, "600")
	bill, _ := s.GetBill(f.Ctx, res.BillID)
	testkit.Eq(t, "bill open", bill.Open, "600")
	testkit.Eq(t, "line returned", bill.Lines[0].ReturnedQty, "4")

	_, err = s.ReturnPurchase(f.Ctx, purchase.ReturnInput{BillID: res.BillID, Date: testkit.Day(2),
		Lines: []purchase.ReturnLine{{BillLineID: res.Lines[0].ID, Qty: dec.I(7)}}})
	wantCode(t, err, "over_return")

	// Paid in cash, with freight in the cost: returning 5 of 10 gives a credit with the vendor at the
	// bill price (500); the freight that left with the goods (50) is a price variance.
	other := f.Item(inventory.ItemInput{Name: "Shade", Uom: "pcs"})
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(3), Payment: &purchase.PaymentInput{Method: "cash", Amount: dec.I(1000)},
		Lines:   []purchase.QuickPurchaseLine{{ItemID: other.ID, Qty: dec.I(10), UnitPrice: dec.I(100)}},
		Charges: []purchase.ChargeInput{{ChargeType: "freight", Amount: dec.I(100), PayMethod: "cash"}}})
	testkit.Eq(t, "unit cost with freight", res.Lines[0].UnitCost, "110")
	ret, err = s.ReturnPurchase(f.Ctx, purchase.ReturnInput{BillID: res.BillID, Date: testkit.Day(4),
		Lines: []purchase.ReturnLine{{BillLineID: res.Lines[0].ID, Qty: dec.I(5)}}})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "return total", ret.Total, "500")
	testkit.Eq(t, "return cost", ret.CostTotal, "550")
	testkit.Eq(t, "variance", ret.Variance, "50")
	testkit.Eq(t, "price variance account", f.AccountBalance("5110"), "50")
	testkit.Eq(t, "stock value", f.StockValue(other.ID), "550")
	// We owe 600 on the first bill and hold a 500 credit: net 100.
	testkit.Eq(t, "vendor balance", ret.VendorBalance, "100")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-100")
}

func TestCancelQuickPurchase(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Vase", Uom: "pcs", Lots: true})
	s := svc(f)

	// Unpaid bill: cancelling takes the stock out and clears the payable.
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(100)}}})
	bill, err := s.CancelBill(f.Ctx, purchase.CancelInput{ID: res.BillID, Reason: "entered twice"})
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if bill.Status != "cancelled" {
		t.Errorf("status = %s", bill.Status)
	}
	testkit.Eq(t, "stock", f.StockQty(item.ID), "0")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "0")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "0")
	testkit.Eq(t, "vendor balance", f.PartyBalance(v, "ap"), "0")
	_, err = s.CancelBill(f.Ctx, purchase.CancelInput{ID: res.BillID, Reason: "again"})
	wantCode(t, err, "wrong_status")
	// The bill and its entries are still there.
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM acct.journals WHERE source_type = 'purchase.vendor_bill' AND source_id = $1`, res.BillID).Scan(&n)
	})
	if n != 2 {
		t.Errorf("journals for the cancelled bill = %d, want 2 (posting and reversal)", n)
	}

	// Paid bill: the money becomes a credit with the vendor, used by the next purchase.
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(2), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(100)}}})
	if _, err := s.CancelBill(f.Ctx, purchase.CancelInput{ID: res.BillID, Reason: "goods refused"}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "vendor owes us", f.PartyBalance(v, "ap"), "1000")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "99000")
	testkit.Eq(t, "stock", f.StockQty(item.ID), "0")

	// Goods already sold: the bill cannot be cancelled.
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(3),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(100)}}})
	issue(t, f, item.ID, res.Lines[0].LotID, dec.I(3), 4)
	_, err = s.CancelBill(f.Ctx, purchase.CancelInput{ID: res.BillID, Reason: "too late"})
	wantCode(t, err, "insufficient_stock")
	f.AssertInvariants()
	testkit.Eq(t, "stock untouched", f.StockQty(item.ID), "7")
}

// ---- requisition → RFQ → quotations → order ----

func TestRequisitionRFQQuotationAward(t *testing.T) {
	f := testkit.StandardCompany(t)
	x, y := f.Vendor("Vendor X"), f.Vendor("Vendor Y")
	pen := f.Item(inventory.ItemInput{Name: "Pen", Uom: "pcs"})
	pad := f.Item(inventory.ItemInput{Name: "Pad", Uom: "pcs"})
	s := svc(f)

	req, err := s.CreateRequisition(f.Ctx, purchase.RequisitionInput{Date: testkit.Day(1),
		Lines: []purchase.RequestLine{{ItemID: pen.ID, Qty: dec.I(100)}, {ItemID: pad.ID, Qty: dec.I(50)}}})
	if err != nil {
		t.Fatal(err)
	}
	if st, err := s.SetRequisitionStatus(f.Ctx, req.ID, purchase.ActionApprove, req.Version); err != nil || st != "approved" {
		t.Fatalf("approve requisition: %v %s", err, st)
	}
	rfq, err := s.CreateRFQ(f.Ctx, purchase.RFQInput{Date: testkit.Day(2), RequisitionID: req.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(rfq.Lines) != 2 {
		t.Fatalf("rfq lines = %+v", rfq.Lines)
	}
	// X: pens 10, pads 20 → 2,000. Y: pens 9, pads 24 → 2,100.
	_, err = s.AddQuotation(f.Ctx, purchase.QuotationInput{RFQID: rfq.ID, VendorID: x, Date: testkit.Day(3), Lines: []purchase.QuotedLine{{ItemID: pen.ID, UnitPrice: dec.I(10)}}})
	wantCode(t, err, "line_not_priced")
	qx, err := s.AddQuotation(f.Ctx, purchase.QuotationInput{RFQID: rfq.ID, VendorID: x, Date: testkit.Day(3), LeadTimeDays: 7,
		Lines: []purchase.QuotedLine{{ItemID: pen.ID, UnitPrice: dec.I(10)}, {ItemID: pad.ID, UnitPrice: dec.I(20)}}})
	if err != nil {
		t.Fatal(err)
	}
	qy, err := s.AddQuotation(f.Ctx, purchase.QuotationInput{RFQID: rfq.ID, VendorID: y, Date: testkit.Day(3),
		Lines: []purchase.QuotedLine{{RFQLineID: rfq.Lines[0].ID, UnitPrice: dec.I(9)}, {RFQLineID: rfq.Lines[1].ID, UnitPrice: dec.I(24)}}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "X total", qx.Total, "2000")
	testkit.Eq(t, "Y total", qy.Total, "2100")

	cmp, err := s.CompareQuotations(f.Ctx, rfq.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cmp.LowestID != qx.ID || len(cmp.Quotations) != 2 || len(cmp.Lines) != 2 {
		t.Fatalf("comparison = %+v", cmp)
	}
	if q := cmp.Lines[0].Quotes; q[0].VendorID != y || !q[0].Lowest || q[1].Lowest {
		t.Errorf("pen quotes = %+v", q)
	}
	if q := cmp.Lines[1].Quotes; q[0].VendorID != x || !q[0].Lowest {
		t.Errorf("pad quotes = %+v", q)
	}

	po, err := s.AwardQuotation(f.Ctx, qx.ID, uuid.Nil, testkit.Day(4))
	if err != nil {
		t.Fatal(err)
	}
	if po.Status != "draft" || po.VendorID != x || len(po.Lines) != 2 {
		t.Fatalf("order = %+v", po)
	}
	testkit.Eq(t, "order total", po.Total, "2000")
	testkit.Eq(t, "pen price", po.Lines[0].UnitPrice, "10")
	cmp, _ = s.CompareQuotations(f.Ctx, rfq.ID)
	if cmp.Status != "awarded" {
		t.Errorf("rfq status = %s", cmp.Status)
	}
	_, err = s.AwardQuotation(f.Ctx, qy.ID, uuid.Nil, testkit.Day(4))
	wantCode(t, err, "wrong_status")
	f.AssertInvariants()
}

// ---- validation ----

func TestQuickPurchaseValidation(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	customer := f.Customer("Ali", dec.Zero, 0)
	item := f.Item(inventory.ItemInput{Name: "Item", Uom: "pcs"})
	milk := f.Item(inventory.ItemInput{Name: "Milk", Uom: "l", Expiry: true})
	line := []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(1), UnitPrice: dec.I(10)}}
	s := svc(f)

	_, err := s.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1)})
	wantCode(t, err, "lines_required")
	_, err = s.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: customer, Date: testkit.Day(1), Lines: line})
	wantCode(t, err, "not_a_vendor")
	_, err = s.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: ids.New(), Date: testkit.Day(1), Lines: line})
	wantCode(t, err, "not_found")
	_, err = s.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(0), UnitPrice: dec.I(10)}}})
	wantCode(t, err, "bad_qty")
	_, err = s.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(1), UnitPrice: dec.I(-1)}}})
	wantCode(t, err, "bad_price")
	_, err = s.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(1), Uom: "kg", UnitPrice: dec.I(10)}}})
	wantCode(t, err, "uom_not_convertible")
	_, err = s.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Lines: line, Payment: &purchase.PaymentInput{Method: "barter"}})
	wantCode(t, err, "bad_payment_method")
	_, err = s.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: milk.ID, Qty: dec.I(10), UnitPrice: dec.I(100)}}})
	wantCode(t, err, "expiry_required")
	f.AssertInvariants()
	testkit.Eq(t, "nothing was posted", f.AccountBalance("1400"), "0")

	exp := testkit.Day(20)
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: milk.ID, Qty: dec.I(10), UnitPrice: dec.I(100), ExpiryDate: &exp}}})
	var got string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT expiry_date::text FROM inventory.lots WHERE id = $1`, res.Lines[0].LotID).Scan(&got)
	})
	if got != "2027-01-20" {
		t.Errorf("lot expiry = %s", got)
	}
	// Every purchase is linked to its payment and can be traced.
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1), Lines: line, Payment: cash()})
	var links int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM core.document_links WHERE to_type = 'purchase.vendor_bill' AND to_id = $1 AND from_type = 'acct.payment' AND from_id = $2`,
			res.BillID, res.PaymentID).Scan(&links)
	})
	if links != 1 {
		t.Errorf("payment → bill links = %d", links)
	}
}
