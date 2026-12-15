package apitest

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// TestE2EWholesaleDay is the wholesale and distribution proof (X2, ADR-0049; rule in docs/plans/PRODUCT-PLAN.md
// Phase D), over HTTP, twice: with the Wholesale template's own modules, and with every module on (plus a payroll
// run and a production order).
//
// Day 1, the owner: buys 1,000 soap @ 40 and 100 rice bags @ 1,000 (140,000 cash); makes the customer group
// Retailers with two trade schemes (soap 10 + 1 free, rice 2% off); a van (warehouse VAN-1) and route R1 with
// the sales rep; Shop A (Retailers, credit limit 20,000, policy hold) and Shop B (no group) on the route; the
// rep's January target 30,000.
// Day 2: the van is loaded (transfer of 200 soap and 20 rice).
// Day 3, the rep on the route, schemes on:
//
//	Shop A  20 soap 1,000 + 2 free · 5 rice 6,000 − 120 (2%)   = 6,880 on credit
//	Shop B  20 soap 1,000 · 1 rice 1,200 (no group, no scheme) = 2,200 cash
//
// Day 4: an order from Shop A for 12 rice (14,400) would take it to 21,280 over 20,000: saved on hold; it cannot
// be delivered; the rep cannot release it; the owner releases, delivers and invoices it.
// Route R1 sold 9,080 (cash 2,200, credit 6,880); the van holds 158 soap and 14 rice; the schemes gave 120
// off and 2 soap (cost 80); the rep reached 23,480 of 30,000 (78.27%). Stock 120,320 = Inventory account.
func TestE2EWholesaleDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("wholesale")
		wholesaleDay(t, a, owner, p)
		acc := owner.trialBalance(t, day(4))
		eq(t, "inventory account", acc["1400"], "120320")
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("wholesale")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		items := wholesaleDay(t, a, owner, p)

		// A production order: 10 soap gift packs of 3 soap each.
		pack := owner.item(map[string]any{"code": "SOAPPACK", "name": "Soap gift pack", "unit": "pcs", "sale_price": "160"}).ID
		owner.productionOrder(t, p, pack, "10", map[string]string{items["soap"]: "3"})
		q, v := owner.stock(t, pack)
		eq(t, "gift packs", q, "10")
		eq(t, "gift pack value", v, "1200")

		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")

		acc := owner.trialBalance(t, day(31))
		total := decimal.Zero
		for _, id := range []string{items["soap"], items["rice"], pack} {
			_, v := owner.stock(t, id)
			total = total.Add(v)
		}
		eq(t, "stock with packs", total, "120320")
		eq(t, "inventory account with packs", acc["1400"], "120320")
	})
}

