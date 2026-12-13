package server_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/core"
)

// TestPharmacyItemDefaults: the pharmacy template makes lot and expiry mandatory and presets more
// units (docs/22 §4). A simple new item gets them without extra questions, they cannot be switched off,
// a purchase needs the expiry date, and a sale takes the batch by itself. A company without a
// template keeps plain items.
func TestPharmacyItemDefaults(t *testing.T) {
	a := newAPI(t)
	slug := "pharm-" + uuid.NewString()[:8]
	email := "owner@" + slug + ".test"
	r := a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{
		"tenant_name": "Shifa Pharmacy", "slug": slug, "owner_name": "Owner", "owner_email": email,
		"owner_password": password, "industry_template": "pharmacy",
	}, map[string]string{"X-Platform-Token": platformToken})
	want(t, r, http.StatusCreated)
	var res core.ProvisionResult
	r.json(t, &res)
	s := a.ownerSession(tenant{ProvisionResult: res, email: email})

	type detail struct {
		ID        string          `json:"id"`
		Tracking  string          `json:"tracking"`
		HasExpiry bool            `json:"has_expiry"`
		Features  map[string]bool `json:"features"`
	}
	newItem := func(s session, name, typ string) detail {
		t.Helper()
		r := s.do(http.MethodPost, "/api/v1/inventory/items", map[string]any{
			"name": name, "unit": "pcs", "cost_price": "50", "sale_price": "80", "item_type": typ,
		})
		want(t, r, http.StatusCreated)
		var it detail
		r.json(t, &it)
		r = s.do(http.MethodGet, "/api/v1/inventory/items/"+it.ID, nil)
		want(t, r, http.StatusOK)
		r.json(t, &it)
		return it
	}

	med := newItem(s, "Panadol 500mg", "")
	if med.Tracking != "lot" || !med.HasExpiry || !med.Features["lot"] || !med.Features["expiry"] || !med.Features["multi_unit"] {
		t.Fatalf("pharmacy item: tracking %q, expiry %v, features %v; want lot + expiry + more units", med.Tracking, med.HasExpiry, med.Features)
	}
	if svc := newItem(s, "Blood pressure check", "service"); svc.Tracking != "none" || svc.HasExpiry {
		t.Errorf("a service got stock features: tracking %q, expiry %v", svc.Tracking, svc.HasExpiry)
	}
	for _, f := range []string{"lot", "expiry"} {
		r := s.do(http.MethodPut, "/api/v1/inventory/items/"+med.ID+"/features/"+f, map[string]any{"on": false})
		if p := r.problem(t); r.status != http.StatusConflict || p.Code != "feature_mandatory" {
			t.Errorf("switch %s off: %d %s, want 409 feature_mandatory", f, r.status, p.Code)
		}
	}
	// More units is only a preset: it can go.
	want(t, s.do(http.MethodPut, "/api/v1/inventory/items/"+med.ID+"/features/multi_unit", map[string]any{"on": false}), http.StatusOK)

	// Buying needs the expiry date; the batch number is made when none is typed.
	var vendor struct {
		ID string `json:"id"`
	}
	r = s.do(http.MethodPost, "/api/v1/core/parties", map[string]any{"name": "Medi Distributors", "is_vendor": true})
	want(t, r, http.StatusCreated)
	r.json(t, &vendor)
	buy := func(line map[string]any) resp {
		return s.do(http.MethodPost, "/api/v1/purchase/quick-purchases", map[string]any{
			"vendor_id": vendor.ID, "warehouse_id": res.WarehouseID, "lines": []map[string]any{line},
		})
	}
	line := map[string]any{"item_id": med.ID, "entered_qty": "10", "unit_price": "50"}
	r = buy(line)
	if p := r.problem(t); r.status != http.StatusUnprocessableEntity || p.Code != "expiry_required" {
		t.Fatalf("purchase without expiry: %d %s, want 422 expiry_required", r.status, p.Code)
	}
	expiry := time.Now().AddDate(1, 0, 0).Format("2006-01-02")
	line["expiry_date"] = expiry
	line["lot_no"] = "B-2401"
	want(t, buy(line), http.StatusCreated)

	// Selling takes the batch first-expiring-first without asking.
	r = s.do(http.MethodPost, "/api/v1/sales/quick-sales", map[string]any{
		"warehouse_id": res.WarehouseID,
		"lines":        []map[string]any{{"item_id": med.ID, "qty": "4", "unit_price": "80"}},
		"payments":     []map[string]any{{"method": "cash", "amount": "320"}},
	})
	want(t, r, http.StatusCreated)
	var left string
	if err := a.db.Owner.QueryRow(t.Context(), `
		SELECT b.qty::text FROM inventory.stock_balances b JOIN inventory.lots l ON l.id = b.lot_id
		WHERE b.item_id = $1 AND l.lot_no = 'B-2401'`, med.ID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(left, "6") {
		t.Errorf("batch B-2401 holds %s after selling 4 of 10", left)
	}

	// No template: a plain item.
	plain := a.provision("Plain")
	if it := newItem(a.ownerSession(plain), "Soap", ""); it.Tracking != "none" || it.HasExpiry || len(it.Features) != 0 {
		t.Errorf("item without a template: tracking %q, expiry %v, features %v", it.Tracking, it.HasExpiry, it.Features)
	}
}
