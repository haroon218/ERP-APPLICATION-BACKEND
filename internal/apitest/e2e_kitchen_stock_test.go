package apitest

import (
	"net/http"
	"testing"
)

// TestE2EKitchenStock follows the ingredients of a dish: a recipe in grams with waste, a platter that holds a
// dish, food cooked and then taken back, and a staff meal. e2e/calc.mjs of the web app checks the money of it.
func TestE2EKitchenStock(t *testing.T) {
	a := newAPI(t)
	s, p := a.signUpAs("restaurant")
	vendor := s.vendor("Market", 0)
	mince := s.item(map[string]any{"code": "MINCE", "name": "Mince", "unit": "kg", "sale_price": "0"}).ID
	s.quickPurchase(p, vendor, 1, map[string]any{"method": "cash"}, buyLine(mince, "10", "1000"))
	dish := func(code, qty, uom, part, waste string) string {
		id := s.item(map[string]any{"code": code, "name": code, "unit": "pcs", "sale_price": "600", "item_type": "combo"}).ID
		s.post("/api/v1/mfg/boms", map[string]any{"item_id": id, "kind": "virtual", "output_qty": "1",
			"lines": []map[string]any{{"item_id": part, "qty": qty, "uom": uom, "scrap_pct": waste}}}, nil)
		return id
	}
	burger := dish("BURGER", "150", "g", mince, "10") // 0.165 kg
	platter := dish("PLATTER", "2", "pcs", burger, "0")
	left := func(what, want string) {
		t.Helper()
		var l page[struct {
			ItemID string `json:"item_id"`
			Qty    string `json:"qty"`
		}]
		s.get("/api/v1/inventory/stock?limit=50", &l)
		for _, x := range l.Items {
			if x.ItemID == mince && x.Qty != want {
				t.Errorf("%s: %s kg of mince left, want %s", what, x.Qty, want)
			}
		}
	}
	expectProblem(t, s.do(http.MethodPost, "/api/v1/mfg/boms", map[string]any{"item_id": burger, "kind": "virtual", "output_qty": "1",
		"lines": []map[string]any{{"item_id": platter, "qty": "1"}}}), http.StatusUnprocessableEntity, "bom_cycle")

	var terms page[idBody]
	s.get("/api/v1/pos/terminals", &terms)
	var shift idBody
	s.post("/api/v1/pos/shifts", map[string]any{"terminal_id": terms.Items[0].ID, "opening_float": "0", "business_date": day(2)}, &shift)
	s.post("/api/v1/pos/sales", map[string]any{"shift_id": shift.ID, "order_type": "takeaway", "tenders": []map[string]any{{"method": "cash"}},
		"lines": []map[string]any{{"item_id": burger, "qty": "1"}, {"item_id": platter, "qty": "1"}}}, nil)
	left("3 burgers sold", "9.505")

	takeBack := func(status string) {
		var k struct {
			Lines []idBody `json:"lines"`
		}
		s.post("/api/v1/pos/kitchen-tickets", map[string]any{"shift_id": shift.ID, "label": "T", "order_type": "takeaway",
			"lines": []map[string]any{{"item_id": burger, "name": "Burger", "qty": "1"}}}, &k)
		if status != "" {
			s.call(http.MethodPost, "/api/v1/pos/kitchen-lines/status", map[string]any{"line_ids": []string{k.Lines[0].ID}, "status": status}, http.StatusOK, nil)
		}
		s.call(http.MethodPost, "/api/v1/pos/kitchen-lines/"+k.Lines[0].ID+"/void", map[string]any{"qty": "1", "reason": "left"}, http.StatusOK, nil)
	}
	takeBack("")
	left("taken back before cooking", "9.505")
	takeBack("ready")
	left("taken back after cooking", "9.34")
	s.post("/api/v1/inventory/write-offs", map[string]any{"warehouse_id": p.WarehouseID, "date": day(2) + "T00:00:00Z", "reason_code": "STAFF-MEAL",
		"lines": []map[string]any{{"item_id": burger, "qty": "2"}}}, nil)
	left("two staff meals", "9.01")
}
