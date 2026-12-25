package apitest

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// TestE2EManufacturingDay is the discrete manufacturing proof (X8, ADR-0054; rule in docs/plans/PRODUCT-PLAN.md
// Phase D), over HTTP, twice: with the Manufacturing template's own modules, and with every module on (plus a
// payroll run).
//
// Day 1: the owner buys 10 tops @ 1,000, 40 legs @ 100 and 200 screws @ 2 (14,400 cash). Work centers SAW (480
// minutes a day, labor 600 an hour, overhead 300) and ASSY (480, labor 300, overhead 60); routing R-TABLE: SAW 30
// setup + 10 a unit, then ASSY 20 a unit. TABLE (3,000, reorder level 5) is made of 1 top, 4 legs and 8 screws, with
// QC. SCREW keeps a reorder level of 300.
// Day 2: MRP suggests making 5 tables and buying 140 screws (200 − 40 for the tables, back up to 300). Both are
// converted: a planned work order and a draft purchase order. The order runs: SAW 90 minutes, ASSY 100 minutes, 4
// good and 1 scrapped (materials of 5 = 7,080, labor 900 + 500, overhead 450 + 100 = 9,030, so 2,257.50 a table),
// waiting for QC until 4 are accepted; closed. Two tops go to a polisher (fee 200 each) and come back as POLTOP
// (2,400). 4 tables are sold for 12,000 cash.
// Machine load on day 2: SAW standard 80 / actual 90 of 480 (load 18.75%, efficiency 88.89%, quality 80%, OEE
// 13.33%); ASSY 100 / 100 (20.83%, 100%, 80%, 16.66%). Stock: tops 3 (3,000), legs 20 (2,000), screws 160 (320),
// POLTOP 2 (2,400), tables 0 = 7,720 = Inventory account; nothing left in work in progress.
func TestE2EManufacturingDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("manufacturing")
		manufacturingDay(t, owner, p)
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("manufacturing")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		manufacturingDay(t, owner, p)
		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")
	})
}

