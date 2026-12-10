package templates

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/testkit"
)

type apiClient struct {
	t     *testing.T
	h     http.Handler
	perms map[string]bool
}

func newAPI(t *testing.T, f *testkit.Fixture, perms map[string]bool) *apiClient {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := tenancy.WithIdentity(req.Context(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID, Permissions: perms})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	Mount(r, httpx.Deps{Pool: f.Pool})
	return &apiClient{t: t, h: r, perms: perms}
}

func (a *apiClient) do(method, path string, body any) *httptest.ResponseRecorder {
	a.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	a.h.ServeHTTP(w, req)
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	return v
}

func TestHTTPEndpoints(t *testing.T) {
	f := testkit.StandardCompany(t)
	api := newAPI(t, f, nil)

	// create, list, get, patch with a stale version, delete
	w := api.do("POST", "/print-templates", map[string]any{"doc_type": DocSalesInvoice, "name": "Inv", "html": "<p>{{doc_no}} {{customer.name}}</p>", "is_default": true})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	created := decode[PrintTemplate](t, w)
	if w := api.do("POST", "/print-templates", map[string]any{"doc_type": DocSalesInvoice, "name": "Bad", "html": "{{#if a}}"}); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "template_syntax") {
		t.Fatalf("bad create: %d %s", w.Code, w.Body)
	}
	page := decode[httpx.Page[TemplateSummary]](t, api.do("GET", "/print-templates?doc_type="+DocSalesInvoice, nil))
	if len(page.Items) != 1 || page.Items[0].ID != created.ID {
		t.Fatalf("list: %+v", page)
	}
	if w := api.do("GET", "/print-templates/"+created.ID.String(), nil); w.Code != http.StatusOK {
		t.Fatalf("get: %d", w.Code)
	}
	if w := api.do("PATCH", "/print-templates/"+created.ID.String(), map[string]any{"version": 1, "name": "Invoice"}); w.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", w.Code, w.Body)
	}
	if w := api.do("PATCH", "/print-templates/"+created.ID.String(), map[string]any{"version": 1, "name": "Stale"}); w.Code != http.StatusConflict {
		t.Fatalf("stale patch: %d %s", w.Code, w.Body)
	}
	if w := api.do("PATCH", "/print-templates/"+created.ID.String(), map[string]any{"name": "No version"}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("patch without version: %d", w.Code)
	}
	if w := api.do("GET", "/print-templates/"+created.ID.String()+"/versions", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"version":2`) {
		t.Fatalf("versions: %d %s", w.Code, w.Body)
	}

	// previews come back as locked-down HTML
	w = api.do("POST", "/print-templates/preview", map[string]any{"doc_type": DocPayslip, "html": "<b>{{employee.name}}</b>"})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<b>Sana Tariq</b>") ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("preview: %d %v", w.Code, w.Header())
	}
	if w := api.do("POST", "/print-templates/"+created.ID.String()+"/preview", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Rahim General Store") {
		t.Fatalf("preview saved: %d %s", w.Code, w.Body)
	}
	if w := api.do("GET", "/print-templates/builtin?doc_type="+DocPayslip, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "net_pay") {
		t.Fatalf("builtin: %d", w.Code)
	}
	if w := api.do("GET", "/print-data/"+DocStatement+"/schema?locale=ur", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"rows[].balance"`) || !strings.Contains(w.Body.String(), "کھاتہ") {
		t.Fatalf("schema: %d %s", w.Code, w.Body.String()[:200])
	}
	if w := api.do("GET", "/print-data/nope/schema", nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown schema: %d", w.Code)
	}
	if w := api.do("GET", "/print-data/doc-types", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), DocPickList) {
		t.Fatalf("doc types: %d", w.Code)
	}

	// printing by id goes through the registered loader
	invoiceID := uuid.New()
	if w := api.do("POST", "/print", map[string]any{"doc_type": DocCreditNote, "id": invoiceID}); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "not_printable_yet") {
		t.Fatalf("no loader: %d %s", w.Code, w.Body)
	}
	RegisterLoader(DocSalesInvoice, func(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
		doc := sampleDocument(DocSalesInvoice, "en")
		doc.DocNo = "INV-" + id.String()[:8]
		doc.Customer.Email = "rahim@example.com"
		return doc, nil
	})
	w = api.do("POST", "/print", map[string]any{"doc_type": DocSalesInvoice, "id": invoiceID, "reprint": true})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<p>INV-"+invoiceID.String()[:8]+" Rahim General Store</p>") {
		t.Fatalf("print html: %d %s", w.Code, w.Body)
	}
	w = api.do("POST", "/print", map[string]any{"doc_type": DocSalesInvoice, "id": invoiceID, "output": "pdf"})
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") { // no Gotenberg here: HTML fallback
		t.Fatalf("print pdf fallback: %d %v", w.Code, w.Header())
	}
	w = api.do("POST", "/print", map[string]any{"doc_type": DocSalesInvoice, "id": invoiceID, "output": "escpos", "paper": PaperThermal58, "open_drawer": true})
	if w.Code != http.StatusOK || !bytes.HasPrefix(w.Body.Bytes(), []byte{0x1B, 0x40}) || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("print escpos: %d % X", w.Code, w.Body.Bytes()[:4])
	}
	if w := api.do("POST", "/print", map[string]any{"doc_type": DocSalesInvoice, "id": invoiceID, "output": "fax"}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad output: %d", w.Code)
	}
	var prints int
	if err := f.Owner.QueryRow(context.Background(), `SELECT count(*) FROM audit.audit_log WHERE entity = $1 AND entity_id = $2 AND action = 'print'`, DocSalesInvoice, invoiceID).Scan(&prints); err != nil || prints != 3 {
		t.Fatalf("print audit rows: %d %v", prints, err)
	}

	// sharing
	w = api.do("POST", "/print/share", map[string]any{"doc_type": DocSalesInvoice, "id": invoiceID, "channel": "whatsapp"})
	share := decode[map[string]any](t, w)
	if w.Code != http.StatusOK || !strings.HasPrefix(share["url"].(string), "https://wa.me/923001234567?text=Tax+Invoice+INV-") {
		t.Fatalf("whatsapp: %d %v", w.Code, share)
	}
	w = api.do("POST", "/print/share", map[string]any{"doc_type": DocSalesInvoice, "id": invoiceID, "channel": "email"})
	mail := decode[struct {
		Email EmailPayload `json:"email"`
	}](t, w)
	if w.Code != http.StatusOK || mail.Email.To[0] != "rahim@example.com" || len(mail.Email.Attachments) != 1 || !bytes.Contains(mail.Email.Attachments[0].Content, []byte("<!DOCTYPE html>")) {
		t.Fatalf("email: %d %s", w.Code, w.Body.String()[:200])
	}

	// labels
	w = api.do("POST", "/labels/print", map[string]any{"items": []map[string]any{
		{"name": "Rice", "barcode": "5901234123457", "price": "1850", "copies": 2},
		{"name": "Oil", "barcode": "OIL-1L", "price": "560"},
	}})
	if w.Code != http.StatusOK || strings.Count(w.Body.String(), `<div class="label">`) != 3 || !strings.Contains(w.Body.String(), "PKR 1,850.00") {
		t.Fatalf("labels: %d %s", w.Code, w.Body)
	}
	if w := api.do("POST", "/labels/print", map[string]any{"items": []map[string]any{{"name": "x", "barcode": "Café"}}}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad barcode label: %d %s", w.Code, w.Body)
	}

	if w := api.do("DELETE", "/print-templates/"+created.ID.String()+"?version=2", nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
}

