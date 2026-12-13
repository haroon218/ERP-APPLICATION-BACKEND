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
	clk := a.withClock()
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
	r = a.do(http.MethodPost, "/api/v1/platform/auth/mfa/verify", map[string]string{"mfa_token": res.MFAToken, "code": totp(t, enr.Secret, clk.now())}, nil)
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
