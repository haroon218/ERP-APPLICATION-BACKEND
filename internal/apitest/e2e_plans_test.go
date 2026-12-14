package apitest

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestE2EPlans (S2, ADR-0045): the super admin creates a Restaurant account on the Starter plan (5 users,
// 1 branch, 2 registers, 1 company; till, restaurant, credit and assembly modules). Each limit stops the next
// one; the company admin switches modules within the plan only; a bigger plan lifts the limits; a suspended
// account's users are refused while the super admin can still manage it; reactivated, they work again.
func TestE2EPlans(t *testing.T) {
	a := newAPI(t)
	plat := map[string]string{"X-Platform-Token": platformToken}
	var list page[struct {
		Code    string         `json:"code"`
		Limits  map[string]int `json:"limits"`
		Modules []string       `json:"modules"`
	}]
	a.do(http.MethodGet, "/api/v1/platform/plans", nil, plat).decode(t, &list)
	if len(list.Items) != 3 || list.Items[0].Code != "starter" || list.Items[0].Limits["users"] != 5 || len(list.Items[2].Modules) != 0 {
		t.Fatalf("plans = %+v", list.Items)
	}

	slug := "plan-" + uuid.NewString()[:8]
	email := "owner@" + slug + ".test"
	r := a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{"tenant_name": "Plan co", "slug": slug, "owner_name": "Owner",
		"industry_template": "restaurant", "owner_email": email, "owner_password": password, "plan": "starter"}, plat)
	if r.status != http.StatusCreated {
		t.Fatalf("provision: %d %s", r.status, r.body)
	}
	var p provisioned
	r.decode(t, &p)
	expectProblem(t, a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{"tenant_name": "X", "slug": "x-" + uuid.NewString()[:8],
		"owner_name": "O", "owner_email": "o@x.test", "owner_password": password, "plan": "gold"}, plat), http.StatusUnprocessableEntity, "unknown_plan")
	login := func() (session, resp) {
		r := a.do(http.MethodPost, "/api/v1/auth/login", map[string]string{"tenant": slug, "email": email, "password": password}, nil)
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		if r.status == http.StatusOK {
			r.decode(t, &tok)
		}
		return session{a: a, token: tok.AccessToken, company: p.CompanyID.String()}, r
	}
	owner, _ := login()
	manage := a.manageAccount(p)
	tenant := func() (out struct {
		Status string `json:"status"`
		Plan   *struct {
			Code string `json:"code"`
		} `json:"plan"`
		Usage map[string]int `json:"usage"`
	}) {
		a.do(http.MethodGet, "/api/v1/platform/tenants/"+p.TenantID.String(), nil, plat).decode(t, &out)
		return out
	}
	if d := tenant(); d.Plan == nil || d.Plan.Code != "starter" || d.Usage["users"] != 1 || d.Usage["branches"] != 1 || d.Usage["companies"] != 1 {
		t.Fatalf("account = %+v", d)
	}

	// Modules: the company admin switches within the plan.
	var mods struct {
		Modules []string `json:"modules"`
		Allowed []string `json:"allowed"`
		Plan    string   `json:"plan"`
	}
	owner.get("/api/v1/company/modules", &mods)
	if mods.Plan != "Starter" || strings.Join(mods.Allowed, " ") != "quick_flows pos restaurant assembly credit" ||
		strings.Join(mods.Modules, " ") != "quick_flows pos restaurant assembly" {
		t.Fatalf("company modules = %+v", mods)
	}
	expectProblem(t, owner.do(http.MethodPut, "/api/v1/company/modules", map[string]any{"modules": []string{"pos", "manufacturing"}}),
		http.StatusUnprocessableEntity, "module_not_in_plan")
	owner.call(http.MethodPut, "/api/v1/company/modules", map[string]any{"modules": []string{"pos", "restaurant", "assembly", "credit"}}, http.StatusOK, &mods)
	if strings.Join(mods.Modules, " ") != "quick_flows pos restaurant assembly credit" {
		t.Fatalf("modules after switching credit on = %v", mods.Modules)
	}

	// Limits: users 5 (the owner is one), 1 branch, 2 registers, 1 company.
	for i := 1; i <= 4; i++ {
		manage.post("/api/v1/users", map[string]any{"email": fmt.Sprintf("u%d@%s.test", i, slug), "full_name": fmt.Sprintf("User %d", i), "password": password}, nil)
	}
	expectProblem(t, manage.do(http.MethodPost, "/api/v1/users", map[string]any{"email": "u5@" + slug + ".test", "full_name": "User 5", "password": password}),
		http.StatusUnprocessableEntity, "plan_limit")
	expectProblem(t, owner.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "B2", "name": "Second"}), http.StatusUnprocessableEntity, "plan_limit")
	for i := 1; i <= 2; i++ {
		owner.post("/api/v1/pos/terminals", map[string]any{"code": fmt.Sprintf("T%d", i), "name": fmt.Sprintf("Till %d", i), "warehouse_id": p.WarehouseID}, nil)
	}
	expectProblem(t, owner.do(http.MethodPost, "/api/v1/pos/terminals", map[string]any{"code": "T3", "name": "Till 3", "warehouse_id": p.WarehouseID}),
		http.StatusUnprocessableEntity, "plan_limit")
	owner.post("/api/v1/pos/terminals", map[string]any{"code": "T3", "name": "Spare till", "warehouse_id": p.WarehouseID, "is_active": false}, nil)
	expectProblem(t, a.do(http.MethodPost, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies", map[string]any{"code": "CO2", "name": "Second co"}, plat),
		http.StatusUnprocessableEntity, "plan_limit")
	if d := tenant(); d.Usage["users"] != 5 || d.Usage["registers"] != 2 {
		t.Fatalf("usage = %+v", d.Usage)
	}

	// Business lifts the limits; going back to Starter is refused while a module is outside it.
	put := func(path string, body any) resp {
		return a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+path, body, plat)
	}
	expectProblem(t, put("/plan", map[string]string{"plan": "gold"}), http.StatusUnprocessableEntity, "unknown_plan")
	if r := put("/plan", map[string]string{"plan": "business"}); r.status != http.StatusOK {
		t.Fatalf("business plan: %d %s", r.status, r.body)
	}
	owner.post("/api/v1/branches", map[string]any{"code": "B2", "name": "Second"}, nil)
	owner.call(http.MethodPut, "/api/v1/company/modules", map[string]any{"modules": []string{"pos", "restaurant", "assembly", "credit", "hr"}}, http.StatusOK, nil)
	expectProblem(t, put("/plan", map[string]string{"plan": "starter"}), http.StatusUnprocessableEntity, "module_not_in_plan")

	// Suspension.
	expectProblem(t, put("/status", map[string]string{"status": "suspended"}), http.StatusUnprocessableEntity, "reason_required")
	if r := put("/status", map[string]string{"status": "suspended", "reason": "Invoice unpaid"}); r.status != http.StatusOK {
		t.Fatalf("suspend: %d %s", r.status, r.body)
	}
	if d := tenant(); d.Status != "suspended" {
		t.Fatalf("status = %s", d.Status)
	}
	expectProblem(t, owner.do(http.MethodGet, "/api/v1/branches", nil), http.StatusForbidden, "account_suspended")
	_, lr := login()
	expectProblem(t, lr, http.StatusForbidden, "account_suspended")
	wrong := a.do(http.MethodPost, "/api/v1/auth/login", map[string]string{"tenant": slug, "email": email, "password": "Wrong-password-1"}, nil)
	if wrong.status != http.StatusUnauthorized {
		t.Fatalf("wrong password on a suspended account: %d, want 401", wrong.status)
	}
	manage.get("/api/v1/branches", nil) // the super admin still manages it
	if r := put("/status", map[string]string{"status": "active"}); r.status != http.StatusOK {
		t.Fatalf("reactivate: %d %s", r.status, r.body)
	}
	owner.get("/api/v1/branches", nil)
	if _, lr := login(); lr.status != http.StatusOK {
		t.Fatalf("sign-in after reactivation: %d %s", lr.status, lr.body)
	}
}
