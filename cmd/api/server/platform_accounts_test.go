package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/platform/auth"
)

// operatorBearer creates an operator, signs in with two factors and returns the bearer header.
func operatorBearer(t *testing.T, a *api) (map[string]string, uuid.UUID) {
	t.Helper()
	email := "console-" + uuid.NewString()[:8] + "@platform.test"
	r := a.do(http.MethodPost, "/api/v1/platform/admins", map[string]string{"email": email, "full_name": "Console", "password": password},
		map[string]string{"X-Platform-Token": platformToken})
	want(t, r, http.StatusCreated)
	var admin auth.PlatformAdmin
	r.json(t, &admin)
	r = a.do(http.MethodPost, "/api/v1/platform/auth/login", map[string]string{"email": email, "password": password}, nil)
	want(t, r, http.StatusOK)
	var res auth.LoginResult
	r.json(t, &res)
	r = a.do(http.MethodPost, "/api/v1/platform/auth/mfa/setup", map[string]string{"mfa_token": res.MFAToken}, nil)
	want(t, r, http.StatusOK)
	var enr auth.Enrollment
	r.json(t, &enr)
	r = a.do(http.MethodPost, "/api/v1/platform/auth/mfa/verify", map[string]string{"mfa_token": res.MFAToken, "code": totp(t, enr.Secret, a.authSvc.Now())}, nil)
	want(t, r, http.StatusOK)
	var tok auth.PlatformTokens
	r.json(t, &tok)
	return map[string]string{"Authorization": "Bearer " + tok.AccessToken}, admin.ID
}

func provisionWith(t *testing.T, a *api, slug string, extra map[string]any) core.ProvisionResult {
	t.Helper()
	body := map[string]any{"tenant_name": "Console " + slug, "slug": slug, "owner_name": "Owner", "owner_email": "owner@" + slug + ".test",
		"owner_password": password}
	for k, v := range extra {
		body[k] = v
	}
	r := a.do(http.MethodPost, "/api/v1/platform/tenants", body, map[string]string{"X-Platform-Token": platformToken})
	want(t, r, http.StatusCreated)
	var res core.ProvisionResult
	r.json(t, &res)
	return res
}

