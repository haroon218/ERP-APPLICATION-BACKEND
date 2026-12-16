package apitest

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

// TestE2EBakeryDay is the bakery proof (X4, ADR-0053; rule in docs/plans/PRODUCT-PLAN.md Phase D), over HTTP,
// twice: with the Bakery template's own modules, and with every module on (plus a payroll run and a production
// order).
//
// Day 1, the owner buys 50 kg flour @ 100, 10 kg butter @ 1,000 and 20 kg sugar @ 150 (18,000 cash). BREAD (200,
// shelf life 1 day, par 20): 10 from 5 kg flour + 0.5 kg butter (100 each). CAKE (3,000, shelf life 2 days, par
// 0): 1 from 0.5 kg each of flour, butter and sugar (625). Ali pre-orders a cake for day 2 at 16:00 ("Happy
// Birthday Sara") with a 1,000 cash deposit; Bilal pre-orders one for day 3 with 500 and cancels it.
// Day 2: the plan suggests 20 bread (par 20, nothing fresh) and 1 cake (Ali's): flour 10.5, butter 1.5, sugar 0.5.
// Baked: 20 bread (2,000, last selling day day 2), 1 cake (625, day 3). 15 bread sold for 3,000 cash. Ali collects
// (2,000 cash; the 1,000 deposit is used first). At closing the 5 bread left are stale and written off (500).
// Day 3: the plan suggests 20 bread again and no cake (Bilal's order was cancelled).
// Made / sold / wasted: BREAD 20 / 15 / 5 (25%, 500), CAKE 1 / 1 / 0. Stock: flour 39.5 (3,950), butter 8.5
// (8,500), sugar 19.5 (2,925) = 15,375 = Inventory account. Customer Advances keep Bilal's 500.
func TestE2EBakeryDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("bakery")
		bakeryDay(t, owner, p)
		acc := owner.trialBalance(t, day(3))
		eq(t, "inventory account", acc["1400"], "15375")
		eq(t, "customer advances", strings.TrimPrefix(acc["2120"], "-"), "500")
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("bakery")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		items := bakeryDay(t, owner, p)

		// A production order: 2 sugar packs of 1 kg sugar each (no expiry on a pack).
		pack := owner.item(map[string]any{"code": "SUGARPACK", "name": "Sugar pack", "unit": "pcs", "sale_price": "300"}).ID
		owner.call(http.MethodPut, "/api/v1/inventory/items/"+pack+"/features/expiry", map[string]any{"on": false}, http.StatusOK, nil)
		owner.productionOrder(t, p, pack, "2", map[string]string{items["sugar"]: "1"})
		q, v := owner.stock(t, pack)
		eq(t, "sugar packs", q, "2")
		eq(t, "sugar pack value", v, "300")

		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")

		acc := owner.trialBalance(t, day(31))
		eq(t, "inventory account with packs", acc["1400"], "15375")
	})
}

