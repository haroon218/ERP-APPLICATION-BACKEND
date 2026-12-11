package reports

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

var eq = testkit.Eq

func d(s string) dec.Decimal { return dec.S(s) }

func pd(s string) *dec.Decimal { v := dec.S(s); return &v }

// must returns v or panics: Go cannot pass a (value, error) call next to a *testing.T argument,
// and the panic still fails the test with the error and its stack.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// month is a small owner month seeded through the real services (Scenario 1 and 9 in miniature).
type month struct {
	f                                          *testkit.Fixture
	necklace, earrings, ring, box, ribbon, set inventory.Item
	shampoo, lamp                              inventory.Item
	vA, vB, vC, vD, vX                         uuid.UUID
	ali                                        uuid.UUID
	giftSale                                   sales.SaleResult
}

func buy(t *testing.T, f *testkit.Fixture, vendor uuid.UUID, day int, pay *purchase.PaymentInput, lines ...purchase.QuickPurchaseLine) {
	t.Helper()
	if _, err := (&purchase.Service{Pool: f.Pool}).QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{CompanyID: f.CompanyID, VendorID: vendor,
		WarehouseID: f.WarehouseID, Date: testkit.Day(day), Lines: lines, Payment: pay}); err != nil {
		t.Fatalf("quick purchase: %v", err)
	}
}

func line(item uuid.UUID, qty, price string) purchase.QuickPurchaseLine {
	return purchase.QuickPurchaseLine{ItemID: item, Qty: d(qty), UnitPrice: d(price)}
}

func sell(t *testing.T, f *testkit.Fixture, in sales.SaleInput) sales.SaleResult {
	t.Helper()
	in.CompanyID, in.WarehouseID = f.CompanyID, f.WarehouseID
	res, err := (&sales.Service{Pool: f.Pool}).CreateSale(f.Ctx, in)
	if err != nil {
		t.Fatalf("sale: %v", err)
	}
	return res
}

func cash(amount string) []sales.Tender { return []sales.Tender{{Method: "cash", Amount: d(amount)}} }

