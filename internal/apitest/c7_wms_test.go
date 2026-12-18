package apitest

import (
	"net/http"
	"testing"
)

// C7: the Locations screen reads the putaway rules and the refill rules of a warehouse with names, and a refill
// rule shows what the picking shelf holds now.
func TestWarehouseRuleLists(t *testing.T) {
	a := newAPI(t)
	owner, p := a.signUpAs("wholesale")
	it := owner.item(map[string]any{"code": "SOAP", "name": "Soap", "unit": "pcs", "sale_price": "100"})
	wh := p.WarehouseID.String()
	owner.call(http.MethodPost, "/api/v1/wms/warehouses/"+wh+"/setup", nil, http.StatusOK, nil)
	bin := func(code, kind string) string {
		var b idBody
		owner.post("/api/v1/wms/bins", map[string]any{"warehouse_id": wh, "level": "bin", "code": code, "bin_type": kind}, &b)
		return b.ID
	}
	pick, bulk := bin("A-01", "pick"), bin("B-01", "bulk")
	owner.post("/api/v1/wms/putaway-rules", map[string]any{"warehouse_id": wh, "strategy": "fixed_bin", "item_id": it.ID, "bin_id": bulk, "priority": 10}, nil)
	owner.post("/api/v1/wms/putaway-rules", map[string]any{"warehouse_id": wh, "strategy": "nearest_empty"}, nil)
	owner.call(http.MethodPost, "/api/v1/wms/replenishment-rules", map[string]any{"warehouse_id": wh, "item_id": it.ID, "pick_bin_id": pick, "min_qty": "5", "max_qty": "20"}, http.StatusNoContent, nil)

	var rules struct {
		Data []struct {
			Priority int    `json:"priority"`
			Strategy string `json:"strategy"`
			ItemName string `json:"item_name"`
			BinCode  string `json:"bin_code"`
		} `json:"data"`
	}
	owner.get("/api/v1/wms/putaway-rules?warehouse_id="+wh, &rules)
	if len(rules.Data) != 2 || rules.Data[0].ItemName != "Soap" || rules.Data[0].BinCode != "B-01" || rules.Data[1].Strategy != "nearest_empty" || rules.Data[1].Priority != 100 {
		t.Fatalf("putaway rules = %+v", rules.Data)
	}
	var refills struct {
		Data []struct {
			ItemCode string `json:"item_code"`
			BinCode  string `json:"bin_code"`
			Min      string `json:"min_qty"`
			Max      string `json:"max_qty"`
			Qty      string `json:"qty"`
		} `json:"data"`
	}
	owner.get("/api/v1/wms/replenishment-rules?warehouse_id="+wh, &refills)
	if len(refills.Data) != 1 || refills.Data[0].ItemCode != "SOAP" || refills.Data[0].BinCode != "A-01" {
		t.Fatalf("refill rules = %+v", refills.Data)
	}
	eq(t, "least", refills.Data[0].Min, "5")
	eq(t, "most", refills.Data[0].Max, "20")
	eq(t, "on the shelf", refills.Data[0].Qty, "0")
}
