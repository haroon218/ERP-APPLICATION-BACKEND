package apitest

import (
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// TestE2ERetailDay is the retail proof (X1, ADR-0047; rule in docs/plans/PRODUCT-PLAN.md Phase D), over HTTP, twice:
// once with the Retail template's own modules and once with every module switched on by the super admin, where a
// payroll run and a production order run alongside the shop. The owner sets up promotions and loyalty, buys stock;
// the super admin adds a cashier, who has no discount right and runs the day:
//
//	price check: 1 shampoo 320 → 32 off (10%)
//	r1 Ayesha: 2 shampoo 640 −64, 3 juice 240 −80 (buy 2 get 1), 2 chips + 1 soda 260 −60 (any 3 for 200) = 936 cash, 9 points
//	gift card GC-0001 sold for 500 cash
//	r2 Ayesha: 1 shampoo 320 −32 = 288, paid 279 by gift card and 9 by points; earns 2 points
//	drawer: 1,000 float + 936 + 500 = 2,436
//
// The owner counts the drinks section: juice 9 on the books, 8 on the shelf (−1, theft, 50); soda 9 on the books, 10
// on the shelf (+1, found, 30). Shrinkage: lost 50, found 30, net 20 = 1.63% of sales 1,224. Promotions gave 236 off.
// Stock 2,580 equals the Inventory account and the trial balance balances.
func TestE2ERetailDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("retail")
		retailDay(t, a, owner, p)
		owner.trialBalance(t, day(2))
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("retail")
		all := []string{"purchase_advanced", "sales_advanced", "pos", "restaurant", "wms", "assembly", "manufacturing", "credit", "hr", "payroll",
			"projects", "fixed_assets", "multi_currency"}
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": all}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		items := retailDay(t, a, owner, p)

		// A production order: 2 party packs, each 1 chips (60) + 1 soda (30), made from the shop's stock.
		pack := owner.item(map[string]any{"code": "PACK", "name": "Party pack", "unit": "pcs", "sale_price": "180"}).ID
		owner.productionOrder(t, p, pack, "2", map[string]string{items["chips"]: "1", items["soda"]: "1"})
		q, v := owner.stock(t, pack)
		eq(t, "party packs", q, "2")
		eq(t, "party pack value", v, "180")

		// A payroll run: one shop assistant on 30,000 a month.
		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll gross", run.Gross, "30000")
		eq(t, "payroll net", run.Net, "30000")

		acc := owner.trialBalance(t, day(31))
		stock := decimal.Zero
		for _, id := range []string{items["shampoo"], items["juice"], items["chips"], items["soda"], pack} {
			_, v := owner.stock(t, id)
			stock = stock.Add(v)
		}
		eq(t, "stock value with packs", stock, "2580") // 2 packs moved 180 from chips and soda into packs
		eq(t, "inventory account with packs", acc["1400"], "2580")
	})
}