// seedMonth: January 2027.
//
//	Day 2  buy necklace 10×1,200 (A, cash), earrings 10×400 (B, credit), ring 10×600 (C, bank),
//	       box 10×50 + ribbon 10×10 (D, cash), shampoo 100×250 (X, bank), old lamp 1×600 (A, cash)
//	Day 5  assemble 10 gift sets at 2,300 (components 2,260 + labor 40)
//	Day 8  Ali buys 6 gift sets × 3,500 = 21,000, pays 10,000 (20 days credit, due day 28)
//	Day 10 old lamp sold for 500 cash (loss 100)
//	Day 12 POS: 30 shampoo × 320 = 9,600 cash
//	Day 18 Ali pays 5,000 cash
//	Day 20 rent 2,000 cash, utilities 500 bank
//	Day 25 Ali returns 1 gift set (3,500)
func seedMonth(t *testing.T) *month {
	t.Helper()
	f := testkit.StandardCompany(t)
	m := &month{f: f}
	item := func(name string, in inventory.ItemInput) inventory.Item {
		in.Name = name
		if in.Uom == "" {
			in.Uom = "pcs"
		}
		return f.Item(in)
	}
	m.necklace, m.earrings, m.ring = item("Necklace", inventory.ItemInput{}), item("Earrings", inventory.ItemInput{}), item("Ring", inventory.ItemInput{})
	m.box, m.ribbon = item("Gift Box", inventory.ItemInput{}), item("Ribbon", inventory.ItemInput{})
	m.set = item("Bridal Gift Set", inventory.ItemInput{ItemType: "kit", SalePrice: d("3500")})
	m.shampoo = item("Shampoo 200ml", inventory.ItemInput{SalePrice: d("320"), ReorderLevel: pd("80")})
	m.lamp = item("Old Lamp", inventory.ItemInput{SalePrice: d("700")})
	m.vA, m.vB, m.vC, m.vD, m.vX = f.Vendor("Vendor A"), f.Vendor("Vendor B"), f.Vendor("Vendor C"), f.Vendor("Vendor D"), f.Vendor("Vendor X")
	m.ali = f.Customer("Ali", d("50000"), 20)
	cashPay, bankPay := &purchase.PaymentInput{Method: "cash"}, &purchase.PaymentInput{Method: "bank"}

	buy(t, f, m.vA, 2, cashPay, line(m.necklace.ID, "10", "1200"))
	buy(t, f, m.vB, 2, nil, line(m.earrings.ID, "10", "400"))
	buy(t, f, m.vC, 2, bankPay, line(m.ring.ID, "10", "600"))
	buy(t, f, m.vD, 2, cashPay, line(m.box.ID, "10", "50"), line(m.ribbon.ID, "10", "10"))
	buy(t, f, m.vX, 2, bankPay, line(m.shampoo.ID, "100", "250"))
	buy(t, f, m.vA, 2, cashPay, line(m.lamp.ID, "1", "600"))

	mf := &mfg.Service{Pool: f.Pool}
	must(mf.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: m.set.ID,
		Lines: []mfg.BomLineInput{{ItemID: m.necklace.ID, Qty: d("1")}, {ItemID: m.earrings.ID, Qty: d("1")}, {ItemID: m.ring.ID, Qty: d("1")},
			{ItemID: m.box.ID, Qty: d("1"), IsPacking: true}, {ItemID: m.ribbon.ID, Qty: d("1"), IsPacking: true}},
		Charges: []mfg.BomChargeInput{{Type: "labor", Description: "Packing labor", AmountPerUnit: d("40")}}}))
	must(mf.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), ItemID: m.set.ID, Qty: d("10")}))

	price := d("3500")
	m.giftSale = sell(t, f, sales.SaleInput{Kind: "quick", Date: testkit.Day(8), CustomerID: m.ali,
		Lines: []sales.SaleLine{{ItemID: m.set.ID, Qty: d("6"), UnitPrice: &price}}, Payments: cash("10000")})
	lampPrice := d("500")
	sell(t, f, sales.SaleInput{Kind: "quick", Date: testkit.Day(10), Lines: []sales.SaleLine{{ItemID: m.lamp.ID, Qty: d("1"), UnitPrice: &lampPrice}}, Payments: cash("500")})
	sell(t, f, sales.SaleInput{Kind: "pos", Date: testkit.Day(12), Lines: []sales.SaleLine{{ItemID: m.shampoo.ID, Qty: d("30")}}, Payments: cash("9600")})

	ss := &sales.Service{Pool: f.Pool}
	must(ss.ReceivePayment(f.Ctx, sales.ReceiptInput{CompanyID: f.CompanyID, CustomerID: m.ali, Date: testkit.Day(18), Method: "cash", Amount: d("5000")}))
	ac := &acct.Service{Pool: f.Pool}
	must(ac.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: testkit.Day(20), Kind: "manual", Memo: "Rent",
		Lines: []acct.ManualLine{{AccountCode: "6200", Debit: d("2000")}, {AccountCode: "1100", Credit: d("2000")}}}))
	must(ac.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: testkit.Day(20), Kind: "manual", Memo: "Electricity",
		Lines: []acct.ManualLine{{AccountCode: "6210", Debit: d("500")}, {AccountCode: "1200", Credit: d("500")}}}))
	must(ss.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: m.giftSale.ID, Date: testkit.Day(25),
		Lines: []sales.ReturnLine{{InvoiceLineID: m.giftSale.Lines[0].ID, Qty: d("1")}}}))
	f.AssertInvariants()
	return m
}

func jan() Range { return Range{From: testkit.Day(1), To: testkit.Day(31)} }

