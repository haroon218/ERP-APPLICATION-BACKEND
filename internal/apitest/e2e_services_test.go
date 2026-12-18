package apitest

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestE2EServicesDay is the services company proof (X12, ADR-0057; rule in docs/plans/PRODUCT-PLAN.md Phase D),
// over HTTP, twice: with the Services template's own modules, and with every module on (plus a payroll run).
//
// Day 1: Acme pays a retainer of 100,000 into the bank. Project WEB (Acme's website, no retention).
// Day 2: timesheet on WEB: designer 20 h (costs 1,500, billed at 4,000), developer 30 h (2,000, billed at 5,000):
// cost 90,000, to bill 230,000. Timesheet on OFFICE (internal, no customer): admin 10 h at 1,000, not billable.
// Day 3: stock photos 6,000 cash, billed on to the customer.
// Day 4: everything billable is billed: 236,000; the retainer pays 100,000 of it, Acme owes 136,000.
// Day 5: the monthly support invoice (service item, 20,000) is due and made by the recurring run, once; the next
// one is due on 5 February. Two consulting hours are sold for cash (10,000): a service item moves no stock.
// Profit of WEB: 236,000 - 96,000 = 140,000. Utilisation: 50 billable hours of 60 = 83.33%.
// Books: receivable 156,000; customer advances 0; project revenue 236,000; sales 30,000; project labour 100,000;
// project other costs 6,000; labour charged to projects 100,000.
func TestE2EServicesDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("services")
		servicesDay(t, owner, p)
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("services")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		servicesDay(t, owner, p)
		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")
	})
}

