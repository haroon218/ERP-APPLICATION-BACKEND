package apitest

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// TestE2EAttachAnything (S3, ADR-0046): any module switches on in any template. A Retail shop (till and credit)
// gets the restaurant and HR modules from the super admin: the waiter, kitchen staff roles come with them and the
// tables and HR screens work. The company admin switches the restaurant off (its requests are refused, nothing
// is removed) and on again (the table is still there, no role is added twice). A Services firm (no stock
// modules) buys and sells stock, and switching manufacturing on adds production, quality control and a planner.
func TestE2EAttachAnything(t *testing.T) {
	a := newAPI(t)
	plat := map[string]string{"X-Platform-Token": platformToken}
	roleCodes := func(s session) []string {
		var roles page[struct {
			Code string `json:"code"`
		}]
		s.get("/api/v1/roles", &roles)
		var out []string
		for _, r := range roles.Items {
			out = append(out, r.Code)
		}
		return out
	}
	type company struct {
		Modules    []string `json:"modules"`
		AddedRoles []string `json:"added_roles"`
	}
	platformModules := func(p provisioned, modules ...string) (c company) {
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": modules}, plat)
		if r.status != http.StatusOK {
			t.Fatalf("platform modules %v: %d %s", modules, r.status, r.body)
		}
		r.decode(t, &c)
		return c
	}

	// Retail: no restaurant, no HR, no waiter.
	shop, p := a.signUpAs("retail")
	if have := roleCodes(shop); slices.Contains(have, "waiter") || slices.Contains(have, "kitchen") {
		t.Fatalf("retail roles before = %v", have)
	}
	expectProblem(t, shop.do(http.MethodPost, "/api/v1/pos/tables", map[string]any{"code": "T1", "seats": 4}), http.StatusForbidden, "forbidden")

	c := platformModules(p, "pos", "credit", "restaurant", "hr")
	if strings.Join(c.AddedRoles, ",") != "Kitchen staff,Waiter" {
		t.Fatalf("added roles = %v (modules %v)", c.AddedRoles, c.Modules)
	}
	have := roleCodes(shop)
	for _, code := range []string{"waiter", "kitchen", "supervisor", "sales_associate", "stock_clerk"} {
		if !slices.Contains(have, code) {
			t.Errorf("role %s missing after restaurant on; roles %v", code, have)
		}
	}
	// It starts with tables and HR masters (ADR-0057); the company adds its own.
	shop.call(http.MethodPost, "/api/v1/pos/tables", map[string]any{"code": "ROOF-1", "seats": 4}, http.StatusCreated, nil)
	shop.call(http.MethodPost, "/api/v1/hr/departments", map[string]any{"company_id": p.CompanyID, "code": "FLOOR", "name": "Shop floor"}, http.StatusCreated, nil)

	// The company admin switches the restaurant off: refused, not removed; on again: the table is back.
	var mods company
	shop.call(http.MethodPut, "/api/v1/company/modules", map[string]any{"modules": []string{"pos", "credit", "hr"}}, http.StatusOK, &mods)
	if slices.Contains(mods.Modules, "restaurant") || len(mods.AddedRoles) != 0 {
		t.Fatalf("restaurant off = %+v", mods)
	}
	expectProblem(t, shop.do(http.MethodPost, "/api/v1/pos/tables", map[string]any{"code": "T2", "seats": 2}), http.StatusForbidden, "forbidden")
	if have := roleCodes(shop); !slices.Contains(have, "waiter") {
		t.Errorf("waiter removed with the module: %v", have)
	}
	shop.call(http.MethodPut, "/api/v1/company/modules", map[string]any{"modules": []string{"pos", "credit", "hr", "restaurant"}}, http.StatusOK, &mods)
	if !slices.Contains(mods.Modules, "restaurant") || len(mods.AddedRoles) != 0 {
		t.Fatalf("restaurant on again = %+v", mods)
	}
	var tables page[struct {
		Code string `json:"code"`
	}]
	shop.get("/api/v1/pos/tables", &tables)
	if len(tables.Items) != 9 || tables.Items[0].Code != "ROOF-1" {
		t.Fatalf("tables after off/on = %+v", tables.Items)
	}
	var depts page[struct {
		Code string `json:"code"`
	}]
	shop.get("/api/v1/hr/departments", &depts)
	if len(depts.Items) != 4 || !strings.Contains(fmt.Sprint(depts.Items), "FLOOR") {
		t.Fatalf("departments = %+v", depts.Items)
	}

	// Services: stock and books work in any template; manufacturing brings its roles.
	firm, fp := a.signUpAs("services")
	it := firm.item(map[string]any{"name": "Printer toner", "unit": "pcs", "sale_price": "150"})
	firm.quickPurchase(fp, firm.vendor("Supplier", 30), 1, map[string]any{"method": "cash"}, buyLine(it.ID, "10", "100"))
	qty, value := firm.stock(t, it.ID)
	eq(t, "services stock", qty, "10")
	eq(t, "services stock value", value, "1000")
	added := platformModules(fp, "sales_advanced", "credit", "projects", "hr", "payroll", "manufacturing")
	mods.AddedRoles = added.AddedRoles
	if strings.Join(mods.AddedRoles, ",") != "Production planner,Production,Quality control" {
		t.Fatalf("manufacturing added roles = %v", mods.AddedRoles)
	}
	if have := roleCodes(firm); slices.Contains(have, "waiter") || !slices.Contains(have, "qc") {
		t.Errorf("services roles = %v", have)
	}
}
