package apitest

import (
	"net/http"
	"testing"
)

type binRow struct {
	ID       string `json:"id"`
	Code     string `json:"code"`
	Path     string `json:"path"`
	BinType  string `json:"bin_type"`
	IsSystem bool   `json:"is_system"`
	Version  int    `json:"version"`
}

func (s session) bin(wh, code string) *binRow {
	s.a.t.Helper()
	var l struct {
		Data []binRow `json:"data"`
	}
	s.get("/api/v1/wms/bins?warehouse_id="+wh, &l)
	for i := range l.Data {
		if l.Data[i].Code == code {
			return &l.Data[i]
		}
	}
	return nil
}

func TestEditAndDeleteWarehouseLocations(t *testing.T) {
	a := newAPI(t)
	s, p := a.signUpAs("wholesale")
	other, _ := a.signUpAs("wholesale")
	wh := p.WarehouseID.String()
	s.call(http.MethodPost, "/api/v1/wms/warehouses/"+wh+"/setup", nil, http.StatusOK, nil)
	zone := s.made("/api/v1/wms/bins", map[string]any{"warehouse_id": wh, "level": "zone", "code": "Z1"})
	pick := s.made("/api/v1/wms/bins", map[string]any{"warehouse_id": wh, "level": "bin", "code": "P1", "bin_type": "pick", "parent_id": zone})
	bulk := s.made("/api/v1/wms/bins", map[string]any{"warehouse_id": wh, "level": "bin", "code": "B1", "bin_type": "bulk", "parent_id": zone})

	// Renaming an area renames the path of what is inside it.
	s.call(http.MethodPut, "/api/v1/wms/bins/"+zone, map[string]any{"code": "COLD", "version": 1}, http.StatusOK, nil)
	if b := s.bin(wh, "P1"); b == nil || b.Path != "/COLD/P1/" || b.BinType != "pick" {
		t.Fatalf("P1 after renaming its zone = %+v", b)
	}
	expectProblem(t, s.do(http.MethodPut, "/api/v1/wms/bins/"+zone, map[string]any{"code": "HOT", "version": 1}), http.StatusConflict, "version_conflict")
	expectProblem(t, s.do(http.MethodPut, "/api/v1/wms/bins/"+pick, map[string]any{"code": "B1", "version": 1}), http.StatusConflict, "duplicate_bin")
	expectProblem(t, other.do(http.MethodPut, "/api/v1/wms/bins/"+pick, map[string]any{"code": "MINE", "version": 1}), http.StatusNotFound, "")
	expectProblem(t, other.do(http.MethodDelete, "/api/v1/wms/bins/"+pick, nil), http.StatusNotFound, "")
	sys := s.bin(wh, "RECV")
	if !sys.IsSystem {
		t.Fatalf("RECV is not marked as a system bin")
	}
	expectProblem(t, s.do(http.MethodPut, "/api/v1/wms/bins/"+sys.ID, map[string]any{"code": "DOCK", "bin_type": "receiving", "version": sys.Version}), http.StatusConflict, "system_bin")
	expectProblem(t, s.do(http.MethodDelete, "/api/v1/wms/bins/"+sys.ID, nil), http.StatusConflict, "system_bin")
	expectProblem(t, s.do(http.MethodDelete, "/api/v1/wms/bins/"+zone, nil), http.StatusConflict, "bin_in_use")

	// Rules: change and delete; while they point at a bin it stays.
	it := s.item(map[string]any{"code": "TEA", "name": "Tea", "unit": "pcs", "sale_price": "100"})
	strange := other.item(map[string]any{"code": "TEA", "name": "Tea", "unit": "pcs", "sale_price": "100"})
	expectProblem(t, s.do(http.MethodPost, "/api/v1/wms/putaway-rules", map[string]any{"warehouse_id": wh, "strategy": "consolidate", "item_id": strange.ID}), http.StatusNotFound, "")
	rule := s.made("/api/v1/wms/putaway-rules", map[string]any{"warehouse_id": wh, "strategy": "fixed_bin", "item_id": it.ID, "bin_id": bulk})
	expectProblem(t, s.do(http.MethodDelete, "/api/v1/wms/bins/"+bulk, nil), http.StatusConflict, "bin_in_use")
	expectProblem(t, other.do(http.MethodDelete, "/api/v1/wms/putaway-rules/"+rule, nil), http.StatusNotFound, "")
	s.call(http.MethodPut, "/api/v1/wms/putaway-rules/"+rule, map[string]any{"strategy": "nearest_empty", "priority": 5, "version": 1}, http.StatusNoContent, nil)
	expectProblem(t, s.do(http.MethodPut, "/api/v1/wms/putaway-rules/"+rule, map[string]any{"strategy": "consolidate", "version": 1}), http.StatusConflict, "version_conflict")
	s.call(http.MethodDelete, "/api/v1/wms/bins/"+bulk, nil, http.StatusNoContent, nil)
	s.call(http.MethodDelete, "/api/v1/wms/putaway-rules/"+rule, nil, http.StatusNoContent, nil)

	s.call(http.MethodPost, "/api/v1/wms/replenishment-rules", map[string]any{"warehouse_id": wh, "item_id": it.ID, "pick_bin_id": pick, "min_qty": "5", "max_qty": "20"}, http.StatusNoContent, nil)
	var refills struct {
		Data []struct {
			ID      string `json:"id"`
			Version int    `json:"version"`
			Max     string `json:"max_qty"`
		} `json:"data"`
	}
	s.get("/api/v1/wms/replenishment-rules?warehouse_id="+wh, &refills)
	ref := "/api/v1/wms/replenishment-rules/" + refills.Data[0].ID
	expectProblem(t, s.do(http.MethodPut, "/api/v1/wms/bins/"+pick, map[string]any{"code": "P1", "bin_type": "bulk", "version": 1}), http.StatusConflict, "bin_in_use")
	expectProblem(t, s.do(http.MethodPut, "/api/v1/wms/bins/"+pick, map[string]any{"code": "P1", "bin_type": "pick", "capacity_qty": "10", "version": 1}), http.StatusUnprocessableEntity, "max_over_capacity")
	expectProblem(t, s.do(http.MethodPut, ref, map[string]any{"min_qty": "9", "max_qty": "8", "version": 1}), http.StatusUnprocessableEntity, "bad_min_max")
	expectProblem(t, other.do(http.MethodPut, ref, map[string]any{"min_qty": "1", "max_qty": "8", "version": 1}), http.StatusNotFound, "")
	s.call(http.MethodPut, ref, map[string]any{"min_qty": "2", "max_qty": "8", "version": 1}, http.StatusNoContent, nil)
	s.call(http.MethodDelete, ref, nil, http.StatusNoContent, nil)
	s.get("/api/v1/wms/replenishment-rules?warehouse_id="+wh, &refills)
	if len(refills.Data) != 0 {
		t.Errorf("deleted refill rule is still listed: %+v", refills.Data)
	}
	s.call(http.MethodPut, "/api/v1/wms/bins/"+pick, map[string]any{"code": "P1", "bin_type": "bulk", "capacity_qty": "10", "version": 1}, http.StatusOK, nil)
	s.made("/api/v1/wms/bins", map[string]any{"warehouse_id": wh, "level": "bin", "code": "B1"}) // the code is free again
}

