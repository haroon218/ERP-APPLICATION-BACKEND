package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/cmd/api/server"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/storage"
	"github.com/erp/erp/internal/platform/testdb"
)

// M1 foundation gaps: attachments, industry templates on provisioning, the erp_owner role.

// multipartBody builds a multipart/form-data body. An empty fileName sends no file part.
func multipartBody(t *testing.T, note, fileName string, content []byte) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if note != "" {
		if err := mw.WriteField("note", note); err != nil {
			t.Fatal(err)
		}
	}
	if fileName != "" {
		fw, err := mw.CreateFormFile("file", fileName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String(), mw.FormDataContentType()
}

func (s session) upload(target, note, fileName string, content []byte) resp {
	s.a.t.Helper()
	body, ct := multipartBody(s.a.t, note, fileName, content)
	return s.do(http.MethodPost, target, body, "Content-Type", ct)
}

var samplePDF = []byte("%PDF-1.4\n1 0 obj\n<< /Type /Catalog >>\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n")

func TestAttachmentsUploadDownloadLinkDelete(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Files")
	s := a.ownerSession(tn)
	target := "/api/v1/attachments?entity=core.branch&entity_id=" + tn.BranchID.String()

	r := s.upload(target, "Lease agreement", "lease.pdf", samplePDF)
	want(t, r, http.StatusCreated)
	var att core.Attachment
	r.json(t, &att)
	sum := sha256.Sum256(samplePDF)
	if att.ContentType != "application/pdf" || att.SizeBytes != int64(len(samplePDF)) || att.SHA256 != hex.EncodeToString(sum[:]) ||
		att.FileName != "lease.pdf" || att.Note == nil || *att.Note != "Lease agreement" ||
		att.Entity != "core.branch" || att.EntityID != tn.BranchID || att.CreatedBy == nil || att.CreatedByName == nil {
		t.Fatalf("attachment: %s", r.body)
	}

	r = s.do(http.MethodGet, target, nil)
	want(t, r, http.StatusOK)
	var list page[core.Attachment]
	r.json(t, &list)
	if len(list.Items) != 1 || list.Items[0].ID != att.ID {
		t.Fatalf("list: %s", r.body)
	}

	// Download: the stored bytes, as a download that the browser must not render or sniff.
	r = s.do(http.MethodGet, "/api/v1/attachments/"+att.ID.String()+"/content", nil)
	want(t, r, http.StatusOK)
	if !bytes.Equal(r.body, samplePDF) || r.header.Get("Content-Type") != "application/pdf" ||
		!strings.HasPrefix(r.header.Get("Content-Disposition"), "attachment") ||
		!strings.Contains(r.header.Get("Content-Disposition"), "lease.pdf") ||
		r.header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(r.header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("download headers %v, %d bytes", r.header, len(r.body))
	}

	// Signed link: works without a bearer token; a changed token does not.
	r = s.do(http.MethodGet, "/api/v1/attachments/"+att.ID.String()+"/link", nil)
	want(t, r, http.StatusOK)
	var link core.AttachmentLink
	r.json(t, &link)
	if !strings.HasPrefix(link.URL, "/api/v1/files/") || time.Until(link.ExpiresAt) > core.AttachmentLinkTTL+time.Second {
		t.Fatalf("link: %s", r.body)
	}
	r = a.do(http.MethodGet, link.URL, nil, nil)
	want(t, r, http.StatusOK)
	if !bytes.Equal(r.body, samplePDF) {
		t.Fatal("signed link returned other bytes")
	}
	tampered := link.URL[:len(link.URL)-3] + "AAA"
	if tampered == link.URL {
		tampered = link.URL[:len(link.URL)-3] + "BBB"
	}
	wantCode(t, a.do(http.MethodGet, tampered, nil, nil), http.StatusNotFound, "not_found")

	// Refused uploads: HTML disguised as a PDF, unknown record kinds, records that do not exist,
	// no file, and a JSON body.
	html := []byte("<html><script>alert(1)</script></html>")
	wantCode(t, s.upload(target, "", "invoice.pdf", html), http.StatusUnsupportedMediaType, "unsupported_file_type")
	wantCode(t, s.upload("/api/v1/attachments?entity=nope.thing&entity_id="+uuid.NewString(), "", "a.pdf", samplePDF),
		http.StatusUnprocessableEntity, "unknown_entity")
	want(t, s.upload("/api/v1/attachments?entity=core.branch&entity_id="+uuid.NewString(), "", "a.pdf", samplePDF), http.StatusNotFound)
	wantCode(t, s.upload(target, "only a note", "", nil), http.StatusUnprocessableEntity, "invalid_input")
	wantCode(t, s.do(http.MethodPost, target, map[string]string{"file": "x"}), http.StatusUnsupportedMediaType, "multipart_required")
	wantCode(t, s.do(http.MethodGet, "/api/v1/attachments?entity=core.branch", nil), http.StatusUnprocessableEntity, "invalid_input")

	// A cashier can neither attach files to a branch nor delete attachments.
	_, cashierEmail := a.createUser(s, tn, "cashier")
	tok, lr := a.login(tn.Slug, cashierEmail, password)
	want(t, lr, http.StatusOK)
	cashier := session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}
	want(t, cashier.upload(target, "", "x.pdf", samplePDF), http.StatusForbidden)
	want(t, cashier.do(http.MethodDelete, "/api/v1/attachments/"+att.ID.String(), nil), http.StatusForbidden)

	// Another tenant cannot see it.
	other := a.ownerSession(a.provision("Other"))
	want(t, other.do(http.MethodGet, "/api/v1/attachments/"+att.ID.String(), nil), http.StatusNotFound)

	// Delete: gone from lists, downloads and links; the audit log keeps who removed it.
	want(t, s.do(http.MethodDelete, "/api/v1/attachments/"+att.ID.String(), nil), http.StatusNoContent)
	want(t, s.do(http.MethodGet, "/api/v1/attachments/"+att.ID.String()+"/content", nil), http.StatusNotFound)
	want(t, a.do(http.MethodGet, link.URL, nil, nil), http.StatusNotFound)
	r = s.do(http.MethodGet, target, nil)
	want(t, r, http.StatusOK)
	r.json(t, &list)
	if len(list.Items) != 0 {
		t.Fatalf("deleted attachment still listed: %s", r.body)
	}
	var actions []string
	rows, err := a.db.Owner.Query(context.Background(),
		`SELECT action FROM audit.audit_log WHERE entity = 'core.attachment' AND entity_id = $1 ORDER BY occurred_at`, att.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		actions = append(actions, s)
	}
	rows.Close()
	if strings.Join(actions, ",") != "create,delete" {
		t.Fatalf("audit actions %v", actions)
	}
}

