package apitest

import (
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// TestE2EPharmacyDay is the pharmacy proof (X5, ADR-0048; rule in docs/plans/PRODUCT-PLAN.md Phase D), over HTTP,
// twice: with the Pharmacy template's own modules, and with every module on (plus a payroll run and a production
// order). The super admin creates the company and adds a pharmacist; the owner buys on day 1 and sets the drug
// details:
//
//	Panadol   Paracetamol 500 mg      OTC           MRP 3.00   100 @ 1.50   sells at 2.50
//	Calpol    Paracetamol 500 mg      OTC           MRP 3.20    50 @ 1.80   (a substitute of Panadol)
//	Augmentin Co-amoxiclav 625 mg     prescription  MRP 60      20 @ 40     sells at 55
//	Xanax     Alprazolam 0.5 mg       controlled    MRP 8       30 @ 5      sells at 7.50
//	Brufen    Ibuprofen 400 mg        OTC           MRP 5       batch B-OLD 10 @ 3 (expires 2027-01-03), B-NEW 20 @ 3
//
// Day 5, the pharmacist: 10 Panadol 25 (3.50 a tablet is refused: above MRP); 6 Augmentin 330 only with the doctor
// and patient (3.50 a tablet is refused even to the owner); 10 Xanax 75 only with the prescription number too; 5 Brufen 20 from B-NEW (B-OLD is past its date).
// Drawer 1,000 + 450 = 1,450. The owner returns B-OLD to the supplier (credit 30). Stock 930 = Inventory account;
// the controlled-drug register shows Xanax in 30, out 10 to the patient with RX-001, balance 20.
func TestE2EPharmacyDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("pharmacy")
		pharmacyDay(t, a, owner, p)
		owner.trialBalance(t, day(5))
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("pharmacy")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		items := pharmacyDay(t, a, owner, p)

		// A production order: 5 fever kits of 2 Calpol each (batch and expiry are mandatory in a pharmacy).
		kit := owner.item(map[string]any{"code": "FEVERKIT", "name": "Fever kit", "unit": "pcs", "sale_price": "20"}).ID
		owner.productionOrder(t, p, kit, "5", map[string]string{items["calpol"]: "2"},
			map[string]any{"lot_no": "FK-1", "expiry_date": "2028-01-31T00:00:00Z"})
		q, v := owner.stock(t, kit)
		eq(t, "fever kits", q, "5")
		eq(t, "fever kit value", v, "18")

		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")

		acc := owner.trialBalance(t, day(31))
		total := decimal.Zero
		for _, id := range []string{items["panadol"], items["calpol"], items["augmentin"], items["xanax"], items["brufen"], kit} {
			_, v := owner.stock(t, id)
			total = total.Add(v)
		}
		eq(t, "stock with kits", total, "930")
		eq(t, "inventory account with kits", acc["1400"], "930")
	})
}

// allModules is every module a company can have (core.ModuleKeys without quick_flows, which is always on).
var allModules = []string{"purchase_advanced", "sales_advanced", "pos", "restaurant", "wms", "assembly", "manufacturing", "credit", "hr", "payroll",
	"projects", "fixed_assets", "multi_currency"}

