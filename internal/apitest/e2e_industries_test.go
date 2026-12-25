package apitest

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Every industry template from the super admin down (ADR-0035, NEXT B6), over HTTP: the operator
// creates the company account with the template; its owner signs in; the modules the template
// switches on are usable and the others are refused (that is what the sidebar shows); a new item
// starts with the template's item features; a purchase and a sale of that item post with the stock
// and profit right. Apparel also makes size variants and sells one; a restaurant adds a table.
func TestE2EIndustryTemplates(t *testing.T) {
	a := newAPI(t)
	// Module key -> a permission prefix only that module owns (auth/modules.go).
	modulePrefix := map[string]string{
		"pos": "pos.sale.", "restaurant": "pos.table.", "wms": "wms.", "assembly": "mfg.assembly.",
		"manufacturing": "mfg.work_order.", "credit": "sales.loan.", "hr": "hr.", "payroll": "payroll.",
		"fixed_assets": "acct.fixed_asset.", "sales_advanced": "sales.order.", "purchase_advanced": "purchase.order.",
		"projects": "projects.",
	}
	cases := []struct {
		code     string
		modules  string // the template's modules, besides quick_flows
		features string // the item features a new item starts with
		roles    string // the job roles the template adds to the standard ones (S1, ADR-0044)
	}{
		{"retail", "pos credit", "multi_unit", "supervisor sales_associate stock_clerk"},
		{"wholesale", "purchase_advanced sales_advanced credit wms", "multi_unit bins", "sales_rep dispatcher purchaser"},
		{"restaurant", "pos restaurant assembly", "multi_unit", "waiter kitchen supervisor"},
		{"bakery", "pos assembly", "lot expiry multi_unit", "production supervisor sales_associate"},
		{"pharmacy", "pos purchase_advanced credit", "lot expiry multi_unit", "pharmacist supervisor purchaser"},
		{"apparel", "pos credit", "variants", "sales_associate supervisor stock_clerk"},
		{"electronics", "pos purchase_advanced credit", "serial", "sales_associate supervisor purchaser"},
		{"manufacturing", "purchase_advanced sales_advanced wms assembly manufacturing hr payroll", "lot bins multi_unit", "production qc planner purchaser"},
		{"process_manufacturing", "purchase_advanced sales_advanced wms assembly manufacturing", "lot expiry", "production qc planner"},
		{"fmcg", "purchase_advanced sales_advanced credit wms", "multi_unit lot expiry", "sales_rep dispatcher purchaser"},
		{"construction", "purchase_advanced hr payroll fixed_assets projects", "multi_unit", "site_engineer purchaser project_manager"},
		{"services", "sales_advanced credit hr payroll projects", "", "sales_rep project_manager"},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			s, p := a.signUpAs(c.code)

			// Sidebar: a module the template has is usable; every other one is denied.
			var me struct {
				Denied []string `json:"denied_permissions"`
			}
			s.get("/api/v1/auth/me", &me)
			denied := strings.Join(me.Denied, " ")
			on := " " + c.modules + " "
			for mod, prefix := range modulePrefix {
				want := strings.Contains(on, " "+mod+" ")
				got := !strings.Contains(denied, prefix)
				if mod == "assembly" && strings.Contains(on, " manufacturing ") {
					continue // mfg.bom is shared; assembly's own screens follow its own switch
				}
				if got != want {
					t.Errorf("module %s usable = %v, want %v", mod, got, want)
				}
			}

			// The template's job roles are there next to the standard ones.
			var roles page[struct {
				Code        string   `json:"code"`
				Permissions []string `json:"permissions"`
			}]
			s.get("/api/v1/roles", &roles)
			have := map[string][]string{}
			for _, r := range roles.Items {
				have[r.Code] = r.Permissions
			}
			for _, code := range append(strings.Fields(c.roles), "owner", "manager", "cashier") {
				if _, ok := have[code]; !ok {
					t.Errorf("role %s missing; roles %v", code, have)
				}
			}
			if c.code == "restaurant" {
				kitchen := strings.Join(have["kitchen"], " ")
				waiter := " " + strings.Join(have["waiter"], " ") + " "
				if !strings.Contains(kitchen, "pos.kitchen.prepare") || strings.Contains(kitchen, "pos.sale.") {
					t.Errorf("kitchen role = %s", kitchen)
				}
				if !strings.Contains(waiter, " pos.kitchen.send ") || strings.Contains(waiter, " pos.shift.close ") || strings.Contains(waiter, " pos.sale.void ") {
					t.Errorf("waiter role = %s", waiter)
				}
			}

			// A new item starts with the template's features.
			var it struct {
				ID       string         `json:"id"`
				Features map[string]any `json:"features"`
			}
			s.post("/api/v1/inventory/items", map[string]any{"name": "Item " + c.code, "unit": "pcs", "sale_price": "150"}, &it)
			want := strings.Fields(c.features)
			if len(it.Features) != len(want) {
				t.Errorf("features = %v, want %v", it.Features, want)
			}
			for _, f := range want {
				if it.Features[f] != true {
					t.Errorf("feature %s missing: %v", f, it.Features)
				}
			}
			itemID := it.ID
			if c.code == "apparel" {
				var vs page[idBody]
				s.post("/api/v1/inventory/items/"+it.ID+"/variants", map[string]any{"axes": []map[string]any{{"attribute": "size", "values": []string{"S", "M"}}}}, &vs)
				if len(vs.Items) != 2 {
					t.Fatalf("variants: %+v", vs)
				}
				itemID = vs.Items[1].ID
			}
			if c.code == "restaurant" {
				s.post("/api/v1/pos/tables", map[string]any{"code": "T21", "seats": 4}, nil)
			}

			// Buy 10 @ 100 in cash, sell 2 @ 150 to a walk-in customer in cash.
			buy := buyLine(itemID, "10", "100")
			sell := map[string]any{"item_id": itemID, "qty": "2", "unit_price": "150"}
			if it.Features["expiry"] == true {
				buy["expiry_date"] = "2028-06-30"
			}
			if it.Features["serial"] == true {
				var sn []string
				for i := 1; i <= 10; i++ {
					sn = append(sn, fmt.Sprintf("SN-%s-%02d", uuid.NewString()[:6], i))
				}
				buy["serials"] = sn
				sell["serials"] = sn[:2]
			}
			vendor := s.vendor("Supplier", 30)
			bill := s.quickPurchase(p, vendor, 1, map[string]any{"method": "cash"}, buy)
			eq(t, "bill total", bill.Total, "1000")
			var sale saleResult
			s.post("/api/v1/sales/quick-sales", map[string]any{
				"warehouse_id": p.WarehouseID, "date": day(2), "lines": []map[string]any{sell},
				"payments": []map[string]any{{"method": "cash", "amount": "300"}},
			}, &sale)
			eq(t, "sale total", sale.Total, "300")
			eq(t, "sale profit", sale.Profit, "100")
			qty, value := s.stock(t, itemID)
			eq(t, "stock left", qty, "8")
			eq(t, "stock value", value, "800")
		})
	}
}

// signUpAs provisions a company account with an industry template and signs its owner in.
func (a *api) signUpAs(template string) (session, provisioned) {
	a.t.Helper()
	slug := strings.ReplaceAll(template, "_", "-") + "-" + uuid.NewString()[:8]
	email := "owner@" + slug + ".test"
	r := a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{
		"tenant_name": template + " co", "slug": slug, "owner_name": "Owner", "industry_template": template,
		"owner_email": email, "owner_password": password,
	}, map[string]string{"X-Platform-Token": platformToken})
	if r.status != http.StatusCreated {
		a.t.Fatalf("provision %s: status %d; body %s", template, r.status, r.body)
	}
	var p provisioned
	r.decode(a.t, &p)
	r = a.do(http.MethodPost, "/api/v1/auth/login", map[string]string{"tenant": slug, "email": email, "password": password}, nil)
	if r.status != http.StatusOK {
		a.t.Fatalf("login: status %d; body %s", r.status, r.body)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	r.decode(a.t, &tok)
	return session{a: a, token: tok.AccessToken, company: p.CompanyID.String()}, p
}
