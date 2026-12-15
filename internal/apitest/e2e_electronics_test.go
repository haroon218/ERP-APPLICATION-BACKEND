package apitest

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/shopspring/decimal"
)

// TestE2EElectronicsDay is the electronics proof (X7, ADR-0052; rule in docs/plans/PRODUCT-PLAN.md Phase D), over
// HTTP, twice: with the Electronics template's own modules, and with every module on (plus a payroll run and a
// production order).
//
// Day 1, the owner: PHONE (50,000, IMEI per unit, 12 months warranty from the template), CASE (1,500) and CHARGER
// (2,500) without serials; the phone's accessories are the case and the charger. Buys IMEI-1..3 @ 40,000, 10 cases
// @ 500 and 10 chargers @ 1,000 from Mobile Distributors (135,000 cash).
// Day 2: a sales associate at the till sells IMEI-1 with a case (51,500 cash). The owner sells IMEI-2 with a
// charger to Ali on credit (52,500) and splits it into 3 monthly installments of 17,500.
// Day 3: IMEI-1 comes back against its receipt (50,000 cash out); it is in stock again. Drawer 1,000 + 51,500 −
// 50,000 = 2,500.
// Day 4: Ali brings IMEI-2 back: the associate takes it in (WC-000001, in warranty to 2028-01-02). The owner sends it
// to Mobile Distributors (RMA-000001); day 10 it is replaced by IMEI-9, which takes over the sale and warranty; day
// 11 Ali takes IMEI-9 home.
// History: IMEI-1 bought, sold, returned; IMEI-2 bought, sold, claim, sent, replaced; IMEI-9 replacement, delivered.
// Stock: 2 phones (IMEI-1, IMEI-3) 80,000 + 9 cases 4,500 + 9 chargers 9,000 = 93,500 = Inventory account.
func TestE2EElectronicsDay(t *testing.T) {
	t.Run("own modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("electronics")
		electronicsDay(t, a, owner, p)
		acc := owner.trialBalance(t, day(11))
		eq(t, "inventory account", acc["1400"], "93500")
	})
	t.Run("all modules", func(t *testing.T) {
		a := newAPI(t)
		owner, p := a.signUpAs("electronics")
		r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
			map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken})
		if r.status != http.StatusOK {
			t.Fatalf("all modules: %d %s", r.status, r.body)
		}
		items := electronicsDay(t, a, owner, p)

		// A production order: 2 starter kits of a case and a charger each (no serials on a kit).
		kit := owner.item(map[string]any{"code": "KIT", "name": "Starter kit", "unit": "pcs", "sale_price": "3500"}).ID
		owner.call(http.MethodPut, "/api/v1/inventory/items/"+kit+"/features/serial", map[string]any{"on": false}, http.StatusOK, nil)
		owner.productionOrder(t, p, kit, "2", map[string]string{items["case"]: "1", items["charger"]: "1"})
		q, v := owner.stock(t, kit)
		eq(t, "kits", q, "2")
		eq(t, "kit value", v, "3000")

		run := owner.payrollRun(t, p, "30000")
		eq(t, "payroll net", run.Net, "30000")

		acc := owner.trialBalance(t, day(31))
		eq(t, "inventory account with kits", acc["1400"], "93500")
	})
}