func TestOwnerDashboardMonth(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	s := &Service{Pool: f.Pool}
	db := must(s.Dashboard(f.Ctx, f.CompanyID, jan()))

	eq(t, "purchases", db.Purchases, "48200")
	eq(t, "sales", db.Sales, "27600")
	eq(t, "cogs", db.COGS, "19600")
	eq(t, "gross profit", db.GrossProfit, "8000")
	eq(t, "other income", db.OtherIncome, "0")
	eq(t, "expenses", db.Expenses, "2500")
	eq(t, "net profit", db.NetProfit, "5500")
	eq(t, "cash", db.CashInHand, "109900")
	eq(t, "bank", db.BankBalance, "68500")
	eq(t, "receivable", db.Receivable, "2500")
	eq(t, "payable", db.Payable, "4000")
	eq(t, "stock value", db.StockValue, "29000")
	// The ledger agrees with the stock ledger.
	eq(t, "stock value vs testkit", f.StockValue(m.set.ID).Add(f.StockValue(m.shampoo.ID)), "29000")

	if db.From != "2027-01-01" || db.To != "2027-01-31" {
		t.Errorf("range %s..%s", db.From, db.To)
	}
	if db.OverdueCount != 1 || len(db.Overdue) != 1 || db.Overdue[0].PartyID != m.ali || db.Overdue[0].DaysOverdue != 3 {
		t.Fatalf("overdue %+v", db.Overdue)
	}
	eq(t, "overdue Ali", db.Overdue[0].Amount, "2500")
	eq(t, "overdue amount", db.OverdueAmount, "2500")
	if len(db.TopProfit) != 2 || db.TopProfit[0].ItemID != m.set.ID || db.TopProfit[1].ItemID != m.shampoo.ID {
		t.Fatalf("top profit %+v", db.TopProfit)
	}
	eq(t, "gift set profit", db.TopProfit[0].Profit, "6000")
	eq(t, "shampoo profit", db.TopProfit[1].Profit, "2100")
	if len(db.LossMaking) != 1 || db.LossMaking[0].ItemID != m.lamp.ID {
		t.Fatalf("loss making %+v", db.LossMaking)
	}
	eq(t, "old lamp", db.LossMaking[0].Profit, "-100")
	if db.LowStockCount != 1 {
		t.Errorf("low stock count %d", db.LowStockCount)
	}
	kinds := map[string]bool{}
	for _, a := range db.Alerts {
		kinds[a.Kind] = true
	}
	if !kinds["low_stock"] || !kinds["overdue"] {
		t.Errorf("alerts %+v", db.Alerts)
	}

	// Before Ali's due date nobody is overdue; the P&L of the first week is the purchases only.
	early := must(s.Dashboard(f.Ctx, f.CompanyID, Range{From: testkit.Day(1), To: testkit.Day(7)}))
	if early.OverdueCount != 0 {
		t.Errorf("day 7 overdue %d", early.OverdueCount)
	}
	eq(t, "week 1 sales", early.Sales, "0")
	eq(t, "week 1 purchases", early.Purchases, "48200")
	eq(t, "week 1 stock", early.StockValue, "48600") // 48,200 bought + 400 labor in the gift sets

	// JSON field names the web dashboard reads.
	b, _ := json.Marshal(db)
	for _, k := range []string{`"cash_in_hand"`, `"bank_balance"`, `"receivable"`, `"payable"`, `"stock_value"`, `"gross_profit"`, `"net_profit"`,
		`"top_profit"`, `"loss_making"`, `"days_overdue"`, `"alerts"`} {
		if !bytes.Contains(b, []byte(k)) {
			t.Errorf("dashboard JSON lacks %s", k)
		}
	}
}

func TestItemStoryGiftSet(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	s := &Service{Pool: f.Pool}
	st := must(s.ItemStory(f.Ctx, StoryFilter{CompanyID: f.CompanyID, ItemID: m.set.ID}))

	if st.Item.Name != "Bridal Gift Set" || len(st.Made) != 1 || len(st.Sold) != 1 || len(st.Returned) != 1 || len(st.Bought) != 0 {
		t.Fatalf("story rows: made %d sold %d returned %d bought %d", len(st.Made), len(st.Sold), len(st.Returned), len(st.Bought))
	}
	eq(t, "made qty", st.Made[0].Qty, "10")
	eq(t, "made amount", st.Made[0].Amount, "23000")
	eq(t, "made unit", *st.Made[0].UnitPrice, "2300")
	if st.Made[0].Date != "2027-01-05" {
		t.Errorf("made date %s", st.Made[0].Date)
	}
	sold := st.Sold[0]
	if sold.PartyName == nil || *sold.PartyName != "Ali" || sold.Date != "2027-01-08" {
		t.Errorf("sold row %+v", sold)
	}
	eq(t, "sold qty", sold.Qty, "6")
	eq(t, "sold amount", sold.Amount, "21000")
	eq(t, "sold cost", *sold.Cost, "13800")
	eq(t, "returned qty", st.Returned[0].Qty, "1")
	eq(t, "returned amount", st.Returned[0].Amount, "3500")

	tt := st.Totals
	eq(t, "made qty", tt.MadeQty, "10")
	eq(t, "made value", tt.MadeValue, "23000")
	eq(t, "sold qty net", tt.SoldQty, "5")
	eq(t, "revenue", tt.Revenue, "17500")
	eq(t, "cost of sales", tt.CostOfSales, "11500")
	eq(t, "cogs", tt.COGS, "11500")
	eq(t, "profit", tt.Profit, "6000")
	eq(t, "left qty", tt.LeftQty, "5")
	eq(t, "left value", tt.LeftValue, "11500")
	eq(t, "on hand", tt.OnHand, "5")
	eq(t, "value", tt.Value, "11500")
	eq(t, "avg cost", tt.AvgCost, "2300")
	eq(t, "qty in", tt.QtyIn, "11") // made 10 + returned 1
	eq(t, "qty out", tt.QtyOut, "6")
	eq(t, "on hand vs testkit", f.StockQty(m.set.ID), "5")

	// Components bought from vendors A–D.
	if len(st.ComponentsBought) != 5 {
		t.Fatalf("components bought %d: %+v", len(st.ComponentsBought), st.ComponentsBought)
	}
	vendors := map[string]string{}
	for _, c := range st.ComponentsBought {
		vendors[c.Description] = *c.PartyName
	}
	if vendors["Necklace"] != "Vendor A" || vendors["Earrings"] != "Vendor B" || vendors["Ring"] != "Vendor C" || vendors["Gift Box"] != "Vendor D" {
		t.Errorf("component vendors %v", vendors)
	}

	// The necklace's story: bought from A, used to make the gift sets.
	nk := must(s.ItemStory(f.Ctx, StoryFilter{CompanyID: f.CompanyID, ItemID: m.necklace.ID}))
	if len(nk.Bought) != 1 || len(nk.UsedIn) != 1 || *nk.Bought[0].PartyName != "Vendor A" {
		t.Fatalf("necklace story bought %d used %d", len(nk.Bought), len(nk.UsedIn))
	}
	eq(t, "necklace bought", nk.Totals.BoughtValue, "12000")
	eq(t, "necklace used", nk.UsedIn[0].Qty, "10")
	if !strings.Contains(nk.UsedIn[0].Description, "Bridal Gift Set") {
		t.Errorf("used in description %q", nk.UsedIn[0].Description)
	}
	eq(t, "necklace left", nk.Totals.LeftQty, "0")

	// A period filter narrows the rows: only the return falls in days 20-31.
	late := must(s.ItemStory(f.Ctx, StoryFilter{CompanyID: f.CompanyID, ItemID: m.set.ID, From: testkit.Day(20), To: testkit.Day(31)}))
	if len(late.Made) != 0 || len(late.Sold) != 0 || len(late.Returned) != 1 {
		t.Errorf("late story made %d sold %d returned %d", len(late.Made), len(late.Sold), len(late.Returned))
	}

	// Without cost permission the cost and profit are hidden.
	limited := tenancy.WithIdentity(f.Ctx, tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{PermInventory: true}})
	hid := must(s.ItemStory(limited, StoryFilter{CompanyID: f.CompanyID, ItemID: m.set.ID}))
	if hid.Sold[0].Cost != nil || hid.Sold[0].Profit != nil {
		t.Errorf("cost visible without permission: %+v", hid.Sold[0])
	}
}

