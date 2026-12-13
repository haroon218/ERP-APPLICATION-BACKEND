package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/platform/auth"
)

// setModules writes a company's module switches the way the platform operator does and drops the
// cached permissions of the tenant.
func (a *api) setModules(tn tenant, companyID uuid.UUID, modules string) {
	a.t.Helper()
	if _, err := a.db.Owner.Exec(context.Background(),
		`UPDATE core.companies SET settings = jsonb_set(settings, '{modules}', $2::jsonb) WHERE id = $1`, companyID, modules); err != nil {
		a.t.Fatal(err)
	}
	a.authSvc.InvalidateTenant(tn.TenantID)
}

func (s session) me(t *testing.T) auth.Me {
	t.Helper()
	r := s.do(http.MethodGet, "/api/v1/auth/me", nil)
	want(t, r, http.StatusOK)
	var me auth.Me
	r.json(t, &me)
	return me
}

// ADR-0032: a module the platform switched off for a company is gone for everyone in that company,
// the owner included: its endpoints answer 403 and /auth/me reports its permissions denied.
func TestModuleSwitchesLimitTheCompany(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Modules")
	owner := a.ownerSession(tn)
	_, cashierEmail := a.createUser(owner, tn, "cashier")
	tok, r := a.login(tn.Slug, cashierEmail, password)
	want(t, r, http.StatusOK)
	cashier := session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}

	// No modules object (every company made before the switches): everything is on.
	want(t, owner.do(http.MethodGet, "/api/v1/pos/terminals", nil), http.StatusOK)
	want(t, cashier.do(http.MethodGet, "/api/v1/pos/terminals", nil), http.StatusOK)
	want(t, owner.do(http.MethodGet, "/api/v1/hr/employees", nil), http.StatusOK)

	// POS and HR off. quick_flows cannot be switched off; purchase_advanced is not named, so it stays on.
	a.setModules(tn, tn.CompanyID, `{"pos": false, "hr": false, "quick_flows": false}`)
	for name, s := range map[string]session{"owner": owner, "cashier": cashier} {
		for _, c := range []struct{ method, path string }{
			{http.MethodGet, "/api/v1/pos/terminals"},
			{http.MethodPost, "/api/v1/pos/shifts"},
			{http.MethodGet, "/api/v1/reports/dashboards/cashier"},
		} {
			r := s.do(c.method, c.path, map[string]any{})
			if r.status != http.StatusForbidden {
				t.Fatalf("%s %s %s with POS off: status %d; body %s", name, c.method, c.path, r.status, r.body)
			}
		}
		want(t, s.do(http.MethodGet, "/api/v1/inventory/items", nil), http.StatusOK)
	}
	wantCode(t, owner.do(http.MethodGet, "/api/v1/hr/employees", nil), http.StatusForbidden, "forbidden")
	want(t, owner.do(http.MethodGet, "/api/v1/purchase/orders", nil), http.StatusOK)

	me := owner.me(t)
	if !slices.Equal(me.Permissions, []string{"*"}) {
		t.Fatalf("owner permissions: %v", me.Permissions)
	}
	for _, p := range []string{"pos.sale.create", "pos.shift.open", "reports.pos.view", "hr.employee.view", core.PermCompanyCreate} {
		if !slices.Contains(me.DeniedPermissions, p) {
			t.Errorf("owner /auth/me does not deny %s", p)
		}
	}
	for _, p := range []string{"sales.quick_sale.post", "purchase.order.view", "acct.receipt.post", "reports.sales.view"} {
		if slices.Contains(me.DeniedPermissions, p) {
			t.Errorf("owner /auth/me denies %s, which no switched-off module owns", p)
		}
	}
	me = cashier.me(t)
	for _, p := range me.Permissions {
		if strings.HasPrefix(p, "pos.") || p == "reports.pos.view" {
			t.Errorf("cashier /auth/me still lists %s with POS off", p)
		}
	}
	if !slices.Contains(me.Permissions, "sales.quick_sale.post") || len(me.DeniedPermissions) != 0 {
		t.Fatalf("cashier /auth/me: %+v", me)
	}

	// Without a company the answer is tenant-wide: no company, no module switch.
	none := owner
	none.company = ""
	me = none.me(t)
	if !slices.Contains(me.DeniedPermissions, core.PermCompanyCreate) {
		t.Fatalf("tenant-level /auth/me does not deny company creation: %v", me.DeniedPermissions)
	}
	for _, p := range me.DeniedPermissions {
		if !auth.PlatformOnly(p) && !auth.OperatorManaged(p) {
			t.Errorf("tenant-level /auth/me denies %s, which no module switch reaches without a company", p)
		}
	}

	// Roles are tenant-wide: the cashier role is still handed out while this company has POS off.
	a.createUser(owner, tn, "cashier")

	// The switches are per company: another company of the tenant keeps POS.
	c2 := a.addCompany(tn, core.CompanyInput{Code: "TWO", Name: "Second Shop"})
	other := owner
	other.company = c2.ID.String()
	want(t, other.do(http.MethodGet, "/api/v1/pos/terminals", nil), http.StatusOK)

	// Switched back on.
	a.setModules(tn, tn.CompanyID, `{"pos": true, "hr": false}`)
	want(t, owner.do(http.MethodGet, "/api/v1/pos/terminals", nil), http.StatusOK)
	want(t, cashier.do(http.MethodGet, "/api/v1/pos/terminals", nil), http.StatusOK)
}

