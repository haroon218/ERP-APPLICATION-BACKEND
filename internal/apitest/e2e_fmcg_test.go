package apitest

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// TestE2EFMCGDay is the FMCG proof (X10, ADR-0050; rule in docs/plans/PRODUCT-PLAN.md Phase D), over HTTP, twice:
// with the FMCG template's own modules, and with every module on (plus a payroll run and a production order).
// Every item has batches with expiry (the template's default).
//
// Day 1, the owner: buys juice J1 300 @ 20 (expires 2027-03-31), J2 300 @ 20 (2027-12-31), chips C1 1,000 @ 10
// (22,000 cash); customer group Retailers with schemes juice 12 + 1 and chips 5% off; van VAN-1 and route R1 with
// the sales rep; Shop A (Retailers) and Shop B, both the rep's customers; the rep's January target 5,000.
// Day 2: the van is loaded with 400 juice and 200 chips, no batch named: the load takes J1 300 + J2 100 (first
// to expire) and C1 200.
// Day 3, the rep on the route:
//
//	Shop A  24 juice 720 + 2 free · 100 chips 1,500 − 75 (5%) = 2,145 on credit
//	Shop B  12 juice 360 · 20 chips 300 (no group, no scheme)  =   660 cash
//
// Day 4: Shop A returns 10 chips (142.50) into the van. Day 5: 50 chips go back to the main store.
// Van settlement: juice loaded 400, sold 38 (2 free), closing 362 (J1 262, J2 100); chips loaded 200, sold 120,
// returned 10, unloaded 50, closing 40. Salesman: 2 customers, 2 invoices, 4 lines, sales 2,805, returns 142.50,
// net 2,662.50, scheme cost 115 (75 off + 2 juice at 20), 53.25% of 5,000. Primary / secondary: juice 600 (12,000)
// / 38 (1,080); chips 1,000 (10,000) / 110 (1,582.50). Stock 562 juice + 890 chips = 20,140 = Inventory account.
func TestE2EFMCGDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("fmcg")
		fmcgDay(t, a, owner, p)
		acc := owner.trialBalance(t, day(5))
		eq(t, "inventory account", acc["1400"], "20140")
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("fmcg")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		items := fmcgDay(t, a, owner, p)

		// A production order: 10 snack packs of 2 chips each (the pack is batch-tracked like every FMCG item).
		pack := owner.item(map[string]any{"code": "SNACKPACK", "name": "Snack pack", "unit": "pcs", "sale_price": "35"}).ID
		owner.productionOrder(t, p, pack, "10", map[string]string{items["chips"]: "2"},
			map[string]any{"lot_no": "SP-1", "expiry_date": "2027-06-30T00:00:00Z"})
		q, v := owner.stock(t, pack)
		eq(t, "snack packs", q, "10")
		eq(t, "snack pack value", v, "200")

		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")

		acc := owner.trialBalance(t, day(31))
		total := decimal.Zero
		for _, id := range []string{items["juice"], items["chips"], pack} {
			_, v := owner.stock(t, id)
			total = total.Add(v)
		}
		eq(t, "stock with packs", total, "20140")
		eq(t, "inventory account with packs", acc["1400"], "20140")
	})
}

