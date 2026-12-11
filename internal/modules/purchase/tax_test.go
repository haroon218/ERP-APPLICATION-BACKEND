package purchase_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// taxSetup is a company with sales tax GST 17% (recoverable), a further tax FT 3% that cannot be
// claimed back, and withholding WHT 4.5% of the gross amount.
type taxSetup struct {
	svc        *tax.Service
	gst, ft    tax.Code
	wht        tax.Code
	g17, g17ft uuid.UUID // groups: GST; GST + FT
}

func setupTax(t *testing.T, f *testkit.Fixture) taxSetup {
	t.Helper()
	// testkit seeds the chart through acct; the tax accounts and roles come from the tax seeder.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tax.SeedCompany(ctx, tx, f.TenantID, f.CompanyID) })
	ts := taxSetup{svc: &tax.Service{Pool: f.Pool}}
	no := false
	var err error
	if ts.gst, err = ts.svc.CreateCode(f.Ctx, tax.CodeInput{Code: "GST", Name: "General Sales Tax", Rate: dec.I(17)}); err != nil {
		t.Fatal(err)
	}
	if ts.ft, err = ts.svc.CreateCode(f.Ctx, tax.CodeInput{Code: "FT", Name: "Further Tax", Rate: dec.I(3), Recoverable: &no}); err != nil {
		t.Fatal(err)
	}
	if ts.wht, err = ts.svc.CreateCode(f.Ctx, tax.CodeInput{Code: "WHT", Name: "Withholding 4.5%", Kind: tax.KindWithholding, Rate: dec.S("4.5")}); err != nil {
		t.Fatal(err)
	}
	g, err := ts.svc.CreateGroup(f.Ctx, tax.GroupInput{Code: "GST17", Name: "GST 17%", CodeIDs: []uuid.UUID{ts.gst.ID}})
	if err != nil {
		t.Fatal(err)
	}
	ts.g17 = g.ID
	if g, err = ts.svc.CreateGroup(f.Ctx, tax.GroupInput{Code: "GST17FT", Name: "GST 17% + further tax 3%", CodeIDs: []uuid.UUID{ts.gst.ID, ts.ft.ID}}); err != nil {
		t.Fatal(err)
	}
	ts.g17ft = g.ID
	return ts
}

