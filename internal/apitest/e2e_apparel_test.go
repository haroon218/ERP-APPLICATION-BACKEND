package apitest

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// TestE2EApparelDay is the apparel and footwear proof (X6, ADR-0051; rule in docs/plans/PRODUCT-PLAN.md Phase D),
// over HTTP, twice: with the Apparel template's own modules, and with every module on (plus a payroll run and a
// production order).
//
// Day 1, the owner: style TEE (1,000) made in S, M × Black, White, season Summer 2027, collection Eid (its four
// variants take them); JEANS (2,500, Winter 2027) as a plain item. Buys 10 of each tee variant @ 400 and 10 jeans
// @ 1,000 (26,000 cash). The grid shows 10 in each of the 4 cells, 40 in all.
// Day 2, the till: 3 TEE M/Black + 1 TEE S/White + 2 JEANS = 9,000 cash. The owner marks Summer 2027 down 30%
// (5 items: the style and its 4 variants; a tee is now 700). A customer brings back a TEE M/Black without a
// receipt: 700 as a store-credit voucher, which pays for a TEE M/White (700). Drawer 1,000 + 9,000 = 10,000.
// Day 3: the markdown is undone (tees 1,000 again; jeans untouched).
// Sell-through Summer 2027: TEE received 40, sold 4 (4 − 1 back + 1), on hand 36 = 10%; with jeans 2 of 10 = 20%.
// Grid: M/Black 8, M/White 9, S/Black 10, S/White 9 = 36. Stock 36 × 400 + 8 × 1,000 = 22,400 = Inventory account.
func TestE2EApparelDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("apparel")
		apparelDay(t, owner, p)
		acc := owner.trialBalance(t, day(3))
		eq(t, "inventory account", acc["1400"], "22400")
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("apparel")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		items := apparelDay(t, owner, p)

		// A production order: 2 gift boxes of 1 pair of jeans each.
		box := owner.item(map[string]any{"code": "GIFTBOX", "name": "Jeans gift box", "unit": "pcs", "sale_price": "3000"}).ID
		owner.productionOrder(t, p, box, "2", map[string]string{items["jeans"]: "1"})
		q, v := owner.stock(t, box)
		eq(t, "gift boxes", q, "2")
		eq(t, "gift box value", v, "2000")

		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")

		acc := owner.trialBalance(t, day(31))
		eq(t, "inventory account with boxes", acc["1400"], "22400")
	})
}

