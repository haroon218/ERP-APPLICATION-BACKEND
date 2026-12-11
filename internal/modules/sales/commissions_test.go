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
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// category creates an item category (parent may be uuid.Nil) and returns its id.
func category(f *testkit.Fixture, code string, parent uuid.UUID) uuid.UUID {
	id := uuid.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO inventory.item_categories (id, tenant_id, company_id, parent_id, code, name) VALUES ($1, $2, $3, $4, $5, $5)`,
			id, f.TenantID, f.CompanyID, nilIfZero(parent), code)
		return err
	})
	return id
}

func nilIfZero(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// commissionTotals checks the GL against the commission sub-ledger: 6120 Sales Commission and
// 2250 Commission Payable mirror each other and equal the sum of sales.commissions.
func commissionTotals(t *testing.T, f *testkit.Fixture, want string) {
	t.Helper()
	eq(t, "6120 Sales Commission", f.AccountBalance("6120"), want)
	eq(t, "2250 Commission Payable", f.AccountBalance("2250").Neg(), want)
	eq(t, "commission rows", scalar(t, f, `SELECT coalesce(sum(amount), 0) FROM sales.commissions WHERE company_id = $1`, f.CompanyID), want)
	f.AssertInvariants()
}

// TestCommissionsNetOfReturns: rules by salesperson, item and category (with a parent category),
// on revenue and on profit; accrual on posting; partial and full returns; cancellation; a
// profit-based line sold below cost; the report and its HTTP endpoint.
func TestCommissionsNetOfReturns(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	electronics := category(f, "ELEC", uuid.Nil)
	phones := category(f, "PHONES", electronics)
	w := widget(f) // cost 60, price 100, no category
	phone := f.Item(inventory.ItemInput{Name: "Phone", SalePrice: d("500"), CategoryID: phones})
	f.Stock(phone.ID, uuid.Nil, d("10"), dec.Zero, d("3000"))
	cable := f.Item(inventory.ItemInput{Name: "Cable", SalePrice: d("10")})
	f.Stock(cable.ID, uuid.Nil, d("50"), dec.Zero, d("250"))
	ali, bea := uuid.New(), uuid.New()

	// Everyone: 2 % of revenue. Ali: 10 % of profit on electronics (phones are a sub-category) and
	// 5 % of revenue on widgets. The first rule goes through HTTP.
	h := s.Routes()
	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf).WithContext(context.WithoutCancel(f.Ctx))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do(http.MethodPost, "/commission-rules", map[string]any{"name": "Everyone", "basis": "revenue", "rate": "2"}); rec.Code != http.StatusCreated {
		t.Fatalf("create rule: %d %s", rec.Code, rec.Body.String())
	}
	must(s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{SalespersonID: ali, CategoryID: electronics, Basis: "profit", Rate: d("10")}))
	must(s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{SalespersonID: ali, ItemID: w.ID, Rate: d("5")}))

	// Sale 1 by Ali: widgets 300 (5 % = 15), phones 1,000 with profit 400 (10 % = 40), cables 40 (2 % = 0.80).
	s1 := sell(t, f, s, sales.SaleInput{SalespersonID: ali, Date: testkit.Day(3), Payments: cash("0"), Lines: []sales.SaleLine{
		{ItemID: w.ID, Qty: d("3")}, {ItemID: phone.ID, Qty: d("2")}, {ItemID: cable.ID, Qty: d("4")}}})
	eq(t, "sale 1 profit", s1.Profit, "540") // 3 × 40 + 2 × 200 + 4 × 5
	commissionTotals(t, f, "55.80")
	if n := count(t, f, `SELECT count(*) FROM acct.journal_lines l JOIN acct.accounts a ON a.id = l.account_id WHERE l.journal_id = $1 AND a.code IN ('6120','2250')`, s1.JournalID); n != 4 {
		t.Errorf("commission lines in the invoice journal: %d, want 3 expense + 1 payable", n)
	}

	// Sale 2 by Bea: only the rule for everyone applies, phones included (2 % of 500 = 10).
	sell(t, f, s, sales.SaleInput{SalespersonID: bea, Date: testkit.Day(3), Payments: cash("0"), Lines: []sales.SaleLine{
		{ItemID: w.ID, Qty: d("1")}, {ItemID: phone.ID, Qty: d("1")}}})
	commissionTotals(t, f, "67.80")

	// Return 1 widget and 1 phone of sale 1: 5 % of 100 and 10 % of the phone's profit 200.
	must(s.CreateReturn(f.Ctx, sales.ReturnInput{InvoiceID: s1.ID, Date: testkit.Day(4), RefundMethod: "cash", Lines: []sales.ReturnLine{
		{InvoiceLineID: s1.Lines[0].ID, Qty: d("1")}, {InvoiceLineID: s1.Lines[1].ID, Qty: d("1")}}}))
	commissionTotals(t, f, "42.80")
	// The last phone: whatever is left on the line (20) comes back.
	must(s.CreateReturn(f.Ctx, sales.ReturnInput{InvoiceID: s1.ID, Date: testkit.Day(5), RefundMethod: "cash", Lines: []sales.ReturnLine{
		{InvoiceLineID: s1.Lines[1].ID, Qty: d("1")}}}))
	commissionTotals(t, f, "22.80")
	eq(t, "nothing left on the phone line", scalar(t, f, `SELECT sum(amount) FROM sales.commissions WHERE invoice_line_id = $1`, s1.Lines[1].ID), "0")

	// Sale 3 by Ali, cancelled: accrued 10, then reversed by the cancellation.
	s3 := sell(t, f, s, sales.SaleInput{SalespersonID: ali, Date: testkit.Day(6), Payments: cash("0"), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("2")}}})
	commissionTotals(t, f, "32.80")
	if err := s.CancelInvoice(f.Ctx, sales.CancelInput{InvoiceID: s3.ID, Date: testkit.Day(6), Reason: "wrong customer"}); err != nil {
		t.Fatal(err)
	}
	commissionTotals(t, f, "22.80")

	// Sale 4 by Ali: a phone below cost (250 against 300) earns a negative profit commission (−5).
	sell(t, f, s, sales.SaleInput{SalespersonID: ali, Date: testkit.Day(7), Payments: cash("0"), Lines: []sales.SaleLine{{ItemID: phone.ID, Qty: d("1"), UnitPrice: p("250")}}})
	commissionTotals(t, f, "17.80")

	// The report: Ali accrued 15 + 40 + 0.80 + 10 − 5 = 60.80 and gave back 5 + 20 + 20 + 10 = 55.
	rep := must(s.Commissions(f.Ctx, sales.CommissionFilter{From: testkit.Day(1), To: testkit.Day(31)}))
	if len(rep.Salespeople) != 2 {
		t.Fatalf("salespeople %+v", rep.Salespeople)
	}
	b, a := rep.Salespeople[0], rep.Salespeople[1]
	if b.SalespersonID != bea || a.SalespersonID != ali {
		t.Fatalf("order %+v", rep.Salespeople)
	}
	eq(t, "bea net", b.Net, "12")
	eq(t, "bea revenue base", b.RevenueBase, "600")
	eq(t, "ali accrued", a.Accrued, "60.80")
	eq(t, "ali reversed", a.Reversed, "-55")
	eq(t, "ali net", a.Net, "5.80")
	eq(t, "ali revenue base (net of returns)", a.RevenueBase, "240")
	eq(t, "ali profit base (net of returns)", a.ProfitBase, "-50")
	if a.Invoices != 3 || b.Invoices != 1 {
		t.Errorf("invoices: ali %d, bea %d", a.Invoices, b.Invoices)
	}
	eq(t, "report total = GL", rep.Total, "17.80")
	// Before the period nothing.
	empty := must(s.Commissions(f.Ctx, sales.CommissionFilter{To: testkit.Day(2)}))
	if len(empty.Salespeople) != 0 || !empty.Total.IsZero() {
		t.Errorf("before the sales: %+v", empty)
	}

	// Ali's entries over HTTP, two pages.
	rec := do(http.MethodGet, "/commissions?salesperson_id="+ali.String()+"&from=2027-01-01&to=2027-01-31&limit=5", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("commissions: %d %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Salespeople []sales.CommissionSummary `json:"salespeople"`
		Total       dec.Decimal               `json:"total"`
		Items       []sales.CommissionEntry   `json:"items"`
		NextCursor  string                    `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Salespeople) != 1 || len(page.Items) != 5 || page.NextCursor == "" {
		t.Fatalf("page 1: %d people, %d items, cursor %q", len(page.Salespeople), len(page.Items), page.NextCursor)
	}
	eq(t, "http total", page.Total, "5.80")
	sum := dec.Zero
	for _, e := range page.Items {
		sum = sum.Add(e.Amount)
	}
	rec = do(http.MethodGet, "/commissions?salesperson_id="+ali.String()+"&from=2027-01-01&to=2027-01-31&limit=5&cursor="+page.NextCursor, nil)
	page.Items, page.NextCursor = nil, ""
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 4 || page.NextCursor != "" {
		t.Fatalf("page 2: %d items, cursor %q", len(page.Items), page.NextCursor)
	}
	for _, e := range page.Items {
		sum = sum.Add(e.Amount)
	}
	eq(t, "entries add up to the net", sum, "5.80")
}