func servicesDay(t *testing.T, owner session, p provisioned) {
	t.Helper()
	str := func(v any) string { return fmt.Sprint(v) }
	type project struct {
		ID              string `json:"id"`
		CustomerAdvance string `json:"customer_advance"`
		Totals          struct {
			Billed, Cost, Profit, Hours, Unbilled string
		} `json:"totals"`
	}
	type entry struct {
		DocNo          string `json:"doc_no"`
		Amount         string `json:"amount"`
		BillableAmount string `json:"billable_amount"`
		Billed         bool   `json:"billed"`
	}

	// ---- day 1: the retainer and the projects ----
	acme := owner.customer("Acme Traders", "0", 30)
	owner.call(http.MethodPost, "/api/v1/acct/receipts", map[string]any{"party_id": acme, "doc_date": day(1), "method": "bank", "amount": "100000"}, http.StatusCreated, nil)
	var web, office project
	owner.call(http.MethodPost, "/api/v1/projects", map[string]any{"code": "WEB", "name": "Acme website", "customer_id": acme,
		"contract_value": "0", "retention_pct": "0", "budget": map[string]any{"material": "0", "labor": "150000", "subcontract": "0", "other": "10000"}}, http.StatusCreated, &web)
	owner.call(http.MethodPost, "/api/v1/projects", map[string]any{"code": "OFFICE", "name": "Internal time",
		"contract_value": "0", "retention_pct": "0", "budget": map[string]any{"material": "0", "labor": "0", "subcontract": "0", "other": "0"}}, http.StatusCreated, &office)
	eq(t, "retainer held", web.CustomerAdvance, "100000")
	add := func(pr project, d int, kind string, extra map[string]any) entry {
		t.Helper()
		extra["kind"], extra["date"] = kind, at(d)
		var e entry
		owner.call(http.MethodPost, "/api/v1/projects/"+pr.ID+"/entries", extra, http.StatusCreated, &e)
		return e
	}

	// ---- day 2 and 3: time and a cost ----
	ts := add(web, 2, "labor", map[string]any{"lines": []map[string]any{
		{"worker": "Designer", "qty": "20", "rate": "1500", "bill_rate": "4000"},
		{"worker": "Developer", "qty": "30", "rate": "2000", "bill_rate": "5000"}}})
	eq(t, "time cost", ts.Amount, "90000")
	eq(t, "time to bill", ts.BillableAmount, "230000")
	admin := add(office, 2, "labor", map[string]any{"lines": []map[string]any{{"worker": "Admin", "qty": "10", "rate": "1000"}}})
	eq(t, "internal time is not billable", admin.BillableAmount, "0")
	photos := add(web, 3, "expense", map[string]any{"amount": "6000", "description": "Stock photos", "billable": true})
	eq(t, "cost billed on", photos.BillableAmount, "6000")
	owner.get("/api/v1/projects/"+web.ID, &web)
	eq(t, "not billed yet", web.Totals.Unbilled, "236000")

	// ---- day 4: bill the time and costs; the retainer is used ----
	expectProblem(t, owner.do(http.MethodPost, "/api/v1/projects/"+office.ID+"/entries", map[string]any{"kind": "time_bill", "date": at(4)}),
		http.StatusUnprocessableEntity, "customer_required")
	tb := add(web, 4, "time_bill", map[string]any{})
	eq(t, "billed", tb.Amount, "236000")
	expectProblem(t, owner.do(http.MethodPost, "/api/v1/projects/"+web.ID+"/entries", map[string]any{"kind": "time_bill", "date": at(4)}),
		http.StatusConflict, "nothing_to_bill")
	owner.get("/api/v1/projects/"+web.ID, &web)
	if got := strings.Join([]string{web.Totals.Billed, web.Totals.Cost, web.Totals.Profit, web.Totals.Hours, web.Totals.Unbilled, web.CustomerAdvance}, "/"); !sameNumbers(got, "236000/96000/140000/50/0/0") {
		t.Errorf("project totals = %s", got)
	}
	var list struct {
		Items []entry `json:"items"`
	}
	owner.get("/api/v1/projects/entries?project_id="+web.ID+"&kind=labor", &list)
	if len(list.Items) != 1 || !list.Items[0].Billed {
		t.Errorf("timesheet after the bill = %+v", list.Items)
	}

	// ---- day 5: recurring invoice and a cash sale of a service ----
	service := func(code, name, price string) string {
		it := owner.item(map[string]any{"code": code, "name": name, "unit": "hour", "sale_price": price, "item_type": "service"})
		if it.ItemType != "service" {
			t.Errorf("item type = %s", it.ItemType)
		}
		return it.ID
	}
	support, consult := service("SUPPORT", "Monthly support", "20000"), service("CONSULT", "Consulting hour", "5000")
	var rec struct {
		ID       string `json:"id"`
		NextDate string `json:"next_date"`
	}
	owner.call(http.MethodPost, "/api/v1/sales/recurring-invoices", map[string]any{"name": "Acme support", "customer_id": acme, "warehouse_id": p.WarehouseID,
		"frequency": "monthly", "start_date": day(5), "lines": []map[string]any{{"item_id": support, "qty": "1"}}}, http.StatusCreated, &rec)
	if rec.NextDate != day(5) {
		t.Errorf("first invoice due = %s", rec.NextDate)
	}
	var ran struct {
		Items []struct {
			DocNo string `json:"doc_no"`
			Total string `json:"total"`
			Error string `json:"error"`
		} `json:"items"`
	}
	owner.call(http.MethodPost, "/api/v1/sales/recurring-invoices/run", map[string]any{"date": day(4)}, http.StatusOK, &ran)
	if len(ran.Items) != 0 {
		t.Errorf("run before the due date made %+v", ran.Items)
	}
	owner.call(http.MethodPost, "/api/v1/sales/recurring-invoices/run", map[string]any{"date": day(5)}, http.StatusOK, &ran)
	if len(ran.Items) != 1 || ran.Items[0].Error != "" || !sameNumbers(ran.Items[0].Total, "20000") {
		t.Fatalf("recurring run = %+v", ran.Items)
	}
	owner.call(http.MethodPost, "/api/v1/sales/recurring-invoices/run", map[string]any{"date": day(5)}, http.StatusOK, &ran)
	if len(ran.Items) != 0 {
		t.Errorf("second run the same day made %+v", ran.Items)
	}
	var recs struct {
		Items []struct {
			NextDate string `json:"next_date"`
			Invoices int    `json:"invoices"`
		} `json:"items"`
	}
	owner.get("/api/v1/sales/recurring-invoices", &recs)
	if len(recs.Items) != 1 || recs.Items[0].NextDate != "2027-02-05" || recs.Items[0].Invoices != 1 {
		t.Errorf("recurring invoices = %+v", recs.Items)
	}
	var sale saleResult
	owner.post("/api/v1/sales/quick-sales", map[string]any{"warehouse_id": p.WarehouseID, "date": day(5),
		"lines": []map[string]any{{"item_id": consult, "qty": "2"}}, "payments": []map[string]any{{"method": "cash", "amount": "10000"}}}, &sale)
	eq(t, "consulting sold", sale.Total, "10000")

	// ---- reports and books ----
	var rep struct {
		Rows   []map[string]any `json:"items"`
		Totals map[string]any   `json:"totals"`
	}
	owner.get("/api/v1/reports/run/projects.profit", &rep)
	found := false
	for _, x := range rep.Rows {
		if str(x["code"]) == "WEB" {
			found = true
			if got := str(x["billed"]) + "/" + str(x["cost"]) + "/" + str(x["profit"]) + "/" + str(x["margin_percent"]) + "/" + str(x["unbilled"]); !sameNumbers(got, "236000/96000/140000/59.32/0") {
				t.Errorf("project profit row = %v", x)
			}
		}
	}
	if !found {
		t.Errorf("WEB not in project profit: %v", rep.Rows)
	}
	owner.get("/api/v1/reports/run/projects.utilisation?from="+day(1)+"&to="+day(31), &rep)
	util := map[string]string{}
	for _, x := range rep.Rows {
		util[str(x["worker"])] = str(x["hours"]) + "/" + str(x["billable_hours"]) + "/" + str(x["utilisation_percent"]) + "/" + str(x["cost"]) + "/" + str(x["billable_value"])
	}
	for who, want := range map[string]string{"Designer": "20/20/100/30000/80000", "Developer": "30/30/100/60000/150000", "Admin": "10/0/0/10000/0"} {
		if !sameNumbers(util[who], want) {
			t.Errorf("utilisation of %s = %s, want %s", who, util[who], want)
		}
	}
	if got := str(rep.Totals["hours"]) + "/" + str(rep.Totals["billable_hours"]) + "/" + str(rep.Totals["utilisation_percent"]); !sameNumbers(got, "60/50/83.33") {
		t.Errorf("utilisation totals = %s", got)
	}

	acc := owner.trialBalance(t, day(31))
	for code, want := range map[string]string{"1300": "156000", "4150": "236000", "4100": "30000", "5320": "100000", "5330": "6000", "6105": "100000"} {
		eq(t, "account "+code, strings.TrimPrefix(acc[code], "-"), want)
	}
	if v := strings.TrimPrefix(acc["2120"], "-"); v != "" && !sameNumbers(v, "0") {
		t.Errorf("customer advances = %s", v)
	}
	if v := acc["1400"]; v != "" && !sameNumbers(v, "0") {
		t.Errorf("inventory = %s: a service moved stock", v)
	}
}