func apparelDay(t *testing.T, owner session, p provisioned) map[string]string {
	t.Helper()
	str := func(v any) string { return fmt.Sprint(v) }
	// ---- day 1, the owner ----
	tee := owner.item(map[string]any{"code": "TEE", "name": "Cotton tee", "unit": "pcs", "sale_price": "1000"}).ID
	var vs page[struct {
		ID     string            `json:"id"`
		Code   string            `json:"code"`
		Values map[string]string `json:"variant_values"`
		Season *string           `json:"season"`
	}]
	owner.post("/api/v1/inventory/items/"+tee+"/variants", map[string]any{"axes": []map[string]any{
		{"attribute": "size", "values": []string{"S", "M"}}, {"attribute": "colour", "values": []string{"Black", "White"}}}}, &vs)
	if len(vs.Items) != 4 {
		t.Fatalf("variants = %+v", vs.Items)
	}
	v := map[string]string{}
	for _, x := range vs.Items {
		v[x.Values["size"]+"/"+x.Values["colour"]] = x.ID
	}
	var style struct {
		Version int `json:"version"`
	}
	owner.get("/api/v1/inventory/items/"+tee, &style)
	owner.call(http.MethodPatch, "/api/v1/inventory/items/"+tee, map[string]any{"version": style.Version, "season": "Summer 2027", "collection": "Eid"}, http.StatusOK, nil)
	var mb struct {
		Season     *string `json:"season"`
		Collection *string `json:"collection"`
	}
	owner.get("/api/v1/inventory/items/"+v["M/Black"], &mb)
	if mb.Season == nil || *mb.Season != "Summer 2027" || mb.Collection == nil || *mb.Collection != "Eid" {
		t.Fatalf("variant season = %v / %v", mb.Season, mb.Collection)
	}
	jeans := owner.item(map[string]any{"code": "JEANS", "name": "Denim jeans", "unit": "pcs", "sale_price": "2500"}).ID
	owner.get("/api/v1/inventory/items/"+jeans, &style)
	owner.call(http.MethodPatch, "/api/v1/inventory/items/"+jeans, map[string]any{"version": style.Version, "season": "Winter 2027"}, http.StatusOK, nil)
	var summer page[idBody]
	owner.get("/api/v1/inventory/items?season=Summer%202027", &summer)
	if len(summer.Items) != 5 {
		t.Fatalf("Summer 2027 items = %d, want 5 (the style and its variants)", len(summer.Items))
	}

	bill := owner.quickPurchase(p, owner.vendor("Textile Mills", 30), 1, map[string]any{"method": "cash"},
		buyLine(v["S/Black"], "10", "400"), buyLine(v["S/White"], "10", "400"), buyLine(v["M/Black"], "10", "400"), buyLine(v["M/White"], "10", "400"),
		buyLine(jeans, "10", "1000"))
	eq(t, "bought", bill.Total, "26000")

	type gridBody struct {
		Rows  []string `json:"rows"`
		Cols  []string `json:"cols"`
		Cells []struct {
			Row    string `json:"row"`
			Col    string `json:"col"`
			OnHand money  `json:"on_hand"`
		} `json:"cells"`
		Total money `json:"total"`
	}
	grid := func() (map[string]string, gridBody) {
		var g gridBody
		owner.get("/api/v1/inventory/items/"+tee+"/variant-grid", &g)
		out := map[string]string{}
		for _, c := range g.Cells {
			out[c.Row+"/"+c.Col] = dec(t, c.OnHand).String()
		}
		return out, g
	}
	cells, g := grid()
	if fmt.Sprint(g.Rows) != "[S M]" || fmt.Sprint(g.Cols) != "[Black White]" || cells["M/Black"] != "10" {
		t.Fatalf("grid = %+v", g)
	}
	eq(t, "grid total", g.Total, "40")

	// ---- day 2, the till ----
	var term idBody
	owner.post("/api/v1/pos/terminals", map[string]any{"code": "TILL-1", "name": "Front till", "warehouse_id": p.WarehouseID}, &term)
	var shift idBody
	owner.post("/api/v1/pos/shifts", map[string]any{"terminal_id": term.ID, "opening_float": "1000", "business_date": day(2)}, &shift)
	var sale struct {
		Total money `json:"total"`
	}
	owner.post("/api/v1/pos/sales", map[string]any{"shift_id": shift.ID, "lines": []map[string]any{
		{"item_id": v["M/Black"], "qty": "3"}, {"item_id": v["S/White"], "qty": "1"}, {"item_id": jeans, "qty": "2"}},
		"tenders": []map[string]any{{"method": "cash"}}}, &sale)
	eq(t, "first receipt", sale.Total, "9000")

	var md struct {
		ID    string `json:"id"`
		Items int    `json:"items"`
	}
	owner.post("/api/v1/inventory/markdowns", map[string]any{"name": "Summer clearance", "percent": "30", "season": "Summer 2027"}, &md)
	if md.Items != 5 {
		t.Fatalf("markdown items = %d, want 5", md.Items)
	}
	var price struct {
		SalePrice money `json:"sale_price"`
	}
	owner.get("/api/v1/inventory/items/"+v["M/White"], &price)
	eq(t, "tee after markdown", price.SalePrice, "700")
	owner.get("/api/v1/inventory/items/"+jeans, &price)
	eq(t, "jeans untouched", price.SalePrice, "2500")

	// Exchange without a receipt: the tee comes back at today's price as store credit, which pays for another.
	var ret struct {
		Total   money `json:"total"`
		Voucher *struct {
			Code    string `json:"code"`
			Balance money  `json:"balance"`
		} `json:"voucher"`
	}
	owner.post("/api/v1/pos/returns", map[string]any{"shift_id": shift.ID, "no_receipt": true, "reason": "Wrong size, no receipt",
		"items": []map[string]any{{"item_id": v["M/Black"], "qty": "1"}}, "refund_method": "store_credit"}, &ret)
	if ret.Voucher == nil {
		t.Fatalf("no store-credit voucher: %+v", ret)
	}
	eq(t, "return at today's price", ret.Total, "700")
	eq(t, "voucher", ret.Voucher.Balance, "700")
	owner.post("/api/v1/pos/sales", map[string]any{"shift_id": shift.ID, "lines": []map[string]any{{"item_id": v["M/White"], "qty": "1"}},
		"tenders": []map[string]any{{"method": "store_credit", "amount": "700", "reference": ret.Voucher.Code}}}, &sale)
	eq(t, "exchange receipt", sale.Total, "700")
	var closed struct {
		Shift struct {
			ExpectedCash string `json:"expected_cash"`
			Variance     string `json:"variance"`
		} `json:"shift"`
	}
	owner.call(http.MethodPost, "/api/v1/pos/shifts/"+shift.ID+"/close", map[string]any{"denominations": []map[string]any{{"value": "1000", "count": 10}}},
		http.StatusOK, &closed)
	eq(t, "expected cash", closed.Shift.ExpectedCash, "10000")
	eq(t, "variance", closed.Shift.Variance, "0")

	// ---- day 3: the markdown is undone ----
	owner.call(http.MethodPost, "/api/v1/inventory/markdowns/"+md.ID+"/revert", map[string]any{}, http.StatusOK, nil)
	owner.get("/api/v1/inventory/items/"+v["M/White"], &price)
	eq(t, "tee after undo", price.SalePrice, "1000")
	expectProblem(t, owner.do(http.MethodPost, "/api/v1/inventory/markdowns/"+md.ID+"/revert", map[string]any{}), http.StatusConflict, "already_reverted")

	// ---- the books ----
	type report struct {
		Rows   []map[string]any `json:"items"`
		Totals map[string]any   `json:"totals"`
	}
	var st report
	owner.get("/api/v1/reports/run/inventory.sell_through?season=Summer%202027&from="+day(1)+"&to="+day(31), &st)
	if len(st.Rows) != 1 || st.Rows[0]["code"] != "TEE" ||
		!sameNumbers(str(st.Rows[0]["received"])+"/"+str(st.Rows[0]["sold"])+"/"+str(st.Rows[0]["on_hand"])+"/"+str(st.Rows[0]["sell_through"]), "40/4/36/10") {
		t.Errorf("sell-through Summer 2027 = %+v", st.Rows)
	}
	owner.get("/api/v1/reports/run/inventory.sell_through?from="+day(1)+"&to="+day(31), &st)
	byCode := map[string]map[string]any{}
	for _, x := range st.Rows {
		byCode[str(x["code"])] = x
	}
	if j := byCode["JEANS"]; j == nil || !sameNumbers(str(j["sold"])+"/"+str(j["on_hand"])+"/"+str(j["sell_through"]), "2/8/20") {
		t.Errorf("sell-through jeans = %+v", byCode["JEANS"])
	}

	cells, g = grid()
	if cells["M/Black"] != "8" || cells["M/White"] != "9" || cells["S/Black"] != "10" || cells["S/White"] != "9" {
		t.Errorf("grid after the day = %+v", cells)
	}
	eq(t, "grid total after the day", g.Total, "36")
	total := decimal.Zero
	for _, id := range []string{v["S/Black"], v["S/White"], v["M/Black"], v["M/White"], jeans} {
		_, val := owner.stock(t, id)
		total = total.Add(val)
	}
	eq(t, "stock value", total, "22400")
	return map[string]string{"jeans": jeans}
}