// check compares the tax register with the accounts: recoverable input tax with Input Tax (1450)
// and withholding deducted with Withholding Tax Payable (2310).
func (ts taxSetup) check(t *testing.T, f *testkit.Fixture) {
	t.Helper()
	f.AssertInvariants()
	sum, err := ts.svc.Summarise(f.Ctx, testkit.Day(1).AddDate(-1, 0, 0), testkit.Day(1).AddDate(2, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "register input tax = account 1450", sum.Input, f.AccountBalance("1450").String())
	testkit.Eq(t, "register withholding = account 2310", sum.Withheld, f.AccountBalance("2310").Neg().String())
}

func (ts taxSetup) entries(t *testing.T, f *testkit.Fixture, sourceID uuid.UUID) []tax.Entry {
	t.Helper()
	l, err := ts.svc.Register(f.Ctx, tax.RegisterFilter{SourceID: sourceID, Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	return l.Items
}

func group(id uuid.UUID) *uuid.UUID { return &id }

func yes() *bool { b := true; return &b }

// Exclusive and inclusive prices, tax that cannot be claimed back going into stock, the company
// default group, and a line explicitly without tax.
func TestTax_QuickPurchase(t *testing.T) {
	t.Parallel() // own company; runs beside the other tax tests
	f := testkit.StandardCompany(t)
	ts := setupTax(t, f)
	v := f.Vendor("Vendor")
	lamp := f.Item(inventory.ItemInput{Name: "Lamp", Uom: "pcs"})

	// Exclusive: 10 × 100 + GST 17% → Dr Inventory 1,000 · Dr Input Tax 170 / Cr AP 1,170.
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: lamp.ID, Qty: dec.I(10), UnitPrice: dec.I(100), TaxGroupID: group(ts.g17)}}})
	testkit.Eq(t, "subtotal", res.Subtotal, "1000")
	testkit.Eq(t, "tax", res.Tax, "170")
	testkit.Eq(t, "total", res.Total, "1170")
	testkit.Eq(t, "payable", res.Payable, "1170")
	testkit.Eq(t, "open", res.Open, "1170")
	testkit.Eq(t, "line tax", res.Lines[0].TaxAmount, "170")
	testkit.Eq(t, "unit cost without tax", res.Lines[0].UnitCost, "100")
	testkit.Eq(t, "inventory", f.AccountBalance("1400"), "1000")
	testkit.Eq(t, "input tax", f.AccountBalance("1450"), "170")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-1170")
	testkit.Eq(t, "vendor", f.PartyBalance(v, "ap"), "-1170")
	if res.Lines[0].TaxGroupID != ts.g17 || len(res.Taxes) != 1 || res.Taxes[0].Code != "GST" {
		t.Errorf("line group %s, taxes %+v", res.Lines[0].TaxGroupID, res.Taxes)
	}
	bill, err := svc(f).GetBill(f.Ctx, res.BillID)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "bill tax total", bill.TaxTotal, "170")
	testkit.Eq(t, "bill line tax", bill.Lines[0].TaxAmount, "170")
	testkit.Eq(t, "bill line recoverable", bill.Lines[0].TaxRecoverable, "170")
	es := ts.entries(t, f, res.BillID)
	if len(es) != 1 || es[0].Direction != tax.DirectionInput || es[0].Code != "GST" || es[0].SourceLineID != res.Lines[0].ID || es[0].PartyID != v {
		t.Fatalf("register entries = %+v", es)
	}
	testkit.Eq(t, "register base", es[0].Base, "1000")
	testkit.Eq(t, "register amount", es[0].Amount, "170")
	ts.check(t, f)

	// Inclusive: 10 at 117 with tax → the same 1,000 + 170.
	shade := f.Item(inventory.ItemInput{Name: "Shade", Uom: "pcs"})
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(2), PricesIncludeTax: yes(), Payment: cash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: shade.ID, Qty: dec.I(10), UnitPrice: dec.I(117), TaxGroupID: group(ts.g17)}}})
	testkit.Eq(t, "inclusive subtotal", res.Subtotal, "1000")
	testkit.Eq(t, "inclusive tax", res.Tax, "170")
	testkit.Eq(t, "inclusive total", res.Total, "1170")
	testkit.Eq(t, "unit price without tax", res.Lines[0].UnitPrice, "100")
	testkit.Eq(t, "paid", res.Paid, "1170")
	testkit.Eq(t, "stock value", f.StockValue(shade.ID), "1000")
	testkit.Eq(t, "input tax", f.AccountBalance("1450"), "340")
	ts.check(t, f)

	// GST + further tax that cannot be claimed back: the 3% is part of what the goods cost.
	bulb := f.Item(inventory.ItemInput{Name: "Bulb", Uom: "pcs"})
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(3),
		Lines: []purchase.QuickPurchaseLine{{ItemID: bulb.ID, Qty: dec.I(10), UnitPrice: dec.I(100), TaxGroupID: group(ts.g17ft)}}})
	testkit.Eq(t, "tax with FT", res.Tax, "200")
	testkit.Eq(t, "total with FT", res.Total, "1200")
	testkit.Eq(t, "stock value with FT", f.StockValue(bulb.ID), "1030")
	testkit.Eq(t, "unit cost with FT", res.Lines[0].UnitCost, "103")
	testkit.Eq(t, "input tax: GST only", f.AccountBalance("1450"), "510")
	ts.check(t, f)

	// Company default group for purchases; a line can still say no tax (the zero uuid).
	st, err := ts.svc.GetSettings(f.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	st.DefaultPurchaseGroupID = group(ts.g17)
	if _, err := ts.svc.SaveSettings(f.Ctx, st); err != nil {
		t.Fatal(err)
	}
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(4),
		Lines: []purchase.QuickPurchaseLine{
			{ItemID: lamp.ID, Qty: dec.I(1), UnitPrice: dec.I(100)},
			{ItemID: lamp.ID, Qty: dec.I(1), UnitPrice: dec.I(100), TaxGroupID: group(uuid.Nil)},
		}})
	testkit.Eq(t, "default group line", res.Lines[0].TaxAmount, "17")
	testkit.Eq(t, "no-tax line", res.Lines[1].TaxAmount, "0")
	testkit.Eq(t, "total", res.Total, "217")
	ts.check(t, f)
}