func manufacturingDay(t *testing.T, owner session, p provisioned) {
	t.Helper()
	str := func(v any) string { return fmt.Sprint(v) }
	// ---- day 1: set-up ----
	part := func(code, name string) string {
		return owner.item(map[string]any{"code": code, "name": name, "unit": "pcs", "sale_price": "0"}).ID
	}
	top, leg, screw := part("TOP", "Table top"), part("LEG", "Table leg"), part("SCREW", "Screw")
	bill := owner.quickPurchase(p, owner.vendor("Timber Traders", 30), 1, map[string]any{"method": "cash"},
		buyLine(top, "10", "1000"), buyLine(leg, "40", "100"), buyLine(screw, "200", "2"))
	eq(t, "bought", bill.Total, "14400")
	setLevel := func(id, level string) {
		var it struct {
			Version int `json:"version"`
		}
		owner.get("/api/v1/inventory/items/"+id, &it)
		owner.call(http.MethodPatch, "/api/v1/inventory/items/"+id, map[string]any{"version": it.Version, "reorder_level": level}, http.StatusOK, nil)
	}
	setLevel(screw, "300")

	var saw, assy idBody
	owner.post("/api/v1/mfg/work-centers", map[string]any{"code": "SAW", "name": "Saw", "capacity_per_day": "480", "labor_rate": "600", "overhead_rate": "300"}, &saw)
	owner.post("/api/v1/mfg/work-centers", map[string]any{"code": "ASSY", "name": "Assembly bench", "capacity_per_day": "480", "labor_rate": "300", "overhead_rate": "60"}, &assy)
	var centers page[struct {
		Code string `json:"code"`
	}]
	owner.get("/api/v1/mfg/work-centers", &centers)
	if len(centers.Items) != 3 || centers.Items[0].Code != "ASSY" {
		t.Fatalf("work centers = %+v", centers.Items)
	}
	table := owner.item(map[string]any{"code": "TABLE", "name": "Dining table", "unit": "pcs", "sale_price": "3000"}).ID
	setLevel(table, "5")
	var rt idBody
	owner.post("/api/v1/mfg/routings", map[string]any{"item_id": table, "code": "R-TABLE", "name": "Cut and assemble", "operations": []map[string]any{
		{"seq": 10, "work_center_id": saw.ID, "description": "Cut", "setup_minutes": "30", "run_minutes_per_unit": "10"},
		{"seq": 20, "work_center_id": assy.ID, "description": "Assemble", "run_minutes_per_unit": "20"}}}, &rt)
	var routings page[struct {
		Code       string `json:"code"`
		Operations []struct {
			WorkCenterCode string `json:"work_center_code"`
		} `json:"operations"`
	}]
	owner.get("/api/v1/mfg/routings?item_id="+table, &routings)
	if len(routings.Items) != 1 || len(routings.Items[0].Operations) != 2 || routings.Items[0].Operations[1].WorkCenterCode != "ASSY" {
		t.Fatalf("routings = %+v", routings.Items)
	}
	owner.post("/api/v1/mfg/boms", map[string]any{"item_id": table, "output_qty": "1", "routing_id": rt.ID, "qc_required": true, "lines": []map[string]any{
		{"item_id": top, "qty": "1"}, {"item_id": leg, "qty": "4"}, {"item_id": screw, "qty": "8"}}}, nil)

	// ---- day 2: plan ----
	type sugg struct {
		ID     string `json:"id"`
		ItemID string `json:"item_id"`
		Kind   string `json:"kind"`
		Qty    money  `json:"qty"`
	}
	var run struct {
		RunID       string `json:"run_id"`
		Suggestions []sugg `json:"suggestions"`
	}
	owner.call(http.MethodPost, "/api/v1/mfg/mrp-runs", map[string]any{"date": at(2), "horizon_days": 30}, http.StatusCreated, &run)
	got := map[string]string{}
	for _, s := range run.Suggestions {
		got[s.ItemID] = s.Kind + " " + dec(t, s.Qty).String()
	}
	if got[table] != "produce 5" || got[screw] != "purchase 140" || len(run.Suggestions) != 2 {
		t.Fatalf("MRP = %+v", run.Suggestions)
	}
	var open struct {
		RunID       string `json:"run_id"`
		Suggestions []sugg `json:"suggestions"`
	}
	owner.get("/api/v1/mfg/mrp-suggestions", &open)
	if open.RunID != run.RunID || len(open.Suggestions) != 2 {
		t.Fatalf("open suggestions = %+v", open)
	}
	var conv struct {
		PurchaseOrders []struct {
			DocNo string `json:"doc_no"`
		} `json:"purchase_orders"`
		WorkOrders []struct {
			ID    string `json:"id"`
			DocNo string `json:"doc_no"`
		} `json:"work_orders"`
	}
	owner.call(http.MethodPost, "/api/v1/mfg/mrp-suggestions/convert", map[string]any{"suggestion_ids": []string{open.Suggestions[0].ID, open.Suggestions[1].ID},
		"date": at(2), "warehouse_id": p.WarehouseID, "vendor_id": owner.vendor("Hardware Mart", 30)}, http.StatusCreated, &conv)
	if len(conv.PurchaseOrders) != 1 || len(conv.WorkOrders) != 1 {
		t.Fatalf("converted = %+v", conv)
	}
	owner.get("/api/v1/mfg/mrp-suggestions", &open)
	if len(open.Suggestions) != 0 {
		t.Errorf("open after convert = %+v", open.Suggestions)
	}

	// ---- day 2: make ----
	wo := "/api/v1/mfg/work-orders/" + conv.WorkOrders[0].ID
	owner.call(http.MethodPost, wo+"/release", nil, http.StatusOK, nil)
	owner.call(http.MethodPost, wo+"/operations", map[string]any{"seq": 10, "minutes": "90", "done": true}, http.StatusOK, nil)
	owner.call(http.MethodPost, wo+"/operations", map[string]any{"seq": 20, "minutes": "100", "done": true}, http.StatusOK, nil)
	var made struct {
		Outputs []struct {
			ItemID string `json:"item_id"`
			LotID  string `json:"lot_id"`
		} `json:"outputs"`
	}
	owner.post(wo+"/completions", map[string]any{"date": at(2), "qty": "4", "scrap_qty": "1", "final": true}, &made)
	lot := ""
	for _, o := range made.Outputs {
		if o.ItemID == table && lot == "" {
			lot = o.LotID
		}
	}
	if lot == "" {
		t.Fatalf("completion outputs = %+v", made)
	}
	owner.call(http.MethodPost, wo+"/inspections", map[string]any{"date": at(2), "accept_qty": "4"}, http.StatusOK, nil)
	var closed struct {
		Status string `json:"status"`
	}
	owner.call(http.MethodPost, wo+"/close", map[string]any{"date": at(2)}, http.StatusOK, &closed)
	if closed.Status != "closed" {
		t.Fatalf("work order = %+v", closed)
	}
	q, v := owner.stock(t, table)
	eq(t, "tables made", q, "4")
	eq(t, "tables value", v, "9030")

	// Subcontract: 2 tops polished outside.
	poltop := part("POLTOP", "Polished top")
	var sc idBody
	owner.call(http.MethodPost, "/api/v1/mfg/subcontract-orders", map[string]any{"warehouse_id": p.WarehouseID, "vendor_id": owner.vendor("Polish House", 30),
		"item_id": poltop, "qty": "2", "fee_per_unit": "200", "date": at(2), "materials": []map[string]any{{"item_id": top, "qty": "2"}}}, http.StatusCreated, &sc)
	owner.call(http.MethodPost, "/api/v1/mfg/subcontract-orders/"+sc.ID+"/receipts", map[string]any{"qty": "2", "final": true, "date": at(2)}, http.StatusCreated, nil)

	var sale saleResult
	owner.post("/api/v1/sales/quick-sales", map[string]any{"warehouse_id": p.WarehouseID, "date": day(2),
		"lines": []map[string]any{{"item_id": table, "qty": "4"}}, "payments": []map[string]any{{"method": "cash", "amount": "12000"}}}, &sale)
	eq(t, "table sale", sale.Total, "12000")

	// ---- the books ----
	var rep struct {
		Rows []map[string]any `json:"items"`
	}
	owner.get("/api/v1/reports/run/mfg.machine_load?from="+day(2)+"&to="+day(2), &rep)
	byCode := map[string]string{}
	for _, x := range rep.Rows {
		byCode[str(x["code"])] = str(x["capacity_minutes"]) + "/" + str(x["standard_minutes"]) + "/" + str(x["actual_minutes"]) + "/" +
			str(x["load_percent"]) + "/" + str(x["efficiency_percent"]) + "/" + str(x["quality_percent"]) + "/" + str(x["oee_percent"])
	}
	if !sameNumbers(byCode["SAW"], "480/80/90/18.75/88.89/80/13.33") || !sameNumbers(byCode["ASSY"], "480/100/100/20.83/100/80/16.66") {
		t.Errorf("machine load = %v", byCode)
	}
	total := decimal.Zero
	for id, want := range map[string]string{top: "3", leg: "20", screw: "160", poltop: "2", table: "0"} {
		q, val := owner.stock(t, id)
		eq(t, "qty", q, want)
		total = total.Add(val)
	}
	eq(t, "stock value", total, "7720")
	acc := owner.trialBalance(t, day(31))
	eq(t, "inventory account", acc["1400"], "7720")
	if w := acc["1410"]; w != "" && !sameNumbers(w, "0") {
		t.Errorf("work in progress = %s", w)
	}
}