func bakeryDay(t *testing.T, owner session, p provisioned) map[string]string {
	t.Helper()
	str := func(v any) string { return fmt.Sprint(v) }
	// ---- day 1 ----
	kg := func(code, name string) string {
		return owner.item(map[string]any{"code": code, "name": name, "unit": "kg", "sale_price": "0"}).ID
	}
	flour, butter, sugar := kg("FLOUR", "Flour"), kg("BUTTER", "Butter"), kg("SUGAR", "Sugar")
	buy := func(id, qty, price string) map[string]any {
		l := buyLine(id, qty, price)
		l["expiry_date"] = "2027-06-30"
		return l
	}
	bill := owner.quickPurchase(p, owner.vendor("Mill Supplies", 30), 1, map[string]any{"method": "cash"},
		buy(flour, "50", "100"), buy(butter, "10", "1000"), buy(sugar, "20", "150"))
	eq(t, "bought", bill.Total, "18000")

	product := func(code, name, price string, shelf int, par string, out string, recipe map[string]string) string {
		id := owner.item(map[string]any{"code": code, "name": name, "unit": "pcs", "sale_price": price}).ID
		var it struct {
			Version int `json:"version"`
		}
		owner.get("/api/v1/inventory/items/"+id, &it)
		owner.call(http.MethodPatch, "/api/v1/inventory/items/"+id, map[string]any{"version": it.Version, "shelf_life_days": shelf, "reorder_level": par}, http.StatusOK, nil)
		var lines []map[string]any
		for c, q := range recipe {
			lines = append(lines, map[string]any{"item_id": c, "qty": q})
		}
		owner.post("/api/v1/mfg/boms", map[string]any{"item_id": id, "output_qty": out, "lines": lines}, nil)
		return id
	}
	bread := product("BREAD", "White bread", "200", 1, "20", "10", map[string]string{flour: "5", butter: "0.5"})
	cake := product("CAKE", "Custom cake", "3000", 2, "0", "1", map[string]string{flour: "0.5", butter: "0.5", sugar: "0.5"})
	var shelf struct {
		ShelfLifeDays *int `json:"shelf_life_days"`
	}
	owner.get("/api/v1/inventory/items/"+bread, &shelf)
	if shelf.ShelfLifeDays == nil || *shelf.ShelfLifeDays != 1 {
		t.Fatalf("bread shelf life = %v", shelf.ShelfLifeDays)
	}

	type preorder struct {
		ID        string `json:"id"`
		DocNo     string `json:"doc_no"`
		PickupAt  string `json:"pickup_at"`
		Message   string `json:"message"`
		Total     money  `json:"total"`
		Deposit   money  `json:"deposit"`
		DepositNo string `json:"deposit_no"`
		Balance   money  `json:"balance"`
		Status    string `json:"status"`
		InvoiceNo string `json:"invoice_no"`
	}
	ali, bilal := owner.customer("Ali", "0", 0), owner.customer("Bilal", "0", 0)
	var po preorder
	owner.post("/api/v1/sales/preorders", map[string]any{"customer_id": ali, "pickup_at": day(2) + "T16:00", "message": "Happy Birthday Sara",
		"lines": []map[string]any{{"item_id": cake, "qty": "1", "note": "Chocolate, 1 kg"}}, "deposit": "1000", "deposit_method": "cash", "date": day(1)}, &po)
	if po.DocNo != "PRE-000001" || po.PickupAt != day(2)+"T16:00" || po.DepositNo == "" || po.Status != "open" {
		t.Fatalf("pre-order = %+v", po)
	}
	eq(t, "pre-order total", po.Total, "3000")
	eq(t, "pre-order balance", po.Balance, "2000")
	expectProblem(t, owner.do(http.MethodPost, "/api/v1/sales/preorders", map[string]any{"customer_id": ali, "pickup_at": day(2) + "T16:00",
		"lines": []map[string]any{{"item_id": cake, "qty": "1"}}, "deposit": "5000"}), http.StatusUnprocessableEntity, "deposit_too_big")
	var po2 preorder
	owner.post("/api/v1/sales/preorders", map[string]any{"customer_id": bilal, "pickup_at": day(3) + "T11:00",
		"lines": []map[string]any{{"item_id": cake, "qty": "1"}}, "deposit": "500", "date": day(1)}, &po2)
	owner.call(http.MethodPost, "/api/v1/sales/preorders/"+po2.ID+"/cancel", map[string]any{"reason": "Party moved"}, http.StatusOK, &po2)
	if po2.Status != "cancelled" {
		t.Fatalf("cancelled = %+v", po2)
	}
	var due page[preorder]
	owner.get("/api/v1/sales/preorders?status=open&date="+day(2), &due)
	if len(due.Items) != 1 || due.Items[0].Message != "Happy Birthday Sara" {
		t.Errorf("pickups on day 2 = %+v", due.Items)
	}

	// ---- day 2: plan, bake, sell ----
	type planBody struct {
		Lines []struct {
			Code      string `json:"code"`
			Par       money  `json:"par"`
			Fresh     money  `json:"fresh"`
			Preorders money  `json:"preorders"`
			Suggested money  `json:"suggested"`
		} `json:"lines"`
		Needs []struct {
			Code  string `json:"code"`
			Need  money  `json:"need"`
			Short money  `json:"short"`
		} `json:"needs"`
		Short bool `json:"short"`
	}
	plan := func(d int) (map[string]string, map[string]string) {
		var pl planBody
		owner.call(http.MethodPost, "/api/v1/mfg/bake-plan", map[string]any{"date": day(d), "warehouse_id": p.WarehouseID}, http.StatusOK, &pl)
		sug, needs := map[string]string{}, map[string]string{}
		for _, l := range pl.Lines {
			sug[l.Code] = dec(t, l.Suggested).String()
		}
		for _, n := range pl.Needs {
			needs[n.Code] = dec(t, n.Need).String()
		}
		if pl.Short {
			t.Errorf("plan for day %d is short: %+v", d, pl.Needs)
		}
		return sug, needs
	}
	sug, needs := plan(2)
	if sug["BREAD"] != "20" || sug["CAKE"] != "1" {
		t.Fatalf("day 2 suggestions = %v", sug)
	}
	if needs["FLOUR"] != "10.5" || needs["BUTTER"] != "1.5" || needs["SUGAR"] != "0.5" {
		t.Fatalf("day 2 needs = %v", needs)
	}
	var baked struct {
		Batches []struct {
			Code       string  `json:"code"`
			Qty        money   `json:"qty"`
			DocNo      string  `json:"doc_no"`
			ExpiryDate *string `json:"expiry_date"`
			Cost       money   `json:"cost"`
		} `json:"batches"`
		Cost money `json:"cost"`
	}
	owner.post("/api/v1/mfg/bakes", map[string]any{"date": day(2), "warehouse_id": p.WarehouseID, "lines": []map[string]any{
		{"item_id": bread, "qty": "20"}, {"item_id": cake, "qty": "1"}}}, &baked)
	if len(baked.Batches) != 2 {
		t.Fatalf("baked = %+v", baked)
	}
	for _, b := range baked.Batches {
		switch b.Code {
		case "BREAD":
			eq(t, "bread cost", b.Cost, "2000")
			if b.ExpiryDate == nil || *b.ExpiryDate != day(2) {
				t.Errorf("bread sells through %v, want %s", b.ExpiryDate, day(2))
			}
		case "CAKE":
			eq(t, "cake cost", b.Cost, "625")
			if b.ExpiryDate == nil || *b.ExpiryDate != day(3) {
				t.Errorf("cake sells through %v, want %s", b.ExpiryDate, day(3))
			}
		}
	}
	eq(t, "bake cost", baked.Cost, "2625")

	var sale saleResult
	owner.post("/api/v1/sales/quick-sales", map[string]any{"warehouse_id": p.WarehouseID, "date": day(2),
		"lines": []map[string]any{{"item_id": bread, "qty": "15"}}, "payments": []map[string]any{{"method": "cash", "amount": "3000"}}}, &sale)
	eq(t, "bread sale", sale.Total, "3000")

	owner.call(http.MethodPost, "/api/v1/sales/preorders/"+po.ID+"/collect", map[string]any{"date": day(2),
		"payments": []map[string]any{{"method": "cash", "amount": "2000"}}}, http.StatusOK, &po)
	if po.Status != "collected" || po.InvoiceNo == "" {
		t.Fatalf("collected = %+v", po)
	}
	expectProblem(t, owner.do(http.MethodPost, "/api/v1/sales/preorders/"+po.ID+"/collect", map[string]any{}), http.StatusConflict, "preorder_closed")

	// Closing: what is past its last selling day goes in the bin.
	var stale page[struct {
		Code       string `json:"code"`
		LotID      string `json:"lot_id"`
		ExpiryDate string `json:"expiry_date"`
		Qty        money  `json:"qty"`
	}]
	owner.get("/api/v1/inventory/stale-stock?warehouse_id="+p.WarehouseID.String()+"&date="+day(1), &stale)
	if len(stale.Items) != 0 {
		t.Errorf("stale on day 1 = %+v", stale.Items)
	}
	owner.get("/api/v1/inventory/stale-stock?warehouse_id="+p.WarehouseID.String()+"&date="+day(2), &stale)
	if len(stale.Items) != 1 || stale.Items[0].Code != "BREAD" || stale.Items[0].ExpiryDate != day(2) {
		t.Fatalf("stale on day 2 = %+v", stale.Items)
	}
	eq(t, "stale bread", stale.Items[0].Qty, "5")
	var wo struct {
		TotalValue money `json:"total_value"`
	}
	owner.post("/api/v1/inventory/write-offs", map[string]any{"warehouse_id": p.WarehouseID, "date": at(2), "reason_code": "STALE",
		"lines": []map[string]any{{"item_id": bread, "lot_id": stale.Items[0].LotID, "qty": "5"}}}, &wo)
	eq(t, "written off", dec(t, wo.TotalValue).Abs(), "500")

	// ---- day 3 ----
	sug, _ = plan(3)
	if sug["BREAD"] != "20" || sug["CAKE"] != "0" {
		t.Errorf("day 3 suggestions = %v", sug)
	}

	// ---- the books ----
	var rep struct {
		Rows   []map[string]any `json:"items"`
		Totals map[string]any   `json:"totals"`
	}
	owner.get("/api/v1/reports/run/mfg.bake_waste?from="+day(1)+"&to="+day(3), &rep)
	byCode := map[string]map[string]any{}
	for _, x := range rep.Rows {
		byCode[str(x["code"])] = x
	}
	if b := byCode["BREAD"]; b == nil || !sameNumbers(str(b["made"])+"/"+str(b["sold"])+"/"+str(b["wasted"])+"/"+str(b["waste_percent"])+"/"+str(b["wasted_value"])+"/"+str(b["sales"]), "20/15/5/25/500/3000") {
		t.Errorf("bread made/sold/wasted = %+v", byCode["BREAD"])
	}
	if c := byCode["CAKE"]; c == nil || !sameNumbers(str(c["made"])+"/"+str(c["sold"])+"/"+str(c["wasted"])+"/"+str(c["sales"]), "1/1/0/3000") {
		t.Errorf("cake made/sold/wasted = %+v", byCode["CAKE"])
	}

	total := decimal.Zero
	for id, want := range map[string]string{flour: "39.5", butter: "8.5", sugar: "19.5", bread: "0", cake: "0"} {
		q, val := owner.stock(t, id)
		eq(t, "qty", q, want)
		total = total.Add(val)
	}
	eq(t, "stock value", total, "15375")
	return map[string]string{"sugar": sugar}
}