func pharmacyDay(t *testing.T, a *api, owner session, p provisioned) map[string]string {
	t.Helper()
	// ---- the owner: medicines, drug details, purchases on day 1 ----
	item := func(code, name, price string) string {
		return owner.item(map[string]any{"code": code, "name": name, "unit": "tablet", "sale_price": price}).ID
	}
	panadol, calpol, augmentin := item("PANADOL", "Panadol 500mg", "2.5"), item("CALPOL", "Calpol 500mg", "2.8"), item("AUGMENTIN", "Augmentin 625mg", "55")
	xanax, brufen := item("XANAX", "Xanax 0.5mg", "7.5"), item("BRUFEN", "Brufen 400mg", "4")
	drug := func(id, generic, strength, schedule, mrp string) {
		owner.call(http.MethodPut, "/api/v1/inventory/items/"+id+"/pharma", map[string]any{"generic_name": generic, "strength": strength,
			"dosage_form": "tablet", "schedule": schedule, "drap_reg_no": "REG-" + id[len(id)-4:], "mrp": mrp}, http.StatusOK, nil)
	}
	drug(panadol, "Paracetamol", "500 mg", "otc", "3")
	drug(calpol, "Paracetamol", "500 mg", "otc", "3.2")
	drug(augmentin, "Co-amoxiclav", "625 mg", "prescription", "60")
	drug(xanax, "Alprazolam", "0.5 mg", "controlled", "8")
	drug(brufen, "Ibuprofen", "400 mg", "otc", "5")
	expect422 := func(r resp, code string) {
		t.Helper()
		expectProblem(t, r, http.StatusUnprocessableEntity, code)
	}
	expect422(owner.do(http.MethodPut, "/api/v1/inventory/items/"+panadol+"/pharma", map[string]any{"schedule": "narcotic"}), "bad_schedule")

	lot := func(id, qty, price, lotNo, expiry string) map[string]any {
		l := buyLine(id, qty, price)
		l["lot_no"], l["expiry_date"] = lotNo, expiry
		return l
	}
	vendor := owner.vendor("Medicine Distributor", 30)
	bill := owner.quickPurchase(p, vendor, 1, map[string]any{"method": "cash"},
		lot(panadol, "100", "1.5", "P1", "2028-06-30"), lot(calpol, "50", "1.8", "C1", "2028-06-30"),
		lot(augmentin, "20", "40", "A1", "2028-03-31"), lot(xanax, "30", "5", "X1", "2028-12-31"))
	eq(t, "medicines bought", bill.Total, "1190")
	brufenBill := owner.quickPurchase(p, vendor, 1, map[string]any{"method": "cash"},
		lot(brufen, "10", "3", "B-OLD", "2027-01-03"), lot(brufen, "20", "3", "B-NEW", "2028-12-31"))
	eq(t, "brufen bought", brufenBill.Total, "90")
	term := idOf(t, owner, "/api/v1/pos/terminals", map[string]any{"code": "TILL-1", "name": "Counter", "warehouse_id": p.WarehouseID})

	// ---- day 5, the pharmacist ----
	ph := a.staff(t, p, "pharmacist")
	var found page[struct {
		Code string `json:"code"`
	}]
	ph.get("/api/v1/inventory/items?q=paracetamol", &found)
	if len(found.Items) != 2 || found.Items[0].Code != "CALPOL" || found.Items[1].Code != "PANADOL" {
		t.Fatalf("search by generic = %+v", found.Items)
	}
	var subs page[struct {
		Code   string `json:"code"`
		OnHand string `json:"on_hand"`
	}]
	ph.get("/api/v1/inventory/items/"+panadol+"/substitutes", &subs)
	if len(subs.Items) != 1 || subs.Items[0].Code != "CALPOL" {
		t.Fatalf("substitutes = %+v", subs.Items)
	}
	eq(t, "Calpol on hand", subs.Items[0].OnHand, "50")
	var look struct {
		Schedule string `json:"schedule"`
		MRP      string `json:"mrp"`
	}
	ph.get("/api/v1/pos/lookup?terminal_id="+term+"&code=XANAX", &look)
	if look.Schedule != "controlled" {
		t.Fatalf("till lookup = %+v", look)
	}
	eq(t, "Xanax MRP at the till", look.MRP, "8")

	var shift idBody
	ph.post("/api/v1/pos/shifts", map[string]any{"terminal_id": term, "opening_float": "1000", "business_date": day(5)}, &shift)
	cash := []map[string]any{{"method": "cash"}}
	sale := func(lines []map[string]any, rx map[string]any) map[string]any {
		b := map[string]any{"shift_id": shift.ID, "lines": lines, "tenders": cash}
		if rx != nil {
			b["prescription"] = rx
		}
		return b
	}
	sell := func(body map[string]any, want string) string {
		t.Helper()
		var out struct {
			ID    string `json:"id"`
			Total string `json:"total"`
		}
		ph.post("/api/v1/pos/sales", body, &out)
		eq(t, "receipt total", out.Total, want)
		return out.ID
	}
	ln := func(id, qty string) map[string]any { return map[string]any{"item_id": id, "qty": qty} }

	sell(sale([]map[string]any{ln(panadol, "10")}, nil), "25")
	above := ln(panadol, "1")
	above["unit_price"] = "3.5"
	// The pharmacist needs a supervisor for any price change; even the owner, who may change prices, cannot go above MRP.
	expectProblem(t, ph.do(http.MethodPost, "/api/v1/pos/sales", sale([]map[string]any{above}, nil)), http.StatusForbidden, "price_override_required")
	expect422(owner.do(http.MethodPost, "/api/v1/sales/quick-sales", map[string]any{"warehouse_id": p.WarehouseID, "date": day(5), "lines": []map[string]any{above},
		"payments": cash}), "above_mrp")

	expect422(ph.do(http.MethodPost, "/api/v1/pos/sales", sale([]map[string]any{ln(augmentin, "6")}, nil)), "prescription_required")
	rx := map[string]any{"doctor_name": "Dr. Ahmed", "doctor_reg_no": "PMDC-12345", "patient_name": "Sara Khan", "patient_phone": "0300-1234567"}
	aug := sell(sale([]map[string]any{ln(augmentin, "6")}, rx), "330")
	var inv struct {
		Prescription struct {
			DoctorName  string `json:"doctor_name"`
			PatientName string `json:"patient_name"`
		} `json:"prescription"`
	}
	owner.get("/api/v1/sales/invoices/"+aug, &inv)
	if inv.Prescription.DoctorName != "Dr. Ahmed" || inv.Prescription.PatientName != "Sara Khan" {
		t.Fatalf("invoice prescription = %+v", inv.Prescription)
	}

	expect422(ph.do(http.MethodPost, "/api/v1/pos/sales", sale([]map[string]any{ln(xanax, "10")}, rx)), "prescription_number_required")
	rx["rx_no"] = "RX-001"
	sell(sale([]map[string]any{ln(xanax, "10")}, rx), "75")
	sell(sale([]map[string]any{ln(brufen, "5")}, nil), "20")
	lots := owner.lotQty(t, brufen)
	eq(t, "B-OLD left (expired, not sold)", lots["B-OLD"], "10")
	eq(t, "B-NEW left", lots["B-NEW"], "15")

	var closed struct {
		Shift struct {
			ExpectedCash string `json:"expected_cash"`
			Variance     string `json:"variance"`
		} `json:"shift"`
	}
	ph.call(http.MethodPost, "/api/v1/pos/shifts/"+shift.ID+"/close", map[string]any{"denominations": []map[string]any{
		{"value": "1000", "count": 1}, {"value": "100", "count": 4}, {"value": "50", "count": 1}}}, http.StatusOK, &closed)
	eq(t, "expected cash", closed.Shift.ExpectedCash, "1450")
	eq(t, "variance", closed.Shift.Variance, "0")

	// ---- the owner returns the expired batch to the supplier ----
	var b struct {
		Lines []struct {
			ID    string `json:"id"`
			LotNo string `json:"lot_no"`
		} `json:"lines"`
	}
	owner.get("/api/v1/purchase/vendor-bills/"+brufenBill.ID, &b)
	oldLine := ""
	for _, l := range b.Lines {
		if l.LotNo == "B-OLD" {
			oldLine = l.ID
		}
	}
	if oldLine == "" {
		t.Fatalf("bill lines = %+v", b.Lines)
	}
	var ret struct {
		Credit string `json:"vendor_credit"`
	}
	owner.post("/api/v1/purchase/returns", map[string]any{"vendor_bill_id": brufenBill.ID, "doc_date": day(5), "reason": "Expired",
		"lines": []map[string]any{{"vendor_bill_line_id": oldLine, "qty": "10"}}}, &ret)
	eq(t, "supplier credit", ret.Credit, "30")
	if q := owner.lotQty(t, brufen)["B-OLD"]; q != "" {
		eq(t, "B-OLD after the return", q, "0")
	}

	// ---- the books and the register ----
	stock := decimal.Zero
	for _, id := range []string{panadol, calpol, augmentin, xanax, brufen} {
		_, v := owner.stock(t, id)
		stock = stock.Add(v)
	}
	eq(t, "stock value", stock, "930") // 90 Panadol 135 + 50 Calpol 90 + 14 Augmentin 560 + 20 Xanax 100 + 15 Brufen 45
	acc := owner.trialBalance(t, day(5))
	eq(t, "inventory account", acc["1400"], "930")

	var reg struct {
		Items []map[string]any `json:"items"`
	}
	owner.get("/api/v1/reports/run/pharmacy.controlled_register?from="+day(1)+"&to="+day(5), &reg)
	if len(reg.Items) != 2 {
		t.Fatalf("controlled register = %+v", reg.Items)
	}
	in, out := reg.Items[0], reg.Items[1]
	if !sameNumbers(in["qty_in"].(string)+"/"+in["balance"].(string), "30/30") || in["batch"] != "X1" || in["doc_no"] == "" {
		t.Errorf("register purchase row = %+v", in)
	}
	if !sameNumbers(out["qty_out"].(string)+"/"+out["balance"].(string), "10/20") || out["rx_no"] != "RX-001" ||
		out["patient"] != "Sara Khan" || out["doctor"] != "Dr. Ahmed" {
		t.Errorf("register sale row = %+v", out)
	}
	return map[string]string{"panadol": panadol, "calpol": calpol, "augmentin": augmentin, "xanax": xanax, "brufen": brufen}
}

// idOf posts and returns the new id.
func idOf(t *testing.T, s session, path string, body map[string]any) string {
	t.Helper()
	var x idBody
	s.post(path, body, &x)
	if x.ID == "" {
		t.Fatalf("POST %s: no id", path)
	}
	return x.ID
}

// lotQty is an item's quantity on hand by batch number.
func (s session) lotQty(t *testing.T, itemID string) map[string]string {
	t.Helper()
	var sd struct {
		Items []struct {
			LotNo *string `json:"lot_no"`
			Qty   string  `json:"qty"`
		} `json:"items"`
	}
	s.get("/api/v1/inventory/stock/"+itemID, &sd)
	out := map[string]string{}
	for _, r := range sd.Items {
		if r.LotNo != nil {
			q := dec(t, r.Qty)
			if prev, ok := out[*r.LotNo]; ok {
				q = q.Add(dec(t, prev))
			}
			out[*r.LotNo] = q.String()
		}
	}
	return out
}
