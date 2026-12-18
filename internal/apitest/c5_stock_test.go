package apitest

import (
	"net/http"
	"testing"
)

// C5: the item screen lists an item's barcodes (the first one from the item itself and the extra ones), adds one
// for a unit and removes it.
func TestItemBarcodesList(t *testing.T) {
	a := newAPI(t)
	owner, _ := a.signUpAs("retail")
	it := owner.item(map[string]any{"code": "SOAP", "name": "Soap", "unit": "pcs", "sale_price": "100", "barcode": "8961000000017"})
	path := "/api/v1/inventory/items/" + it.ID + "/barcodes"
	owner.call(http.MethodPost, path, map[string]any{"barcode": "8961000000024", "kind": "code128"}, http.StatusCreated, nil)
	var got struct {
		Items []struct {
			Barcode string `json:"barcode"`
			Uom     string `json:"uom"`
			Kind    string `json:"kind"`
		} `json:"items"`
	}
	owner.get(path, &got)
	if len(got.Items) != 2 || got.Items[0].Barcode != "8961000000017" || got.Items[1].Barcode != "8961000000024" || got.Items[1].Kind != "code128" {
		t.Fatalf("barcodes = %+v", got.Items)
	}
	// A price list shows each price with the item's code and name.
	var list struct {
		ID string `json:"id"`
	}
	owner.call(http.MethodPut, "/api/v1/inventory/price-lists", map[string]any{"code": "TRADE", "name": "Trade prices"}, http.StatusOK, &list)
	owner.call(http.MethodPut, "/api/v1/inventory/price-lists/"+list.ID+"/items", map[string]any{"item_id": it.ID, "min_qty": "10", "price": "90"}, http.StatusOK, nil)
	var prices struct {
		Items []struct {
			ItemCode string `json:"item_code"`
			ItemName string `json:"item_name"`
			Price    string `json:"price"`
		} `json:"items"`
	}
	owner.get("/api/v1/inventory/price-lists/"+list.ID+"/items", &prices)
	if len(prices.Items) != 1 || prices.Items[0].ItemCode != "SOAP" || prices.Items[0].ItemName != "Soap" || !sameNumbers(prices.Items[0].Price, "90") {
		t.Errorf("prices = %+v", prices.Items)
	}
	owner.call(http.MethodDelete, path+"/8961000000024", nil, http.StatusNoContent, nil)
	owner.get(path, &got)
	if len(got.Items) != 1 {
		t.Errorf("after remove = %+v", got.Items)
	}
}

// C5: an item with no vendor set is suggested from the vendor it was last bought from, at the price last paid.
func TestReorderSuggestionTakesLastVendor(t *testing.T) {
	a := newAPI(t)
	owner, p := a.signUpAs("retail")
	it := owner.item(map[string]any{"code": "SOAP", "name": "Soap", "unit": "pcs", "sale_price": "100", "reorder_level": "20"})
	var vendor struct {
		ID string `json:"id"`
	}
	owner.call(http.MethodPost, "/api/v1/core/parties", map[string]any{"name": "Soap Works", "is_vendor": true, "vendor": map[string]any{"credit_days": 0}}, http.StatusCreated, &vendor)
	owner.call(http.MethodPost, "/api/v1/purchase/quick-purchases", map[string]any{"vendor_id": vendor.ID, "warehouse_id": p.WarehouseID, "doc_date": day(1),
		"payment": map[string]any{"method": "cash"}, "lines": []map[string]any{{"item_id": it.ID, "entered_qty": "5", "unit_price": "60"}}}, http.StatusCreated, nil)
	var got struct {
		Items []struct {
			Code      string `json:"code"`
			VendorID  string `json:"vendor_id"`
			Vendor    string `json:"vendor_name"`
			LastPrice string `json:"last_price"`
			Suggested string `json:"suggested_qty"`
		} `json:"items"`
	}
	owner.get("/api/v1/inventory/reorder-suggestions", &got)
	if len(got.Items) != 1 || got.Items[0].VendorID != vendor.ID || got.Items[0].Vendor != "Soap Works" || !sameNumbers(got.Items[0].LastPrice, "60") || !sameNumbers(got.Items[0].Suggested, "35") {
		t.Fatalf("suggestions = %+v", got.Items)
	}
}

// Phase P (apparel): scanning the style at the till offers its sizes and colours; scanning a variant offers none.
func TestTillLookupOffersVariants(t *testing.T) {
	a := newAPI(t)
	owner, p := a.signUpAs("apparel")
	tee := owner.item(map[string]any{"code": "TEE", "name": "Cotton tee", "unit": "pcs", "sale_price": "1000"}).ID
	owner.post("/api/v1/inventory/items/"+tee+"/variants", map[string]any{"axes": []map[string]any{
		{"attribute": "size", "values": []string{"S", "M"}}, {"attribute": "colour", "values": []string{"Black"}}}}, nil)
	var term struct {
		ID string `json:"id"`
	}
	owner.post("/api/v1/pos/terminals", map[string]any{"code": "TILL-1", "name": "Front till", "warehouse_id": p.WarehouseID}, &term)
	var hit struct {
		Variants []struct {
			Code  string `json:"code"`
			Price string `json:"sale_price"`
		} `json:"variants"`
	}
	owner.get("/api/v1/pos/lookup?terminal_id="+term.ID+"&code=TEE", &hit)
	if len(hit.Variants) != 2 || !sameNumbers(hit.Variants[0].Price, "1000") {
		t.Fatalf("variants of the style = %+v", hit.Variants)
	}
	code := hit.Variants[0].Code
	hit.Variants = nil
	owner.get("/api/v1/pos/lookup?terminal_id="+term.ID+"&code="+code, &hit)
	if len(hit.Variants) != 0 {
		t.Errorf("a variant offers variants: %+v", hit.Variants)
	}
}