func TestStockReportsMatchBalances(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	s := &Service{Pool: f.Pool}

	all := must(s.StockOnHand(f.Ctx, StockFilter{CompanyID: f.CompanyID}, PageReq{}))
	if len(all.Items) != 2 || all.NextCursor != "" {
		t.Fatalf("stock rows %d: %+v", len(all.Items), all.Items)
	}
	total := dec.Zero
	for _, r := range all.Items {
		eq(t, r.Name+" qty", r.Qty, f.StockQty(r.ItemID).String())
		eq(t, r.Name+" value", *r.Value, f.StockValue(r.ItemID).String())
		total = total.Add(*r.Value)
		if r.WarehouseName != "Main Warehouse" {
			t.Errorf("warehouse %s", r.WarehouseName)
		}
	}
	eq(t, "stock total", total, "29000")
	tot := all.Totals.(StockTotals)
	eq(t, "stock totals value", *tot.Value, "29000")
	sh := all.Items[1] // codes are generated in creation order: gift set before shampoo
	if sh.ItemID != m.shampoo.ID {
		sh = all.Items[0]
	}
	if !sh.BelowReorder || sh.QtyDisplay != "70 pcs" {
		t.Errorf("shampoo row %+v", sh)
	}
	eq(t, "shampoo avg cost", *sh.AvgCost, "250")

	// Keyset paging returns the same rows one by one.
	var paged []StockRow
	pg := PageReq{Limit: 1}
	for i := 0; i < 5; i++ {
		p := must(s.StockOnHand(f.Ctx, StockFilter{CompanyID: f.CompanyID}, pg))
		paged = append(paged, p.Items...)
		if p.NextCursor == "" {
			break
		}
		pg.Cursor = p.NextCursor
	}
	if len(paged) != 2 || paged[0].ItemID != all.Items[0].ItemID || paged[1].ItemID != all.Items[1].ItemID {
		t.Errorf("paged %d rows", len(paged))
	}
	below := must(s.StockOnHand(f.Ctx, StockFilter{CompanyID: f.CompanyID, BelowReorder: true}, PageReq{}))
	if len(below.Items) != 1 || below.Items[0].ItemID != m.shampoo.ID {
		t.Errorf("below reorder %+v", below.Items)
	}
	search := must(s.StockOnHand(f.Ctx, StockFilter{CompanyID: f.CompanyID, Query: "sham"}, PageReq{}))
	if len(search.Items) != 1 {
		t.Errorf("search rows %d", len(search.Items))
	}
	withZero := must(s.StockOnHand(f.Ctx, StockFilter{CompanyID: f.CompanyID, ShowZero: true}, PageReq{}))
	if len(withZero.Items) != 8 { // the six used-up items appear with zero
		t.Errorf("show_zero rows %d", len(withZero.Items))
	}

	// Valuation now, as of day 4 (before the assembly) and as of day 1 (nothing bought yet).
	for _, c := range []struct {
		asOf  time.Time
		value string
	}{{testkit.Day(31), "29000"}, {testkit.Day(4), "48200"}, {testkit.Day(1), "0"}} {
		v := must(s.StockValuation(f.Ctx, ValuationFilter{CompanyID: f.CompanyID, AsOf: c.asOf}, PageReq{}))
		vt := v.Totals.(ValuationTotals)
		eq(t, "valuation "+vt.AsOf, *vt.Value, c.value)
		eq(t, "gl difference "+vt.AsOf, *vt.Difference, "0")
	}
	day4 := must(s.StockValuation(f.Ctx, ValuationFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(4)}, PageReq{}))
	if len(day4.Items) != 7 {
		t.Errorf("day 4 valuation rows %d", len(day4.Items))
	}

	// Movement summary for January: opening + in − out = closing.
	mv := must(s.StockMovement(f.Ctx, MovementFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{}))
	byItem := map[uuid.UUID]MovementRow{}
	for _, r := range mv.Items {
		byItem[r.ItemID] = r
		if !r.OpeningQty.Add(r.InQty).Sub(r.OutQty).Equal(r.ClosingQty) {
			t.Errorf("%s: opening %s + in %s - out %s != closing %s", r.Name, r.OpeningQty, r.InQty, r.OutQty, r.ClosingQty)
		}
		if !r.OpeningValue.Add(*r.InValue).Sub(*r.OutValue).Equal(*r.ClosingValue) {
			t.Errorf("%s value does not balance", r.Name)
		}
	}
	gs := byItem[m.set.ID]
	eq(t, "set opening", gs.OpeningQty, "0")
	eq(t, "set produced", gs.ProducedQty, "10")
	eq(t, "set sold net", gs.SoldQty, "5")
	eq(t, "set closing", gs.ClosingQty, "5")
	eq(t, "set closing value", *gs.ClosingValue, "11500")
	nk := byItem[m.necklace.ID]
	eq(t, "necklace purchased", nk.PurchasedQty, "10")
	eq(t, "necklace consumed", nk.ConsumedQty, "10")
	eq(t, "necklace closing", nk.ClosingQty, "0")
	// From day 10 the gift sets open with 10 made, then 6 out and 1 back.
	mv2 := must(s.StockMovement(f.Ctx, MovementFilter{CompanyID: f.CompanyID, Range: Range{From: testkit.Day(6), To: testkit.Day(31)}, Query: "Bridal"}, PageReq{}))
	if len(mv2.Items) != 1 {
		t.Fatalf("movement rows %d", len(mv2.Items))
	}
	eq(t, "set opening day 6", mv2.Items[0].OpeningQty, "10")
	eq(t, "set opening value day 6", *mv2.Items[0].OpeningValue, "23000")
}

