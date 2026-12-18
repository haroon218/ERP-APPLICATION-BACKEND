package apitest

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// TestE2EProcessDay is the process manufacturing proof (X9, ADR-0055; rule in docs/plans/PRODUCT-PLAN.md Phase D),
// over HTTP, twice: with the Process manufacturing template's own modules, and with every module on (plus a
// payroll run).
//
// Day 1: the owner buys 100 kg juice concentrate @ 400 (batch C1) and 200 kg sugar @ 100 (batch S1): 60,000 cash.
// The lab finds C1 at 40% strength. SYRUP (300 a kg) has the formula, per 100 kg: 20 kg concentrate at 50%
// strength, 50 kg sugar, labor 10 a kg; 5 kg PULP (65 a kg) also comes out, valued at its sale price.
// Day 2: the plan for a 200 kg batch asks for 40 kg concentrate at 50%, so 50 kg of C1 (40%), 100 kg sugar, and
// expects 10 kg pulp. The batch gives 190 kg (yield 95%): cost 20,000 + 10,000 + labor 2,000 = 32,000; pulp takes
// 650, syrup 31,350 = 165 a kg. 100 kg syrup sell for 30,000 and the 10 kg pulp for 650.
// Trace: the syrup batch goes back to C1 (50 kg) and S1 (100 kg); C1 goes forward to the syrup and the pulp.
// Stock: concentrate 50 (20,000), sugar 100 (10,000), syrup 90 (14,850) = 44,850 = Inventory account.
func TestE2EProcessDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("process_manufacturing")
		processDay(t, owner, p)
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("process_manufacturing")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		processDay(t, owner, p)
		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")
	})
}