// Document rounding, a rate change, an exempt vendor and withholding.
func TestTax_RoundingRatesExemptWithholding(t *testing.T) {
	t.Parallel() // own company; runs beside the other tax tests
	f := testkit.StandardCompany(t)
	ts := setupTax(t, f)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Cable", Uom: "pcs"})
	line := func(price string, g uuid.UUID) purchase.QuickPurchaseLine {
		return purchase.QuickPurchaseLine{ItemID: item.ID, Qty: dec.I(1), UnitPrice: dec.S(price), TaxGroupID: group(g)}
	}

	// Per-line rounding (default): 3 × 5.6661 → 5.67 each, 17.01.
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{line("33.33", ts.g17), line("33.33", ts.g17), line("33.33", ts.g17)}})
	testkit.Eq(t, "line rounding", res.Tax, "17.01")
	// Per-document rounding: 16.9983 → 17.00, spread 5.67 + 5.67 + 5.66 so the lines add up.
	st, err := ts.svc.GetSettings(f.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	st.Rounding = tax.RoundDocument
	if st, err = ts.svc.SaveSettings(f.Ctx, st); err != nil {
		t.Fatal(err)
	}
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{line("33.33", ts.g17), line("33.33", ts.g17), line("33.33", ts.g17)}})
	testkit.Eq(t, "document rounding", res.Tax, "17")
	testkit.Eq(t, "total", res.Total, "116.99")
	sum := dec.Zero
	for _, l := range res.Lines {
		sum = sum.Add(l.TaxAmount)
	}
	testkit.Eq(t, "line taxes add up to the document tax", sum, "17")
	testkit.Eq(t, "first line", res.Lines[0].TaxAmount, "5.67")
	testkit.Eq(t, "last line", res.Lines[2].TaxAmount, "5.66")
	ts.check(t, f)
	st.Rounding = tax.RoundLine
	if _, err = ts.svc.SaveSettings(f.Ctx, st); err != nil {
		t.Fatal(err)
	}

	// GST goes to 18% from day 10: a bill dated day 9 keeps 17%, day 10 takes 18%.
	if _, err := ts.svc.AddRate(f.Ctx, tax.RateInput{CodeID: ts.gst.ID, EffectiveFrom: testkit.Day(10), Rate: dec.I(18)}); err != nil {
		t.Fatal(err)
	}
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(9), Lines: []purchase.QuickPurchaseLine{line("1000", ts.g17)}})
	testkit.Eq(t, "day 9", res.Tax, "170")
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(10), Lines: []purchase.QuickPurchaseLine{line("1000", ts.g17)}})
	testkit.Eq(t, "day 10", res.Tax, "180")
	ts.check(t, f)

	// An exempt vendor: no tax, the line is in the register as exempt.
	ex := f.Vendor("Exempt Co")
	if _, err := ts.svc.SaveAssignment(f.Ctx, tax.Assignment{TargetType: tax.TargetParty, TargetID: ex, Exempt: true, ExemptionRef: "EX-1"}); err != nil {
		t.Fatal(err)
	}
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: ex, Date: testkit.Day(11), Lines: []purchase.QuickPurchaseLine{line("1000", ts.g17)}})
	testkit.Eq(t, "exempt tax", res.Tax, "0")
	testkit.Eq(t, "exempt total", res.Total, "1000")
	if es := ts.entries(t, f, res.BillID); len(es) != 1 || es[0].Treatment != tax.TreatmentExempt || !es[0].Amount.IsZero() {
		t.Errorf("exempt entries = %+v", es)
	}

	// Withholding set on the vendor: 4.5% of the gross 1,180 = 53.10 is kept back for the tax office.
	w := f.Vendor("Contractor")
	if _, err := ts.svc.SaveAssignment(f.Ctx, tax.Assignment{TargetType: tax.TargetParty, TargetID: w, WithholdingCodeID: &ts.wht.ID}); err != nil {
		t.Fatal(err)
	}
	ap, wht := f.AccountBalance("2100"), f.AccountBalance("2310")
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: w, Date: testkit.Day(12), Payment: cash(), Lines: []purchase.QuickPurchaseLine{line("1000", ts.g17)}})
	testkit.Eq(t, "gross", res.Total, "1180")
	testkit.Eq(t, "withholding", res.Withholding, "53.1")
	testkit.Eq(t, "payable", res.Payable, "1126.9")
	testkit.Eq(t, "paid", res.Paid, "1126.9")
	testkit.Eq(t, "open", res.Open, "0")
	testkit.Eq(t, "withholding payable", f.AccountBalance("2310").Sub(wht), "-53.1")
	testkit.Eq(t, "AP unchanged (paid)", f.AccountBalance("2100").Sub(ap), "0")
	testkit.Eq(t, "contractor", f.PartyBalance(w, "ap"), "0")
	bill, err := svc(f).GetBill(f.Ctx, res.BillID)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "bill wht", bill.WHTTotal, "53.1")
	// The document can turn withholding off.
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: w, Date: testkit.Day(12), WithholdingCodeID: group(uuid.Nil),
		Lines: []purchase.QuickPurchaseLine{line("1000", ts.g17)}})
	testkit.Eq(t, "no withholding", res.Withholding, "0")
	ts.check(t, f)
}