func TestExpirySlowReorderAndPrices(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := &Service{Pool: f.Pool}
	v1, v2 := f.Vendor("Dairy One"), f.Vendor("Dairy Two")
	milk := f.Item(inventory.ItemInput{Name: "Milk 1L", Uom: "pcs", Lots: true, Expiry: true, ReorderLevel: pd("50"), SalePrice: d("150")})
	rice := f.Item(inventory.ItemInput{Name: "Rice", Uom: "kg", ReorderLevel: pd("10")})
	pay := &purchase.PaymentInput{Method: "cash"}
	exp := func(n int) *time.Time { v := testkit.Day(n); return &v }
	buy(t, f, v1, 1, pay, purchase.QuickPurchaseLine{ItemID: milk.ID, Qty: d("20"), UnitPrice: d("100"), LotNo: "M-1", ExpiryDate: exp(10)})
	buy(t, f, v2, 3, pay, purchase.QuickPurchaseLine{ItemID: milk.ID, Qty: d("20"), UnitPrice: d("110"), LotNo: "M-2", ExpiryDate: exp(60)})
	buy(t, f, v1, 5, pay, purchase.QuickPurchaseLine{ItemID: milk.ID, Qty: d("10"), UnitPrice: d("105"), LotNo: "M-3", ExpiryDate: exp(90)})
	buy(t, f, v2, 5, pay, line(rice.ID, "100", "200"))
	price := d("150")
	sell(t, f, sales.SaleInput{Kind: "quick", Date: testkit.Day(6), Lines: []sales.SaleLine{{ItemID: milk.ID, Qty: d("15"), UnitPrice: &price}}, Payments: cash("2250")})
	f.AssertInvariants()

	// Expiry as of day 8 within 30 days: lot M-1 (day 10); with 400 days all three lots.
	ex := must(s.Expiry(f.Ctx, ExpiryFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(8), Days: 30, IncludeExpired: true}, PageReq{}))
	if len(ex.Items) != 1 || ex.Items[0].LotNo != "M-1" || ex.Items[0].DaysLeft != 2 || ex.Items[0].Status != "expiring" {
		t.Fatalf("expiry %+v", ex.Items)
	}
	all := must(s.Expiry(f.Ctx, ExpiryFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(20), Days: 400, IncludeExpired: true}, PageReq{Limit: 2}))
	if len(all.Items) != 2 || all.Items[0].Status != "expired" || all.NextCursor == "" {
		t.Fatalf("expiry page 1 %+v", all.Items)
	}
	rest := must(s.Expiry(f.Ctx, ExpiryFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(20), Days: 400, IncludeExpired: true}, PageReq{Limit: 2, Cursor: all.NextCursor}))
	if len(rest.Items) != 1 || rest.Items[0].LotNo != "M-3" {
		t.Fatalf("expiry page 2 %+v", rest.Items)
	}
	noExpired := must(s.Expiry(f.Ctx, ExpiryFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(20), Days: 400}, PageReq{}))
	if len(noExpired.Items) != 2 {
		t.Errorf("without expired %d", len(noExpired.Items))
	}

	// Slow / dead as of day 30 over 30 days: rice never sold (dead); milk sold 15 in 30 days with
	// 35 left = 70 days of cover, slow only when the threshold is below that.
	sl := must(s.SlowStock(f.Ctx, SlowFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(30), Days: 30, CoverDays: 60}, PageReq{}))
	classes := map[uuid.UUID]SlowRow{}
	for _, r := range sl.Items {
		classes[r.ItemID] = r
	}
	if classes[rice.ID].Class != "dead" || classes[milk.ID].Class != "slow" || len(sl.Items) != 2 {
		t.Fatalf("slow %+v", sl.Items)
	}
	eq(t, "milk cover", *classes[milk.ID].DaysOfCover, "70")
	if classes[milk.ID].LastSaleDate == nil || *classes[milk.ID].LastSaleDate != "2027-01-06" {
		t.Errorf("last sale %v", classes[milk.ID].LastSaleDate)
	}
	sl = must(s.SlowStock(f.Ctx, SlowFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(30), Days: 30, CoverDays: 90}, PageReq{}))
	if len(sl.Items) != 1 || sl.Items[0].ItemID != rice.ID {
		t.Errorf("slow with 90 days cover %+v", sl.Items)
	}

	// Reorder: milk 35 ≤ 50 → order up to 100 (twice the level) = 65 from the preferred or last vendor.
	ro := must(s.Reorder(f.Ctx, ReorderFilter{CompanyID: f.CompanyID}, PageReq{}))
	if len(ro.Items) != 1 || ro.Items[0].ItemID != milk.ID {
		t.Fatalf("reorder %+v", ro.Items)
	}
	eq(t, "milk available", ro.Items[0].Available, "35")
	eq(t, "milk suggested", ro.Items[0].SuggestedQty, "65")
	if ro.Items[0].VendorName == nil {
		t.Errorf("reorder vendor missing")
	}

	// Price history, newest first, with the change from the same vendor's previous price.
	ph := must(s.PriceHistory(f.Ctx, PriceFilter{CompanyID: f.CompanyID, ItemID: milk.ID}, PageReq{}))
	if len(ph.Items) != 3 || ph.Items[0].Date != "2027-01-05" || ph.Items[0].VendorID != v1 {
		t.Fatalf("price history %+v", ph.Items)
	}
	eq(t, "latest price", ph.Items[0].BasePrice, "105")
	eq(t, "previous from Dairy One", *ph.Items[0].PrevBasePrice, "100")
	eq(t, "change", *ph.Items[0].ChangePct, "5")
	if ph.Items[1].PrevBasePrice != nil {
		t.Errorf("first Dairy Two purchase has a previous price")
	}
	byV := must(s.PriceHistory(f.Ctx, PriceFilter{CompanyID: f.CompanyID, ItemID: milk.ID, VendorID: v2}, PageReq{}))
	if len(byV.Items) != 1 {
		t.Errorf("price history by vendor %d", len(byV.Items))
	}
}

