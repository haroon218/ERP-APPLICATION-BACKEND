package templates

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

func ptr[T any](v T) *T { return &v }

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if apperr.Code(err) != code {
		t.Fatalf("want error %s, got %v", code, err)
	}
}

func renderWith(t *testing.T, f *testkit.Fixture, docType, paper string, data map[string]any) string {
	t.Helper()
	var out string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = Render(ctx, tx, docType, paper, data)
		return err
	})
	return out
}

func TestDefaultTemplateResolution(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	svc := &Service{Pool: f.Pool}
	data, _ := SampleData(DocSalesInvoice, "en")

	// nothing stored: the built-in template
	if out := renderWith(t, f, DocSalesInvoice, PaperA4, data); !strings.Contains(out, `class="doc-title"`) {
		t.Fatal("built-in template was not used")
	}
	company, err := svc.Create(f.Ctx, TemplateInput{DocType: DocSalesInvoice, Name: "Company invoice", Paper: PaperA4, HTML: "<p>COMPANY {{doc_no}}</p>", IsDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	if out := renderWith(t, f, DocSalesInvoice, PaperA4, data); !strings.Contains(out, "<p>COMPANY INV-2027-000123</p>") {
		t.Fatal("company default was not used")
	}
	_, err = svc.Create(f.Ctx, TemplateInput{BranchID: &f.BranchID, DocType: DocSalesInvoice, Name: "Branch invoice", Paper: PaperA4, HTML: "<p>BRANCH {{doc_no}}</p>", IsDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	withBranch := ToMap(data)
	withBranch["branch"] = map[string]any{"id": f.BranchID.String(), "name": "Head Office"}
	if out := renderWith(t, f, DocSalesInvoice, PaperA4, withBranch); !strings.Contains(out, "<p>BRANCH INV-2027-000123</p>") {
		t.Fatal("branch default was not used")
	}
	other := ToMap(data)
	other["branch"] = map[string]any{"id": uuid.NewString()}
	if out := renderWith(t, f, DocSalesInvoice, PaperA4, other); !strings.Contains(out, "<p>COMPANY") {
		t.Fatal("another branch should fall back to the company default")
	}
	// another paper has no stored default: built-in
	if out := renderWith(t, f, DocSalesInvoice, PaperThermal80, data); !strings.Contains(out, `class="receipt"`) {
		t.Fatal("thermal paper should use the built-in receipt")
	}
	// a non-default template is used only when asked for by id
	alt, err := svc.Create(f.Ctx, TemplateInput{DocType: DocSalesInvoice, Name: "Alt", Paper: PaperA4, HTML: "<p>ALT</p>"})
	if err != nil {
		t.Fatal(err)
	}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		r, err := RenderDoc(ctx, tx, RenderRequest{DocType: DocSalesInvoice, TemplateID: alt.ID, Data: data})
		if err != nil {
			return err
		}
		if !strings.Contains(r.HTML, "<p>ALT</p>") || r.Source != "company" || r.TemplateID != alt.ID {
			t.Errorf("template by id: %+v", r.Source)
		}
		_, err = RenderDoc(ctx, tx, RenderRequest{DocType: DocPayment, TemplateID: alt.ID, Data: data})
		wantCode(t, err, "wrong_template")
		return nil
	})
	// a second company default takes the flag from the first
	second, err := svc.Create(f.Ctx, TemplateInput{DocType: DocSalesInvoice, Name: "Company invoice 2", Paper: PaperA4, HTML: "<p>SECOND</p>", IsDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := svc.Get(f.Ctx, company.ID)
	if first.IsDefault || first.Version != 2 || !second.IsDefault {
		t.Fatalf("default flag: first %v v%d, second %v", first.IsDefault, first.Version, second.IsDefault)
	}
	if out := renderWith(t, f, DocSalesInvoice, PaperA4, data); !strings.Contains(out, "<p>SECOND</p>") {
		t.Fatal("new company default was not used")
	}

	// row-level security: another tenant sees nothing
	g := testkit.NewCompany(t, testkit.Options{})
	_, err = (&Service{Pool: g.Pool}).Get(g.Ctx, company.ID)
	wantCode(t, err, "not_found")
	if out := renderWith(t, g, DocSalesInvoice, PaperA4, data); !strings.Contains(out, `class="doc-title"`) {
		t.Fatal("another tenant must get the built-in template")
	}
}

func TestValidateOnSave(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	svc := &Service{Pool: f.Pool}
	_, err := svc.Create(f.Ctx, TemplateInput{DocType: DocSalesInvoice, Name: "Broken", HTML: "<p>\n{{#each lines}}{{name}}</p>"})
	wantCode(t, err, "template_syntax")
	if e := err.(*apperr.Error); !strings.HasPrefix(e.Fields["html"], "2:1 ") {
		t.Fatalf("position: %v", e.Fields)
	}
	_, err = svc.Create(f.Ctx, TemplateInput{DocType: DocSalesInvoice, Name: "Bad helper use", HTML: "{{money customer.name}}"})
	wantCode(t, err, "template_render")
	_, err = svc.Create(f.Ctx, TemplateInput{DocType: DocSalesInvoice, Name: "Missing partial", HTML: "{{> nope}}"})
	wantCode(t, err, "template_render")
	_, err = svc.Create(f.Ctx, TemplateInput{DocType: DocSalesInvoice, Name: "Script", HTML: "<script>alert(1)</script>"})
	wantCode(t, err, "invalid_template")
	_, err = svc.Create(f.Ctx, TemplateInput{DocType: "sales.unknown", Name: "x", HTML: "x"})
	wantCode(t, err, "invalid_template")
	_, err = svc.Create(f.Ctx, TemplateInput{DocType: DocPartial, Name: "Has Space", HTML: "x"})
	wantCode(t, err, "invalid_template")
	_, err = svc.Create(f.Ctx, TemplateInput{DocType: DocPartial, Name: "p", HTML: "x", IsDefault: true})
	wantCode(t, err, "invalid_template")
	other := uuid.New()
	_, err = svc.Create(f.Ctx, TemplateInput{BranchID: &other, DocType: DocSalesInvoice, Name: "x", HTML: "x"})
	wantCode(t, err, "bad_branch")

	ok, err := svc.Create(f.Ctx, TemplateInput{DocType: DocPayslip, Name: "Payslip Urdu", HTML: `<h1>{{t "payslip"}}</h1>{{money net}}`, Locale: "ur"})
	if err != nil {
		t.Fatal(err)
	}
	if !ok.RTL || ok.Paper != PaperA4 || ok.Version != 1 {
		t.Fatalf("defaults: rtl %v paper %s", ok.RTL, ok.Paper)
	}
	_, err = svc.Create(f.Ctx, TemplateInput{DocType: DocPayslip, Name: "payslip urdu", HTML: "x"})
	wantCode(t, err, "duplicate")
}

func TestUpdateLockingAndVersions(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	svc := &Service{Pool: f.Pool}
	tp, err := svc.Create(f.Ctx, TemplateInput{DocType: DocPOSReceipt, Name: "Receipt", Paper: PaperThermal80, HTML: "<p>v1 {{doc_no}}</p>"})
	if err != nil {
		t.Fatal(err)
	}
	v2, err := svc.Update(f.Ctx, tp.ID, TemplatePatch{Version: 1, HTML: ptr("<p>v2 {{doc_no}}</p>"), CSS: ptr("p{font-weight:700}")})
	if err != nil {
		t.Fatal(err)
	}
	if v2.Version != 2 || v2.CSS != "p{font-weight:700}" {
		t.Fatalf("v2: %+v", v2)
	}
	_, err = svc.Update(f.Ctx, tp.ID, TemplatePatch{Version: 1, Name: ptr("stale")})
	wantCode(t, err, "version_conflict")
	_, err = svc.Update(f.Ctx, tp.ID, TemplatePatch{Version: 2, HTML: ptr("{{#if x}}")})
	wantCode(t, err, "template_syntax")
	if cur, _ := svc.Get(f.Ctx, tp.ID); cur.Version != 2 || cur.HTML != "<p>v2 {{doc_no}}</p>" {
		t.Fatal("a rejected save changed the template")
	}
	vs, err := svc.Versions(f.Ctx, tp.ID)
	if err != nil || len(vs) != 2 || vs[0].Version != 2 || vs[1].HTML != "<p>v1 {{doc_no}}</p>" {
		t.Fatalf("versions: %v %+v", err, vs)
	}
	v3, err := svc.Restore(f.Ctx, tp.ID, 2, 1)
	if err != nil || v3.Version != 3 || v3.HTML != "<p>v1 {{doc_no}}</p>" {
		t.Fatalf("restore: %v %+v", err, v3)
	}
	_, err = svc.Restore(f.Ctx, tp.ID, 3, 99)
	wantCode(t, err, "not_found")
	// locale change follows rtl unless rtl is given
	v4, err := svc.Update(f.Ctx, tp.ID, TemplatePatch{Version: 3, Locale: ptr("ar")})
	if err != nil || !v4.RTL {
		t.Fatalf("locale ar: %v rtl=%v", err, v4.RTL)
	}

	wantCode(t, svc.Delete(f.Ctx, tp.ID, 3), "version_conflict")
	if err := svc.Delete(f.Ctx, tp.ID, 4); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Get(f.Ctx, tp.ID)
	wantCode(t, err, "not_found")

	var audits int
	if err := f.Owner.QueryRow(context.Background(), `SELECT count(*) FROM audit.audit_log WHERE entity = 'core.print_template' AND entity_id = $1`, tp.ID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 5 { // create, update to v2, restore, locale change, delete; rejected saves leave none
		t.Fatalf("%d audit rows, want 5", audits)
	}
}

func TestPartialsStoredAndInUse(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	svc := &Service{Pool: f.Pool}
	p, err := svc.Create(f.Ctx, TemplateInput{DocType: DocPartial, Name: "shop_footer", HTML: `<footer>Visit {{company.website}}</footer>`})
	if err != nil {
		t.Fatal(err)
	}
	// a company partial with a built-in name replaces the built-in one
	if _, err := svc.Create(f.Ctx, TemplateInput{DocType: DocPartial, Name: "fiscal_qr", HTML: `<i>no qr</i>`}); err != nil {
		t.Fatal(err)
	}
	tp, err := svc.Create(f.Ctx, TemplateInput{DocType: DocSalesInvoice, Name: "With footer", HTML: `<main>{{doc_no}}</main>{{> shop_footer}}{{> fiscal_qr}}`, IsDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := SampleData(DocSalesInvoice, "en")
	out := renderWith(t, f, DocSalesInvoice, PaperA4, data)
	if !strings.Contains(out, "<footer>Visit www.demo.example</footer>") || !strings.Contains(out, "<i>no qr</i>") {
		t.Fatalf("partials not used: %s", out[strings.Index(out, "<body"):])
	}
	wantCode(t, svc.Delete(f.Ctx, p.ID, p.Version), "in_use")
	_, err = svc.Update(f.Ctx, p.ID, TemplatePatch{Version: p.Version, Name: ptr("renamed")})
	wantCode(t, err, "in_use")
	// a partial that includes itself is rejected when saved
	_, err = svc.Update(f.Ctx, p.ID, TemplatePatch{Version: p.Version, HTML: ptr(`{{> shop_footer}}`)})
	wantCode(t, err, "template_render")
	if err := svc.Delete(f.Ctx, tp.ID, tp.Version); err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(f.Ctx, p.ID, p.Version); err != nil {
		t.Fatalf("unused partial could not be deleted: %v", err)
	}
}

func TestListAndPreview(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	svc := &Service{Pool: f.Pool}
	for _, n := range []string{"A", "B", "C"} {
		if _, err := svc.Create(f.Ctx, TemplateInput{DocType: DocQuotation, Name: n, HTML: "<p>{{doc_no}}</p>"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.Create(f.Ctx, TemplateInput{DocType: DocPayment, Name: "P", HTML: "<p>{{doc_no}}</p>"}); err != nil {
		t.Fatal(err)
	}
	page1, next, err := svc.List(f.Ctx, ListFilter{DocType: DocQuotation, Limit: 2})
	if err != nil || len(page1) != 2 || next == uuid.Nil {
		t.Fatalf("page 1: %v %d %v", err, len(page1), next)
	}
	page2, next2, err := svc.List(f.Ctx, ListFilter{DocType: DocQuotation, Limit: 2, After: next})
	if err != nil || len(page2) != 1 || next2 != uuid.Nil || page2[0].Name != "C" {
		t.Fatalf("page 2: %v %+v %v", err, page2, next2)
	}
	all, _, _ := svc.List(f.Ctx, ListFilter{})
	if len(all) != 4 {
		t.Fatalf("all: %d", len(all))
	}

	html, err := svc.Preview(f.Ctx, PreviewInput{DocType: DocQuotation, HTML: ptr(`<h1>{{t "quotation"}} {{doc_no}}</h1>`), Locale: "ar"})
	if err != nil || !strings.Contains(html, "<h1>عرض سعر QUO-2027-000123</h1>") || !strings.Contains(html, `dir="rtl"`) {
		t.Fatalf("preview: %v", err)
	}
	_, err = svc.Preview(f.Ctx, PreviewInput{DocType: DocQuotation, HTML: ptr(`{{#if}}`)})
	wantCode(t, err, "template_syntax")
	html, err = svc.Preview(f.Ctx, PreviewInput{TemplateID: page1[0].ID, CSS: ptr("h1{color:red}")})
	if err != nil || !strings.Contains(html, "h1{color:red}") || !strings.Contains(html, "<p>QUO-2027-000123</p>") {
		t.Fatalf("preview saved: %v", err)
	}
	// previewing a real document needs the right to print it
	noPrint := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{PermTemplateView: true}})
	_, err = svc.Preview(noPrint, PreviewInput{DocType: DocQuotation, HTML: ptr("x"), SourceID: uuid.New()})
	wantCode(t, err, "forbidden")
}

func TestCompanyHeader(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE core.companies SET settings = settings || '{"phone":"042-111","print_footer":"Thanks"}', brand_color = '#112233' WHERE id = $1`, f.CompanyID); err != nil {
			return err
		}
		h, err := CompanyHeader(ctx, tx, f.CompanyID, f.BranchID)
		if err != nil {
			return err
		}
		if h.Company.Name != "Demo Traders" || h.Company.Phone != "042-111" || h.Company.Footer != "Thanks" || h.Company.Color != "#112233" ||
			h.Company.Currency != "PKR" || h.Branch.Name != "Head Office" || h.Branch.ID != f.BranchID.String() {
			t.Errorf("header: %+v", h)
		}
		return nil
	})
}