// The gate register, a count and a transfer read back with everything the screens show.
func TestWarehouseReadBack(t *testing.T) {
	a := newAPI(t)
	s, p := a.signUpAs("wholesale")
	other, _ := a.signUpAs("wholesale")
	wh := p.WarehouseID.String()
	in := func(no string) string {
		return s.made("/api/v1/wms/gate-entries", map[string]any{"warehouse_id": wh, "vehicle_no": no, "driver_name": "Aslam", "driver_phone": "0300", "notes": "flour"})
	}
	left, stays := in("LEA-1"), in("LEB-2")
	s.call(http.MethodPost, "/api/v1/wms/gate-entries/"+left+"/out", nil, http.StatusNoContent, nil)
	type gate struct {
		ID      string  `json:"id"`
		Vehicle string  `json:"vehicle_no"`
		Driver  string  `json:"driver_name"`
		TimeOut *string `json:"time_out"`
	}
	list := func(who session, q string) page[gate] {
		var l page[gate]
		who.get("/api/v1/wms/gate-entries?"+q, &l)
		return l
	}
	if l := list(s, "status=in&warehouse_id="+wh); len(l.Items) != 1 || l.Items[0].ID != stays || l.Items[0].Driver != "Aslam" || l.Items[0].TimeOut != nil {
		t.Errorf("inside now = %+v", l.Items)
	}
	if l := list(s, "status=out"); len(l.Items) != 1 || l.Items[0].ID != left || l.Items[0].TimeOut == nil {
		t.Errorf("left = %+v", l.Items)
	}
	if l := list(s, "limit=1"); len(l.Items) != 1 || l.NextCursor == "" {
		t.Errorf("first page = %+v", l)
	}
	if l := list(other, ""); len(l.Items) != 0 {
		t.Errorf("another company sees %+v", l.Items)
	}

	it := s.item(map[string]any{"code": "OIL", "name": "Oil", "unit": "pcs", "sale_price": "100"})
	s.quickPurchase(p, s.vendor("Mill", 0), 1, nil, buyLine(it.ID, "50", "10"))
	var second idBody
	s.post("/api/v1/warehouses", map[string]any{"code": "W2", "name": "Second", "branch_id": p.BranchID}, &second)
	tr := s.made("/api/v1/wms/transfers", map[string]any{"from_warehouse_id": wh, "to_warehouse_id": second.ID, "notes": "urgent", "lines": []map[string]any{{"item_id": it.ID, "qty": "10"}}})
	type detail struct {
		Status string `json:"status"`
		Notes  string `json:"notes"`
		Lines  []struct {
			LineID    string `json:"line_id"`
			Name      string `json:"item_name"`
			Qty       string `json:"qty"`
			Received  string `json:"qty_received"`
			Remaining string `json:"qty_remaining"`
		} `json:"lines"`
	}
	read := func() (d detail) { s.get("/api/v1/wms/transfers/"+tr, &d); return }
	d := read()
	if len(d.Lines) != 1 || d.Lines[0].Name != "Oil" || d.Notes != "urgent" || d.Status != "draft" {
		t.Fatalf("transfer = %+v", d)
	}
	s.call(http.MethodPost, "/api/v1/wms/transfers/"+tr+"/ship", map[string]any{}, http.StatusNoContent, nil)
	s.call(http.MethodPost, "/api/v1/wms/transfers/"+tr+"/receive", map[string]any{"lines": []map[string]any{{"line_id": d.Lines[0].LineID, "qty": "4"}}}, http.StatusOK, nil)
	d = read()
	eq(t, "received", d.Lines[0].Received, "4")
	eq(t, "still coming", d.Lines[0].Remaining, "6")
	expectProblem(t, other.do(http.MethodGet, "/api/v1/wms/transfers/"+tr, nil), http.StatusNotFound, "")

	cnt := s.made("/api/v1/wms/counts", map[string]any{"warehouse_id": wh, "kind": "full", "blind": true})
	var c struct {
		Status  string `json:"status"`
		Lines   int    `json:"lines"`
		Blind   bool   `json:"blind"`
		Entries []struct {
			Item   string  `json:"item_name"`
			System *string `json:"system_qty"`
		} `json:"entries"`
	}
	s.get("/api/v1/wms/counts/"+cnt, &c)
	if c.Status != "counting" || c.Lines != 1 || !c.Blind || c.Entries[0].Item != "Oil" || c.Entries[0].System != nil {
		t.Errorf("count = %+v", c)
	}
	expectProblem(t, other.do(http.MethodGet, "/api/v1/wms/counts/"+cnt, nil), http.StatusNotFound, "")
}