func TestAttachmentUploadLimit(t *testing.T) {
	db := testdb.Get(t)
	c := cache.NewMemory(0)
	svc, err := auth.NewService(db.App, []byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, time.Hour, c)
	if err != nil {
		t.Fatal(err)
	}
	files := storage.NewMemory()
	h := server.New(server.Options{
		Deps:           httpx.Deps{Pool: db.App, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Cache: c, Bus: events.NewInProcess()},
		Auth:           svc,
		PlatformToken:  platformToken,
		LoginLimiter:   httpx.NewRateLimiter(1000, time.Minute),
		Files:          files,
		MaxUploadBytes: 1024,
	})
	a := &api{t: t, h: h, db: db, authSvc: svc}
	tn := a.provision("Limit")
	s := a.ownerSession(tn)
	target := "/api/v1/attachments?entity=core.warehouse&entity_id=" + tn.WarehouseID.String()

	big := []byte(strings.Repeat("code,name\n", 103)) // 1030 bytes
	wantCode(t, s.upload(target, "", "items.csv", big), http.StatusRequestEntityTooLarge, "file_too_large")
	if files.Len() != 0 {
		t.Fatalf("an oversized upload left %d file(s) in storage", files.Len())
	}
	want(t, s.upload(target, "", "items.csv", big[:1024]), http.StatusCreated)
	if files.Len() != 1 {
		t.Fatalf("storage holds %d files, want 1", files.Len())
	}
}