func processDay(t *testing.T, owner session, p provisioned) {
	t.Helper()
	str := func(v any) string { return fmt.Sprint(v) }
	// ---- day 1: materials and the formula ----
	kg := func(code, name, price string) string {
		return owner.item(map[string]any{"code": code, "name": name, "unit": "kg", "sale_price": price}).ID
	}
	conc, sugar := kg("CONC", "Juice concentrate", "0"), kg("SUGAR", "Sugar", "0")
	syrup, pulp := kg("SYRUP", "Fruit syrup", "300"), kg("PULP", "Fruit pulp", "65")
	lot := func(id, qty, price, lotNo string) map[string]any {
		l := buyLine(id, qty, price)
		l["lot_no"], l["expiry_date"] = lotNo, "2027-12-31"
		return l
	}
	bill := owner.quickPurchase(p, owner.vendor("Fruit Processors", 30), 1, map[string]any{"method": "cash"},
		lot(conc, "100", "400", "C1"), lot(sugar, "200", "100", "S1"))
	eq(t, "bought", bill.Total, "60000")

	lotID := func(itemID, lotNo string) string {
		var sd struct {
			Items []struct {
				LotID string  `json:"lot_id"`
				LotNo *string `json:"lot_no"`
			} `json:"items"`
		}
		owner.get("/api/v1/inventory/stock/"+itemID, &sd)
		for _, r := range sd.Items {
			if r.LotNo != nil && *r.LotNo == lotNo {
				return r.LotID
			}
		}
		t.Fatalf("lot %s not in stock", lotNo)
		return ""
	}
	c1 := lotID(conc, "C1")
	expectProblem(t, owner.do(http.MethodPut, "/api/v1/inventory/lots/"+c1+"/potency", map[string]any{"potency_pct": "140"}), http.StatusUnprocessableEntity, "bad_potency")
	owner.call(http.MethodPut, "/api/v1/inventory/lots/"+c1+"/potency", map[string]any{"potency_pct": "40"}, http.StatusNoContent, nil)

	var bom struct {
		Lines []struct {
			PotencyPct string `json:"potency_pct"`
		} `json:"lines"`
		Byproducts []struct {
			ItemID string `json:"item_id"`
		} `json:"byproducts"`
	}
	owner.post("/api/v1/mfg/boms", map[string]any{"item_id": syrup, "output_qty": "100", "byproduct_method": "net_realisable",
		"charges": []map[string]any{{"type": "labor", "description": "Mixing", "amount_per_unit": "10"}},
		"lines": []map[string]any{
			{"item_id": conc, "qty": "20", "potency_pct": "50"},
			{"item_id": sugar, "qty": "50"},
			{"item_id": pulp, "qty": "5", "is_byproduct": true}}}, &bom)
	if len(bom.Lines) != 2 || len(bom.Byproducts) != 1 || bom.Byproducts[0].ItemID != pulp || !sameNumbers(bom.Lines[0].PotencyPct, "50") {
		t.Fatalf("formula = %+v", bom)
	}

	// ---- day 2: the batch ----
	var plan struct {
		Short bool `json:"short"`
		Lines []struct {
			Code       string `json:"code"`
			Standard   string `json:"standard"`
			Need       string `json:"need"`
			LotNo      string `json:"lot_no"`
			LotPotency string `json:"lot_potency_pct"`
		} `json:"lines"`
		Byproducts []struct {
			Code string `json:"code"`
			Qty  string `json:"qty"`
		} `json:"byproducts"`
	}
	owner.call(http.MethodPost, "/api/v1/mfg/batch-plan", map[string]any{"warehouse_id": p.WarehouseID, "date": at(2), "item_id": syrup, "qty": "200"}, http.StatusOK, &plan)
	needs, lots := map[string]string{}, map[string]string{}
	for _, l := range plan.Lines {
		needs[l.Code], lots[l.Code] = l.Standard+"/"+l.Need+"/"+l.LotPotency, l.LotNo
	}
	if plan.Short || !sameNumbers(needs["CONC"], "40/50/40") || lots["CONC"] != "C1" || !sameNumbers(needs["SUGAR"], "100/100/0") || lots["SUGAR"] != "" ||
		len(plan.Byproducts) != 1 || plan.Byproducts[0].Code != "PULP" || !sameNumbers(plan.Byproducts[0].Qty, "10") {
		t.Fatalf("batch plan = %+v", plan)
	}

	var made struct {
		DocNo    string `json:"doc_no"`
		YieldPct string `json:"yield_pct"`
		Outputs  []struct {
			ItemID string `json:"item_id"`
			LotID  string `json:"lot_id"`
			Cost   string `json:"cost"`
		} `json:"outputs"`
	}
	owner.post("/api/v1/mfg/assemblies", map[string]any{"warehouse_id": p.WarehouseID, "date": at(2), "item_id": syrup, "qty": "200", "actual_qty": "190",
		"lot_no": "SY-1", "expiry_date": "2027-08-31T00:00:00Z"}, &made)
	eq(t, "yield", made.YieldPct, "95")
	syrupLot := ""
	for _, o := range made.Outputs {
		switch o.ItemID {
		case syrup:
			syrupLot = o.LotID
			eq(t, "syrup cost", o.Cost, "31350")
		case pulp:
			eq(t, "pulp value", o.Cost, "650")
		}
	}
	if syrupLot == "" || len(made.Outputs) != 2 {
		t.Fatalf("batch outputs = %+v", made.Outputs)
	}

	sell := func(itemID, qty, amount string) {
		var sale saleResult
		owner.post("/api/v1/sales/quick-sales", map[string]any{"warehouse_id": p.WarehouseID, "date": day(2),
			"lines": []map[string]any{{"item_id": itemID, "qty": qty}}, "payments": []map[string]any{{"method": "cash", "amount": amount}}}, &sale)
		eq(t, "sale", sale.Total, amount)
	}
	sell(syrup, "100", "30000")
	sell(pulp, "10", "650")

	// ---- trace, report, books ----
	type node struct {
		ItemID string `json:"item_id"`
		LotNo  string `json:"lot_no"`
		Qty    string `json:"qty"`
	}
	// The trace shares what went in between the outputs by cost: of the 50 kg of C1, 48.984375 went into the
	// syrup and 1.015625 into the pulp.
	trace := func(dir, itemID, lot string) (map[string]string, decimal.Decimal) {
		var nodes []node
		owner.get("/api/v1/mfg/trace/"+dir+"?item_id="+itemID+"&lot_id="+lot, &nodes)
		out, sum := map[string]string{}, decimal.Zero
		for _, n := range nodes {
			out[n.ItemID] = n.LotNo
			sum = sum.Add(dec(t, n.Qty))
		}
		return out, sum
	}
	if back, _ := trace("backward", syrup, syrupLot); back[conc] != "C1" || back[sugar] != "S1" || len(back) != 2 {
		t.Errorf("trace back = %v", back)
	}
	fwd, used := trace("forward", conc, c1)
	if fwd[syrup] != "SY-1" || fwd[pulp] == "" || len(fwd) != 2 {
		t.Errorf("trace forward = %v", fwd)
	}
	eq(t, "C1 used", used, "50")

	var rep struct {
		Rows []map[string]any `json:"items"`
	}
	owner.get("/api/v1/reports/run/mfg.batch_yield?from="+day(2)+"&to="+day(2), &rep)
	if len(rep.Rows) != 1 {
		t.Fatalf("batch yield = %+v", rep.Rows)
	}
	x := rep.Rows[0]
	if got := str(x["planned_qty"]) + "/" + str(x["made_qty"]) + "/" + str(x["yield_percent"]) + "/" + str(x["byproduct_qty"]) + "/" + str(x["cost"]) + "/" + str(x["unit_cost"]); str(x["code"]) != "SYRUP" || !sameNumbers(got, "200/190/95/10/32000/165") {
		t.Errorf("batch yield row = %v (%s)", x, got)
	}

	total := decimal.Zero
	for id, want := range map[string]string{conc: "50", sugar: "100", syrup: "90", pulp: "0"} {
		q, val := owner.stock(t, id)
		eq(t, "qty", q, want)
		total = total.Add(val)
	}
	eq(t, "stock value", total, "44850")
	eq(t, "inventory account", owner.trialBalance(t, day(31))["1400"], "44850")
}