func TestSalesAndPurchaseReports(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	s := &Service{Pool: f.Pool}
	sf := SalesFilter{CompanyID: f.CompanyID, Range: jan()}

	items := must(s.SalesBy(f.Ctx, DimItem, sf, PageReq{}))
	if len(items.Items) != 3 || items.Items[0].Key != m.set.ID.String() {
		t.Fatalf("sales by item %+v", items.Items)
	}
	eq(t, "gift set revenue", items.Items[0].Revenue, "17500")
	eq(t, "gift set profit", *items.Items[0].Profit, "6000")
	eq(t, "gift set qty", *items.Items[0].Qty, "5")
	eq(t, "shampoo revenue", items.Items[1].Revenue, "9600")
	eq(t, "lamp profit", *items.Items[2].Profit, "-100")
	st := items.Totals.(SalesTotals)
	eq(t, "sales total", st.Revenue, "27600")
	eq(t, "profit total", *st.Profit, "8000")
	eq(t, "gift set share", items.Items[0].SharePct, "63.41")

	// Page by page.
	p1 := must(s.SalesBy(f.Ctx, DimItem, sf, PageReq{Limit: 2}))
	p2 := must(s.SalesBy(f.Ctx, DimItem, sf, PageReq{Limit: 2, Cursor: p1.NextCursor}))
	if len(p1.Items) != 2 || len(p2.Items) != 1 || p2.Items[0].Key != m.lamp.ID.String() || p2.NextCursor != "" {
		t.Errorf("sales paging %d + %d", len(p1.Items), len(p2.Items))
	}

	cust := must(s.SalesBy(f.Ctx, DimCustomer, sf, PageReq{}))
	if len(cust.Items) != 2 || cust.Items[0].Label != "Ali" || cust.Items[1].Label != "Walk-in" {
		t.Fatalf("sales by customer %+v", cust.Items)
	}
	eq(t, "walk-in", cust.Items[1].Revenue, "10100")

	days := must(s.SalesBy(f.Ctx, DimDay, sf, PageReq{}))
	if len(days.Items) != 4 || days.Items[0].Key != "2027-01-08" || days.Items[3].Key != "2027-01-25" {
		t.Fatalf("sales by day %+v", days.Items)
	}
	eq(t, "return day", days.Items[3].Revenue, "-3500")

	// Profit by category and by branch (doc 13 §3.12) are these rows: the totals carry the same profit.
	for _, dim := range []string{DimCategory, DimSalesperson, DimBranch} {
		r := must(s.SalesBy(f.Ctx, dim, sf, PageReq{}))
		eq(t, dim+" total", r.Totals.(SalesTotals).Revenue, "27600")
		eq(t, dim+" profit", *r.Totals.(SalesTotals).Profit, "8000")
	}

	pm := must(s.SalesBy(f.Ctx, DimPaymentMethod, sf, PageReq{}))
	if len(pm.Items) != 2 || pm.Items[0].Key != "cash" || pm.Items[1].Key != "credit" {
		t.Fatalf("payment methods %+v", pm.Items)
	}
	eq(t, "cash tendered", pm.Items[0].Revenue, "20100")
	eq(t, "on credit", pm.Items[1].Revenue, "7500") // 11,000 less the 3,500 return: tenders add up to net sales
	if *pm.Items[0].Invoices != 3 {
		t.Errorf("cash invoices %d", *pm.Items[0].Invoices)
	}

	if _, err := s.SalesBy(f.Ctx, "planet", sf, PageReq{}); err == nil {
		t.Errorf("unknown dimension accepted")
	}

	hm := must(s.SalesHeatmap(f.Ctx, sf))
	sum := dec.Zero
	for _, c := range hm.Cells {
		sum = sum.Add(c.Revenue)
	}
	eq(t, "heatmap total", sum, "27600")
	if hm.Peak == nil {
		t.Errorf("no peak")
	}

	pf := PurchaseFilter{CompanyID: f.CompanyID, Range: jan()}
	bv := must(s.PurchasesByVendor(f.Ctx, pf, PageReq{}))
	if len(bv.Items) != 5 || bv.Items[0].VendorID != m.vX || bv.Items[1].VendorID != m.vA {
		t.Fatalf("purchases by vendor %+v", bv.Items)
	}
	eq(t, "vendor A", bv.Items[1].Net, "12600")
	if bv.Items[1].Bills != 2 {
		t.Errorf("vendor A bills %d", bv.Items[1].Bills)
	}
	eq(t, "purchases total", bv.Totals.(PurchaseTotals).Net, "48200")
	bi := must(s.PurchasesByItem(f.Ctx, pf, PageReq{}))
	if len(bi.Items) != 7 || bi.Items[0].ItemID != m.shampoo.ID {
		t.Fatalf("purchases by item %+v", bi.Items)
	}
	eq(t, "shampoo avg price", bi.Items[0].AvgPrice, "250")
	eq(t, "items total", bi.Totals.(PurchaseTotals).Purchased, "48200")
}