// Returns and cancellation take tax back; a charge with tax, added later or on the bill.
func TestTax_ReturnCancelCharges(t *testing.T) {
	t.Parallel() // own company; runs beside the other tax tests
	f := testkit.StandardCompany(t)
	ts := setupTax(t, f)
	s := svc(f)
	w := f.Vendor("Contractor")
	if _, err := ts.svc.SaveAssignment(f.Ctx, tax.Assignment{TargetType: tax.TargetParty, TargetID: w, WithholdingCodeID: &ts.wht.ID}); err != nil {
		t.Fatal(err)
	}
	item := f.Item(inventory.ItemInput{Name: "Pipe", Uom: "pcs"})

	// 10 × 100 + GST 170 = 1,170, withholding 52.65: the vendor is owed 1,117.35.
	res := buy(t, f, purchase.QuickPurchaseInput{VendorID: w, Date: testkit.Day(1),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(100), TaxGroupID: group(ts.g17)}}})
	testkit.Eq(t, "owed", f.PartyBalance(w, "ap"), "-1117.35")
	// Return 3: 300 + 51 tax back, less 15.795 withholding back.
	ret, err := s.ReturnPurchase(f.Ctx, purchase.ReturnInput{BillID: res.BillID, Date: testkit.Day(2), Reason: "cracked",
		Lines: []purchase.ReturnLine{{BillLineID: res.Lines[0].ID, Qty: dec.I(3)}}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "debit note", ret.Total, "351")
	testkit.Eq(t, "tax back", ret.Tax, "51")
	testkit.Eq(t, "withholding back", ret.Withholding, "15.795")
	testkit.Eq(t, "vendor credit", ret.Credit, "335.205")
	testkit.Eq(t, "variance", ret.Variance, "0")
	testkit.Eq(t, "input tax", f.AccountBalance("1450"), "119")
	testkit.Eq(t, "withholding payable", f.AccountBalance("2310"), "-36.855")
	testkit.Eq(t, "owed", f.PartyBalance(w, "ap"), "-782.145")
	if es := ts.entries(t, f, ret.ID); len(es) != 2 || es[0].Amount.IsPositive() || es[0].SourceType != purchase.SrcPurchaseReturn {
		t.Errorf("return entries = %+v", es)
	}
	ts.check(t, f)
	// Return the other 7: all the tax is back, to the cent.
	if _, err := s.ReturnPurchase(f.Ctx, purchase.ReturnInput{BillID: res.BillID, Date: testkit.Day(3),
		Lines: []purchase.ReturnLine{{BillLineID: res.Lines[0].ID, Qty: dec.I(7)}}}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "input tax", f.AccountBalance("1450"), "0")
	testkit.Eq(t, "withholding payable", f.AccountBalance("2310"), "0")
	testkit.Eq(t, "owed", f.PartyBalance(w, "ap"), "0")
	ts.check(t, f)

	// A bill with the vendor's own freight taxed, then cancelled: everything is taken back.
	v := f.Vendor("Vendor")
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(4),
		Lines:   []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(100), TaxGroupID: group(ts.g17)}},
		Charges: []purchase.ChargeInput{{ChargeType: "freight", Amount: dec.I(100), TaxGroupID: ts.g17ft}}})
	testkit.Eq(t, "bill tax", res.Tax, "190")      // 170 + 17 + 3
	testkit.Eq(t, "bill total", res.Total, "1290") // 1,000 + 100 + 190
	testkit.Eq(t, "stock with freight and its FT", f.StockValue(item.ID), "1103")
	testkit.Eq(t, "input tax", f.AccountBalance("1450"), "187")
	ts.check(t, f)
	if _, err := s.CancelBill(f.Ctx, purchase.CancelInput{ID: res.BillID, Reason: "wrong vendor"}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "input tax after cancel", f.AccountBalance("1450"), "0")
	testkit.Eq(t, "vendor after cancel", f.PartyBalance(v, "ap"), "0")
	testkit.Eq(t, "stock after cancel", f.StockValue(item.ID), "0")
	testkit.Eq(t, "variance after cancel", f.AccountBalance("5110"), "0")
	ts.check(t, f)

	// Freight billed later by a carrier, with GST + FT: 50 + 8.50 + 1.50; 51.50 goes into stock.
	res = buy(t, f, purchase.QuickPurchaseInput{VendorID: v, Date: testkit.Day(5),
		Lines: []purchase.QuickPurchaseLine{{ItemID: item.ID, Qty: dec.I(10), UnitPrice: dec.I(100)}}})
	carrier := f.Vendor("Carrier")
	lcs, err := s.AddLandedCost(f.Ctx, purchase.LandedCostInput{BillID: res.BillID, Date: testkit.Day(6),
		Charges: []purchase.ChargeInput{{ChargeType: "freight", Amount: dec.I(50), VendorID: carrier, TaxGroupID: ts.g17ft}}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "charge", lcs[0].Total, "50")
	testkit.Eq(t, "charge tax", lcs[0].Tax, "10")
	testkit.Eq(t, "stock with charge", f.StockValue(item.ID), "1051.5")
	testkit.Eq(t, "carrier owed", f.PartyBalance(carrier, "ap"), "-60")
	testkit.Eq(t, "input tax", f.AccountBalance("1450"), "8.5")
	if es := ts.entries(t, f, lcs[0].ID); len(es) != 2 || es[0].PartyID != carrier {
		t.Errorf("charge entries = %+v", es)
	}
	ts.check(t, f)
}