func TestProvisioningLoadsIndustryTemplate(t *testing.T) {
	a := newAPI(t)
	ctx := context.Background()

	r := a.do(http.MethodGet, "/api/v1/platform/industry-templates", nil, map[string]string{"X-Platform-Token": platformToken})
	want(t, r, http.StatusOK)
	var tpls struct {
		Items []core.IndustryTemplate `json:"items"`
	}
	r.json(t, &tpls)
	if len(tpls.Items) != 12 || tpls.Items[0].Code != "retail" {
		t.Fatalf("templates: %s", r.body)
	}

	provision := func(template string) resp {
		slug := "tpl-" + uuid.NewString()[:8]
		return a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{
			"tenant_name": "Template Co", "slug": slug, "owner_name": "Owner", "owner_email": "owner@" + slug + ".test",
			"owner_password": password, "industry_template": template,
		}, map[string]string{"X-Platform-Token": platformToken})
	}
	wantCode(t, provision("spaceship"), http.StatusUnprocessableEntity, "unknown_industry_template")

	r = provision("Pharmacy") // codes are case-insensitive
	want(t, r, http.StatusCreated)
	var res core.ProvisionResult
	r.json(t, &res)

	var settingsRaw []byte
	var tplCode *string
	if err := a.db.Owner.QueryRow(ctx, `SELECT settings, industry_template FROM core.companies WHERE id = $1`, res.CompanyID).
		Scan(&settingsRaw, &tplCode); err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Modules      map[string]bool `json:"modules"`
		Valuation    string          `json:"valuation_method"`
		ItemDefaults struct {
			Features  []string `json:"features"`
			Mandatory []string `json:"mandatory"`
		} `json:"item_defaults"`
	}
	if err := json.Unmarshal(settingsRaw, &settings); err != nil {
		t.Fatal(err)
	}
	if tplCode == nil || *tplCode != "pharmacy" || settings.Valuation != "fefo" ||
		!settings.Modules["pos"] || !settings.Modules["quick_flows"] || settings.Modules["wms"] || len(settings.Modules) != len(core.ModuleKeys) ||
		strings.Join(settings.ItemDefaults.Mandatory, ",") != "lot,expiry" {
		t.Fatalf("company settings after the pharmacy template: %s (template %v)", settingsRaw, tplCode)
	}

	counts := []struct {
		what  string
		query string
		args  []any
		want  int
	}{
		{"pharmacy units and default units", `SELECT count(*) FROM inventory.uoms WHERE tenant_id = $1 AND code IN ('strip', 'tablet', 'pcs')`, []any{res.TenantID}, 3},
		{"pharmacy and default categories", `SELECT count(*) FROM inventory.item_categories WHERE company_id = $1 AND code IN ('TABLETS', 'SYRUPS', 'GENERAL')`, []any{res.CompanyID}, 3},
		{"pharmacy and default reasons", `SELECT count(*) FROM inventory.reason_codes WHERE company_id = $1 AND code IN ('NEAR-EXPIRY', 'RECALL', 'DAMAGED')`, []any{res.CompanyID}, 3},
		{"pharmacy account", `SELECT count(*) FROM acct.accounts WHERE company_id = $1 AND code = '6370' AND name = 'Drug Licence and Regulatory Fees'`, []any{res.CompanyID}, 1},
		{"template audit entry", `SELECT count(*) FROM audit.audit_log WHERE entity = 'core.company' AND entity_id = $1 AND action = 'update' AND after->>'industry_template' = 'pharmacy'`, []any{res.CompanyID}, 1},
	}
	for _, c := range counts {
		var n int
		if err := a.db.Owner.QueryRow(ctx, c.query, c.args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		if n != c.want {
			t.Errorf("%s: %d, want %d", c.what, n, c.want)
		}
	}

	// A second company of the same tenant with another template: restaurant renames the cost of
	// sales account and switches restaurant mode on. Tenant users can list the templates too.
	tn := tenant{ProvisionResult: res, email: ""}
	var email string
	if err := a.db.Owner.QueryRow(ctx, `SELECT email FROM core.users WHERE id = $1`, res.OwnerUserID).Scan(&email); err != nil {
		t.Fatal(err)
	}
	tn.email = email
	s := a.ownerSession(tn)
	r = s.do(http.MethodGet, "/api/v1/industry-templates", nil)
	want(t, r, http.StatusOK)
	r = s.do(http.MethodPost, "/api/v1/companies", map[string]any{"code": "CAFE", "name": "Cafe", "industry_template": "restaurant"})
	want(t, r, http.StatusCreated)
	var cafe core.Company
	r.json(t, &cafe)
	if cafe.IndustryTemplate == nil || *cafe.IndustryTemplate != "restaurant" || !bytes.Contains(cafe.Settings, []byte(`"restaurant": true`)) &&
		!bytes.Contains(cafe.Settings, []byte(`"restaurant":true`)) {
		t.Fatalf("cafe company: %s", r.body)
	}
	var cogsName string
	if err := a.db.Owner.QueryRow(ctx, `
		SELECT a.name FROM acct.account_roles r JOIN acct.accounts a ON a.id = r.account_id
		WHERE r.company_id = $1 AND r.role = 'cogs' AND r.category_id IS NULL`, cafe.ID).Scan(&cogsName); err != nil {
		t.Fatal(err)
	}
	if cogsName != "Food and Beverage Cost" {
		t.Fatalf("cogs account of the cafe: %q", cogsName)
	}
	// The first company keeps its own settings.
	var stillPharmacy bool
	if err := a.db.Owner.QueryRow(ctx, `SELECT settings->>'valuation_method' = 'fefo' FROM core.companies WHERE id = $1`, res.CompanyID).
		Scan(&stillPharmacy); err != nil || !stillPharmacy {
		t.Fatalf("pharmacy company settings changed: %v", err)
	}
}