// ---- HTTP: CSV export and permissions ----

func call(t *testing.T, h http.Handler, ctx context.Context, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func as(f *testkit.Fixture, perms ...string) context.Context {
	p := map[string]bool{}
	for _, x := range perms {
		p[x] = true
	}
	return tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID, Permissions: p})
}

func TestHTTPCSVAndPermissions(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	h := (&Service{Pool: f.Pool}).Routes()

	// Full access: CSV with BOM, header and one row per stock line.
	rec := call(t, h, f.Ctx, "/stock?format=csv")
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("csv status %d %s: %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	body := rec.Body.Bytes()
	if !bytes.HasPrefix(body, []byte("\xEF\xBB\xBF")) {
		t.Fatalf("no BOM")
	}
	recs, err := csv.NewReader(bytes.NewReader(body[3:])).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 || recs[0][0] != "Item code" {
		t.Fatalf("csv %v", recs)
	}
	found := false
	for _, r := range recs[1:] {
		if r[1] == "Shampoo 200ml" && r[6] == "70" && r[11] == "17500" {
			found = true
		}
	}
	if !found {
		t.Errorf("shampoo row missing: %v", recs)
	}
	if n := countRows(t, f, `SELECT count(*) FROM audit.audit_log WHERE entity = 'report' AND action = 'export'`); n != 1 {
		t.Errorf("export audit rows %d", n)
	}

	// Every list report exports.
	for _, path := range []string{"/stock/valuation", "/stock/movement?from=2027-01-01&to=2027-01-31", "/stock/expiry", "/stock/slow",
		"/stock/reorder", "/sales/by/item?from=2027-01-01&to=2027-01-31", "/sales/by/payment-method?from=2027-01-01&to=2027-01-31",
		"/purchases/by-vendor?from=2027-01-01&to=2027-01-31", "/purchases/by-item?from=2027-01-01&to=2027-01-31",
		"/purchases/price-history?item_id=" + m.shampoo.ID.String(), "/run/profit.by_product?from=2027-01-01&to=2027-01-31"} {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		if rec := call(t, h, f.Ctx, path+sep+"format=csv"); rec.Code != http.StatusOK {
			t.Errorf("%s csv: %d %s", path, rec.Code, rec.Body.String())
		}
		if rec := call(t, h, f.Ctx, path); rec.Code != http.StatusOK {
			t.Errorf("%s json: %d %s", path, rec.Code, rec.Body.String())
		}
	}

	// JSON page.
	rec = call(t, h, f.Ctx, "/stock?limit=1")
	var page struct {
		Items      []map[string]any `json:"items"`
		NextCursor string           `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("json page %d %s", rec.Code, rec.Body.String())
	}

	// Inventory report permission only: JSON yes, CSV no (needs reports.export), value hidden.
	inv := as(f, PermInventory)
	if rec := call(t, h, inv, "/stock?format=csv"); rec.Code != http.StatusForbidden {
		t.Errorf("csv without reports.export: %d", rec.Code)
	}
	rec = call(t, h, inv, "/stock")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"value":null`) {
		t.Errorf("stock without cost permission: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(t, h, inv, "/dashboards/owner"); rec.Code != http.StatusForbidden {
		t.Errorf("dashboard without reports.exec.view: %d", rec.Code)
	}
	if rec := call(t, h, inv, "/sales/by/item"); rec.Code != http.StatusForbidden {
		t.Errorf("sales report without reports.sales.view: %d", rec.Code)
	}
	if rec := call(t, h, inv, "/run/purchases.by_vendor"); rec.Code != http.StatusForbidden {
		t.Errorf("catalog run without permission: %d", rec.Code)
	}
	if rec := call(t, h, as(f, PermExec), "/dashboards/owner?from=2027-01-01&to=2027-01-31"); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"net_profit":"5500`) {
		t.Errorf("dashboard: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(t, h, f.Ctx, "/items/"+m.set.ID.String()+"/story"); rec.Code != http.StatusOK {
		t.Errorf("item story: %d", rec.Code)
	}
	if rec := call(t, h, f.Ctx, "/stock?cursor=garbage"); rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("bad cursor: %d", rec.Code)
	}

	// The /dashboards/owner alias the web client calls.
	root := newRoot(f)
	if rec := call(t, root, as(f, PermExec), "/dashboards/owner?from=2027-01-01&to=2027-01-31"); rec.Code != http.StatusOK {
		t.Errorf("alias: %d %s", rec.Code, rec.Body.String())
	}
}

func countRows(t *testing.T, f *testkit.Fixture, q string, args ...any) int {
	t.Helper()
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&n) })
	return n
}
