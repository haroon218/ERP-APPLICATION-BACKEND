package apitest

import (
	"net/http"
	"testing"
)

// Goods received against an order carry one serial for each unit of a serial item, as a Quick Purchase does.
// Units in a quality check cannot be sold; the rejected ones are named.
func TestSerialsOnGoodsReceipt(t *testing.T) {
	a := newAPI(t)
	s, p := a.signUpAs("electronics")
	phone := s.item(map[string]any{"code": "PH", "name": "Phone", "unit": "pcs", "sale_price": "50000"})
	vendor := s.vendor("Importer", 30)
	order := func(qty string) (id, line string) {
		var o struct {
			ID    string `json:"id"`
			Lines []struct {
				ID string `json:"id"`
			} `json:"lines"`
		}
		s.post("/api/v1/purchase/orders", map[string]any{"vendor_id": vendor, "warehouse_id": p.WarehouseID, "doc_date": day(1), "lines": []map[string]any{buyLine(phone.ID, qty, "40000")}}, &o)
		s.call(http.MethodPost, "/api/v1/purchase/orders/"+o.ID+"/approve", nil, http.StatusOK, nil)
		return o.ID, o.Lines[0].ID
	}
	receive := func(o, line, qty string, qc bool, serials ...string) resp {
		return s.do(http.MethodPost, "/api/v1/purchase/orders/"+o+"/receive", map[string]any{"doc_date": day(2), "qc_required": qc,
			"lines": []map[string]any{{"po_line_id": line, "entered_qty": qty, "serials": serials}}})
	}
	type unit struct {
		SerialNo string `json:"serial_no"`
		Status   string `json:"status"`
		BillNo   string `json:"bill_no"`
	}
	units := func() map[string]unit {
		var l struct {
			Items []unit `json:"items"`
		}
		s.get("/api/v1/inventory/serials?item_id="+phone.ID, &l)
		out := map[string]unit{}
		for _, u := range l.Items {
			out[u.SerialNo] = u
		}
		return out
	}
	o, line := order("5")
	expectProblem(t, receive(o, line, "2", false), http.StatusUnprocessableEntity, "serials_count")
	expectProblem(t, receive(o, line, "2", false, "A1"), http.StatusUnprocessableEntity, "serials_count")
	expectProblem(t, receive(o, line, "2", false, "A1", "A1"), http.StatusUnprocessableEntity, "serial_repeated")
	r := receive(o, line, "2", false, "A1", "A2")
	if r.status != http.StatusCreated {
		t.Fatalf("receive: %d %s", r.status, r.body)
	}
	expectProblem(t, receive(o, line, "1", false, "A1"), http.StatusConflict, "serial_exists")
	type grn struct {
		ID    string `json:"id"`
		DocNo string `json:"doc_no"`
		Lines []struct {
			ID      string   `json:"id"`
			Serials []string `json:"serials"`
		} `json:"lines"`
	}
	var g grn
	r.decode(t, &g)
	if u := units(); len(u) != 2 || u["A1"].Status != "in_stock" || u["A1"].BillNo != g.DocNo {
		t.Fatalf("units = %+v, receipt %s", u, g.DocNo)
	}
	s.get("/api/v1/purchase/grns/"+g.ID, &g)
	if len(g.Lines[0].Serials) != 2 {
		t.Errorf("the receipt shows serials %v", g.Lines[0].Serials)
	}

	// Three units wait for the quality check; one is rejected.
	r = receive(o, line, "3", true, "B1", "B2", "B3")
	if r.status != http.StatusCreated {
		t.Fatalf("receive for QC: %d %s", r.status, r.body)
	}
	var q grn
	r.decode(t, &q)
	if u := units(); u["B1"].Status != "qc" {
		t.Fatalf("B1 = %+v", u["B1"])
	}
	decide := func(acc, rej string, serials ...string) resp {
		return s.do(http.MethodPost, "/api/v1/purchase/grns/"+q.ID+"/qc", map[string]any{"doc_date": day(3), "reason": "scratched",
			"lines": []map[string]any{{"grn_line_id": q.Lines[0].ID, "accepted": acc, "rejected": rej, "rejected_serials": serials}}})
	}
	expectProblem(t, decide("2", "1"), http.StatusUnprocessableEntity, "rejected_serials_count")
	// The warehouse's own check cannot pass them without their receipt: no serial could be sold afterwards.
	if r := a.do(http.MethodPut, "/api/v1/platform/tenants/"+p.TenantID.String()+"/companies/"+p.CompanyID.String()+"/modules",
		map[string]any{"modules": allModules}, map[string]string{"X-Platform-Token": platformToken}); r.status != http.StatusOK {
		t.Fatalf("all modules: %d %s", r.status, r.body)
	}
	expectProblem(t, s.do(http.MethodPost, "/api/v1/wms/qc-inspections", map[string]any{"warehouse_id": p.WarehouseID, "date": at(3),
		"lines": []map[string]any{{"item_id": phone.ID, "accepted": "3"}}}), http.StatusUnprocessableEntity, "choose_receipt")
	expectProblem(t, decide("2", "1", "A1"), http.StatusUnprocessableEntity, "serial_not_on_line")
	expectProblem(t, decide("1", "0"), http.StatusUnprocessableEntity, "serials_decide_all")
	if r := decide("2", "1", "B2"); r.status != http.StatusOK {
		t.Fatalf("decide: %d %s", r.status, r.body)
	}
	if u := units(); u["B1"].Status != "in_stock" || u["B2"].Status != "returned" || u["B3"].Status != "in_stock" {
		t.Errorf("after the check: %+v", u)
	}

	// Cancelling the first receipt takes its units off the register.
	s.call(http.MethodPost, "/api/v1/purchase/grns/"+g.ID+"/cancel", map[string]any{"reason": "wrong order"}, http.StatusOK, nil)
	if u := units(); len(u) != 3 {
		t.Errorf("after cancelling the receipt: %+v", u)
	}
}
