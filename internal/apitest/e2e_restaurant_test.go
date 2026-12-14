package apitest

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/auth"

	"github.com/shopspring/decimal"
)

// TestE2ERestaurantDay is the restaurant proof (R6, ADR-0043; rule in docs/plans/PRODUCT-PLAN.md Phase D), over
// HTTP: the super admin creates a Restaurant company; the owner sets up the menu (categories, a topping that sells
// cheese, stations, tables, a delivery area, a rider, a coupon), buys stock and adds a cashier; the cashier sees
// only the till's screens and runs the day; the owner takes back a dish and closes the books; the trial balance
// balances, stock value equals the Inventory account, nothing is left with the rider, and the restaurant reports
// show the exact numbers of the day.
//
//	r1 T1, 2 guests: 2 Burger + Coke = 1,350 cash (the kitchen got 3 burgers; the owner takes one back)
//	r2 T2, 4 guests: Pizza + Extra cheese + 2 Coke = 1,450, coupon EID10 145 off (over the till's 5% limit) = 1,305
//	r3 takeaway: Burger 600 cash
//	r4 delivery: Pizza 1,000 + Clifton 150 = 1,150 cash on delivery, delivered and handed in
//	r5 delivery: Burger 600 + 150 = 750, came back: voided
//	drawer: 1,000 float + 3,255 cash sales + 1,150 from the rider = 5,405
func TestE2ERestaurantDay(t *testing.T) {
	a := newAPI(t)
	owner, p := a.signUpAs("restaurant")
	id := func(path string, body map[string]any) string {
		t.Helper()
		var x struct {
			ID string `json:"id"`
		}
		owner.post(path, body, &x)
		if x.ID == "" {
			t.Fatalf("POST %s: no id", path)
		}
		return x.ID
	}

	// ---- set-up by the owner ----
	food := id("/api/v1/inventory/categories", map[string]any{"code": "R6-FOOD", "name": "Grill and oven"})
	drinks := id("/api/v1/inventory/categories", map[string]any{"code": "R6-DRK", "name": "Cold drinks"})
	item := func(code, name, price, cat string) string {
		return owner.item(map[string]any{"code": code, "name": name, "unit": "pcs", "sale_price": price, "category_id": cat}).ID
	}
	burger, pizza := item("BURGER", "Burger", "600", food), item("PIZZA", "Pizza", "1000", food)
	cheese, coke := item("CHEESE", "Cheese", "200", food), item("COKE", "Coke", "150", drinks)
	vendor := owner.vendor("Food Supplies", 0)
	bill := owner.quickPurchase(p, vendor, 1, map[string]any{"method": "cash"},
		buyLine(burger, "10", "250"), buyLine(pizza, "10", "400"), buyLine(cheese, "10", "50"), buyLine(coke, "10", "80"))
	eq(t, "purchase", bill.Total, "7800")

	var tops struct {
		ID      string `json:"id"`
		Options []struct {
			ID string `json:"id"`
		} `json:"options"`
	}
	owner.post("/api/v1/inventory/modifier-groups", map[string]any{"name": "Toppings", "max_choices": 2,
		"options": []map[string]any{{"name": "Extra cheese", "price": "150", "item_id": cheese}}}, &tops)
	owner.call(http.MethodPut, "/api/v1/inventory/modifier-groups/"+tops.ID+"/items", map[string]any{"item_ids": []string{pizza}}, http.StatusOK, nil)
	id("/api/v1/pos/kitchen-stations", map[string]any{"name": "Kitchen", "sort": 1, "is_active": true})
	id("/api/v1/pos/kitchen-stations", map[string]any{"name": "Bar", "sort": 2, "is_active": true, "category_ids": []string{drinks}})
	t1 := id("/api/v1/pos/tables", map[string]any{"code": "T1", "area": "Hall", "seats": 4, "is_active": true})
	t2 := id("/api/v1/pos/tables", map[string]any{"code": "T2", "area": "Roof", "seats": 4, "is_active": true})
	var zone struct {
		ID     string `json:"id"`
		ItemID string `json:"item_id"`
	}
	owner.post("/api/v1/pos/delivery-zones", map[string]any{"name": "Clifton", "charge": "150"}, &zone)
	asif := id("/api/v1/pos/riders", map[string]any{"name": "Asif", "phone": "0300-1111111"})
	id("/api/v1/pos/coupons", map[string]any{"code": "EID10", "name": "Eid", "kind": "percent", "value": "10"})
	term := id("/api/v1/pos/terminals", map[string]any{"code": "TILL-1", "name": "Front till", "warehouse_id": p.WarehouseID, "max_line_discount_pct": "5"})

	// The super admin adds a cashier ("Manage account"): the till's screens only.
	manage := a.manageAccount(p)
	var roles page[struct {
		ID   string `json:"id"`
		Code string `json:"code"`
	}]
	manage.get("/api/v1/roles", &roles)
	cashierRole := ""
	for _, r := range roles.Items {
		if r.Code == "cashier" {
			cashierRole = r.ID
		}
	}
	email := "cashier@" + p.Slug + ".test"
	manage.post("/api/v1/users", map[string]any{"email": email, "full_name": "Bilal", "password": password,
		"roles": []map[string]any{{"role_id": cashierRole, "company_id": p.CompanyID, "branch_id": p.BranchID}}}, nil)
	r := a.do(http.MethodPost, "/api/v1/auth/login", map[string]string{"tenant": p.Slug, "email": email, "password": password}, nil)
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	r.decode(t, &tok)
	cs := session{a: a, token: tok.AccessToken, company: p.CompanyID.String()}
	if got := cs.do(http.MethodGet, "/api/v1/acct/reports/trial-balance", nil).status; got != http.StatusForbidden {
		t.Errorf("cashier trial balance: status %d, want 403", got)
	}
	if got := cs.do(http.MethodPost, "/api/v1/pos/coupons", map[string]any{"code": "X", "kind": "amount", "value": "1"}).status; got != http.StatusForbidden {
		t.Errorf("cashier makes a coupon: status %d, want 403", got)
	}

	// ---- the day, by the cashier ----
	var shift struct {
		ID string `json:"id"`
	}
	cs.post("/api/v1/pos/shifts", map[string]any{"terminal_id": term, "opening_float": "1000", "business_date": day(2)}, &shift)
	var ticket struct {
		TicketNo int `json:"ticket_no"`
		Lines    []struct {
			ID          string `json:"id"`
			StationName string `json:"station_name"`
		} `json:"lines"`
	}
	cs.post("/api/v1/pos/kitchen-tickets", map[string]any{"shift_id": shift.ID, "table_id": t1, "label": "Table T1", "order_type": "dine_in", "covers": 2,
		"lines": []map[string]any{{"item_id": burger, "name": "Burger", "qty": "3"}, {"item_id": coke, "name": "Coke", "qty": "1"}}}, &ticket)
	if ticket.TicketNo != 1 || len(ticket.Lines) != 2 || ticket.Lines[0].StationName != "Kitchen" || ticket.Lines[1].StationName != "Bar" {
		t.Fatalf("ticket = %+v", ticket)
	}
	takeBack := map[string]any{"qty": "1", "reason": "Guest changed mind"}
	expectProblem(t, cs.do(http.MethodPost, "/api/v1/pos/kitchen-lines/"+ticket.Lines[0].ID+"/void", takeBack), http.StatusForbidden, "override_required")
	owner.call(http.MethodPost, "/api/v1/pos/kitchen-lines/"+ticket.Lines[0].ID+"/void", takeBack, http.StatusOK, nil)
	cs.call(http.MethodPost, "/api/v1/pos/kitchen-lines/status", map[string]any{"line_ids": []string{ticket.Lines[0].ID, ticket.Lines[1].ID}, "status": "served"}, http.StatusOK, nil)

	type saleOut struct {
		Total string `json:"total"`
	}
	sell := func(body map[string]any, want string) {
		t.Helper()
		body["shift_id"] = shift.ID
		var out saleOut
		cs.post("/api/v1/pos/sales", body, &out)
		eq(t, "receipt total", out.Total, want)
	}
	ln := func(item, qty string) map[string]any { return map[string]any{"item_id": item, "qty": qty} }
	cash := []map[string]any{{"method": "cash"}}
	sell(map[string]any{"table_id": t1, "covers": 2, "lines": []map[string]any{ln(burger, "2"), ln(coke, "1")}, "tenders": cash}, "1350")
	var offer struct {
		Discount string `json:"discount"`
	}
	cs.call(http.MethodPost, "/api/v1/pos/coupons/check", map[string]any{"code": "eid10", "subtotal": "1450"}, http.StatusOK, &offer)
	eq(t, "coupon offer", offer.Discount, "145")
	pz := ln(pizza, "1")
	pz["modifiers"], pz["discount"] = []string{tops.Options[0].ID}, "145"
	sell(map[string]any{"table_id": t2, "covers": 4, "coupon_code": "eid10", "lines": []map[string]any{pz, ln(coke, "2")}, "tenders": cash}, "1305")
	sell(map[string]any{"order_type": "takeaway", "lines": []map[string]any{ln(burger, "1")}, "tenders": cash}, "600")
	delivery := map[string]any{"customer_name": "Sara", "phone": "0321-5555555", "address": "House 7", "zone_id": zone.ID}
	board := func() string {
		var b page[struct {
			ID string `json:"id"`
		}]
		cs.get("/api/v1/pos/deliveries?status=preparing", &b)
		if len(b.Items) != 1 {
			t.Fatalf("preparing deliveries = %+v", b.Items)
		}
		return b.Items[0].ID
	}
	move := func(s session, d string, body map[string]any) {
		t.Helper()
		s.call(http.MethodPost, "/api/v1/pos/deliveries/"+d+"/actions", body, http.StatusOK, nil)
	}
	sell(map[string]any{"delivery": delivery, "lines": []map[string]any{ln(pizza, "1"), ln(zone.ItemID, "1")}, "tenders": []map[string]any{{"method": "cod", "amount": "1150"}}}, "1150")
	d4 := board()
	move(cs, d4, map[string]any{"action": "dispatch", "rider_id": asif})
	move(cs, d4, map[string]any{"action": "delivered"})
	var st struct {
		Amount     string `json:"amount"`
		DrawerCash string `json:"drawer_cash"`
	}
	cs.call(http.MethodPost, "/api/v1/pos/riders/"+asif+"/settle", map[string]any{"shift_id": shift.ID}, http.StatusOK, &st)
	eq(t, "rider hands in", st.Amount, "1150")
	sell(map[string]any{"delivery": delivery, "lines": []map[string]any{ln(burger, "1"), ln(zone.ItemID, "1")}, "tenders": []map[string]any{{"method": "cod", "amount": "750"}}}, "750")
	d5 := board()
	move(cs, d5, map[string]any{"action": "dispatch", "rider_id": asif})
	move(owner, d5, map[string]any{"action": "returned", "reason": "Customer not home"})

	var closed struct {
		Shift struct {
			ExpectedCash string `json:"expected_cash"`
			Variance     string `json:"variance"`
		} `json:"shift"`
	}
	cs.call(http.MethodPost, "/api/v1/pos/shifts/"+shift.ID+"/close", map[string]any{"denominations": []map[string]any{
		{"value": "5000", "count": 1}, {"value": "100", "count": 4}, {"value": "5", "count": 1}}}, http.StatusOK, &closed)
	eq(t, "expected cash", closed.Shift.ExpectedCash, "5405")
	eq(t, "variance", closed.Shift.Variance, "0")

	// ---- the books ----
	var tb struct {
		Rows []struct {
			Code    string `json:"code"`
			Closing string `json:"closing"`
		} `json:"rows"`
		Balanced bool `json:"balanced"`
	}
	owner.get("/api/v1/acct/reports/trial-balance?as_of="+day(2), &tb)
	if !tb.Balanced {
		t.Fatalf("trial balance does not balance: %+v", tb)
	}
	acc := map[string]string{}
	for _, r := range tb.Rows {
		acc[r.Code] = r.Closing
	}
	stock := decimal.Zero
	for _, it := range []string{burger, pizza, cheese, coke} {
		_, v := owner.stock(t, it)
		stock = stock.Add(v)
	}
	eq(t, "stock value", stock, "5960") // 7 burgers 1,750 + 8 pizzas 3,200 + 9 cheese 450 + 7 coke 560
	eq(t, "inventory account", acc["1400"], "5960")
	if c := acc["1250"]; c != "" {
		eq(t, "cash with riders", c, "0")
	}

	// ---- the restaurant reports ----
	run := func(id string, dst any) {
		t.Helper()
		owner.get("/api/v1/reports/run/"+id+"?from="+day(2)+"&to="+day(2), dst)
	}
	type row = map[string]any
	var types struct {
		Items []row `json:"items"`
	}
	run("pos.order_types", &types)
	got := map[string]string{}
	for _, x := range types.Items {
		got[x["order_type"].(string)] = x["revenue"].(string) + "/" + x["share_pct"].(string)
	}
	want := map[string]string{"dine_in": "2655/60.27", "takeaway": "600/13.62", "delivery": "1150/26.11"}
	for k, v := range want {
		if g := got[k]; !sameNumbers(g, v) {
			t.Errorf("order type %s = %s, want %s", k, g, v)
		}
	}
	var tables, mods, voids, times, riders, coupons, foodCost struct {
		Items []row `json:"items"`
	}
	run("pos.tables", &tables)
	run("pos.modifier_sales", &mods)
	run("pos.kitchen_voids", &voids)
	run("pos.kitchen_times", &times)
	run("pos.riders", &riders)
	run("pos.coupons", &coupons)
	run("pos.food_cost", &foodCost)
	check := func(what string, rows []row, n int, field, want string) {
		t.Helper()
		if len(rows) <= n {
			t.Errorf("%s: %d rows, want more than %d", what, len(rows), n)
			return
		}
		g, _ := rows[n][field].(string)
		if !sameNumbers(g, want) {
			t.Errorf("%s %s = %q, want %s", what, field, g, want)
		}
	}
	check("T1", tables.Items, 0, "per_cover", "675")
	check("T2", tables.Items, 1, "per_cover", "326.25")
	check("extra cheese", mods.Items, 0, "revenue", "150")
	check("taken back", voids.Items, 0, "qty", "1")
	if len(times.Items) != 2 {
		t.Errorf("kitchen times = %+v, want Bar and Kitchen", times.Items)
	}
	check("Asif", riders.Items, 0, "value", "1150")
	check("Asif", riders.Items, 0, "cod", "1150")
	check("Asif", riders.Items, 0, "unsettled", "0")
	check("EID10", coupons.Items, 0, "discount", "145")
	check("Food", foodCost.Items, 0, "food_cost_pct", "42.05")
	check("Drinks", foodCost.Items, 1, "food_cost_pct", "53.33")
	if len(riders.Items) == 1 {
		if n, _ := riders.Items[0]["returned"].(float64); n != 1 {
			t.Errorf("Asif returned = %v, want 1", riders.Items[0]["returned"])
		}
	}
}

