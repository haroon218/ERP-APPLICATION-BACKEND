package apitest

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestE2EConstructionDay is the construction proof (X11, ADR-0056; rule in docs/plans/PRODUCT-PLAN.md Phase D),
// over HTTP, twice: with the Construction template's own modules, and with every module on (plus a payroll run).
//
// Project VILLA for the Khan family: contract 1,000,000, retention 10%, budget materials 300,000, labour 100,000,
// subcontractors 200,000, other 20,000. Bill of quantities: foundation 100 m3 @ 4,000, walls 200 m2 @ 3,000.
// Day 1: 200 bags of cement @ 1,000 bought for cash. Day 2: the site engineer issues 120 bags (120,000).
// Day 3: the steel fixers bill 50,000: 5,000 is held back, 45,000 is owed and paid in cash.
// Day 4: timesheet, mason 40 h @ 500 and helper 40 h @ 250 = 30,000. Day 5: site permit 4,000 cash.
// Day 6: progress bill for 60 m3 of foundation = 240,000: the customer holds 24,000 and pays 216,000.
// Day 7: the steel fixers' 5,000 is released (owed again) and 10,000 of the customer's retention is billed.
// Profit: 240,000 - (120,000 + 50,000 + 30,000 + 4,000) = 36,000 (15%).
// Books: stock 80,000; receivable 10,000; retention receivable 14,000; payable 5,000; retention payable 0.
func TestE2EConstructionDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("construction")
		constructionDay(t, a, owner, p)
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("construction")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		constructionDay(t, a, owner, p)
		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")
	})
}