// retailDay runs the shop's day (see TestE2ERetailDay) and checks every number; it returns the item ids.
func retailDay(t *testing.T, a *api, owner session, p provisioned) map[string]string {
	t.Helper()
	id := func(path string, body map[string]any) string {
		t.Helper()
		var x idBody
		owner.post(path, body, &x)
		if x.ID == "" {
			t.Fatalf("POST %s: no id", path)
		}
		return x.ID
	}

	// ---- set-up by the owner ----
	hair := id("/api/v1/inventory/categories", map[string]any{"code": "X1-HAIR", "name": "Hair care"})
	drinks := id("/api/v1/inventory/categories", map[string]any{"code": "X1-DRK", "name": "Drinks"})
	snacks := id("/api/v1/inventory/categories", map[string]any{"code": "X1-SNK", "name": "Snacks"})
	item := func(code, name, price, cat string) string {
		return owner.item(map[string]any{"code": code, "name": name, "unit": "pcs", "sale_price": price, "category_id": cat}).ID
	}
	shampoo, juice := item("SHAMPOO", "Shampoo", "320", hair), item("JUICE", "Juice", "80", drinks)
	chips, soda := item("CHIPS", "Chips", "100", snacks), item("SODA", "Soda", "60", drinks)
	bill := owner.quickPurchase(p, owner.vendor("Wholesaler", 0), 1, map[string]any{"method": "cash"},
		buyLine(shampoo, "10", "200"), buyLine(juice, "12", "50"), buyLine(chips, "10", "60"), buyLine(soda, "10", "30"))
	eq(t, "purchase", bill.Total, "3500")

	promo := func(name, kind string, rule map[string]any) {
		id("/api/v1/inventory/promotions", map[string]any{"name": name, "kind": kind, "rule": rule, "is_active": true})
	}
	promo("Shampoo 10% off", "percent", map[string]any{"item_ids": []string{shampoo}, "percent": "10"})
	promo("Juice buy 2 get 1", "buy_x_get_y", map[string]any{"item_ids": []string{juice}, "buy_qty": "2", "get_qty": "1"})
	promo("Snacks any 3 for 200", "mix_match", map[string]any{"item_ids": []string{chips, soda}, "mix_qty": "3", "mix_price": "200"})
	owner.call(http.MethodPut, "/api/v1/pos/loyalty/program", map[string]any{"points_per_unit": "0.01", "point_value": "1", "min_redeem_points": "5",
		"is_active": true, "version": 0}, http.StatusOK, nil)
	ayesha := owner.customer("Ayesha", "0", 0)
	term := id("/api/v1/pos/terminals", map[string]any{"code": "TILL-1", "name": "Front till", "warehouse_id": p.WarehouseID, "max_line_discount_pct": "0"})

	// The super admin adds a cashier ("Manage account").
	cs := a.cashier(t, p)

	// ---- the day, by the cashier ----
	var shift idBody
	cs.post("/api/v1/pos/shifts", map[string]any{"terminal_id": term, "opening_float": "1000", "business_date": day(2)}, &shift)
	var quote struct {
		Lines []struct {
			Name     string `json:"name"`
			Discount string `json:"discount"`
		} `json:"lines"`
		Total string `json:"total"`
	}
	cs.call(http.MethodPost, "/api/v1/pos/promotions/quote", map[string]any{"lines": []map[string]any{{"item_id": shampoo, "qty": "1", "unit_price": "320"}}}, http.StatusOK, &quote)
	eq(t, "price check", quote.Total, "32")
	cart := []map[string]any{{"item_id": shampoo, "qty": "2", "unit_price": "320"}, {"item_id": juice, "qty": "3", "unit_price": "80"},
		{"item_id": chips, "qty": "2", "unit_price": "100"}, {"item_id": soda, "qty": "1", "unit_price": "60"}}
	cs.call(http.MethodPost, "/api/v1/pos/promotions/quote", map[string]any{"lines": cart}, http.StatusOK, &quote)
	eq(t, "promotions", quote.Total, "204")
	var lines []map[string]any
	for i, l := range cart {
		lines = append(lines, map[string]any{"item_id": l["item_id"], "qty": l["qty"], "discount": quote.Lines[i].Discount})
	}
	eq(t, "mix and match chips", quote.Lines[2].Discount, "46.16")

	sell := func(body map[string]any, want string) {
		t.Helper()
		body["shift_id"] = shift.ID
		var out struct {
			Total string `json:"total"`
		}
		cs.post("/api/v1/pos/sales", body, &out)
		eq(t, "receipt total", out.Total, want)
	}
	over := map[string]any{"shift_id": shift.ID, "lines": []map[string]any{{"item_id": shampoo, "qty": "1", "discount": "33"}}, "tenders": []map[string]any{{"method": "cash"}}}
	expectProblem(t, cs.do(http.MethodPost, "/api/v1/pos/sales", over), http.StatusForbidden, "discount_over_limit")
	sell(map[string]any{"customer_id": ayesha, "lines": lines, "tenders": []map[string]any{{"method": "cash"}}}, "936")
	points := func(want string) {
		t.Helper()
		var acc struct {
			Points string `json:"points"`
		}
		cs.get("/api/v1/pos/loyalty/accounts/"+ayesha, &acc)
		eq(t, "Ayesha's points", acc.Points, want)
	}
	points("9")

	cs.post("/api/v1/pos/gift-cards", map[string]any{"shift_id": shift.ID, "code": "GC-0001", "amount": "500", "method": "cash"}, nil)
	sell(map[string]any{"customer_id": ayesha, "lines": []map[string]any{{"item_id": shampoo, "qty": "1", "discount": "32"}},
		"tenders": []map[string]any{{"method": "gift_card", "amount": "279", "reference": "GC-0001"}, {"method": "points", "amount": "9"}}}, "288")
	points("2")
	var card struct {
		Balance string `json:"balance"`
	}
	cs.get("/api/v1/pos/gift-cards/GC-0001", &card)
	eq(t, "gift card balance", card.Balance, "221")

	var closed struct {
		Shift struct {
			ExpectedCash string `json:"expected_cash"`
			Variance     string `json:"variance"`
		} `json:"shift"`
	}
	cs.call(http.MethodPost, "/api/v1/pos/shifts/"+shift.ID+"/close", map[string]any{"denominations": []map[string]any{
		{"value": "1000", "count": 2}, {"value": "100", "count": 4}, {"value": "20", "count": 1}, {"value": "10", "count": 1}, {"value": "5", "count": 1},
		{"value": "1", "count": 1}}}, http.StatusOK, &closed)
	eq(t, "expected cash", closed.Shift.ExpectedCash, "2436")
	eq(t, "variance", closed.Shift.Variance, "0")

	// ---- the owner counts the drinks section ----
	var book page[struct {
		ItemID string `json:"item_id"`
		Qty    string `json:"qty"`
	}]
	owner.get("/api/v1/inventory/stock?warehouse_id="+p.WarehouseID.String()+"&category_id="+drinks, &book)
	onBook := map[string]string{}
	for _, r := range book.Items {
		onBook[r.ItemID] = r.Qty
	}
	eq(t, "juice on the books", onBook[juice], "9")
	eq(t, "soda on the books", onBook[soda], "9")
	var count struct {
		Status     string `json:"status"`
		TotalValue string `json:"total_value"`
	}
	owner.post("/api/v1/inventory/adjustments", map[string]any{"warehouse_id": p.WarehouseID, "date": at(2), "reason_code": "THEFT", "notes": "Count: Drinks",
		"lines": []map[string]any{{"item_id": juice, "qty": "-1", "reason_code": "THEFT"}, {"item_id": soda, "qty": "1", "reason_code": "FOUND"}}}, &count)
	if count.Status != "posted" {
		t.Fatalf("count = %+v", count)
	}

	// ---- the books and the reports ----
	stock := decimal.Zero
	for _, it := range []string{shampoo, juice, chips, soda} {
		_, v := owner.stock(t, it)
		stock = stock.Add(v)
	}
	eq(t, "stock value", stock, "2580") // 7 shampoo 1,400 + 8 juice 400 + 8 chips 480 + 10 soda 300
	acc := owner.trialBalance(t, day(2))
	eq(t, "inventory account", acc["1400"], "2580")

	type row = map[string]any
	var promos, shrink struct {
		Items  []row `json:"items"`
		Totals row   `json:"totals"`
	}
	owner.get("/api/v1/reports/run/pos.promotions?from="+day(2)+"&to="+day(2), &promos)
	want := [][3]string{{"Shampoo 10% off", "96", "864"}, {"Juice buy 2 get 1", "80", "160"}, {"Snacks any 3 for 200", "60", "200"}}
	if len(promos.Items) != len(want) {
		t.Fatalf("promotions report = %+v", promos.Items)
	}
	for i, w := range want {
		r := promos.Items[i]
		got := r["discount"].(string) + "/" + r["sales"].(string)
		if r["name"] != w[0] || !sameNumbers(got, w[1]+"/"+w[2]) {
			t.Errorf("promotion %d = %v %s, want %v", i, r["name"], got, w)
		}
	}
	owner.get("/api/v1/reports/run/inventory.shrinkage?from="+day(2)+"&to="+day(2), &shrink)
	got := ""
	for _, k := range []string{"lost", "found", "net_loss", "sales", "pct_of_sales"} {
		s, _ := shrink.Totals[k].(string)
		got += s + "/"
	}
	if !sameNumbers(got[:len(got)-1], "50/30/20/1224/1.63") {
		t.Errorf("shrinkage totals = %s, want 50/30/20/1224/1.63 (rows %+v)", got, shrink.Items)
	}
	return map[string]string{"shampoo": shampoo, "juice": juice, "chips": chips, "soda": soda}
}