func TestHTTPPermissions(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	viewer := newAPI(t, f, map[string]bool{PermTemplateView: true})
	if w := viewer.do("POST", "/print-templates", map[string]any{"doc_type": DocSalesInvoice, "name": "x", "html": "x"}); w.Code != http.StatusForbidden {
		t.Fatalf("create without permission: %d", w.Code)
	}
	if w := viewer.do("GET", "/print-templates", nil); w.Code != http.StatusOK {
		t.Fatalf("list with view: %d", w.Code)
	}
	RegisterLoader(DocQuotation, func(context.Context, pgx.Tx, uuid.UUID) (any, error) { return sampleDocument(DocQuotation, "en"), nil })
	if w := viewer.do("POST", "/print", map[string]any{"doc_type": DocQuotation, "id": uuid.New()}); w.Code != http.StatusForbidden {
		t.Fatalf("print without permission: %d", w.Code)
	}
	cashier := newAPI(t, f, map[string]bool{"sales.quotation.print": true})
	if w := cashier.do("POST", "/print", map[string]any{"doc_type": DocQuotation, "id": uuid.New()}); w.Code != http.StatusOK {
		t.Fatalf("print with permission: %d %s", w.Code, w.Body)
	}
	if w := cashier.do("POST", "/labels/print", map[string]any{"items": []map[string]any{{"name": "x"}}}); w.Code != http.StatusForbidden {
		t.Fatalf("labels without permission: %d", w.Code)
	}
}