// storedModules reads core.companies.settings->'modules' as stored (nil when the key is absent).
func storedModules(t *testing.T, a *api, companyID uuid.UUID) map[string]bool {
	t.Helper()
	var raw []byte
	if err := a.db.Owner.QueryRow(context.Background(), `SELECT settings->'modules' FROM core.companies WHERE id = $1`, companyID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if raw == nil {
		return nil
	}
	var m map[string]bool
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestPlatformConsoleAccounts: the operator lists company accounts (newest first, keyset paged,
// searchable), provisions an account with chosen modules, lists its companies with their modules,
// adds a company and switches its modules. Tenant tokens and anonymous callers are refused.
func TestPlatformConsoleAccounts(t *testing.T) {
	a := newAPI(t)
	ctx := context.Background()
	static := map[string]string{"X-Platform-Token": platformToken}
	bearer, adminID := operatorBearer(t, a)

	// ---- the account list ----
	mark := "cons" + uuid.NewString()[:6]
	slugs := []string{mark + "-a", mark + "-b", mark + "-c"}
	made := map[string]core.ProvisionResult{}
	for _, s := range slugs {
		made[s] = provisionWith(t, a, s, nil)
	}
	wantCode(t, a.do(http.MethodGet, "/api/v1/platform/tenants", nil, nil), http.StatusForbidden, "forbidden")
	tok, r := a.login(slugs[0], "owner@"+slugs[0]+".test", password)
	want(t, r, http.StatusOK)
	want(t, a.do(http.MethodGet, "/api/v1/platform/tenants", nil, map[string]string{"Authorization": "Bearer " + tok.AccessToken}), http.StatusUnauthorized)

	list := func(query string, headers map[string]string) page[core.TenantSummary] {
		t.Helper()
		r := a.do(http.MethodGet, "/api/v1/platform/tenants?"+query, nil, headers)
		want(t, r, http.StatusOK)
		var p page[core.TenantSummary]
		r.json(t, &p)
		return p
	}
	p1 := list("q="+mark+"&limit=2", bearer)
	if len(p1.Items) != 2 || p1.NextCursor == "" || p1.Items[0].Slug != slugs[2] || p1.Items[1].Slug != slugs[1] {
		t.Fatalf("first page, newest first: %+v", p1)
	}
	if it := p1.Items[0]; it.ID != made[slugs[2]].TenantID || it.Status != "active" || it.Name != "Console "+slugs[2] || it.CreatedAt.IsZero() {
		t.Fatalf("account row: %+v", it)
	}
	p2 := list("q="+mark+"&limit=2&cursor="+url.QueryEscape(p1.NextCursor), static)
	if len(p2.Items) != 1 || p2.NextCursor != "" || p2.Items[0].Slug != slugs[0] {
		t.Fatalf("second page: %+v", p2)
	}
	if p := list("q="+strings.ToUpper(mark)+"-B", bearer); len(p.Items) != 1 || p.Items[0].Slug != slugs[1] {
		t.Fatalf("search by slug, any case: %+v", p)
	}
	if p := list("q="+mark+"%25", bearer); len(p.Items) != 0 {
		t.Fatalf("%% is matched literally: %+v", p)
	}
	wantCode(t, a.do(http.MethodGet, "/api/v1/platform/tenants?cursor=nope!", nil, bearer), http.StatusUnprocessableEntity, "invalid_cursor")

	// ---- modules at provisioning ----
	companies := func(tenantID uuid.UUID) []core.PlatformCompany {
		t.Helper()
		r := a.do(http.MethodGet, "/api/v1/platform/tenants/"+tenantID.String()+"/companies", nil, bearer)
		want(t, r, http.StatusOK)
		var p page[core.PlatformCompany]
		r.json(t, &p)
		return p.Items
	}
	// No modules and no template: no modules setting, so every module is on.
	plain := companies(made[slugs[0]].TenantID)
	if len(plain) != 1 || plain[0].Code != "MAIN" || !slices.Equal(plain[0].Modules, core.ModuleKeys) || storedModules(t, a, plain[0].ID) != nil {
		t.Fatalf("account without chosen modules: %+v", plain)
	}

	var tplCode string
	var tplModules []string
	if err := a.db.Owner.QueryRow(ctx, `
		SELECT code, ARRAY(SELECT jsonb_array_elements_text(payload->'modules')) FROM platform.industry_templates
		WHERE active AND jsonb_array_length(coalesce(payload->'modules', '[]')) > 0 AND NOT payload->'modules' ? 'hr'
		ORDER BY sort_order LIMIT 1`).Scan(&tplCode, &tplModules); err != nil {
		t.Fatal(err)
	}
	// The operator's choice wins over the template's modules; the rest of the template still applies.
	slug := mark + "-mods"
	r = a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{"tenant_name": "Mods", "slug": slug, "owner_name": "O",
		"owner_email": "o@" + slug + ".test", "owner_password": password, "modules": []string{"hr", "pos", "nope"}}, bearer)
	wantCode(t, r, http.StatusUnprocessableEntity, "invalid_input")
	if p := r.problem(t); p.Fields["modules"] == "" {
		t.Fatalf("unknown module field error missing: %s", r.body)
	}
	mods := provisionWith(t, a, slug, map[string]any{"industry_template": tplCode, "modules": []string{"hr", "pos"}})
	got := companies(mods.TenantID)
	if len(got) != 1 || !slices.Equal(got[0].Modules, []string{"quick_flows", "pos", "hr"}) || got[0].IndustryTemplate == nil || *got[0].IndustryTemplate != tplCode {
		t.Fatalf("provisioned with modules: %+v", got)
	}
	stored := storedModules(t, a, mods.CompanyID)
	if len(stored) != len(core.ModuleKeys) || !stored["quick_flows"] || !stored["hr"] || !stored["pos"] || stored["wms"] {
		t.Fatalf("stored modules: %v", stored)
	}
	r = a.do(http.MethodGet, "/api/v1/platform/tenants/"+mods.TenantID.String(), nil, bearer)
	want(t, r, http.StatusOK)
	var detail core.TenantDetail
	r.json(t, &detail)
	if detail.Slug != slug || detail.ID != mods.TenantID || !slices.Equal(detail.OwnerEmails, []string{"owner@" + slug + ".test"}) {
		t.Fatalf("account detail: %s", r.body)
	}
	want(t, a.do(http.MethodGet, "/api/v1/platform/tenants/"+uuid.NewString(), nil, bearer), http.StatusNotFound)
	want(t, a.do(http.MethodGet, "/api/v1/platform/tenants/"+mods.TenantID.String(), nil, nil), http.StatusForbidden)

	// ---- add a company to an account ----
	tenantPath := "/api/v1/platform/tenants/" + mods.TenantID.String() + "/companies"
	r = a.do(http.MethodPost, tenantPath, map[string]any{"code": "sis", "name": "Sister Co", "base_currency": "usd",
		"timezone": "Asia/Dubai", "modules": []string{"wms", "credit"}}, bearer)
	want(t, r, http.StatusCreated)
	var sister core.PlatformCompany
	r.json(t, &sister)
	if sister.Code != "SIS" || sister.BaseCurrency != "USD" || sister.Timezone != "Asia/Dubai" ||
		!slices.Equal(sister.Modules, []string{"quick_flows", "wms", "credit"}) {
		t.Fatalf("added company: %s", r.body)
	}
	seedMu.Lock()
	seededTenant := seeded[sister.ID]
	seedMu.Unlock()
	if seededTenant != mods.TenantID {
		t.Fatalf("company seeders did not run for the added company")
	}
	// Without modules the template decides.
	r = a.do(http.MethodPost, tenantPath, map[string]any{"code": "TPL", "name": "Template Co", "industry_template": tplCode}, static)
	want(t, r, http.StatusCreated)
	var tplCo core.PlatformCompany
	r.json(t, &tplCo)
	wantTpl := []string{}
	for _, k := range core.ModuleKeys {
		if k == "quick_flows" || slices.Contains(tplModules, k) {
			wantTpl = append(wantTpl, k)
		}
	}
	if !slices.Equal(tplCo.Modules, wantTpl) {
		t.Fatalf("template modules: got %v, want %v", tplCo.Modules, wantTpl)
	}
	wantCode(t, a.do(http.MethodPost, tenantPath, map[string]any{"code": "SIS", "name": "Again"}, bearer), http.StatusConflict, "duplicate")
	wantCode(t, a.do(http.MethodPost, tenantPath, map[string]any{"code": "X1", "name": "X", "modules": []string{"payroll", "crm"}}, bearer),
		http.StatusUnprocessableEntity, "invalid_input")
	want(t, a.do(http.MethodPost, "/api/v1/platform/tenants/"+uuid.NewString()+"/companies", map[string]any{"code": "X1", "name": "X"}, bearer),
		http.StatusNotFound)
	want(t, a.do(http.MethodGet, "/api/v1/platform/tenants/"+uuid.NewString()+"/companies", nil, bearer), http.StatusNotFound)
	want(t, a.do(http.MethodPost, tenantPath, map[string]any{"code": "X1", "name": "X"}, map[string]string{"Authorization": "Bearer " + tok.AccessToken}),
		http.StatusUnauthorized)

	// The owner (tenant-wide role) sees the new company with its HQ branch and MAIN warehouse.
	ownerS := a.ownerSession(tenant{ProvisionResult: mods, email: "owner@" + slug + ".test"})
	r = ownerS.do(http.MethodGet, "/api/v1/auth/me", nil)
	want(t, r, http.StatusOK)
	var me auth.Me
	r.json(t, &me)
	if len(me.Companies) != 3 {
		t.Fatalf("owner companies after the operator added two: %s", r.body)
	}
	ownerS.company = sister.ID.String()
	var whs page[core.Warehouse]
	r = ownerS.do(http.MethodGet, "/api/v1/warehouses", nil)
	want(t, r, http.StatusOK)
	r.json(t, &whs)
	if len(whs.Items) != 1 || whs.Items[0].Code != "MAIN" {
		t.Fatalf("added company warehouses: %s", r.body)
	}

	// ---- switch modules ----
	list3 := companies(mods.TenantID)
	if len(list3) != 3 || list3[0].Code != "MAIN" || list3[1].Code != "SIS" || list3[2].Code != "TPL" {
		t.Fatalf("companies by code: %+v", list3)
	}
	modPath := tenantPath + "/" + sister.ID.String() + "/modules"
	r = a.do(http.MethodPut, modPath, map[string]any{"modules": []string{"payroll", "hr", "quick_flows"}, "version": list3[1].Version}, bearer)
	want(t, r, http.StatusOK)
	var switched core.PlatformCompany
	r.json(t, &switched)
	if !slices.Equal(switched.Modules, []string{"quick_flows", "hr", "payroll"}) || switched.Version != list3[1].Version+1 {
		t.Fatalf("switched modules: %s", r.body)
	}
	if stored := storedModules(t, a, sister.ID); stored["wms"] || !stored["payroll"] || len(stored) != len(core.ModuleKeys) {
		t.Fatalf("stored after switch: %v", stored)
	}
	var after map[string]any
	if err := a.db.Owner.QueryRow(ctx, `SELECT after FROM audit.audit_log WHERE tenant_id = $1 AND entity = 'core.company' AND entity_id = $2
		AND after ? 'by_operator' ORDER BY occurred_at DESC LIMIT 1`, mods.TenantID, sister.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after["by_operator"] != adminID.String() {
		t.Fatalf("modules audit row does not name the operator: %v", after)
	}
	// Stale version, unknown module, missing list, wrong account, empty list.
	wantCode(t, a.do(http.MethodPut, modPath, map[string]any{"modules": []string{"pos"}, "version": list3[1].Version}, bearer),
		http.StatusConflict, "version_conflict")
	wantCode(t, a.do(http.MethodPut, modPath, map[string]any{"modules": []string{"bogus"}}, bearer), http.StatusUnprocessableEntity, "invalid_input")
	wantCode(t, a.do(http.MethodPut, modPath, map[string]any{"version": switched.Version}, bearer), http.StatusUnprocessableEntity, "invalid_input")
	otherPath := "/api/v1/platform/tenants/" + made[slugs[1]].TenantID.String() + "/companies/" + sister.ID.String() + "/modules"
	want(t, a.do(http.MethodPut, otherPath, map[string]any{"modules": []string{"pos"}}, bearer), http.StatusNotFound)
	r = a.do(http.MethodPut, modPath, map[string]any{"modules": []string{}}, static)
	want(t, r, http.StatusOK)
	r.json(t, &switched)
	if !slices.Equal(switched.Modules, []string{"quick_flows"}) {
		t.Fatalf("empty list leaves only the quick flows: %s", r.body)
	}
	// A company made before modules were switched gets a full modules object on its first switch.
	r = a.do(http.MethodPut, "/api/v1/platform/tenants/"+made[slugs[0]].TenantID.String()+"/companies/"+plain[0].ID.String()+"/modules",
		map[string]any{"modules": []string{"pos"}}, bearer)
	want(t, r, http.StatusOK)
	if stored := storedModules(t, a, plain[0].ID); len(stored) != len(core.ModuleKeys) || !stored["pos"] || stored["hr"] {
		t.Fatalf("first switch of an old company: %v", stored)
	}
}

// adminSession is the platform super admin managing tn's account ("Manage account"):
// a tenant session for the account's hidden system user, scoped to tn's first company.
func (a *api) adminSession(tn tenant) session {
	a.t.Helper()
	if s, ok := a.admins[tn.TenantID]; ok {
		return s
	}
	s := a.operatorSessionFor(tn.TenantID, tn.CompanyID)
	if a.admins == nil {
		a.admins = map[uuid.UUID]session{}
	}
	a.admins[tn.TenantID] = s
	return s
}

func (a *api) operatorSessionFor(tenantID, companyID uuid.UUID) session {
	a.t.Helper()
	bearer, _ := operatorBearer(a.t, a)
	r := a.do(http.MethodPost, "/api/v1/platform/tenants/"+tenantID.String()+"/session", map[string]string{"reason": "test"}, bearer)
	want(a.t, r, http.StatusCreated)
	var os core.OperatorSession
	r.json(a.t, &os)
	return session{a: a, token: os.AccessToken, company: companyID.String()}
}

// ADR-0032: the platform super admin manages an account from the console ("Manage account"): a
// short tenant session for the account's hidden system user, holding every permission. The
// account's owner keeps company details, branches and warehouses; users and what each role may
// see are the super admin's.
func TestSuperAdminManagesAnAccount(t *testing.T) {
	a := newAPI(t)
	ctx := context.Background()
	tn := a.provision("Managed")
	owner := a.ownerSession(tn)
	sessionPath := "/api/v1/platform/tenants/" + tn.TenantID.String() + "/session"

	// Only a signed-in operator may open one: the static token has no one to audit.
	wantCode(t, a.do(http.MethodPost, sessionPath, map[string]string{}, map[string]string{"X-Platform-Token": platformToken}),
		http.StatusForbidden, "operator_only")
	want(t, owner.do(http.MethodPost, sessionPath, map[string]string{}), http.StatusUnauthorized)
	bearer, adminID := operatorBearer(t, a)
	want(t, a.do(http.MethodPost, "/api/v1/platform/tenants/"+uuid.NewString()+"/session", map[string]string{}, bearer), http.StatusNotFound)

	r := a.do(http.MethodPost, sessionPath, map[string]string{"reason": "set up the shop"}, bearer)
	want(t, r, http.StatusCreated)
	var os core.OperatorSession
	r.json(t, &os)
	if os.AccessToken == "" || os.TokenType != "Bearer" || os.ExpiresIn <= 0 || os.Tenant.ID != tn.TenantID || os.Tenant.Slug != tn.Slug {
		t.Fatalf("session: %s", r.body)
	}
	admin := session{a: a, token: os.AccessToken, company: tn.CompanyID.String()}
	me := admin.me(t)
	if !me.Operator || !slices.Equal(me.Permissions, []string{"*"}) || len(me.DeniedPermissions) != 0 || len(me.Companies) != 1 {
		t.Fatalf("super admin /auth/me: %+v", me)
	}
	if ownerMe := owner.me(t); ownerMe.Operator || !slices.Contains(ownerMe.DeniedPermissions, core.PermUserCreate) {
		t.Fatalf("owner /auth/me: %+v", ownerMe)
	}

	// The audit trail names the operator, the account and the reason.
	var reason string
	if err := a.db.Owner.QueryRow(ctx, `SELECT reason FROM platform.impersonations WHERE admin_id = $1 AND tenant_id = $2`,
		adminID, tn.TenantID).Scan(&reason); err != nil || reason != "set up the shop" {
		t.Fatalf("impersonation row: %q, %v", reason, err)
	}

	// Inside the account: a second company, a branch, a warehouse, a user.
	r = admin.do(http.MethodPost, "/api/v1/companies", map[string]any{"code": "PHARMA", "name": "City Pharmacy"})
	want(t, r, http.StatusCreated)
	var co core.Company
	r.json(t, &co)
	if me = admin.me(t); len(me.Companies) != 2 {
		t.Fatalf("the super admin does not see the new company: %+v", me.Companies)
	}
	want(t, admin.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "B2", "name": "Mall Kiosk"}), http.StatusCreated)
	want(t, admin.do(http.MethodPost, "/api/v1/warehouses", map[string]any{"code": "W2", "name": "Back Store", "branch_id": tn.BranchID}), http.StatusCreated)
	cashier, cashierEmail := a.createUser(owner, tn, "cashier")

	// The owner runs branches and warehouses, never users or roles.
	want(t, owner.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "B3", "name": "Owner's Branch"}), http.StatusCreated)
	want(t, owner.do(http.MethodPost, "/api/v1/warehouses", map[string]any{"code": "W3", "name": "Owner's Store", "branch_id": tn.BranchID}), http.StatusCreated)
	wantCode(t, owner.do(http.MethodPost, "/api/v1/companies", map[string]any{"code": "MINE", "name": "Mine"}), http.StatusForbidden, "forbidden")
	wantCode(t, owner.do(http.MethodPost, "/api/v1/users", map[string]any{"email": "x@" + tn.Slug + ".test", "full_name": "X", "password": password}),
		http.StatusForbidden, "forbidden")
	cashierRole := roleID(t, owner, "cashier")
	wantCode(t, owner.do(http.MethodPut, "/api/v1/roles/"+cashierRole.String(), map[string]any{"code": "cashier", "name": "Cashier",
		"permissions": []string{"pos.sale.create"}, "version": 1}), http.StatusForbidden, "forbidden")

	// What a role sees: the super admin narrows the built-in cashier role; the cashier's menu follows.
	var roles page[core.Role]
	r = admin.do(http.MethodGet, "/api/v1/roles", nil)
	want(t, r, http.StatusOK)
	r.json(t, &roles)
	var cr core.Role
	for _, x := range roles.Items {
		if x.Code == "cashier" {
			cr = x
		}
	}
	r = admin.do(http.MethodPut, "/api/v1/roles/"+cr.ID.String(), map[string]any{"code": "cashier", "name": "Till operator",
		"permissions": []string{"pos.sale.create", "pos.shift.open", "pos.shift.close", "sales.quick_sale.post"}, "version": cr.Version})
	want(t, r, http.StatusOK)
	tok, r := a.login(tn.Slug, cashierEmail, password)
	want(t, r, http.StatusOK)
	cs := session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}
	if got := cs.me(t).Permissions; !slices.Equal(got, []string{"pos.sale.create", "pos.shift.close", "pos.shift.open", "sales.quick_sale.post"}) {
		t.Fatalf("cashier permissions after the edit: %v", got)
	}
	ownerRole := roleID(t, owner, "owner")
	wantCode(t, admin.do(http.MethodPut, "/api/v1/roles/"+ownerRole.String(), map[string]any{"code": "owner", "name": "Owner",
		"permissions": []string{"sales.quick_sale.post"}, "version": 1}), http.StatusConflict, "system_role")

	// The super admin may hand user management to the account: a role that names it explicitly.
	want(t, admin.do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "useradmin", "name": "User admin",
		"permissions": []string{core.PermUserView, core.PermUserCreate, core.PermRoleView}}), http.StatusCreated)
	want(t, admin.do(http.MethodPost, "/api/v1/users/"+tn.OwnerUserID.String()+"/roles",
		map[string]any{"role_id": roleID(t, owner, "useradmin"), "company_id": tn.CompanyID}), http.StatusCreated)
	want(t, owner.do(http.MethodPost, "/api/v1/users", map[string]any{"email": "new@" + tn.Slug + ".test", "full_name": "New", "password": password}),
		http.StatusCreated)

	// The system user is invisible to the account and cannot sign in.
	var users page[core.User]
	r = owner.do(http.MethodGet, "/api/v1/users?limit=200", nil)
	want(t, r, http.StatusOK)
	r.json(t, &users)
	for _, u := range users.Items {
		if u.ID == me.User.ID || strings.HasSuffix(u.Email, "@platform.invalid") {
			t.Fatalf("the super admin's system user is listed: %s", r.body)
		}
	}
	want(t, owner.do(http.MethodGet, "/api/v1/users/"+me.User.ID.String(), nil), http.StatusNotFound)
	if _, r := a.login(tn.Slug, me.User.Email, "!"); r.status != http.StatusUnauthorized {
		t.Fatalf("the system user signed in: %d", r.status)
	}
	_ = cashier
	_ = co
}