func constructionDay(t *testing.T, a *api, owner session, p provisioned) {
	t.Helper()
	type totals struct {
		Billed, Material, Labor, Subcontract, Other, Cost, Profit, Hours string
		RetentionReceivable                                              string `json:"retention_receivable"`
		RetentionPayable                                                 string `json:"retention_payable"`
	}
	type project struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Totals totals `json:"totals"`
		Boq    []struct {
			ID        string `json:"id"`
			BilledQty string `json:"billed_qty"`
		} `json:"boq"`
	}
	type entry struct {
		ID        string `json:"id"`
		DocNo     string `json:"doc_no"`
		Amount    string `json:"amount"`
		Retention string `json:"retention"`
		Hours     string `json:"hours"`
	}

	// ---- the project ----
	customer := owner.customer("Khan Family", "0", 0)
	body := map[string]any{"code": "VILLA", "name": "Khan villa", "customer_id": customer, "warehouse_id": p.WarehouseID,
		"contract_value": "1000000", "retention_pct": "10",
		"budget": map[string]any{"material": "300000", "labor": "100000", "subcontract": "200000", "other": "20000"},
		"boq": []map[string]any{
			{"description": "Foundation concrete", "uom": "m3", "qty": "100", "rate": "4000"},
			{"description": "Block walls", "uom": "m2", "qty": "200", "rate": "3000"},
		}}
	var pr project
	owner.call(http.MethodPost, "/api/v1/projects", body, http.StatusCreated, &pr)
	if len(pr.Boq) != 2 {
		t.Fatalf("project = %+v", pr)
	}
	expectProblem(t, owner.do(http.MethodPost, "/api/v1/projects", body), http.StatusConflict, "duplicate")
	path := "/api/v1/projects/" + pr.ID
	add := func(s session, d int, kind string, extra map[string]any) entry {
		t.Helper()
		extra["kind"], extra["date"] = kind, at(d)
		var e entry
		s.call(http.MethodPost, path+"/entries", extra, http.StatusCreated, &e)
		return e
	}

	// ---- day 1 and 2: cement bought, then issued to the site by the site engineer ----
	cement := owner.item(map[string]any{"code": "CEMENT", "name": "Cement bag", "unit": "pcs", "sale_price": "0"}).ID
	bill := owner.quickPurchase(p, owner.vendor("Cement Depot", 0), 1, map[string]any{"method": "cash"}, buyLine(cement, "200", "1000"))
	eq(t, "bought", bill.Total, "200000")
	engineer := a.staff(t, p, "site_engineer")
	if r := engineer.do(http.MethodPost, "/api/v1/projects", body); r.status != http.StatusForbidden {
		t.Errorf("site engineer creating a project: %d", r.status)
	}
	issue := add(engineer, 2, "material", map[string]any{"lines": []map[string]any{{"item_id": cement, "qty": "120"}}})
	eq(t, "issued", issue.Amount, "120000")
	expectProblem(t, owner.do(http.MethodPost, path+"/entries", map[string]any{"kind": "material", "date": at(2),
		"lines": []map[string]any{{"item_id": cement, "qty": "500"}}}), http.StatusConflict, "insufficient_stock")

	// ---- day 3: subcontractor bill with retention, paid ----
	fixers := owner.vendor("Steel Fixers", 0)
	sub := add(owner, 3, "subcontract", map[string]any{"party_id": fixers, "amount": "50000", "description": "Steel fixing, foundation"})
	eq(t, "held from the subcontractor", sub.Retention, "5000")
	owner.call(http.MethodPost, "/api/v1/acct/vendor-payments", map[string]any{"party_id": fixers, "doc_date": day(3), "method": "cash", "amount": "45000"}, http.StatusCreated, nil)

	// ---- day 4 and 5: timesheet and a site cost ----
	ts := add(engineer, 4, "labor", map[string]any{"lines": []map[string]any{
		{"worker": "Mason", "qty": "40", "rate": "500"}, {"worker": "Helper", "qty": "40", "rate": "250"}}})
	eq(t, "labour", ts.Amount, "30000")
	eq(t, "hours", ts.Hours, "80")
	add(owner, 5, "expense", map[string]any{"amount": "4000", "description": "Site permit"})

	// ---- day 6: progress bill, the customer pays what is not held back ----
	pb := add(owner, 6, "bill", map[string]any{"lines": []map[string]any{{"boq_line_id": pr.Boq[0].ID, "qty": "60"}}})
	eq(t, "billed", pb.Amount, "240000")
	eq(t, "held by the customer", pb.Retention, "24000")
	expectProblem(t, owner.do(http.MethodPost, path+"/entries", map[string]any{"kind": "bill", "date": at(6),
		"lines": []map[string]any{{"boq_line_id": pr.Boq[0].ID, "qty": "50"}}}), http.StatusConflict, "over_boq")
	owner.call(http.MethodPost, "/api/v1/acct/receipts", map[string]any{"party_id": customer, "doc_date": day(6), "method": "bank", "amount": "216000"}, http.StatusCreated, nil)

	// ---- day 7: retention released and billed ----
	expectProblem(t, owner.do(http.MethodPost, path+"/entries", map[string]any{"kind": "retention_release", "date": at(7), "party_id": fixers, "amount": "6000"}),
		http.StatusConflict, "over_retention")
	add(owner, 7, "retention_release", map[string]any{"party_id": fixers, "amount": "5000"})
	add(owner, 7, "retention_bill", map[string]any{"amount": "10000"})

	// ---- the project, its reports and the books ----
	owner.get(path, &pr)
	tt := pr.Totals
	if got := strings.Join([]string{tt.Billed, tt.Material, tt.Labor, tt.Subcontract, tt.Other, tt.Cost, tt.Profit, tt.Hours, tt.RetentionReceivable, tt.RetentionPayable}, "/"); !sameNumbers(got, "240000/120000/30000/50000/4000/204000/36000/80/14000/0") {
		t.Errorf("project totals = %s", got)
	}
	eq(t, "foundation billed", pr.Boq[0].BilledQty, "60")

	str := func(v any) string { return fmt.Sprint(v) }
	var rep struct {
		Rows []map[string]any `json:"items"`
	}
	owner.get("/api/v1/reports/run/projects.profit", &rep)
	if len(rep.Rows) != 1 {
		t.Fatalf("project profit = %+v", rep.Rows)
	}
	x := rep.Rows[0]
	if got := str(x["billed"]) + "/" + str(x["cost"]) + "/" + str(x["profit"]) + "/" + str(x["margin_percent"]); str(x["code"]) != "VILLA" || !sameNumbers(got, "240000/204000/36000/15") {
		t.Errorf("project profit row = %v", x)
	}
	owner.get("/api/v1/reports/run/projects.budget", &rep)
	used := ""
	for _, r := range rep.Rows {
		used += str(r["actual"]) + "/" + str(r["used_percent"]) + "/"
	}
	if !sameNumbers(strings.TrimSuffix(used, "/"), "120000/40/30000/30/50000/25/4000/20") {
		t.Errorf("budget against actual = %s", used)
	}

	var list struct {
		Items []entry `json:"items"`
	}
	owner.get("/api/v1/projects/entries?project_id="+pr.ID+"&kind=labor", &list)
	if len(list.Items) != 1 || list.Items[0].DocNo != ts.DocNo {
		t.Errorf("timesheets = %+v", list.Items)
	}

	q, val := owner.stock(t, cement)
	eq(t, "cement left", q, "80")
	eq(t, "stock value", val, "80000")
	acc := owner.trialBalance(t, day(31))
	for code, want := range map[string]string{"1400": "80000", "1300": "10000", "1340": "14000", "2100": "5000", "4150": "240000",
		"5300": "120000", "5310": "50000", "5320": "30000", "5330": "4000", "6105": "30000"} {
		eq(t, "account "+code, strings.TrimPrefix(acc[code], "-"), want)
	}
	if v := strings.TrimPrefix(acc["2150"], "-"); v != "" && !sameNumbers(v, "0") {
		t.Errorf("retention payable = %s", v)
	}

	// A closed project takes nothing more.
	body["status"] = "closed"
	delete(body, "boq")
	owner.call(http.MethodPut, path, body, http.StatusOK, &pr)
	expectProblem(t, owner.do(http.MethodPost, path+"/entries", map[string]any{"kind": "expense", "date": at(8), "amount": "100", "description": "Late cost"}),
		http.StatusConflict, "project_closed")
}