func wholesaleDay(t *testing.T, a *api, owner session, p provisioned) map[string]string {
	t.Helper()
	expect := func(r resp, status int, code string) {
		t.Helper()
		expectProblem(t, r, status, code)
	}
	// ---- day 1, the owner ----
	soap := owner.item(map[string]any{"code": "SOAP", "name": "Soap bar", "unit": "pcs", "sale_price": "50"}).ID
	rice := owner.item(map[string]any{"code": "RICE", "name": "Rice bag", "unit": "pcs", "sale_price": "1200"}).ID
	bill := owner.quickPurchase(p, owner.vendor("Mill", 30), 1, map[string]any{"method": "cash"}, buyLine(soap, "1000", "40"), buyLine(rice, "100", "1000"))
	eq(t, "bought", bill.Total, "140000")

	var grp idBody
	owner.call(http.MethodPut, "/api/v1/core/customer-groups", map[string]any{"code": "RETAIL", "name": "Retailers"}, http.StatusOK, &grp)
	idOf(t, owner, "/api/v1/inventory/promotions", map[string]any{"name": "Soap 10 + 1", "kind": "buy_x_get_y", "is_active": true,
		"rule": map[string]any{"item_ids": []string{soap}, "buy_qty": "10", "get_qty": "1", "customer_group_ids": []string{grp.ID}}})
	idOf(t, owner, "/api/v1/inventory/promotions", map[string]any{"name": "Rice trade 2%", "kind": "percent", "is_active": true,
		"rule": map[string]any{"item_ids": []string{rice}, "percent": "2", "customer_group_ids": []string{grp.ID}}})

	rep := a.staff(t, p, "sales_rep")
	var me struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	rep.get("/api/v1/auth/me", &me)
	van := idOf(t, owner, "/api/v1/warehouses", map[string]any{"branch_id": p.BranchID, "code": "VAN-1", "name": "Van 1"})
	route := idOf(t, owner, "/api/v1/sales/routes", map[string]any{"code": "R1", "name": "North route", "salesperson_id": me.User.ID,
		"warehouse_id": van, "days": 63})
	shopA := idOf(t, owner, "/api/v1/core/parties", map[string]any{"name": "Shop A", "is_customer": true, "customer": map[string]any{
		"credit_limit": "20000", "credit_days": 30, "credit_policy": "hold", "customer_group_id": grp.ID, "salesperson_id": me.User.ID}})
	shopB := idOf(t, owner, "/api/v1/core/parties", map[string]any{"name": "Shop B", "is_customer": true, "customer": map[string]any{
		"credit_limit": "0", "credit_days": 0}})
	var onRoute page[struct {
		Name string `json:"name"`
		Seq  int    `json:"seq"`
	}]
	owner.call(http.MethodPut, "/api/v1/sales/routes/"+route+"/customers", map[string]any{"customer_ids": []string{shopA, shopB}}, http.StatusOK, &onRoute)
	if len(onRoute.Items) != 2 || onRoute.Items[0].Name != "Shop A" || onRoute.Items[1].Seq != 2 {
		t.Fatalf("route customers = %+v", onRoute.Items)
	}
	owner.call(http.MethodPut, "/api/v1/sales/targets", map[string]any{"salesperson_id": me.User.ID, "month": "2027-01", "amount": "30000"}, http.StatusOK, nil)

	// ---- day 2: load the van ----
	var tr struct {
		ID      string   `json:"id"`
		LineIDs []string `json:"line_ids"`
	}
	owner.post("/api/v1/wms/transfers", map[string]any{"date": at(2), "from_warehouse_id": p.WarehouseID, "to_warehouse_id": van,
		"lines": []map[string]any{{"item_id": soap, "qty": "200"}, {"item_id": rice, "qty": "20"}}}, &tr)
	owner.call(http.MethodPost, "/api/v1/wms/transfers/"+tr.ID+"/ship", map[string]any{"date": at(2)}, http.StatusNoContent, nil)
	owner.call(http.MethodPost, "/api/v1/wms/transfers/"+tr.ID+"/receive", map[string]any{"date": at(2), "lines": []map[string]any{
		{"line_id": tr.LineIDs[0], "qty": "200"}, {"line_id": tr.LineIDs[1], "qty": "20"}}}, http.StatusOK, nil)

	// ---- day 3: the rep sells from the van ----
	line := func(id, qty string) map[string]any { return map[string]any{"item_id": id, "qty": qty} }
	var quote struct {
		Lines []struct {
			Name     string `json:"name"`
			Discount money  `json:"discount"`
			FreeQty  money  `json:"free_qty"`
		} `json:"lines"`
		Discount money `json:"discount_total"`
	}
	rep.call(http.MethodPost, "/api/v1/sales/schemes/quote", map[string]any{"customer_id": shopA, "date": day(3),
		"lines": []map[string]any{line(soap, "20"), line(rice, "5")}}, http.StatusOK, &quote)
	if len(quote.Lines) != 2 || quote.Lines[0].Name != "Soap 10 + 1" {
		t.Fatalf("scheme quote = %+v", quote)
	}
	eq(t, "quoted free soap", quote.Lines[0].FreeQty, "2")
	eq(t, "quoted discount", quote.Discount, "120")
	var saleA saleResult
	rep.post("/api/v1/sales/quick-sales", map[string]any{"route_id": route, "customer_id": shopA, "date": day(3), "apply_schemes": true,
		"lines": []map[string]any{line(soap, "20"), line(rice, "5")}}, &saleA)
	eq(t, "shop A total", saleA.Total, "6880")
	eq(t, "shop A on credit", saleA.Credit, "6880")
	var invA struct {
		WarehouseID string `json:"warehouse_id"`
		Lines       []struct {
			ItemID   string `json:"item_id"`
			Qty      money  `json:"qty"`
			Discount money  `json:"discount"`
			IsFree   bool   `json:"is_free"`
			Cost     money  `json:"cost_total"`
		} `json:"lines"`
	}
	rep.get("/api/v1/sales/invoices/"+saleA.ID, &invA)
	if invA.WarehouseID != van || len(invA.Lines) != 3 || !invA.Lines[2].IsFree || invA.Lines[2].ItemID != soap {
		t.Fatalf("shop A invoice = %+v", invA)
	}
	eq(t, "free soap", invA.Lines[2].Qty, "2")
	eq(t, "rice discount", invA.Lines[1].Discount, "120")

	var saleB saleResult
	rep.post("/api/v1/sales/quick-sales", map[string]any{"route_id": route, "customer_id": shopB, "date": day(3), "apply_schemes": true,
		"lines":    []map[string]any{line(soap, "20"), line(rice, "1")},
		"payments": []map[string]any{{"method": "cash", "amount": "2200"}}}, &saleB)
	eq(t, "shop B total (no scheme)", saleB.Total, "2200")
	eq(t, "shop B paid", saleB.Paid, "2200")

	// ---- day 4: an order over the credit limit waits ----
	var order struct {
		ID       string   `json:"id"`
		Status   string   `json:"status"`
		Warnings []string `json:"warnings"`
	}
	owner.post("/api/v1/sales/orders", map[string]any{"customer_id": shopA, "warehouse_id": p.WarehouseID, "date": day(4),
		"lines": []map[string]any{{"item_id": rice, "qty": "12"}}}, &order)
	if order.Status != "on_hold" || len(order.Warnings) == 0 || order.Warnings[0] != "credit_limit_exceeded" {
		t.Fatalf("order over the limit = %+v", order)
	}
	deliver := map[string]any{"date": day(4), "lines": []map[string]any{}}
	expect(owner.do(http.MethodPost, "/api/v1/sales/orders/"+order.ID+"/deliveries", deliver), http.StatusConflict, "order_on_hold")
	expect(rep.do(http.MethodPost, "/api/v1/sales/orders/"+order.ID+"/release", map[string]any{}), http.StatusForbidden, "forbidden")
	owner.call(http.MethodPost, "/api/v1/sales/orders/"+order.ID+"/release", map[string]any{}, http.StatusOK, nil)
	owner.post("/api/v1/sales/orders/"+order.ID+"/deliveries", deliver, nil)
	var orderInv saleResult
	owner.post("/api/v1/sales/orders/"+order.ID+"/invoice", map[string]any{"date": day(4)}, &orderInv)
	eq(t, "order invoice", orderInv.Total, "14400")
	// A sale on the spot over the limit is refused for a customer on hold.
	expect(owner.do(http.MethodPost, "/api/v1/sales/quick-sales", map[string]any{"customer_id": shopA, "warehouse_id": p.WarehouseID,
		"date": day(4), "lines": []map[string]any{line(soap, "1")}}), http.StatusConflict, "credit_limit_exceeded")

	// ---- the books ----
	str := func(v any) string { return fmt.Sprint(v) }
	type report struct {
		Rows   []map[string]any `json:"items"`
		Totals map[string]any   `json:"totals"`
	}
	var routes report
	owner.get("/api/v1/reports/run/sales.route_sales?from="+day(1)+"&to="+day(31), &routes)
	if len(routes.Rows) != 1 {
		t.Fatalf("route sales = %+v", routes)
	}
	r1 := routes.Rows[0]
	if !sameNumbers(str(r1["sales"])+"/"+str(r1["cash"])+"/"+str(r1["credit"])+"/"+str(r1["invoices"])+"/"+str(r1["customers_sold"]), "9080/2200/6880/2/2") ||
		r1["van"] != "Van 1" || r1["salesperson"] != "Bilal" {
		t.Errorf("route R1 = %+v", r1)
	}
	var schemes report
	owner.get("/api/v1/reports/run/sales.schemes?from="+day(1)+"&to="+day(31), &schemes)
	if len(schemes.Rows) != 2 {
		t.Fatalf("schemes = %+v", schemes)
	}
	byName := map[string]map[string]any{}
	for _, x := range schemes.Rows {
		byName[x["scheme"].(string)] = x
	}
	if !sameNumbers(str(byName["Rice trade 2%"]["discount"])+"/"+str(byName["Soap 10 + 1"]["free_qty"])+"/"+str(byName["Soap 10 + 1"]["free_cost"]), "120/2/80") {
		t.Errorf("schemes = %+v", byName)
	}
	var targets page[struct {
		Name     string `json:"salesperson_name"`
		Target   money  `json:"target"`
		Achieved money  `json:"achieved"`
		Percent  money  `json:"percent"`
	}]
	rep.get("/api/v1/sales/targets?month=2027-01", &targets)
	if len(targets.Items) != 1 || targets.Items[0].Name != "Bilal" {
		t.Fatalf("targets = %+v", targets.Items)
	}
	eq(t, "achieved", targets.Items[0].Achieved, "23480")
	eq(t, "achieved %", targets.Items[0].Percent, "78.27")

	var sd stockDetail
	owner.get("/api/v1/inventory/stock/"+soap, &sd)
	inVan := decimal.Zero
	for _, x := range sd.Items {
		if x.WarehouseID == van {
			inVan = inVan.Add(dec(t, x.Qty))
		}
	}
	eq(t, "soap in the van", inVan, "158")
	sq, sv := owner.stock(t, soap)
	rq, rv := owner.stock(t, rice)
	eq(t, "soap", sq, "958")
	eq(t, "rice", rq, "82")
	eq(t, "stock value", sv.Add(rv), "120320")
	return map[string]string{"soap": soap, "rice": rice}
}
