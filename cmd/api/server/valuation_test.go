package server_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

// TestCompanyValuation: the owner picks FIFO before the first purchase and a sale is then costed from
// the oldest layer (Scenario 3b: 100 @ 50, 100 @ 60, sell 50 → cost 2,500, profit 1,500). Once stock is
// held the setting is locked (ADR-0034), and only wavg, fifo and fefo are accepted.
func TestCompanyValuation(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Valuation")
	s := a.ownerSession(tn)

	type company struct {
		Code                 string          `json:"code"`
		Name                 string          `json:"name"`
		LegalName            *string         `json:"legal_name"`
		BaseCurrency         string          `json:"base_currency"`
		TaxID                *string         `json:"tax_id"`
		Country              *string         `json:"country"`
		Timezone             string          `json:"timezone"`
		FiscalYearStartMonth int             `json:"fiscal_year_start_month"`
		Settings             json.RawMessage `json:"settings"`
		Version              int             `json:"version"`
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	setValuation := func(method string) resp {
		t.Helper()
		r := s.do(http.MethodGet, "/api/v1/companies/"+tn.CompanyID.String(), nil)
		want(t, r, http.StatusOK)
		var c company
		r.json(t, &c)
		settings := map[string]any{}
		if len(c.Settings) > 0 {
			if err := json.Unmarshal(c.Settings, &settings); err != nil {
				t.Fatal(err)
			}
		}
		settings["valuation_method"] = method
		return s.do(http.MethodPut, "/api/v1/companies/"+tn.CompanyID.String(), map[string]any{
			"code": c.Code, "name": c.Name, "legal_name": str(c.LegalName), "base_currency": c.BaseCurrency, "tax_id": str(c.TaxID),
			"country": str(c.Country), "timezone": c.Timezone, "fiscal_year_start_month": c.FiscalYearStartMonth,
			"settings": settings, "version": c.Version,
		})
	}

	if p := setValuation("lifo").problem(t); p.Code != "bad_valuation" {
		t.Errorf("lifo: %s, want bad_valuation", p.Code)
	}
	want(t, setValuation("fifo"), http.StatusOK)

	var item, vendor struct {
		ID string `json:"id"`
	}
	r := s.do(http.MethodPost, "/api/v1/inventory/items", map[string]any{"name": "Notebook", "unit": "pcs", "cost_price": "50", "sale_price": "80"})
	want(t, r, http.StatusCreated)
	r.json(t, &item)
	r = s.do(http.MethodPost, "/api/v1/core/parties", map[string]any{"name": "Vendor X", "is_vendor": true})
	want(t, r, http.StatusCreated)
	r.json(t, &vendor)
	for _, price := range []string{"50", "60"} {
		want(t, s.do(http.MethodPost, "/api/v1/purchase/quick-purchases", map[string]any{
			"vendor_id": vendor.ID, "warehouse_id": tn.WarehouseID,
			"lines": []map[string]any{{"item_id": item.ID, "entered_qty": "100", "unit_price": price}},
		}), http.StatusCreated)
	}
	r = s.do(http.MethodPost, "/api/v1/sales/quick-sales", map[string]any{
		"warehouse_id": tn.WarehouseID,
		"lines":        []map[string]any{{"item_id": item.ID, "qty": "50", "unit_price": "80"}},
		"payments":     []map[string]any{{"method": "cash", "amount": "4000"}},
	})
	want(t, r, http.StatusCreated)
	var sale struct {
		Cost   string `json:"cost_total"`
		Profit string `json:"profit"`
	}
	r.json(t, &sale)
	if sale.Cost != "2500" || sale.Profit != "1500" {
		t.Errorf("FIFO sale: cost %s profit %s, want 2500 and 1500", sale.Cost, sale.Profit)
	}

	r = setValuation("wavg")
	if p := r.problem(t); r.status != http.StatusConflict || p.Code != "has_stock" {
		t.Errorf("change with stock: %d %s, want 409 has_stock", r.status, p.Code)
	}
	// Saving the company without touching the valuation still works.
	want(t, setValuation("fifo"), http.StatusOK)
}