func TestCommissionRulesAndSeeder(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f)
	ali := uuid.New()

	r1 := must(s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{SalespersonID: ali, ItemID: w.ID, Rate: d("5")}))
	r2 := must(s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{SalespersonID: ali, ItemID: w.ID, Rate: d("7")}))
	if r2.Replaced != r1.ID {
		t.Errorf("the new rule should replace the old one of the same scope")
	}
	if rules := must(s.ListCommissionRules(f.Ctx, f.CompanyID, false)); len(rules) != 1 || !rules[0].Rate.Equal(d("7")) {
		t.Errorf("active rules %+v", rules)
	}
	if rules := must(s.ListCommissionRules(f.Ctx, f.CompanyID, true)); len(rules) != 2 {
		t.Errorf("all rules %d", len(rules))
	}
	_, err := s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{Rate: d("120")})
	wantCode(t, err, "bad_rate")
	_, err = s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{Rate: d("1"), Basis: "margin"})
	wantCode(t, err, "bad_basis")
	_, err = s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{Rate: d("1"), ItemID: w.ID, CategoryID: uuid.New()})
	wantCode(t, err, "bad_scope")
	_, err = s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{Rate: d("1"), CategoryID: uuid.New()})
	wantCode(t, err, "not_found")

	// 7 % of 300.
	sell(t, f, s, sales.SaleInput{SalespersonID: ali, Date: testkit.Day(2), Payments: cash("0"), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("3")}}})
	eq(t, "6120", f.AccountBalance("6120"), "21")
	if err := s.DeactivateCommissionRule(f.Ctx, f.CompanyID, r2.ID); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.DeactivateCommissionRule(f.Ctx, f.CompanyID, r2.ID), "not_found")
	// No rule, no commission; no salesperson, no commission.
	sell(t, f, s, sales.SaleInput{SalespersonID: ali, Date: testkit.Day(2), Payments: cash("0"), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	must(s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{Rate: d("3")}))
	sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), Payments: cash("0"), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	eq(t, "6120 unchanged", f.AccountBalance("6120"), "21")
	f.AssertInvariants()

	// Commission rows are append-only.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SAVEPOINT sp`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sales.commissions SET amount = 0 WHERE company_id = $1`, f.CompanyID); err == nil {
			t.Error("a commission row was updated")
		}
		_, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp`)
		return err
	})

	// The seeder maps the roles again when they are missing, and creates the accounts for a
	// company without a chart; it is idempotent and the accounting seeder still works after it.
	roleAccount := func(companyID uuid.UUID, role string) string {
		var code string
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT a.code FROM acct.account_roles r JOIN acct.accounts a ON a.id = r.account_id
				WHERE r.company_id = $1 AND r.role = $2 AND r.category_id IS NULL`, companyID, role).Scan(&code)
		})
		return code
	}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM acct.account_roles WHERE company_id = $1 AND role = $2`, f.CompanyID, sales.RoleCommissionPayable)
		return err
	})
	fresh := uuid.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := sales.SeedCompany(ctx, tx, f.TenantID, f.CompanyID); err != nil {
			return err
		}
		if err := sales.SeedCompany(ctx, tx, f.TenantID, f.CompanyID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.companies (id, tenant_id, code, name) VALUES ($1, $2, 'NEW', 'New Co')`, fresh, f.TenantID); err != nil {
			return err
		}
		if err := sales.SeedCompany(ctx, tx, f.TenantID, fresh); err != nil {
			return err
		}
		return acct.SeedCompany(ctx, tx, f.TenantID, fresh)
	})
	if c := roleAccount(f.CompanyID, sales.RoleCommissionPayable); c != "2250" {
		t.Errorf("payable role maps to %q", c)
	}
	if c := roleAccount(fresh, sales.RoleCommissionPayable); c != "2250" {
		t.Errorf("new company: payable role maps to %q", c)
	}
	if c := roleAccount(fresh, sales.RoleCommissionExpense); c != "6120" {
		t.Errorf("new company: expense role maps to %q", c)
	}
	if n := count(t, f, `SELECT count(*) FROM acct.accounts WHERE company_id = $1 AND code IN ('2250','6120')`, fresh); n != 2 {
		t.Errorf("new company: %d commission accounts", n)
	}
}