func fmcgDay(t *testing.T, a *api, owner session, p provisioned) map[string]string {
	t.Helper()
	// ---- day 1, the owner ----
	juice := owner.item(map[string]any{"code": "JUICE", "name": "Mango juice", "unit": "pcs", "sale_price": "30"}).ID
	chips := owner.item(map[string]any{"code": "CHIPS", "name": "Salted chips", "unit": "pcs", "sale_price": "15"}).ID
	lot := func(id, qty, price, lotNo, expiry string) map[string]any {
		l := buyLine(id, qty, price)
		l["lot_no"], l["expiry_date"] = lotNo, expiry
		return l
	}
	bill := owner.quickPurchase(p, owner.vendor("Principal Foods", 30), 1, map[string]any{"method": "cash"},
		lot(juice, "300", "20", "J1", "2027-03-31"), lot(juice, "300", "20", "J2", "2027-12-31"), lot(chips, "1000", "10", "C1", "2027-06-30"))
	eq(t, "bought", bill.Total, "22000")

	var grp idBody
	owner.call(http.MethodPut, "/api/v1/core/customer-groups", map[string]any{"code": "RETAIL", "name": "Retailers"}, http.StatusOK, &grp)
	idOf(t, owner, "/api/v1/inventory/promotions", map[string]any{"name": "Juice 12 + 1", "kind": "buy_x_get_y", "is_active": true,
		"rule": map[string]any{"item_ids": []string{juice}, "buy_qty": "12", "get_qty": "1", "customer_group_ids": []string{grp.ID}}})
	idOf(t, owner, "/api/v1/inventory/promotions", map[string]any{"name": "Chips 5%", "kind": "percent", "is_active": true,
		"rule": map[string]any{"item_ids": []string{chips}, "percent": "5", "customer_group_ids": []string{grp.ID}}})

	rep := a.staff(t, p, "sales_rep")
	var me struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	rep.get("/api/v1/auth/me", &me)
	van := idOf(t, owner, "/api/v1/warehouses", map[string]any{"branch_id": p.BranchID, "code": "VAN-1", "name": "Van 1"})
	route := idOf(t, owner, "/api/v1/sales/routes", map[string]any{"code": "R1", "name": "City route", "salesperson_id": me.User.ID, "warehouse_id": van})
	customer := func(name string, group string) string {
		c := map[string]any{"credit_limit": "10000", "credit_days": 15, "salesperson_id": me.User.ID}
		if group != "" {
			c["customer_group_id"] = group
		}
		return idOf(t, owner, "/api/v1/core/parties", map[string]any{"name": name, "is_customer": true, "customer": c})
	}
	shopA, shopB := customer("Shop A", grp.ID), customer("Shop B", "")
	owner.call(http.MethodPut, "/api/v1/sales/routes/"+route+"/customers", map[string]any{"customer_ids": []string{shopA, shopB}}, http.StatusOK, nil)
	owner.call(http.MethodPut, "/api/v1/sales/targets", map[string]any{"salesperson_id": me.User.ID, "month": "2027-01", "amount": "5000"}, http.StatusOK, nil)

	// ---- day 2: load the van; no batch named, so the first to expire go ----
	var tr struct {
		ID      string   `json:"id"`
		LineIDs []string `json:"line_ids"`
	}
	owner.post("/api/v1/wms/transfers", map[string]any{"date": at(2), "from_warehouse_id": p.WarehouseID, "to_warehouse_id": van,
		"lines": []map[string]any{{"item_id": juice, "qty": "400"}, {"item_id": chips, "qty": "200"}}}, &tr)
	if len(tr.LineIDs) != 3 {
		t.Fatalf("van load lines = %d, want 3 (J1, J2, C1)", len(tr.LineIDs))
	}
	owner.call(http.MethodPost, "/api/v1/wms/transfers/"+tr.ID+"/ship", map[string]any{"date": at(2)}, http.StatusNoContent, nil)
	owner.call(http.MethodPost, "/api/v1/wms/transfers/"+tr.ID+"/receive", map[string]any{"date": at(2), "lines": []map[string]any{
		{"line_id": tr.LineIDs[0], "qty": "300"}, {"line_id": tr.LineIDs[1], "qty": "100"}, {"line_id": tr.LineIDs[2], "qty": "200"}}}, http.StatusOK, nil)

	// ---- day 3: the rep sells from the van ----
	line := func(id, qty string) map[string]any { return map[string]any{"item_id": id, "qty": qty} }
	var saleA saleResult
	rep.post("/api/v1/sales/quick-sales", map[string]any{"route_id": route, "customer_id": shopA, "date": day(3), "apply_schemes": true,
		"lines": []map[string]any{line(juice, "24"), line(chips, "100")}}, &saleA)
	eq(t, "shop A total", saleA.Total, "2145")
	eq(t, "shop A on credit", saleA.Credit, "2145")
	var saleB saleResult
	rep.post("/api/v1/sales/quick-sales", map[string]any{"route_id": route, "customer_id": shopB, "date": day(3), "apply_schemes": true,
		"lines":    []map[string]any{line(juice, "12"), line(chips, "20")},
		"payments": []map[string]any{{"method": "cash", "amount": "660"}}}, &saleB)
	eq(t, "shop B total (no scheme)", saleB.Total, "660")

	// ---- day 4: Shop A returns 10 chips into the van ----
	var invA struct {
		WarehouseID string `json:"warehouse_id"`
		Lines       []struct {
			ID     string `json:"id"`
			ItemID string `json:"item_id"`
			IsFree bool   `json:"is_free"`
		} `json:"lines"`
	}
	owner.get("/api/v1/sales/invoices/"+saleA.ID, &invA)
	if invA.WarehouseID != van || len(invA.Lines) != 3 || invA.Lines[1].ItemID != chips || !invA.Lines[2].IsFree {
		t.Fatalf("shop A invoice = %+v", invA)
	}
	var ret struct {
		Total money `json:"total"`
	}
	owner.post("/api/v1/sales/returns", map[string]any{"invoice_id": saleA.ID, "date": day(4),
		"lines": []map[string]any{{"invoice_line_id": invA.Lines[1].ID, "qty": "10"}}}, &ret)
	eq(t, "chips returned", ret.Total, "142.5")

	// ---- day 5: 50 chips back to the main store ----
	var back struct {
		ID      string   `json:"id"`
		LineIDs []string `json:"line_ids"`
	}
	owner.post("/api/v1/wms/transfers", map[string]any{"date": at(5), "from_warehouse_id": van, "to_warehouse_id": p.WarehouseID,
		"lines": []map[string]any{{"item_id": chips, "qty": "50"}}}, &back)
	owner.call(http.MethodPost, "/api/v1/wms/transfers/"+back.ID+"/ship", map[string]any{"date": at(5)}, http.StatusNoContent, nil)
	owner.call(http.MethodPost, "/api/v1/wms/transfers/"+back.ID+"/receive", map[string]any{"date": at(5), "lines": []map[string]any{
		{"line_id": back.LineIDs[0], "qty": "50"}}}, http.StatusOK, nil)

	// ---- the books ----
	str := func(v any) string { return fmt.Sprint(v) }
	type report struct {
		Rows []map[string]any `json:"items"`
	}
	var vs report
	owner.get("/api/v1/reports/run/sales.van_stock?route_id="+route+"&from="+day(1)+"&to="+day(31), &vs)
	byItem := map[string]string{}
	for _, x := range vs.Rows {
		byItem[str(x["item_code"])] = str(x["opening"]) + "/" + str(x["loaded"]) + "/" + str(x["sold"]) + "/" + str(x["free"]) + "/" +
			str(x["returned"]) + "/" + str(x["unloaded"]) + "/" + str(x["other"]) + "/" + str(x["closing"])
	}
	if len(vs.Rows) != 2 || !sameNumbers(byItem["JUICE"], "0/400/38/2/0/0/0/362") || !sameNumbers(byItem["CHIPS"], "0/200/120/0/10/50/0/40") {
		t.Errorf("van settlement = %+v", byItem)
	}
	var lots struct {
		Items []struct {
			WarehouseID string  `json:"warehouse_id"`
			LotNo       *string `json:"lot_no"`
			Qty         money   `json:"qty"`
		} `json:"items"`
	}
	owner.get("/api/v1/inventory/stock/"+juice, &lots)
	inVan := map[string]decimal.Decimal{}
	for _, x := range lots.Items {
		if x.WarehouseID == van && x.LotNo != nil {
			inVan[*x.LotNo] = inVan[*x.LotNo].Add(dec(t, x.Qty))
		}
	}
	eq(t, "J1 in the van", inVan["J1"], "262")
	eq(t, "J2 in the van", inVan["J2"], "100")

	var perf report
	owner.get("/api/v1/reports/run/sales.salesman_performance?from="+day(1)+"&to="+day(31), &perf)
	if len(perf.Rows) != 1 {
		t.Fatalf("salesman performance = %+v", perf.Rows)
	}
	s := perf.Rows[0]
	got := str(s["customers"]) + "/" + str(s["customers_sold"]) + "/" + str(s["invoices"]) + "/" + str(s["lines"]) + "/" + str(s["lines_per_invoice"]) + "/" +
		str(s["sales"]) + "/" + str(s["returns"]) + "/" + str(s["net_sales"]) + "/" + str(s["scheme_cost"]) + "/" + str(s["target"]) + "/" + str(s["target_percent"])
	if s["salesperson"] != "Bilal" || !sameNumbers(got, "2/2/2/4/2/2805/142.5/2662.5/115/5000/53.25") {
		t.Errorf("salesman = %s %s", s["salesperson"], got)
	}

	var ps report
	owner.get("/api/v1/reports/run/sales.primary_secondary?from="+day(1)+"&to="+day(31), &ps)
	pss := map[string]string{}
	for _, x := range ps.Rows {
		pss[str(x["item_code"])] = str(x["primary_qty"]) + "/" + str(x["primary_value"]) + "/" + str(x["secondary_qty"]) + "/" + str(x["secondary_value"]) + "/" + str(x["stock"])
	}
	if !sameNumbers(pss["JUICE"], "600/12000/38/1080/562") || !sameNumbers(pss["CHIPS"], "1000/10000/110/1582.5/890") {
		t.Errorf("primary / secondary = %+v", pss)
	}

	jq, jv := owner.stock(t, juice)
	cq, cv := owner.stock(t, chips)
	eq(t, "juice", jq, "562")
	eq(t, "chips", cq, "890")
	eq(t, "stock value", jv.Add(cv), "20140")
	return map[string]string{"juice": juice, "chips": chips}
}
