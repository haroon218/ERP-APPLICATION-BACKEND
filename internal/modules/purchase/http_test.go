package purchase_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func call(t *testing.T, f *testkit.Fixture, ctx context.Context, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	svc(f).Routes().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestHTTP_QuickPurchasePreviewPermissionsAudit(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor X")
	item := f.Item(inventory.ItemInput{Name: "Shampoo 200ml", Uom: "pcs"})
	body := `{"vendor_id":"` + v.String() + `","doc_date":"2027-01-02","payment":{"method":"cash"},
		"lines":[{"item_id":"` + item.ID.String() + `","entered_qty":"100","unit_price":"250"}]}`

	// Preview: the numbers come back, nothing is saved.
	rec, out := call(t, f, f.Ctx, http.MethodPost, "/quick-purchases/preview", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	if out["total"] != "25000" {
		t.Errorf("preview total = %v", out["total"])
	}
	f.AssertInvariants()
	testkit.Eq(t, "stock after preview", f.StockQty(item.ID), "0")
	testkit.Eq(t, "cash after preview", f.AccountBalance("1100"), "100000")

	// Without the permission: 403 and nothing posted.
	limited := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{"purchase.bill.view": true}})
	rec, _ = call(t, f, limited, http.MethodPost, "/quick-purchases", body)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("without permission: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = call(t, f, limited, http.MethodGet, "/payables", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("payables with view permission: %d %s", rec.Code, rec.Body.String())
	}

	// Posted for real.
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/quick-purchases", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
	testkit.Eq(t, "stock", f.StockQty(item.ID), "100")
	testkit.Eq(t, "cash", f.AccountBalance("1100"), "75000")
	billID, _ := out["id"].(string)

	// Audit row and outbox event committed with the bill.
	var audits, events int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit.audit_log WHERE entity = 'purchase.vendor_bill' AND entity_id = $1 AND action = 'post'`, billID).Scan(&audits); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM core.outbox WHERE event_type = 'purchase.bill.posted' AND aggregate_id = $1`, billID).Scan(&events)
	})
	if audits != 1 || events != 1 {
		t.Errorf("audit rows = %d, outbox events = %d, want 1 and 1", audits, events)
	}

	rec, out = call(t, f, f.Ctx, http.MethodGet, "/vendor-bills/"+billID, "")
	if rec.Code != http.StatusOK || out["status"] != "posted" {
		t.Fatalf("get bill: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = call(t, f, f.Ctx, http.MethodPost, "/vendor-bills/"+billID+"/cancel", `{"reason":""}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("cancel without reason: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/vendor-bills/"+billID+"/cancel", `{"reason":"entered twice"}`)
	if rec.Code != http.StatusOK || out["status"] != "cancelled" {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
	testkit.Eq(t, "stock after cancel", f.StockQty(item.ID), "0")
	// The cash paid is now a credit the vendor holds for us.
	testkit.Eq(t, "vendor holds our money", f.PartyBalance(v, "ap"), "25000")

	// Bad input is a problem response, not a 500.
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/quick-purchases", `{"vendor_id":"`+v.String()+`","lines":[],"bogus":1}`)
	if rec.Code != http.StatusUnprocessableEntity || out["code"] != "unknown_field" {
		t.Fatalf("unknown field: %d %s", rec.Code, rec.Body.String())
	}
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/quick-purchases", `{"vendor_id":"`+v.String()+`","lines":[]}`)
	if rec.Code != http.StatusUnprocessableEntity || out["code"] != "lines_required" {
		t.Fatalf("no lines: %d %s", rec.Code, rec.Body.String())
	}
}

func TestHTTP_OrderFlow(t *testing.T) {
	f := testkit.StandardCompany(t)
	v := f.Vendor("Vendor")
	item := f.Item(inventory.ItemInput{Name: "Bolt", Uom: "pcs"})
	rec, out := call(t, f, f.Ctx, http.MethodPost, "/orders", `{"vendor_id":"`+v.String()+`","doc_date":"2027-01-01",
		"lines":[{"item_id":"`+item.ID.String()+`","entered_qty":"10","unit_price":"5"}]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create order: %d %s", rec.Code, rec.Body.String())
	}
	id := out["id"].(string)
	if rec, out = call(t, f, f.Ctx, http.MethodPost, "/orders/"+id+"/approve", ""); rec.Code != http.StatusOK || out["status"] != "approved" {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	// Approving needs purchase.order.approve.
	clerk := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{"purchase.order.view": true, "purchase.order.edit": true}})
	if rec, _ = call(t, f, clerk, http.MethodPost, "/orders/"+id+"/approve", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("clerk approve: %d", rec.Code)
	}
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/orders/"+id+"/receive", `{"doc_date":"2027-01-02"}`)
	if rec.Code != http.StatusCreated || out["total_value"] != "50" {
		t.Fatalf("receive: %d %s", rec.Code, rec.Body.String())
	}
	grnID := out["id"].(string)
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/grns/"+grnID+"/bill", "")
	if rec.Code != http.StatusCreated || out["total"] != "50" {
		t.Fatalf("bill: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
	testkit.Eq(t, "AP", f.AccountBalance("2100"), "-50")
	testkit.Eq(t, "GRNI", f.AccountBalance("2110"), "0")
	rec, out = call(t, f, f.Ctx, http.MethodPost, "/vendor-payments", `{"vendor_id":"`+v.String()+`","method":"cash","amount":"50","doc_date":"2027-01-03"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("pay: %d %s", rec.Code, rec.Body.String())
	}
	f.AssertInvariants()
	testkit.Eq(t, "AP after payment", f.AccountBalance("2100"), "0")
	_ = dec.Zero
}