// cashier is a till user added by the super admin through "Manage account".
func (a *api) cashier(t *testing.T, p provisioned) session {
	t.Helper()
	return a.staff(t, p, "cashier")
}

// staff is a user with one built-in role (by code), added by the super admin through "Manage account".
func (a *api) staff(t *testing.T, p provisioned, role string) session {
	t.Helper()
	manage := a.manageAccount(p)
	var roles page[struct {
		ID   string `json:"id"`
		Code string `json:"code"`
	}]
	manage.get("/api/v1/roles", &roles)
	roleID := ""
	for _, r := range roles.Items {
		if r.Code == role {
			roleID = r.ID
		}
	}
	if roleID == "" {
		t.Fatalf("no %s role", role)
	}
	email := role + "@" + p.Slug + ".test"
	manage.post("/api/v1/users", map[string]any{"email": email, "full_name": "Bilal", "password": password,
		"roles": []map[string]any{{"role_id": roleID, "company_id": p.CompanyID, "branch_id": p.BranchID}}}, nil)
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	a.do(http.MethodPost, "/api/v1/auth/login", map[string]string{"tenant": p.Slug, "email": email, "password": password}, nil).decode(t, &tok)
	return session{a: a, token: tok.AccessToken, company: p.CompanyID.String()}
}