// Migrations run as erp_owner, which owns every object; erp_app owns nothing (docs/04, docs/03 §3).
func TestDatabaseObjectsBelongToOwnerRole(t *testing.T) {
	db := testdb.Get(t)
	ctx := context.Background()

	var super, bypass, login bool
	if err := db.Owner.QueryRow(ctx, `SELECT rolsuper, rolbypassrls, rolcanlogin FROM pg_roles WHERE rolname = 'erp_owner'`).
		Scan(&super, &bypass, &login); err != nil {
		t.Fatalf("erp_owner role: %v", err)
	}
	if super || !bypass || login {
		t.Fatalf("erp_owner: superuser=%v bypassrls=%v login=%v; want false, true, false", super, bypass, login)
	}

	rows, err := db.Owner.Query(ctx, `
		SELECT n.nspname || '.' || c.relname || ' (' || pg_get_userbyid(c.relowner) || ')'
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname NOT IN ('public', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
		  AND c.relkind IN ('r', 'p', 'v', 'm', 'S') AND pg_get_userbyid(c.relowner) <> 'erp_owner'
		UNION ALL
		SELECT n.nspname || '.' || p.proname || ' (' || pg_get_userbyid(p.proowner) || ')'
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname NOT IN ('public', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
		  AND pg_get_userbyid(p.proowner) <> 'erp_owner'
		UNION ALL
		SELECT nspname || ' (' || pg_get_userbyid(nspowner) || ')' FROM pg_namespace
		WHERE nspname NOT IN ('public', 'information_schema') AND nspname NOT LIKE 'pg\_%'
		  AND pg_get_userbyid(nspowner) <> 'erp_owner'
		ORDER BY 1 LIMIT 20`)
	if err != nil {
		t.Fatal(err)
	}
	var wrong []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		wrong = append(wrong, s)
	}
	rows.Close()
	if len(wrong) > 0 {
		t.Fatalf("objects not owned by erp_owner:\n  %s", strings.Join(wrong, "\n  "))
	}

	var appOwns int
	if err := db.Owner.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relowner = 'erp_app'::regrole`).Scan(&appOwns); err != nil {
		t.Fatal(err)
	}
	if appOwns != 0 {
		t.Fatalf("erp_app owns %d relations", appOwns)
	}
}
