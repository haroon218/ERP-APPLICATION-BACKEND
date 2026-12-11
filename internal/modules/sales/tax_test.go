package sales_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// salesTax is a company with output tax GST 17 % in the group GST17. Nothing is taxed until a line,
// an assignment or the company default names the group.
type salesTax struct {
	svc *tax.Service
	gst tax.Code
	g17 uuid.UUID
}

func setupSalesTax(t *testing.T, f *testkit.Fixture) salesTax {
	t.Helper()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tax.SeedCompany(ctx, tx, f.TenantID, f.CompanyID) })
	ts := salesTax{svc: &tax.Service{Pool: f.Pool}}
	var err error
	if ts.gst, err = ts.svc.CreateCode(f.Ctx, tax.CodeInput{Code: "GST", Name: "General Sales Tax", Rate: dec.I(17)}); err != nil {
		t.Fatal(err)
	}
	g, err := ts.svc.CreateGroup(f.Ctx, tax.GroupInput{Code: "GST17", Name: "GST 17%", CodeIDs: []uuid.UUID{ts.gst.ID}})
	if err != nil {
		t.Fatal(err)
	}
	ts.g17 = g.ID
	return ts
}

// setDefault sets (nil: clears) the company's default sales tax group.
func (ts salesTax) setDefault(t *testing.T, f *testkit.Fixture, group *uuid.UUID) {
	t.Helper()
	cur, err := ts.svc.GetSettings(f.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	cur.DefaultSalesGroupID = group
	if _, err := ts.svc.SaveSettings(f.Ctx, cur); err != nil {
		t.Fatal(err)
	}
}

// check compares the output tax in the register with Sales Tax Payable (2300) and checks the
// invariants.
func (ts salesTax) check(t *testing.T, f *testkit.Fixture) {
	t.Helper()
	f.AssertInvariants()
	sum, err := ts.svc.Summarise(f.Ctx, testkit.Day(1).AddDate(-1, 0, 0), testkit.Day(1).AddDate(2, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "register output tax = account 2300", sum.Output, f.AccountBalance("2300").Neg().String())
}

func (ts salesTax) entries(t *testing.T, f *testkit.Fixture, sourceID uuid.UUID) []tax.Entry {
	t.Helper()
	l, err := ts.svc.Register(f.Ctx, tax.RegisterFilter{SourceID: sourceID, Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	return l.Items
}

func sumEntries(es []tax.Entry) dec.Decimal {
	s := dec.Zero
	for _, e := range es {
		s = s.Add(e.Amount)
	}
	return s
}

func grp(id uuid.UUID) *uuid.UUID { return &id }

func yes() *bool { b := true; return &b }

// TestSalesTax_QuickSale: a sale without any tax set up posts as before; exclusive and inclusive
// prices; a discount on an inclusive line; the group on the line, from the company default, or
// explicitly none; an exempt customer; profit and commission on the amount without tax; the read
// model, an offline replay and the HTTP body.
func TestSalesTax_QuickSale(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f) // cost 60, price 100
	ts := setupSalesTax(t, f)
	ali := uuid.New()
	must(s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{Name: "Everyone", Rate: d("2")}))

	// No group anywhere: exactly the journal of a sale before tax existed.
	r0 := sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), Payments: cash("0"), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	eq(t, "untaxed total", r0.Total, "100")
	eq(t, "untaxed tax", r0.Tax, "0")
	if r0.PricesIncludeTax || len(r0.Taxes) != 0 || r0.Lines[0].TaxGroupID != uuid.Nil {
		t.Errorf("untaxed sale: %+v", r0)
	}
	if n := count(t, f, `SELECT count(*) FROM acct.journal_lines WHERE journal_id = $1`, r0.JournalID); n != 4 {
		t.Errorf("untaxed journal has %d lines, want cash, sales, cogs, inventory", n)
	}
	if n := count(t, f, `SELECT count(*) FROM acct.tax_entries WHERE source_id = $1`, r0.ID); n != 0 {
		t.Errorf("untaxed sale wrote %d register entries", n)
	}
	eq(t, "2300 untouched", f.AccountBalance("2300"), "0")

	// Exclusive, the group on the line: 2 × 100 + 17 % = 234. Profit and commission on the 200.
	r1 := sell(t, f, s, sales.SaleInput{SalespersonID: ali, Date: testkit.Day(2), Payments: cash("0"),
		Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("2"), TaxGroupID: grp(ts.g17)}}})
	eq(t, "subtotal", r1.Subtotal, "200")
	eq(t, "tax", r1.Tax, "34")
	eq(t, "total", r1.Total, "234")
	eq(t, "paid", r1.Paid, "234")
	eq(t, "line without tax", r1.Lines[0].LineTotal, "200")
	eq(t, "line tax", r1.Lines[0].TaxAmount, "34")
	eq(t, "profit on the net amount", r1.Profit, "80")
	if r1.Lines[0].TaxGroupID != ts.g17 || r1.PricesIncludeTax {
		t.Errorf("line group %s, inclusive %v", r1.Lines[0].TaxGroupID, r1.PricesIncludeTax)
	}
	if len(r1.Taxes) != 1 || r1.Taxes[0].Code != "GST" {
		t.Fatalf("taxes per code: %+v", r1.Taxes)
	}
	eq(t, "GST base", r1.Taxes[0].Base, "200")
	eq(t, "GST amount", r1.Taxes[0].Amount, "34")
	eq(t, "commission on the net amount", scalar(t, f, `SELECT sum(amount) FROM sales.commissions WHERE invoice_line_id = $1`, r1.Lines[0].ID), "4")
	es := ts.entries(t, f, r1.ID)
	if len(es) != 1 {
		t.Fatalf("register entries %d", len(es))
	}
	if es[0].Direction != tax.DirectionOutput || es[0].SourceType != sales.SrcInvoice || es[0].SourceLineID != r1.Lines[0].ID || es[0].JournalID != r1.JournalID {
		t.Errorf("register entry %+v", es[0])
	}
	eq(t, "entry base", es[0].Base, "200")
	eq(t, "entry amount", es[0].Amount, "34")
	eq(t, "cash", f.AccountBalance("1100"), "100334")
	eq(t, "sales", f.AccountBalance("4100"), "-300")
	eq(t, "sales tax payable", f.AccountBalance("2300"), "-34")
	eq(t, "stored tax total", scalar(t, f, `SELECT tax_total FROM sales.invoices WHERE id = $1 AND doc_date = $2`, r1.ID, testkit.Day(2)), "34")
	if n := count(t, f, `SELECT count(*) FROM sales.invoice_lines WHERE id = $1 AND tax_group_id = $2 AND tax_amount = 34 AND line_total = 200`, r1.Lines[0].ID, ts.g17); n != 1 {
		t.Error("stored line")
	}

	// Prices include tax (the document says so), the group from the company default: 117 is
	// 100 + 17. The unit price stays as entered; revenue, line total and profit are net.
	ts.setDefault(t, f, &ts.g17)
	r2 := sell(t, f, s, sales.SaleInput{SalespersonID: ali, Date: testkit.Day(2), PricesIncludeTax: yes(), Payments: cash("0"),
		Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("117")}}})
	eq(t, "inclusive total", r2.Total, "117")
	eq(t, "inclusive tax", r2.Tax, "17")
	eq(t, "inclusive subtotal is net", r2.Subtotal, "100")
	eq(t, "unit price as entered", r2.Lines[0].UnitPrice, "117")
	eq(t, "line net", r2.Lines[0].LineTotal, "100")
	eq(t, "profit on net", r2.Lines[0].Profit, "40")
	if !r2.PricesIncludeTax || r2.Lines[0].TaxGroupID != ts.g17 {
		t.Errorf("inclusive %v, group %s", r2.PricesIncludeTax, r2.Lines[0].TaxGroupID)
	}
	eq(t, "stored line total", scalar(t, f, `SELECT line_total FROM sales.invoice_lines WHERE id = $1`, r2.Lines[0].ID), "100")
	eq(t, "stored profit", scalar(t, f, `SELECT profit FROM sales.invoice_lines WHERE id = $1`, r2.Lines[0].ID), "40")
	eq(t, "commission on net", scalar(t, f, `SELECT sum(amount) FROM sales.commissions WHERE invoice_line_id = $1`, r2.Lines[0].ID), "2")
	eq(t, "sales", f.AccountBalance("4100"), "-400")
	eq(t, "sales tax payable", f.AccountBalance("2300"), "-51")

	// An inclusive line with a discount: 2 × 117 − 34 = 200 with tax, 170.94 without.
	r2b := sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), PricesIncludeTax: yes(), Payments: cash("0"),
		Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("2"), UnitPrice: p("117"), Discount: d("34")}}})
	eq(t, "discounted total", r2b.Total, "200")
	eq(t, "discounted tax", r2b.Tax, "29.06")
	eq(t, "discounted subtotal", r2b.Subtotal, "204.94")
	eq(t, "discount", r2b.Discount, "34")
	eq(t, "discounted line net", r2b.Lines[0].LineTotal, "170.94")
	eq(t, "discounted profit", r2b.Profit, "50.94")
	eq(t, "sales", f.AccountBalance("4100"), "-604.94")
	eq(t, "sales discounts", f.AccountBalance("4120"), "34")
	eq(t, "sales tax payable", f.AccountBalance("2300"), "-80.06")

	// On credit: one line explicitly without tax (the zero uuid), one under the default.
	cara := f.Customer("Cara", d("10000"), 30)
	r3 := sell(t, f, s, sales.SaleInput{CustomerID: cara, Date: testkit.Day(3), Lines: []sales.SaleLine{
		{ItemID: w.ID, Qty: d("1"), TaxGroupID: grp(uuid.Nil)}, {ItemID: w.ID, Qty: d("1")}}})
	eq(t, "credit total", r3.Total, "217")
	eq(t, "credit tax", r3.Tax, "17")
	eq(t, "no-tax line", r3.Lines[0].TaxAmount, "0")
	if r3.Lines[0].TaxGroupID != uuid.Nil || r3.Lines[1].TaxGroupID != ts.g17 {
		t.Errorf("groups %s %s", r3.Lines[0].TaxGroupID, r3.Lines[1].TaxGroupID)
	}
	if n := count(t, f, `SELECT count(*) FROM sales.invoice_lines WHERE id = $1 AND tax_group_id IS NULL AND tax_amount = 0`, r3.Lines[0].ID); n != 1 {
		t.Error("the line without tax stores no group")
	}
	eq(t, "cara owes the tax", f.PartyBalance(cara, "ar"), "217")
	es = ts.entries(t, f, r3.ID)
	if len(es) != 1 || es[0].SourceLineID != r3.Lines[1].ID || es[0].PartyID != cara {
		t.Errorf("register entries %+v", es)
	}

	// An exempt customer keeps the group (the register shows an exempt supply) and pays no tax.
	dina := f.Customer("Dina", d("10000"), 30)
	must(ts.svc.SaveAssignment(f.Ctx, tax.Assignment{TargetType: tax.TargetParty, TargetID: dina, Exempt: true, ExemptionRef: "EX-1"}))
	r4 := sell(t, f, s, sales.SaleInput{CustomerID: dina, Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	eq(t, "exempt total", r4.Total, "100")
	eq(t, "exempt tax", r4.Tax, "0")
	if r4.Lines[0].TaxGroupID != ts.g17 {
		t.Errorf("exempt line group %s", r4.Lines[0].TaxGroupID)
	}
	es = ts.entries(t, f, r4.ID)
	if len(es) != 1 || es[0].Treatment != tax.TreatmentExempt {
		t.Fatalf("exempt register entries %+v", es)
	}
	eq(t, "exempt base", es[0].Base, "100")
	eq(t, "exempt amount", es[0].Amount, "0")
	eq(t, "sales tax payable", f.AccountBalance("2300"), "-97.06")

	// The invoice read model and an offline replay carry the tax.
	inv := must(s.GetInvoice(f.Ctx, r1.ID))
	eq(t, "read tax", inv.Tax, "34")
	eq(t, "read line tax", inv.Lines[0].TaxAmount, "34")
	if inv.Lines[0].TaxGroupID != ts.g17 || len(inv.Taxes) != 1 {
		t.Errorf("read model %+v", inv)
	}
	client := uuid.New()
	first := sell(t, f, s, sales.SaleInput{Date: testkit.Day(4), Payments: cash("0"), ClientUUID: client, Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	again := sell(t, f, s, sales.SaleInput{Date: testkit.Day(4), Payments: cash("0"), ClientUUID: client, Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	if !again.Replayed || again.ID != first.ID {
		t.Fatal("not replayed")
	}
	eq(t, "replayed tax", again.Tax, "17")
	eq(t, "replayed total", again.Total, "117")
	eq(t, "replayed line tax", again.Lines[0].TaxAmount, "17")

	// Over HTTP: the fields decode, the zero uuid included.
	h := s.Routes()
	post := func(body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		_ = json.NewEncoder(&buf).Encode(body)
		req := httptest.NewRequest(http.MethodPost, "/quick-sales", &buf).WithContext(context.WithoutCancel(f.Ctx))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := post(map[string]any{"warehouse_id": f.WarehouseID, "date": "2027-01-05", "prices_include_tax": true,
		"payments": []map[string]any{{"method": "cash", "amount": "0"}},
		"lines":    []map[string]any{{"item_id": w.ID, "qty": "1", "unit_price": "117", "tax_group_id": ts.g17}}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("quick sale: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Tax   dec.Decimal `json:"tax_total"`
		Total dec.Decimal `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	eq(t, "http tax", body.Tax, "17")
	eq(t, "http total", body.Total, "117")
	rec = post(map[string]any{"warehouse_id": f.WarehouseID, "date": "2027-01-05",
		"payments": []map[string]any{{"method": "cash", "amount": "0"}},
		"lines":    []map[string]any{{"item_id": w.ID, "qty": "1", "tax_group_id": uuid.Nil}}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("quick sale without tax: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	eq(t, "http no tax", body.Tax, "0")
	eq(t, "http no-tax total", body.Total, "100")

	ts.check(t, f)
}

// TestSalesTax_ReturnsAndCancel: a return gives back its share of the invoice's tax, the last part
// takes what is left; a walk-in refund equals what was paid; a cancellation reverses the tax in the
// register under the invoice.
func TestSalesTax_ReturnsAndCancel(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f)
	ts := setupSalesTax(t, f)
	ts.setDefault(t, f, &ts.g17)
	omar := f.Customer("Omar", d("100000"), 30)

	inv := sell(t, f, s, sales.SaleInput{CustomerID: omar, Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("3")}}})
	eq(t, "invoice total", inv.Total, "351")
	eq(t, "invoice tax", inv.Tax, "51")

	// 1 of 3 back: 100 and a third of the tax.
	r1 := must(s.CreateReturn(f.Ctx, sales.ReturnInput{InvoiceID: inv.ID, Date: testkit.Day(3), Lines: []sales.ReturnLine{{InvoiceLineID: inv.Lines[0].ID, Qty: d("1")}}}))
	f.AssertInvariants()
	eq(t, "return 1 tax", r1.Tax, "17")
	eq(t, "return 1 total", r1.Total, "117")
	eq(t, "return 1 off the invoice", r1.InvoiceLess, "117")
	eq(t, "return 1 cost", r1.CostTotal, "60")
	es := ts.entries(t, f, r1.ID)
	if len(es) != 1 || es[0].SourceType != sales.SrcReturn || es[0].JournalID != r1.JournalID {
		t.Fatalf("return 1 register %+v", es)
	}
	eq(t, "return 1 entry", es[0].Amount, "-17")
	eq(t, "return 1 entry base", es[0].Base, "-100")
	if n := count(t, f, `SELECT count(*) FROM sales.sales_return_lines WHERE id = $1 AND sales_return_id = $2 AND tax_amount = 17 AND line_total = 100`,
		es[0].SourceLineID, r1.ID); n != 1 {
		t.Error("the entry belongs to the return line")
	}
	eq(t, "stored return tax", scalar(t, f, `SELECT tax_total FROM sales.sales_returns WHERE id = $1`, r1.ID), "17")
	eq(t, "returned amount stays net", scalar(t, f, `SELECT returned_amount FROM sales.invoice_lines WHERE id = $1`, inv.Lines[0].ID), "100")
	eq(t, "omar", f.PartyBalance(omar, "ar"), "234")
	eq(t, "sales tax payable", f.AccountBalance("2300"), "-34")
	eq(t, "sales returns", f.AccountBalance("4110"), "100")

	// The other 2: exactly the rest of the tax.
	r2 := must(s.CreateReturn(f.Ctx, sales.ReturnInput{InvoiceID: inv.ID, Date: testkit.Day(4), Lines: []sales.ReturnLine{{InvoiceLineID: inv.Lines[0].ID, Qty: d("2")}}}))
	f.AssertInvariants()
	eq(t, "return 2 tax", r2.Tax, "34")
	eq(t, "return 2 total", r2.Total, "234")
	eq(t, "omar settled", f.PartyBalance(omar, "ar"), "0")
	eq(t, "no tax left", f.AccountBalance("2300"), "0")
	eq(t, "register nets to zero", sumEntries(append(append(ts.entries(t, f, inv.ID), ts.entries(t, f, r1.ID)...), ts.entries(t, f, r2.ID)...)), "0")

	// Walk-in, prices with tax: the refund is what was paid.
	walk := sell(t, f, s, sales.SaleInput{Date: testkit.Day(5), PricesIncludeTax: yes(), Payments: cash("0"),
		Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("117")}}})
	rw := must(s.CreateReturn(f.Ctx, sales.ReturnInput{InvoiceID: walk.ID, Date: testkit.Day(5), Lines: []sales.ReturnLine{{InvoiceLineID: walk.Lines[0].ID, Qty: d("1")}}}))
	f.AssertInvariants()
	eq(t, "walk-in refund", rw.Refunded, "117")
	eq(t, "walk-in return tax", rw.Tax, "17")
	eq(t, "no tax left", f.AccountBalance("2300"), "0")

	// Cancel: the tax comes off in the register, under the invoice, dated the cancellation.
	c := sell(t, f, s, sales.SaleInput{CustomerID: omar, Date: testkit.Day(6), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("2")}}})
	eq(t, "to cancel", c.Total, "234")
	eq(t, "tax before cancel", f.AccountBalance("2300"), "-34")
	if err := s.CancelInvoice(f.Ctx, sales.CancelInput{InvoiceID: c.ID, Date: testkit.Day(7), Reason: "wrong customer"}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	eq(t, "tax after cancel", f.AccountBalance("2300"), "0")
	eq(t, "omar after cancel", f.PartyBalance(omar, "ar"), "0")
	es = ts.entries(t, f, c.ID)
	if len(es) != 2 {
		t.Fatalf("cancel register %+v", es)
	}
	eq(t, "cancel nets to zero", sumEntries(es), "0")
	for _, e := range es {
		if e.Amount.IsNegative() && !e.Date.Equal(testkit.Day(7)) {
			t.Errorf("reversal dated %s", e.Date)
		}
	}

	ts.check(t, f)
}

// TestSalesTax_ReturnWithoutInvoice: the tax given back is what a sale on the return date would
// charge (the rate in force then), with or without tax in the price, or none.
func TestSalesTax_ReturnWithoutInvoice(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f)
	ts := setupSalesTax(t, f)
	ts.setDefault(t, f, &ts.g17)
	must(ts.svc.AddRate(f.Ctx, tax.RateInput{CodeID: ts.gst.ID, EffectiveFrom: testkit.Day(10), Rate: d("18")}))

	in := sales.NoInvoiceReturnInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Reason: "receipt lost",
		Lines: []sales.NoInvoiceReturnLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("100")}}}

	// Before the new rate: 17 %.
	in.Date = testkit.Day(5)
	r := must(s.CreateReturnWithoutInvoice(f.Ctx, in))
	f.AssertInvariants()
	eq(t, "17% tax", r.Tax, "17")
	eq(t, "17% refund", r.Refunded, "117")
	eq(t, "line net", r.Lines[0].LineTotal, "100")
	eq(t, "line tax", r.Lines[0].TaxAmount, "17")
	if r.Lines[0].TaxGroupID != ts.g17 {
		t.Errorf("line group %s", r.Lines[0].TaxGroupID)
	}

	// After it: 18 %.
	in.Date = testkit.Day(12)
	r = must(s.CreateReturnWithoutInvoice(f.Ctx, in))
	f.AssertInvariants()
	eq(t, "18% tax", r.Tax, "18")
	eq(t, "18% refund", r.Total, "118")
	es := ts.entries(t, f, r.ID)
	if len(es) != 1 || es[0].Direction != tax.DirectionOutput || es[0].SourceType != sales.SrcReturn {
		t.Fatalf("register %+v", es)
	}
	eq(t, "entry amount", es[0].Amount, "-18")
	eq(t, "entry base", es[0].Base, "-100")
	eq(t, "entry rate", es[0].Rate, "18")
	eq(t, "stored tax", scalar(t, f, `SELECT tax_total FROM sales.sales_returns WHERE id = $1`, r.ID), "18")

	// A price that includes tax refunds that price.
	in.PricesIncludeTax = yes()
	in.Lines = []sales.NoInvoiceReturnLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("118")}}
	r = must(s.CreateReturnWithoutInvoice(f.Ctx, in))
	f.AssertInvariants()
	eq(t, "inclusive refund", r.Total, "118")
	eq(t, "inclusive tax", r.Tax, "18")
	eq(t, "inclusive net", r.Lines[0].LineTotal, "100")

	// A line without tax.
	in.PricesIncludeTax = nil
	in.Lines = []sales.NoInvoiceReturnLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("100"), TaxGroupID: grp(uuid.Nil)}}
	r = must(s.CreateReturnWithoutInvoice(f.Ctx, in))
	f.AssertInvariants()
	eq(t, "no tax", r.Tax, "0")
	eq(t, "no-tax refund", r.Total, "100")
	if n := count(t, f, `SELECT count(*) FROM acct.tax_entries WHERE source_id = $1`, r.ID); n != 0 {
		t.Errorf("register entries for a return without tax: %d", n)
	}

	eq(t, "cash", f.AccountBalance("1100"), "99547") // 100,000 − 117 − 118 − 118 − 100
	eq(t, "sales returns", f.AccountBalance("4110"), "400")
	eq(t, "tax given back", f.AccountBalance("2300"), "53")
	ts.check(t, f)
}

// TestSalesTax_QuotationOrderInvoice: quotations and orders carry tax in their totals; an order line
// keeps the group it resolved to (or none) through to the invoice; the credit check counts the tax;
// an order priced with tax is invoiced the same way; the lists show the tax.
func TestSalesTax_QuotationOrderInvoice(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f) // 100 in stock at 60
	ts := setupSalesTax(t, f)
	ts.setDefault(t, f, &ts.g17)
	omar := f.Customer("Omar", d("100000"), 30)

	q := must(s.CreateQuotation(f.Ctx, sales.QuotationInput{CompanyID: f.CompanyID, CustomerID: omar, Date: testkit.Day(1),
		Lines: []sales.OrderLine{{ItemID: w.ID, Qty: d("5")}}}))
	f.AssertInvariants() // nothing posted
	eq(t, "quotation tax", q.Tax, "85")
	eq(t, "quotation total", q.Total, "585")
	if n := count(t, f, `SELECT count(*) FROM sales.quotation_lines WHERE quotation_id = $1 AND tax_group_id = $2 AND tax_amount = 85 AND line_total = 500`, q.ID, ts.g17); n != 1 {
		t.Error("stored quotation line")
	}
	if n := count(t, f, `SELECT count(*) FROM sales.quotations WHERE id = $1 AND total = 585 AND tax_total = 85 AND NOT prices_include_tax`, q.ID); n != 1 {
		t.Error("stored quotation")
	}

	// A line explicitly without tax stays without tax on the invoice, whatever the default says.
	so0 := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: omar, WarehouseID: f.WarehouseID, Date: testkit.Day(2),
		Lines: []sales.OrderLine{{ItemID: w.ID, Qty: d("1"), TaxGroupID: grp(uuid.Nil)}}}))
	eq(t, "untaxed order", so0.Total, "100")
	eq(t, "untaxed order tax", so0.Tax, "0")
	must(s.DeliverOrder(f.Ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: so0.ID, Date: testkit.Day(3)}))
	i0 := must(s.InvoiceOrder(f.Ctx, sales.OrderInvoiceInput{CompanyID: f.CompanyID, OrderID: so0.ID, Date: testkit.Day(3)}))
	f.AssertInvariants()
	eq(t, "untaxed invoice", i0.Total, "100")
	eq(t, "untaxed invoice tax", i0.Tax, "0")
	if i0.Lines[0].TaxGroupID != uuid.Nil {
		t.Errorf("untaxed order line invoiced with group %s", i0.Lines[0].TaxGroupID)
	}

	// The credit check counts the tax: 585 is over a limit of 550 that 500 would fit in.
	tight := f.Customer("Tight", d("550"), 30)
	setCreditPolicy(f, tight, "block")
	_, err := s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: tight, WarehouseID: f.WarehouseID, Date: testkit.Day(3),
		Lines: []sales.OrderLine{{ItemID: w.ID, Qty: d("5")}}})
	wantCode(t, err, "credit_limit_exceeded")

	// The company stops charging tax by default: the quotation's lines keep the tax they were quoted
	// with, on the order and on the invoice.
	ts.setDefault(t, f, nil)
	so := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4), QuotationID: q.ID}))
	eq(t, "order tax", so.Tax, "85")
	eq(t, "order total", so.Total, "585")
	eq(t, "order line net", so.Lines[0].LineTotal, "500")
	eq(t, "order line tax", so.Lines[0].TaxAmount, "85")
	if so.Lines[0].TaxGroupID != ts.g17 {
		t.Errorf("order line group %s", so.Lines[0].TaxGroupID)
	}
	must(s.DeliverOrder(f.Ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(5)}))
	inv := must(s.InvoiceOrder(f.Ctx, sales.OrderInvoiceInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(5)}))
	f.AssertInvariants()
	eq(t, "invoice tax", inv.Tax, "85")
	eq(t, "invoice total", inv.Total, "585")
	eq(t, "invoice profit on net", inv.Profit, "200")
	if inv.Lines[0].TaxGroupID != ts.g17 {
		t.Errorf("invoice line group %s", inv.Lines[0].TaxGroupID)
	}
	eq(t, "omar", f.PartyBalance(omar, "ar"), "685")

	// An order priced with tax is invoiced the same way.
	so2 := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: omar, WarehouseID: f.WarehouseID, Date: testkit.Day(6),
		PricesIncludeTax: yes(), Lines: []sales.OrderLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("117"), TaxGroupID: grp(ts.g17)}}}))
	eq(t, "inclusive order", so2.Total, "117")
	eq(t, "inclusive order tax", so2.Tax, "17")
	eq(t, "inclusive order line", so2.Lines[0].LineTotal, "100")
	eq(t, "inclusive order price", so2.Lines[0].UnitPrice, "117")
	if !so2.PricesIncludeTax {
		t.Error("order prices include tax")
	}
	must(s.DeliverOrder(f.Ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: so2.ID, Date: testkit.Day(6)}))
	inv2 := must(s.InvoiceOrder(f.Ctx, sales.OrderInvoiceInput{CompanyID: f.CompanyID, OrderID: so2.ID, Date: testkit.Day(6)}))
	f.AssertInvariants()
	eq(t, "inclusive invoice", inv2.Total, "117")
	eq(t, "inclusive invoice tax", inv2.Tax, "17")
	eq(t, "inclusive invoice line", inv2.Lines[0].LineTotal, "100")
	if !inv2.PricesIncludeTax {
		t.Error("invoice prices include tax")
	}
	eq(t, "sales tax payable", f.AccountBalance("2300"), "-102")

	// The lists show the tax.
	orders, _, err := s.ListOrders(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID, CustomerID: omar})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range orders {
		if o.ID == so2.ID {
			found = true
			eq(t, "listed order tax", o.Tax, "17")
			eq(t, "listed order total", o.Total, "117")
		}
	}
	if !found {
		t.Error("order not listed")
	}
	quotes, _, err := s.ListQuotations(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID})
	if err != nil {
		t.Fatal(err)
	}
	if len(quotes) != 1 {
		t.Fatalf("quotations %d", len(quotes))
	}
	eq(t, "listed quotation tax", quotes[0].Tax, "85")

	ts.check(t, f)
}

// TestInstallmentsFollowAccountingReceipts: a receipt posted on the accounting screens (acct) settles
// installment open items, and the settlement hook keeps the plan's stored statuses in step.
func TestInstallmentsFollowAccountingReceipts(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f)
	k := f.Customer("Kamran", dec.Zero, 0)
	r := sell(t, f, s, sales.SaleInput{CustomerID: k, Date: testkit.Day(1), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("90")}},
		Installments: &sales.InstallmentInput{Frequency: "monthly", Count: 3}})
	plan := must(s.Installments(f.Ctx, r.ID, testkit.Day(1)))
	if len(plan.Installments) != 3 {
		t.Fatalf("installments %d", len(plan.Installments))
	}
	status := func(id uuid.UUID) string {
		var st string
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT status FROM sales.installments WHERE id = $1`, id).Scan(&st)
		})
		return st
	}

	// 3,500 oldest first: installment 1 paid, 500 of installment 2.
	a := &acct.Service{Pool: f.Pool}
	must(a.Receive(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: k, DocDate: acct.DateOf(testkit.Day(5)), Method: "cash", Amount: d("3500")}))
	f.AssertInvariants()
	if got := status(plan.Installments[0].ID); got != "paid" {
		t.Errorf("installment 1 is %s", got)
	}
	if got := status(plan.Installments[1].ID); got != "partly_paid" {
		t.Errorf("installment 2 is %s", got)
	}
	if got := status(plan.Installments[2].ID); got != "pending" {
		t.Errorf("installment 3 is %s", got)
	}
	eq(t, "balance", f.PartyBalance(k, "ar"), "5500")

	// The rest of installment 2.
	must(a.Receive(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: k, DocDate: acct.DateOf(testkit.Day(6)), Method: "cash", Amount: d("2500")}))
	if got := status(plan.Installments[1].ID); got != "paid" {
		t.Errorf("installment 2 is %s", got)
	}
	if got := status(plan.Installments[2].ID); got != "pending" {
		t.Errorf("installment 3 is %s", got)
	}

	// A payment to a vendor (ap side) leaves the plans alone.
	v := f.Vendor("Vic")
	must(a.Pay(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: v, DocDate: acct.DateOf(testkit.Day(7)), Method: "cash", Amount: d("10")}))
	if got := status(plan.Installments[2].ID); got != "pending" {
		t.Errorf("installment 3 after a vendor payment is %s", got)
	}
	f.AssertInvariants()
}