// trialBalance fails unless the trial balance balances on the date and returns closing balances by account code.
func (s session) trialBalance(t *testing.T, asOf string) map[string]string {
	t.Helper()
	var tb struct {
		Rows []struct {
			Code    string `json:"code"`
			Closing string `json:"closing"`
		} `json:"rows"`
		Balanced bool `json:"balanced"`
	}
	s.get("/api/v1/acct/reports/trial-balance?as_of="+asOf, &tb)
	if !tb.Balanced {
		t.Fatalf("trial balance on %s does not balance: %+v", asOf, tb)
	}
	acc := map[string]string{}
	for _, r := range tb.Rows {
		acc[r.Code] = r.Closing
	}
	return acc
}

// productionOrder makes qty of an item from a one-level recipe (component id → qty per unit) on day 3: recipe,
// work order, release, completion (materials backflushed), close.
func (s session) productionOrder(t *testing.T, p provisioned, itemID, qty string, recipe map[string]string, completion ...map[string]any) {
	t.Helper()
	var lines []map[string]any
	for id, q := range recipe {
		lines = append(lines, map[string]any{"item_id": id, "qty": q})
	}
	var bom idBody
	s.post("/api/v1/mfg/boms", map[string]any{"item_id": itemID, "output_qty": "1", "lines": lines}, &bom)
	var wo struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	s.post("/api/v1/mfg/work-orders", map[string]any{"warehouse_id": p.WarehouseID, "date": at(3), "item_id": itemID, "bom_id": bom.ID, "qty": qty}, &wo)
	s.call(http.MethodPost, "/api/v1/mfg/work-orders/"+wo.ID+"/release", nil, http.StatusOK, nil)
	done := map[string]any{"date": at(3), "qty": qty, "final": true}
	for _, c := range completion {
		for k, v := range c {
			done[k] = v
		}
	}
	s.post("/api/v1/mfg/work-orders/"+wo.ID+"/completions", done, nil)
	s.call(http.MethodPost, "/api/v1/mfg/work-orders/"+wo.ID+"/close", map[string]any{"date": at(3)}, http.StatusOK, &wo)
	if wo.Status != "closed" {
		t.Fatalf("work order after close = %+v", wo)
	}
}

type payrollRunBody struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Gross  string `json:"gross"`
	Net    string `json:"net"`
}

// payrollRun pays one employee a fixed monthly basic for January 2027 (no attendance kept, no tax): salary set-up,
// employee, run, compute, approve, post. The owner holds the segregation-of-duties override.
func (s session) payrollRun(t *testing.T, p provisioned, basic string) payrollRunBody {
	t.Helper()
	co := p.CompanyID.String()
	s.post("/api/v1/payroll/components", map[string]any{"company_id": co, "code": "WAGE", "name": "Basic", "kind": "earning", "calc": "fixed", "sort_order": 10}, nil)
	var st, group idBody
	s.post("/api/v1/payroll/structures", map[string]any{"company_id": co, "code": "SHOP", "name": "Shop staff", "lines": []map[string]any{{"component": "WAGE"}}}, &st)
	s.post("/api/v1/payroll/pay-groups", map[string]any{"company_id": co, "code": "SHOP-MONTHLY", "name": "Monthly", "frequency": "monthly", "country": "PK",
		"tax_year_start_month": 7, "pay_without_attendance": true}, &group)
	var emp idBody
	s.post("/api/v1/hr/employees", map[string]any{"company_id": co, "name": "Sana", "join_date": "2026-12-01T00:00:00Z", "pay_group_id": group.ID, "pay_type": "monthly"}, &emp)
	s.call(http.MethodPost, "/api/v1/payroll/salaries", map[string]any{"company_id": co, "employee_id": emp.ID, "structure_id": st.ID, "effective_from": "2026-12-01T00:00:00Z",
		"values": map[string]string{"WAGE": basic}}, http.StatusOK, nil)
	var run payrollRunBody
	s.post("/api/v1/payroll/runs", map[string]any{"company_id": co, "pay_group_id": group.ID, "period_start": at(1), "period_end": at(31)}, &run)
	s.call(http.MethodPost, "/api/v1/payroll/runs/"+run.ID+"/compute", nil, http.StatusOK, &run)
	s.call(http.MethodPost, "/api/v1/payroll/runs/"+run.ID+"/approve", nil, http.StatusNoContent, nil)
	s.call(http.MethodPost, "/api/v1/payroll/runs/"+run.ID+"/post", nil, http.StatusOK, &run)
	if run.Status != "posted" {
		t.Fatalf("payroll run = %+v", run)
	}
	return run
}
