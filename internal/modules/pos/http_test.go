package pos_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

type client struct {
	t   *testing.T
	h   http.Handler
	ctx context.Context
}

func (c client) do(method, path string, body any, wantStatus int, out any) map[string]any {
	c.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else if err := json.NewEncoder(&buf).Encode(body); err != nil {
			c.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf).WithContext(c.ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		c.t.Fatalf("%s %s: status %d, want %d: %s", method, path, rec.Code, wantStatus, rec.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			c.t.Fatalf("%s %s: decode: %v: %s", method, path, err, rec.Body.String())
		}
	}
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return m
}

func TestHTTPSmoke(t *testing.T) {
	f := testkit.StandardCompany(t)
	it := f.Item(inventory.ItemInput{Code: "TEA", Name: "Tea 100g", Barcode: "4000000000017", SalePrice: dec.S("150")})
	f.Stock(it.ID, uuid.Nil, dec.S("20"), dec.Zero, dec.S("2000"))
	h := pos.New(f.Pool).Routes()
	owner := client{t: t, h: h, ctx: context.WithoutCancel(f.Ctx)}

	var term pos.Terminal
	owner.do("POST", "/terminals", map[string]any{"code": "R1", "name": "Front till", "warehouse_id": f.WarehouseID,
		"printer": map[string]any{"width_mm": 80}}, http.StatusCreated, &term)
	owner.do("POST", "/terminals", map[string]any{"code": "R1", "name": "Again", "warehouse_id": f.WarehouseID}, http.StatusConflict, nil)
	var list struct{ Items []pos.Terminal }
	owner.do("GET", "/terminals", nil, http.StatusOK, &list)
	if len(list.Items) != 1 {
		t.Fatalf("terminals %d", len(list.Items))
	}

	var look pos.LookupResult
	owner.do("GET", "/lookup?terminal_id="+term.ID.String()+"&code=4000000000017", nil, http.StatusOK, &look)
	eq(t, "lookup price", look.Price, "150")
	eq(t, "lookup stock", look.Stock, "20")

	var shift pos.Shift
	owner.do("POST", "/shifts", map[string]any{"terminal_id": term.ID, "opening_float": "500", "business_date": "2027-01-02"}, http.StatusCreated, &shift)
	owner.do("POST", "/shifts", map[string]any{"terminal_id": term.ID}, http.StatusConflict, nil)

	var sale pos.SaleResult
	owner.do("POST", "/sales", map[string]any{"shift_id": shift.ID,
		"lines":   []map[string]any{{"item_id": it.ID, "qty": "2"}},
		"tenders": []map[string]any{{"method": "card", "amount": "100"}, {"method": "cash", "amount": "500"}}}, http.StatusCreated, &sale)
	eq(t, "total", sale.Total, "300")
	eq(t, "change", sale.ChangeDue, "300")
	f.AssertInvariants()

	// Unknown fields are refused.
	owner.do("POST", "/sales", map[string]any{"shift_id": shift.ID, "tip": "5"}, http.StatusUnprocessableEntity, nil)

	owner.do("POST", "/shifts/"+shift.ID.String()+"/cash-movements", map[string]any{"kind": "drop", "amount": "400", "reason": "To safe"}, http.StatusCreated, nil)

	var held pos.HeldCart
	owner.do("POST", "/held-carts", map[string]any{"terminal_id": term.ID, "label": "Table 4", "cart": map[string]any{"lines": []any{}}}, http.StatusCreated, &held)
	var heldList struct{ Items []pos.HeldCart }
	owner.do("GET", "/held-carts?terminal_id="+term.ID.String(), nil, http.StatusOK, &heldList)
	if len(heldList.Items) != 1 {
		t.Fatalf("held %d", len(heldList.Items))
	}
	owner.do("POST", "/held-carts/"+held.ID.String()+"/resume", nil, http.StatusOK, nil)
	owner.do("DELETE", "/held-carts/"+held.ID.String(), nil, http.StatusConflict, nil)

	var x pos.Report
	owner.do("GET", "/shifts/"+shift.ID.String()+"/x-report", nil, http.StatusOK, &x)
	if x.Receipts != 1 {
		t.Errorf("x receipts %d", x.Receipts)
	}
	eq(t, "x expected cash", x.ExpectedCash, "300") // 500 + 200 cash kept − 400 dropped
	owner.do("GET", "/shifts/"+shift.ID.String()+"/z-report", nil, http.StatusConflict, nil)

	var sync pos.SyncResult
	owner.do("POST", "/sync", map[string]any{"shift_id": shift.ID, "sales": []map[string]any{{
		"client_uuid": uuid.Must(uuid.NewV7()), "lines": []map[string]any{{"item_id": it.ID, "qty": "1"}},
		"tenders": []map[string]any{{"method": "cash"}}}}}, http.StatusOK, &sync)
	if sync.Accepted != 1 {
		t.Errorf("sync %+v", sync.Results)
	}

	var closed pos.CloseResult
	owner.do("POST", "/shifts/"+shift.ID.String()+"/close", map[string]any{"denominations": []map[string]any{{"value": "50", "count": 9}}}, http.StatusOK, &closed)
	eq(t, "variance", *closed.Shift.Variance, "0") // 300 + 150 from the synced receipt
	owner.do("GET", "/shifts/"+shift.ID.String()+"/z-report", nil, http.StatusOK, nil)
	f.AssertInvariants()

	// A cashier without pos permissions is refused; one with sale.create cannot see cost.
	nobody := client{t: t, h: h, ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID,
		UserID: f.UserID, Permissions: map[string]bool{}})}
	nobody.do("POST", "/terminals", map[string]any{"code": "R2", "name": "x", "warehouse_id": f.WarehouseID}, http.StatusForbidden, nil)
	nobody.do("POST", "/sales", map[string]any{"shift_id": shift.ID}, http.StatusForbidden, nil)
	nobody.do("GET", "/shifts/"+shift.ID.String()+"/x-report", nil, http.StatusForbidden, nil)
	nobody.do("GET", "/terminals", nil, http.StatusForbidden, nil)

	cashier := client{t: t, h: h, ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID,
		UserID: f.UserID, Permissions: map[string]bool{pos.PermSaleCreate: true, pos.PermShiftOpen: true}})}
	var shift2 pos.Shift
	cashier.do("POST", "/shifts", map[string]any{"terminal_id": term.ID, "business_date": "2027-01-03"}, http.StatusCreated, &shift2)
	var sale2 pos.SaleResult
	cashier.do("POST", "/sales", map[string]any{"shift_id": shift2.ID, "lines": []map[string]any{{"item_id": it.ID, "qty": "1"}},
		"tenders": []map[string]any{{"method": "cash", "amount": "200"}}}, http.StatusCreated, &sale2)
	eq(t, "cashier change", sale2.ChangeDue, "50")
	eq(t, "cost hidden", sale2.CostTotal, "0")
	cashier.do("POST", "/shifts/"+shift2.ID.String()+"/close", map[string]any{"denominations": []map[string]any{{"value": "200", "count": 1}}}, http.StatusForbidden, nil)

	noCompany := client{t: t, h: h, ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, UserID: f.UserID})}
	noCompany.do("GET", "/terminals", nil, http.StatusUnprocessableEntity, nil)
}
