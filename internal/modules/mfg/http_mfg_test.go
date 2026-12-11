package mfg_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/testkit"
)

// The full-manufacturing endpoints through the HTTP layer: work centers, routings, the work-order
// lifecycle (create, release, issue, record time, report output, close; create and cancel), MRP
// runs and conversion, and subcontract orders with a final receipt. Bodies are decoded strictly,
// errors come back as problem documents, and each route checks its permission.
func TestHTTPFullManufacturing(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	h := s.Routes()
	call := func(ctx context.Context, method, path string, body any) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}
	must := func(method, path string, body any, status int) map[string]any {
		t.Helper()
		rec, out := call(f.Ctx, method, path, body)
		if rec.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return out
	}
	problem := func(method, path string, body any, status int, code string) {
		t.Helper()
		rec, out := call(f.Ctx, method, path, body)
		if rec.Code != status || (code != "" && out["code"] != code) {
			t.Fatalf("%s %s: %d %s, want %d %s", method, path, rec.Code, rec.Body.String(), status, code)
		}
	}
	str := func(m map[string]any, k string) string {
		t.Helper()
		v, _ := m[k].(string)
		return v
	}

	// Flour costs 100 a kg; a loaf takes 2 kg and 30 minutes in the oven.
	flour := stocked(f, "Flour", "kg", "50", "5000")
	bread := f.Item(inventory.ItemInput{Name: "Bread", Uom: "pcs"})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: bread.ID, Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2")}}}))

	wc := must(http.MethodPost, "/work-centers", map[string]any{"code": "OVEN", "name": "Oven", "capacity_per_day": "480", "labor_rate": "120", "overhead_rate": "40"}, http.StatusCreated)
	problem(http.MethodPost, "/work-centers", map[string]any{"code": "OVEN", "name": "Oven again"}, http.StatusConflict, "duplicate")
	problem(http.MethodPost, "/work-centers", map[string]any{"code": "X", "rate": "1"}, http.StatusUnprocessableEntity, "")
	rt := must(http.MethodPost, "/routings", map[string]any{"item_id": bread.ID, "code": "R-BREAD", "name": "Bake",
		"operations": []map[string]any{{"seq": 10, "work_center_id": wc["id"], "description": "Bake", "run_minutes_per_unit": "30"}}}, http.StatusCreated)
	if str(wc, "id") == "" || str(rt, "id") == "" {
		t.Fatalf("ids: %v %v", wc, rt)
	}

	// Ten loaves, flour issued by hand: 21 kg go out, the loaves use 20, 1 kg comes back on close.
	wo := must(http.MethodPost, "/work-orders", map[string]any{"warehouse_id": f.WarehouseID, "item_id": bread.ID, "routing_id": rt["id"],
		"qty": "10", "manual_issue": true, "date": testkit.Day(2)}, http.StatusCreated)
	woPath := "/work-orders/" + str(wo, "id")
	if str(wo, "status") != "planned" || str(wo, "routing_id") != str(rt, "id") {
		t.Fatalf("work order: %v", wo)
	}
	problem(http.MethodPost, woPath+"/close", nil, http.StatusConflict, "wrong_state")
	if out := must(http.MethodPost, woPath+"/release", nil, http.StatusOK); str(out, "status") != "released" {
		t.Fatalf("release: %v", out)
	}
	must(http.MethodPost, woPath+"/issues", map[string]any{"date": testkit.Day(3), "lines": []map[string]any{{"item_id": flour.ID, "qty": "21"}}}, http.StatusCreated)
	problem(http.MethodPost, woPath+"/issues", map[string]any{"lines": []map[string]any{{"item_id": flour.ID, "qty": "500"}}}, http.StatusConflict, "insufficient_stock")
	eq(t, "flour after the issue", f.StockQty(flour.ID), "29")
	if out := must(http.MethodPost, woPath+"/operations", map[string]any{"seq": 10, "minutes": "300", "done": true}, http.StatusOK); str(out, "status") != "in_progress" {
		t.Fatalf("operation: %v", out)
	}
	problem(http.MethodPost, woPath+"/operations", map[string]any{"seq": 99, "minutes": "1"}, http.StatusNotFound, "")
	done := must(http.MethodPost, woPath+"/completions", map[string]any{"date": testkit.Day(4), "qty": "10", "final": true}, http.StatusCreated)
	if str(done, "transformation_id") == "" && str(done, "id") == "" {
		t.Fatalf("completion: %v", done)
	}
	problem(http.MethodPost, woPath+"/cancel", nil, http.StatusConflict, "wrong_state")
	closed := must(http.MethodPost, woPath+"/close", nil, http.StatusOK)
	if str(closed, "status") != "closed" || str(closed, "wip_returned") != "100" {
		t.Fatalf("close: %v", closed)
	}
	eq(t, "flour after the close", f.StockQty(flour.ID), "30")
	eq(t, "bread made", f.StockQty(bread.ID), "10")
	eq(t, "no work in progress", f.AccountBalance("1410"), "0")
	f.AssertInvariants()

	// A planned order cancelled.
	other := must(http.MethodPost, "/work-orders", map[string]any{"warehouse_id": f.WarehouseID, "item_id": bread.ID, "qty": "5"}, http.StatusCreated)
	if out := must(http.MethodPost, "/work-orders/"+str(other, "id")+"/cancel", nil, http.StatusOK); str(out, "status") != "cancelled" {
		t.Fatalf("cancel: %v", out)
	}
	problem(http.MethodPost, "/work-orders/"+uuid.NewString()+"/release", nil, http.StatusNotFound, "not_found")

	// 30 loaves planned need 60 kg of flour; 30 are on hand: MRP buys 30 from the miller, and the
	// suggestion becomes a draft purchase order.
	miller := f.Vendor("Miller")
	if err := (&inventory.Service{Pool: f.Pool}).SetItemVendor(f.Ctx, flour.ID, inventory.ItemVendorInput{PartyID: miller, Preferred: true}); err != nil {
		t.Fatal(err)
	}
	must(http.MethodPost, "/work-orders", map[string]any{"warehouse_id": f.WarehouseID, "item_id": bread.ID, "qty": "30", "date": testkit.Day(5)}, http.StatusCreated)
	run := must(http.MethodPost, "/mrp-runs", map[string]any{"date": testkit.Day(5), "horizon_days": 30}, http.StatusCreated)
	sgs, _ := run["suggestions"].([]any)
	if str(run, "run_id") == "" || len(sgs) != 1 {
		t.Fatalf("MRP run: %v", run)
	}
	sg := sgs[0].(map[string]any)
	if str(sg, "item_id") != flour.ID.String() || str(sg, "kind") != "purchase" || str(sg, "qty") != "30" || str(sg, "vendor_id") != miller.String() {
		t.Fatalf("suggestion: %v", sg)
	}
	convert := map[string]any{"suggestion_ids": []any{sg["id"]}, "date": testkit.Day(5)}
	// Running MRP does not allow converting its suggestions.
	planner := tenancy.WithIdentity(f.Ctx, tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{"mfg.mrp.run": true}})
	if rec, out := call(planner, http.MethodPost, "/mrp-suggestions/convert", convert); rec.Code != http.StatusForbidden {
		t.Fatalf("convert without mfg.mrp.convert: %d %v", rec.Code, out)
	}
	if rec, _ := call(planner, http.MethodPost, "/mrp-runs", map[string]any{"date": testkit.Day(5)}); rec.Code != http.StatusCreated {
		t.Fatalf("MRP run with mfg.mrp.run: %d", rec.Code)
	}
	conv := must(http.MethodPost, "/mrp-suggestions/convert", convert, http.StatusCreated)
	pos, _ := conv["purchase_orders"].([]any)
	wos, _ := conv["work_orders"].([]any)
	if len(pos) != 1 || len(wos) != 0 || str(pos[0].(map[string]any), "vendor_id") != miller.String() {
		t.Fatalf("convert: %v", conv)
	}
	problem(http.MethodPost, "/mrp-suggestions/convert", convert, http.StatusConflict, "not_open")

	// Subcontracting: 4 m of fabric (100 a metre) for 2 shirts at 50 each. One shirt comes back
	// and the order is closed: 0.5 m is returned, the 1.5 m the vendor cannot account for is
	// written off.
	fabric := stocked(f, "Fabric", "m", "10", "1000")
	shirt := f.Item(inventory.ItemInput{Name: "Shirt"})
	tailor := f.Vendor("Tailor")
	sc := must(http.MethodPost, "/subcontract-orders", map[string]any{"warehouse_id": f.WarehouseID, "vendor_id": tailor, "item_id": shirt.ID,
		"qty": "2", "fee_per_unit": "50", "date": testkit.Day(6), "materials": []map[string]any{{"item_id": fabric.ID, "qty": "4"}}}, http.StatusCreated)
	if str(sc, "status") != "sent" {
		t.Fatalf("subcontract order: %v", sc)
	}
	scPath := "/subcontract-orders/" + str(sc, "id") + "/receipts"
	problem(http.MethodPost, scPath, map[string]any{"qty": "1", "shortage": "write_off"}, http.StatusUnprocessableEntity, "not_final")
	rc := must(http.MethodPost, scPath, map[string]any{"qty": "1", "final": true, "date": testkit.Day(7), "shortage": "write_off",
		"returned": []map[string]any{{"item_id": fabric.ID, "qty": "0.5"}}}, http.StatusCreated)
	if str(rc, "status") != "received" || str(rc, "returned_qty") != "0.5" || str(rc, "shortage_qty") != "1.5" || str(rc, "shortage_value") != "150" ||
		str(rc, "output_cost") != "250" || str(rc, "shortage_action") != "write_off" {
		t.Fatalf("receipt: %v", rc)
	}
	problem(http.MethodPost, scPath, map[string]any{"qty": "1"}, http.StatusConflict, "wrong_state")
	eq(t, "fabric back", f.StockQtyState(fabric.ID, inventory.StateAvailable), "6.5")
	eq(t, "nothing at the tailor", f.StockQtyState(fabric.ID, inventory.StateInTransit), "0")
	eq(t, "written off", f.AccountBalance("5250"), "150")
	eq(t, "owed to the tailor", f.PartyBalance(tailor, "ap"), "-50")
	f.AssertInvariants()
}