// Order → receipt → bill: the order's tax group travels to the bill; several receipts on one bill
// with tax that cannot be claimed back and withholding; cancelling the bill takes it all back.
func TestTax_OrderReceiveBill(t *testing.T) {
	t.Parallel() // own company; runs beside the other tax tests
	f := testkit.StandardCompany(t)
	ts := setupTax(t, f)
	s := svc(f)
	v := f.Vendor("Vendor")
	nut := f.Item(inventory.ItemInput{Name: "Nut", Uom: "pcs"})
	bolt := f.Item(inventory.ItemInput{Name: "Bolt", Uom: "pcs"})

	po := approvedOrder(t, f, v, 1, purchase.OrderLineInput{ItemID: nut.ID, Qty: dec.I(10), UnitPrice: dec.I(100), TaxGroupID: group(ts.g17)})
	testkit.Eq(t, "order subtotal", po.Subtotal, "1000")
	testkit.Eq(t, "order tax", po.TaxTotal, "170")
	testkit.Eq(t, "order total", po.Total, "1170")
	if po.Lines[0].TaxGroupID != ts.g17 {
		t.Errorf("order line group = %s", po.Lines[0].TaxGroupID)
	}
	// Prices with tax on the order are stored without it.
	po2, err := s.CreateOrder(f.Ctx, purchase.OrderInput{VendorID: v, Date: testkit.Day(1), PricesIncludeTax: yes(),
		Lines: []purchase.OrderLineInput{{ItemID: bolt.ID, Qty: dec.I(10), UnitPrice: dec.I(117), TaxGroupID: group(ts.g17)}}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "inclusive order line", po2.Lines[0].LineTotal, "1000")
	testkit.Eq(t, "inclusive order total", po2.Total, "1170")

	g := receiveGoods(t, f, purchase.ReceiveInput{OrderID: po.ID, Date: testkit.Day(2)})
	if g.Lines[0].TaxGroupID != ts.g17 {
		t.Errorf("receipt line group = %s", g.Lines[0].TaxGroupID)
	}
	bill, err := s.BillGRN(f.Ctx, purchase.BillGRNInput{GRNID: g.ID, Date: testkit.Day(3)})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "bill tax", bill.Tax, "170")
	testkit.Eq(t, "bill total", bill.Total, "1170")
	testkit.Eq(t, "GRNI cleared", f.AccountBalance("2110"), "0")
	testkit.Eq(t, "input tax", f.AccountBalance("1450"), "170")
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-1170")
	testkit.Eq(t, "stock", f.StockValue(nut.ID), "1000")
	ts.check(t, f)

	// Two receipts on one bill, taxed GST + FT on the bill, with withholding: the 3% FT goes into
	// stock (as a price difference would).
	poA := approvedOrder(t, f, v, 4, purchase.OrderLineInput{ItemID: nut.ID, Qty: dec.I(10), UnitPrice: dec.I(100)})
	poB := approvedOrder(t, f, v, 4, purchase.OrderLineInput{ItemID: bolt.ID, Qty: dec.I(5), UnitPrice: dec.I(40)})
	gA := receiveGoods(t, f, purchase.ReceiveInput{OrderID: poA.ID, Date: testkit.Day(5)})
	gB := receiveGoods(t, f, purchase.ReceiveInput{OrderID: poB.ID, Date: testkit.Day(5)})
	nutBefore, boltBefore := f.StockValue(nut.ID), f.StockValue(bolt.ID)
	multi, err := s.BillReceipts(f.Ctx, purchase.BillReceiptsInput{Date: testkit.Day(6), WithholdingCodeID: &ts.wht.ID,
		Lines: []purchase.BillGRNLine{
			{GRNLineID: gA.Lines[0].ID, TaxGroupID: group(ts.g17ft)},
			{GRNLineID: gB.Lines[0].ID, TaxGroupID: group(ts.g17ft)},
		}})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "multi subtotal", multi.Subtotal, "1200")
	testkit.Eq(t, "multi tax", multi.Tax, "240")                  // 20% of 1,200
	testkit.Eq(t, "multi withholding", multi.Withholding, "64.8") // 4.5% of 1,440
	testkit.Eq(t, "multi payable", multi.Payable, "1375.2")
	testkit.Eq(t, "FT into nut stock", f.StockValue(nut.ID).Sub(nutBefore), "30")
	testkit.Eq(t, "FT into bolt stock", f.StockValue(bolt.ID).Sub(boltBefore), "6")
	testkit.Eq(t, "input tax", f.AccountBalance("1450"), "374")
	ts.check(t, f)

	if _, err := s.CancelBill(f.Ctx, purchase.CancelInput{ID: multi.BillID, Reason: "billed twice"}); err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "input tax after cancel", f.AccountBalance("1450"), "170")
	testkit.Eq(t, "withholding after cancel", f.AccountBalance("2310"), "0")
	testkit.Eq(t, "nut stock back", f.StockValue(nut.ID), nutBefore.String())
	testkit.Eq(t, "bolt stock back", f.StockValue(bolt.ID), boltBefore.String())
	testkit.Eq(t, "GRNI back", f.AccountBalance("2110"), "-1200")
	ts.check(t, f)
}
