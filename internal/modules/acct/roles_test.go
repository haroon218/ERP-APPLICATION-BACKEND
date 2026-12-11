package acct_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// roleAccount returns the company default account of a role.
func roleAccount(t *testing.T, f *testkit.Fixture, role string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		id, err = acct.AccountForRole(ctx, tx, f.CompanyID, role)
		return err
	})
	return id
}

// auditRows counts audit rows of an entity type with an action.
func auditRows(t *testing.T, f *testkit.Fixture, entity, action string) int {
	t.Helper()
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit.audit_log WHERE company_id = $1 AND entity = $2 AND action = $3`,
			f.CompanyID, entity, action).Scan(&n)
	})
	return n
}

// TestSetAccountRole: PUT /acct/account-roles/{role} moves a role to another account of the same
// type, writes an audit row, refuses unknown roles, wrong types and sub-ledger roles with postings,
// and takes item-category overrides.
func TestSetAccountRole(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	meezan := must(s.CreateAccount(f.Ctx, acct.AccountInput{CompanyID: f.CompanyID, Code: "1220", Name: "Meezan Bank", Type: "asset", Subtype: "bank"}))

	m := must(s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: acct.RoleBank, AccountID: &meezan.ID, Reason: "new main bank"}))
	if m.AccountID != meezan.ID || m.AccountCode != "1220" {
		t.Fatalf("mapping: %+v", m)
	}
	if got := roleAccount(t, f, acct.RoleBank); got != meezan.ID {
		t.Fatalf("bank role now maps to %s, want %s", got, meezan.ID)
	}
	if n := auditRows(t, f, "acct.account_role", "update"); n != 1 {
		t.Fatalf("audit rows: %d, want 1", n)
	}
	// Postings by role use the new account from now on.
	if err := postOn(f, day(3), acct.RoleBank, acct.RoleSales, "250"); err != nil {
		t.Fatal(err)
	}
	eq(t, "new bank account", f.AccountBalance("1220"), "250")
	// Setting the same account again changes nothing and is not audited.
	must(s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: acct.RoleBank, AccountCode: "1220"}))
	if n := auditRows(t, f, "acct.account_role", "update"); n != 1 {
		t.Fatalf("audit rows after a no-op: %d, want 1", n)
	}

	// Refusals.
	_, err := s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: acct.RoleBank, AccountCode: "6200"})
	wantCode(t, err, "type_mismatch")
	_, err = s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: "no_such_role", AccountCode: "1220"})
	wantCode(t, err, "role_not_found")
	_, err = s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: acct.RoleBank})
	wantCode(t, err, "account_required")
	_, err = s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: acct.RoleBank, AccountCode: "9999"})
	wantCode(t, err, "not_found")

	// A sub-ledger role cannot move once its account has postings (AR after a credit sale)...
	b := newBook(t, f)
	b.buyOnCredit(f.Vendor("Role Vendor"), "10", "100", 1, 30)
	cust := f.Customer("Role Customer", d("100000"), 10)
	b.sell(cust, "1", "300", 4, 14)
	must(s.CreateAccount(f.Ctx, acct.AccountInput{CompanyID: f.CompanyID, Code: "1301", Name: "Trade Debtors", Type: "asset", Subtype: "receivable"}))
	_, err = s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: acct.RoleAR, AccountCode: "1301"})
	wantCode(t, err, "role_locked")
	// ... but can while it has none (WIP has no postings here).
	wip2 := must(s.CreateAccount(f.Ctx, acct.AccountInput{CompanyID: f.CompanyID, Code: "1411", Name: "WIP – Line 2", Type: "asset", Subtype: "inventory"}))
	must(s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: acct.RoleWIP, AccountID: &wip2.ID}))
	if got := roleAccount(t, f, acct.RoleWIP); got != wip2.ID {
		t.Fatalf("wip role maps to %s, want %s", got, wip2.ID)
	}
	// A control role makes its new account a control account (separate company: I4 of the
	// invariants reads the default AR, AP and loan accounts by code).
	g := testkit.StandardCompany(t)
	gs := svc(g)
	loans := must(gs.CreateAccount(g.Ctx, acct.AccountInput{CompanyID: g.CompanyID, Code: "1311", Name: "Staff Loans", Type: "asset", Subtype: "receivable"}))
	must(gs.SetAccountRole(g.Ctx, acct.RoleInput{CompanyID: g.CompanyID, Role: acct.RoleLoansReceivable, AccountID: &loans.ID}))
	if a := must(gs.GetAccount(g.Ctx, g.CompanyID, loans.ID)); !a.IsControl {
		t.Fatal("the new loans account is not a control account")
	}

	// An item-category override: COGS of one category goes to its own account.
	catID := ids.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO inventory.item_categories (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, 'BEV', 'Beverages')`,
			catID, f.TenantID, f.CompanyID)
		return err
	})
	cogsBev := must(s.CreateAccount(f.Ctx, acct.AccountInput{CompanyID: f.CompanyID, Code: "5101", Name: "COGS – Beverages", Type: "expense", Subtype: "cogs"}))
	ov := must(s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: acct.RoleCOGS, CategoryID: &catID, AccountID: &cogsBev.ID}))
	if ov.CategoryID == nil || *ov.CategoryID != catID {
		t.Fatalf("override: %+v", ov)
	}
	if got := roleAccount(t, f, acct.RoleCOGS); got == cogsBev.ID {
		t.Fatal("the category override replaced the company default")
	}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: day(5), SourceType: "test.role", SourceID: ids.New(),
			Lines: []acct.Line{acct.Dr(acct.RoleCOGS, d("40")).WithItem(uuid.Nil, catID), acct.Cr(acct.RoleCash, d("40"))}})
		return err
	})
	eq(t, "COGS of the category", f.AccountBalance("5101"), "40")
	_, err = s.SetAccountRole(f.Ctx, acct.RoleInput{CompanyID: f.CompanyID, Role: acct.RoleCOGS, CategoryID: ptr(ids.New()), AccountID: &cogsBev.ID})
	wantCode(t, err, "category_not_found")
	f.AssertInvariants()

	// HTTP.
	c := client{t: t, h: s.Routes(), ctx: f.Ctx}
	out := c.ok("PUT", "/account-roles/"+acct.RoleBank, map[string]any{"account_code": "1200", "reason": "back to the old bank"}, http.StatusOK)
	if out["account_code"] != "1200" || out["role"] != acct.RoleBank {
		t.Fatalf("PUT account role: %v", out)
	}
	rec, body := c.do("PUT", "/account-roles/nope", map[string]any{"account_code": "1200"})
	if rec.Code != http.StatusNotFound || body["code"] != "role_not_found" {
		t.Fatalf("unknown role: %d %v", rec.Code, body)
	}
	viewer := client{t: t, h: c.h, ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{
		TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID, Permissions: map[string]bool{acct.PermAccountView: true},
	})}
	if rec, body := viewer.do("PUT", "/account-roles/"+acct.RoleBank, map[string]any{"account_code": "1220"}); rec.Code != http.StatusForbidden {
		t.Fatalf("remap without acct.account.edit: %d %v", rec.Code, body)
	}
}

func ptr[T any](v T) *T { return &v }