func electronicsDay(t *testing.T, a *api, owner session, p provisioned) map[string]string {
	t.Helper()
	str := func(v any) string { return fmt.Sprint(v) }
	// ---- day 1, the owner ----
	phone := owner.item(map[string]any{"code": "PHONE", "name": "Smartphone X", "unit": "pcs", "sale_price": "50000"})
	var feat struct {
		Features map[string]any `json:"features"`
	}
	owner.get("/api/v1/inventory/items/"+phone.ID, &feat)
	if feat.Features["serial"] != true {
		t.Fatalf("a new electronics item should track serials: %+v", feat.Features)
	}
	plain := func(code, name, price string) string {
		id := owner.item(map[string]any{"code": code, "name": name, "unit": "pcs", "sale_price": price}).ID
		owner.call(http.MethodPut, "/api/v1/inventory/items/"+id+"/features/serial", map[string]any{"on": false}, http.StatusOK, nil)
		return id
	}
	cover, charger := plain("CASE", "Phone case", "1500"), plain("CHARGER", "Fast charger", "2500")
	var acc page[struct {
		ID   string `json:"id"`
		Code string `json:"code"`
	}]
	owner.call(http.MethodPut, "/api/v1/inventory/items/"+phone.ID+"/accessories", map[string]any{"accessory_ids": []string{cover, charger}}, http.StatusOK, &acc)
	if len(acc.Items) != 2 || acc.Items[0].Code != "CASE" || acc.Items[1].Code != "CHARGER" {
		t.Fatalf("accessories = %+v", acc.Items)
	}
	expectProblem(t, owner.do(http.MethodPut, "/api/v1/inventory/items/"+phone.ID+"/accessories", map[string]any{"accessory_ids": []string{phone.ID}}),
		http.StatusUnprocessableEntity, "accessory_self")

	vendor := owner.vendor("Mobile Distributors", 30)
	phones := buyLine(phone.ID, "3", "40000")
	phones["serials"] = []string{"IMEI-1", "IMEI-2", "IMEI-3"}
	bill := owner.quickPurchase(p, vendor, 1, map[string]any{"method": "cash"}, phones, buyLine(cover, "10", "500"), buyLine(charger, "10", "1000"))
	eq(t, "bought", bill.Total, "135000")

	// The till carries the accessories with the phone.
	var term idBody
	owner.post("/api/v1/pos/terminals", map[string]any{"code": "TILL-1", "name": "Front till", "warehouse_id": p.WarehouseID}, &term)
	var cat struct {
		Items []struct {
			ID          string   `json:"id"`
			Accessories []string `json:"accessories"`
		} `json:"items"`
	}
	owner.get("/api/v1/pos/catalog?terminal_id="+term.ID, &cat)
	found := false
	for _, it := range cat.Items {
		if it.ID == phone.ID {
			found = true
			if fmt.Sprint(it.Accessories) != fmt.Sprint([]string{cover, charger}) {
				t.Errorf("catalog accessories = %v", it.Accessories)
			}
		}
	}
	if !found {
		t.Errorf("phone not in the till catalog")
	}
	// Scanning the box at the till brings the phone with its accessories.
	var lk struct {
		ItemID      string `json:"item_id"`
		Serial      string `json:"serial"`
		Accessories []struct {
			Code      string `json:"code"`
			SalePrice money  `json:"sale_price"`
		} `json:"accessories"`
	}
	owner.get("/api/v1/pos/lookup?terminal_id="+term.ID+"&code=IMEI-3", &lk)
	if lk.ItemID != phone.ID || lk.Serial != "IMEI-3" || len(lk.Accessories) != 2 || lk.Accessories[0].Code != "CASE" {
		t.Errorf("till lookup = %+v", lk)
	} else {
		eq(t, "case price at the till", lk.Accessories[0].SalePrice, "1500")
	}

	// ---- day 2 ----
	assoc := a.staff(t, p, "sales_associate")
	var shift idBody
	owner.post("/api/v1/pos/shifts", map[string]any{"terminal_id": term.ID, "opening_float": "1000", "business_date": day(2)}, &shift)
	var receipt saleResult
	assoc.post("/api/v1/pos/sales", map[string]any{"shift_id": shift.ID, "lines": []map[string]any{
		{"item_id": phone.ID, "qty": "1", "serials": []string{"IMEI-1"}}, {"item_id": cover, "qty": "1"}},
		"tenders": []map[string]any{{"method": "cash"}}}, &receipt)
	eq(t, "till receipt", receipt.Total, "51500")

	ali := owner.customer("Ali", "100000", 30)
	var credit saleResult
	owner.post("/api/v1/sales/quick-sales", map[string]any{"customer_id": ali, "warehouse_id": p.WarehouseID, "date": day(2), "lines": []map[string]any{
		{"item_id": phone.ID, "qty": "1", "serials": []string{"IMEI-2"}}, {"item_id": charger, "qty": "1"}}}, &credit)
	eq(t, "credit sale", credit.Total, "52500")
	var plan struct {
		Installments []struct {
			Amount money `json:"amount"`
		} `json:"installments"`
	}
	owner.post("/api/v1/sales/invoices/"+credit.ID+"/installments", map[string]any{"count": 3}, &plan)
	if len(plan.Installments) != 3 {
		t.Fatalf("installments = %+v", plan)
	}
	for _, x := range plan.Installments {
		eq(t, "installment", x.Amount, "17500")
	}

	// ---- day 3: IMEI-1 comes back against its receipt ----
	var ret struct {
		Total money `json:"total"`
	}
	owner.post("/api/v1/pos/returns", map[string]any{"shift_id": shift.ID, "receipt_no": receipt.DocNo, "reason": "Changed mind",
		"lines": []map[string]any{{"line_no": 1, "qty": "1"}}, "refund_method": "cash"}, &ret)
	eq(t, "return", ret.Total, "50000")
	type serialRow struct {
		ID            string  `json:"id"`
		SerialNo      string  `json:"serial_no"`
		Status        string  `json:"status"`
		InvoiceNo     string  `json:"invoice_no"`
		CustomerName  string  `json:"customer_name"`
		WarrantyUntil *string `json:"warranty_until"`
	}
	unit := func(no string) serialRow {
		var rows page[serialRow]
		owner.get("/api/v1/inventory/serials?q="+no, &rows)
		for _, r := range rows.Items {
			if r.SerialNo == no {
				return r
			}
		}
		t.Fatalf("serial %s not found: %+v", no, rows.Items)
		return serialRow{}
	}
	if u := unit("IMEI-1"); u.Status != "in_stock" {
		t.Errorf("IMEI-1 after the return = %+v", u)
	}
	var closed struct {
		Shift struct {
			ExpectedCash string `json:"expected_cash"`
			Variance     string `json:"variance"`
		} `json:"shift"`
	}
	owner.call(http.MethodPost, "/api/v1/pos/shifts/"+shift.ID+"/close", map[string]any{"denominations": []map[string]any{{"value": "500", "count": 5}}},
		http.StatusOK, &closed)
	eq(t, "expected cash", closed.Shift.ExpectedCash, "2500")
	eq(t, "variance", closed.Shift.Variance, "0")

	// ---- day 4: Ali's phone on a warranty claim ----
	expectProblem(t, assoc.do(http.MethodPost, "/api/v1/inventory/warranty-claims", map[string]any{"serial_no": "IMEI-3", "problem": "x", "date": day(4)}),
		http.StatusConflict, "serial_not_sold")
	type claimBody struct {
		ID                  string  `json:"id"`
		DocNo               string  `json:"doc_no"`
		Status              string  `json:"status"`
		InWarranty          bool    `json:"in_warranty"`
		WarrantyUntil       *string `json:"warranty_until"`
		CustomerName        string  `json:"customer_name"`
		VendorName          string  `json:"vendor_name"`
		RMANo               string  `json:"rma_no"`
		Outcome             string  `json:"outcome"`
		ReplacementSerialNo string  `json:"replacement_serial_no"`
	}
	var claim claimBody
	assoc.post("/api/v1/inventory/warranty-claims", map[string]any{"serial_no": "IMEI-2", "problem": "Screen flickers", "date": day(4)}, &claim)
	if claim.DocNo != "WC-000001" || !claim.InWarranty || claim.WarrantyUntil == nil || *claim.WarrantyUntil != "2028-01-02" || claim.CustomerName != "Ali" || claim.Status != "received" {
		t.Fatalf("claim = %+v", claim)
	}
	expectProblem(t, assoc.do(http.MethodPost, "/api/v1/inventory/warranty-claims", map[string]any{"serial_no": "IMEI-2", "problem": "again"}),
		http.StatusConflict, "claim_open")
	expectProblem(t, assoc.do(http.MethodPost, "/api/v1/inventory/warranty-claims/"+claim.ID+"/send", map[string]any{}), http.StatusForbidden, "")
	owner.call(http.MethodPost, "/api/v1/inventory/warranty-claims/"+claim.ID+"/send", map[string]any{"date": day(4)}, http.StatusOK, &claim)
	if claim.Status != "at_vendor" || claim.RMANo != "RMA-000001" || claim.VendorName != "Mobile Distributors" {
		t.Fatalf("sent = %+v", claim)
	}
	expectProblem(t, owner.do(http.MethodPost, "/api/v1/inventory/warranty-claims/"+claim.ID+"/deliver", map[string]any{}), http.StatusConflict, "claim_status")
	owner.call(http.MethodPost, "/api/v1/inventory/warranty-claims/"+claim.ID+"/back", map[string]any{"outcome": "replaced", "new_serial_no": "IMEI-9",
		"resolution": "Vendor swapped the unit", "date": day(10)}, http.StatusOK, &claim)
	if claim.Status != "ready" || claim.Outcome != "replaced" || claim.ReplacementSerialNo != "IMEI-9" {
		t.Fatalf("back = %+v", claim)
	}
	owner.call(http.MethodPost, "/api/v1/inventory/warranty-claims/"+claim.ID+"/deliver", map[string]any{"date": day(11)}, http.StatusOK, &claim)
	if claim.Status != "delivered" {
		t.Fatalf("delivered = %+v", claim)
	}
	if u := unit("IMEI-9"); u.Status != "sold" || u.CustomerName != "Ali" || u.InvoiceNo != credit.DocNo || u.WarrantyUntil == nil || (*u.WarrantyUntil)[:10] != "2028-01-02" {
		t.Errorf("IMEI-9 = %+v", u)
	}
	if u := unit("IMEI-2"); u.Status != "returned" {
		t.Errorf("IMEI-2 = %+v", u)
	}
	var open page[claimBody]
	owner.get("/api/v1/inventory/warranty-claims?status=open", &open)
	if len(open.Items) != 0 {
		t.Errorf("open claims = %+v", open.Items)
	}

	// ---- history ----
	kinds := func(no string) string {
		var h page[struct {
			Kind  string `json:"kind"`
			DocNo string `json:"doc_no"`
		}]
		owner.get("/api/v1/inventory/serials/"+unit(no).ID+"/history", &h)
		out := ""
		for _, e := range h.Items {
			out += e.Kind + "(" + e.DocNo + ") "
		}
		return out
	}
	if k := kinds("IMEI-1"); k != fmt.Sprintf("purchased(%s) sold(%s) returned(SRN-000001) ", bill.DocNo, receipt.DocNo) {
		t.Errorf("IMEI-1 history = %s", k)
	}
	if k := kinds("IMEI-2"); k != fmt.Sprintf("purchased(%s) sold(%s) claim_received(WC-000001) sent_to_vendor(RMA-000001) replaced(WC-000001) ", bill.DocNo, credit.DocNo) {
		t.Errorf("IMEI-2 history = %s", k)
	}
	if k := kinds("IMEI-9"); k != "replacement(WC-000001) claim_delivered(WC-000001) " {
		t.Errorf("IMEI-9 history = %s", k)
	}
	var rep struct {
		Rows []map[string]any `json:"items"`
	}
	owner.get("/api/v1/reports/run/inventory.serial_history?from="+day(1)+"&to="+day(31), &rep)
	if len(rep.Rows) != 11 {
		t.Errorf("serial history report = %d rows, want 11: %+v", len(rep.Rows), rep.Rows)
	}
	owner.get("/api/v1/reports/run/inventory.serial_history?serial=IMEI-2&from="+day(1)+"&to="+day(31), &rep)
	if len(rep.Rows) != 5 || str(rep.Rows[4]["kind"]) != "replaced" {
		t.Errorf("IMEI-2 in the report = %+v", rep.Rows)
	}

	// ---- stock ----
	total := decimal.Zero
	for id, want := range map[string]string{phone.ID: "2", cover: "9", charger: "9"} {
		q, val := owner.stock(t, id)
		eq(t, "qty", q, want)
		total = total.Add(val)
	}
	eq(t, "stock value", total, "93500")
	return map[string]string{"case": cover, "charger": charger}
}