// ADR-0032: only the platform operator adds companies and sets module switches.
func TestCompanyCreationAndModulesArePlatformOnly(t *testing.T) {
	a := newAPI(t)
	ctx := context.Background()
	tn := a.provision("PlatformOnly")
	owner := a.ownerSession(tn)
	admin := a.adminSession(tn)

	wantCode(t, owner.do(http.MethodPost, "/api/v1/companies", map[string]any{"code": "NEW", "name": "New Co"}),
		http.StatusForbidden, "forbidden")

	// The role editor does not offer it and a role cannot carry it.
	r := owner.do(http.MethodGet, "/api/v1/permissions", nil)
	want(t, r, http.StatusOK)
	var perms struct {
		Items []string `json:"items"`
	}
	r.json(t, &perms)
	if slices.Contains(perms.Items, core.PermCompanyCreate) || !slices.Contains(perms.Items, core.PermCompanyEdit) {
		t.Fatalf("role editor permissions: %d items, company create listed: %v", len(perms.Items), slices.Contains(perms.Items, core.PermCompanyCreate))
	}
	wantCode(t, admin.do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "maker", "name": "Company maker",
		"permissions": []string{core.PermCompanyView, core.PermCompanyCreate}}), http.StatusUnprocessableEntity, "invalid_input")

	// A grant left from before the rule (migration 0094 deletes these) gives nothing.
	r = admin.do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "legacy", "name": "Legacy admin",
		"permissions": []string{core.PermCompanyView, core.PermCompanyEdit}})
	want(t, r, http.StatusCreated)
	var legacy core.Role
	r.json(t, &legacy)
	_, legacyEmail := a.createUser(owner, tn, "legacy")
	if _, err := a.db.Owner.Exec(ctx, `INSERT INTO core.role_permissions (tenant_id, role_id, permission) VALUES ($1, $2, $3)`,
		tn.TenantID, legacy.ID, core.PermCompanyCreate); err != nil {
		t.Fatal(err)
	}
	a.authSvc.InvalidateTenant(tn.TenantID)
	ltok, r := a.login(tn.Slug, legacyEmail, password)
	want(t, r, http.StatusOK)
	old := session{a: a, token: ltok.AccessToken, company: tn.CompanyID.String()}
	wantCode(t, old.do(http.MethodPost, "/api/v1/companies", map[string]any{"code": "OLD", "name": "Old Way"}), http.StatusForbidden, "forbidden")
	if me := old.me(t); slices.Contains(me.Permissions, core.PermCompanyCreate) {
		t.Fatalf("a stale role row grants company creation: %v", me.Permissions)
	}

	// The account admin still edits company details, but settings.modules stays as the
	// console set it: switches change only through the platform route.
	a.setModules(tn, tn.CompanyID, `{"pos": false}`)
	update := func(companyID uuid.UUID, settings string) core.Company {
		t.Helper()
		r := owner.do(http.MethodGet, "/api/v1/companies/"+companyID.String(), nil)
		want(t, r, http.StatusOK)
		var c core.Company
		r.json(t, &c)
		r = owner.do(http.MethodPut, "/api/v1/companies/"+companyID.String(), map[string]any{
			"name": c.Name + " Renamed", "timezone": c.Timezone, "fiscal_year_start_month": c.FiscalYearStartMonth,
			"settings": json.RawMessage(settings), "version": c.Version,
		})
		want(t, r, http.StatusOK)
		var out core.Company
		r.json(t, &out)
		if out.Name != c.Name+" Renamed" {
			t.Fatalf("name not saved: %s", r.body)
		}
		return out
	}
	c := update(tn.CompanyID, `{"modules": {"pos": true, "wms": false}, "print_footer": "Thanks"}`)
	var got struct {
		Modules     map[string]bool `json:"modules"`
		PrintFooter string          `json:"print_footer"`
	}
	if err := json.Unmarshal(c.Settings, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Modules) != 1 || got.Modules["pos"] || got.PrintFooter != "Thanks" {
		t.Fatalf("settings after a tenant edit: %s", c.Settings)
	}
	want(t, owner.do(http.MethodGet, "/api/v1/pos/terminals", nil), http.StatusForbidden)

	// A company without switches does not get any from a tenant edit.
	c2 := a.addCompany(tn, core.CompanyInput{Code: "OPEN", Name: "Open Co"})
	c2 = update(c2.ID, `{"modules": {"pos": false}}`)
	if strings.Contains(string(c2.Settings), "modules") {
		t.Fatalf("a tenant edit added module switches: %s", c2.Settings)
	}
}