// sameNumbers compares "a/b" lists of decimals by value ("60.27" = "60.2700"); an empty want matches anything.
func sameNumbers(got, want string) bool {
	if want == "" {
		return true
	}
	g, w := strings.Split(got, "/"), strings.Split(want, "/")
	if len(g) != len(w) {
		return false
	}
	for i := range w {
		a, err1 := decimal.NewFromString(g[i])
		b, err2 := decimal.NewFromString(w[i])
		if err1 != nil || err2 != nil || !a.Equal(b) {
			return false
		}
	}
	return true
}

// manageAccount is the super admin's "Manage account" (ADR-0032): a platform admin signs in with a second factor
// and opens a session in the company account, where users and roles are managed.
func (a *api) manageAccount(p provisioned) session {
	a.t.Helper()
	email := "console-" + uuid.NewString()[:8] + "@platform.test"
	plat := map[string]string{"X-Platform-Token": platformToken}
	if r := a.do(http.MethodPost, "/api/v1/platform/admins", map[string]string{"email": email, "full_name": "Console", "password": password}, plat); r.status != http.StatusCreated {
		a.t.Fatalf("platform admin: %d %s", r.status, r.body)
	}
	var login struct {
		MFAToken string `json:"mfa_token"`
	}
	a.do(http.MethodPost, "/api/v1/platform/auth/login", map[string]string{"email": email, "password": password}, nil).decode(a.t, &login)
	var enr struct {
		Secret string `json:"secret"`
	}
	a.do(http.MethodPost, "/api/v1/platform/auth/mfa/setup", map[string]string{"mfa_token": login.MFAToken}, nil).decode(a.t, &enr)
	code, err := auth.TOTPCode(enr.Secret, time.Now())
	if err != nil {
		a.t.Fatal(err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	a.do(http.MethodPost, "/api/v1/platform/auth/mfa/verify", map[string]string{"mfa_token": login.MFAToken, "code": code}, nil).decode(a.t, &tok)
	r := a.do(http.MethodPost, "/api/v1/platform/tenants/"+p.TenantID.String()+"/session", map[string]string{"reason": "add the cashier"},
		map[string]string{"Authorization": "Bearer " + tok.AccessToken})
	if r.status != http.StatusCreated {
		a.t.Fatalf("manage account: %d %s", r.status, r.body)
	}
	var os struct {
		AccessToken string `json:"access_token"`
	}
	r.decode(a.t, &os)
	return session{a: a, token: os.AccessToken, company: p.CompanyID.String()}
}
