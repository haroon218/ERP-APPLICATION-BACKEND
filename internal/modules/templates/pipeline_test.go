package templates

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/erp/erp/internal/shared/apperr"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata/golden")

// builtinCases are every built-in template with the document type it is checked against.
var builtinCases = []struct{ docType, paper, locale string }{
	{DocPOSReceipt, PaperThermal80, "en"},
	{DocPOSReceipt, PaperThermal58, "en"},
	{DocSalesInvoice, PaperA4, "en"},
	{DocSalesInvoice, PaperA4, "ur"},
	{DocSalesInvoice, PaperThermal80, "ar"},
	{DocQuotation, PaperA4, "en"},
	{DocDeliveryNote, PaperA4, "en"},
	{DocPurchaseOrder, PaperA4, "en"},
	{DocGRN, PaperLetter, "en"},
	{DocCreditNote, PaperA4, "en"},
	{DocPayment, PaperA4, "en"},
	{DocPayment, PaperThermal80, "ur"},
	{DocStatement, PaperA4, "en"},
	{DocStatement, PaperA4, "ur"},
	{DocPayslip, PaperA4, "en"},
	{DocLabel, PaperLabel, "en"},
	{DocPickList, PaperA4, "en"},
}

func TestBuiltinTemplatesGolden(t *testing.T) {
	for _, c := range builtinCases {
		data, ok := SampleData(c.docType, c.locale)
		if !ok {
			t.Fatalf("no sample for %s", c.docType)
		}
		out, err := RenderBuiltin(c.docType, c.paper, c.locale, data)
		if err != nil {
			t.Fatalf("%s/%s/%s: %v", c.docType, c.paper, c.locale, err)
		}
		name := filepath.Join("testdata", "golden", strings.ReplaceAll(c.docType, ".", "_")+"_"+c.paper+"_"+c.locale+".html")
		if *update {
			if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(name, []byte(out), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("%v (run go test -run Golden -update to create it)", err)
		}
		if out != strings.ReplaceAll(string(want), "\r\n", "\n") {
			t.Errorf("%s differs from the golden file; review the change and run with -update", name)
		}
		// structural checks that hold for every built-in output
		if !strings.HasPrefix(out, "<!DOCTYPE html>") || strings.Contains(out, "{{") || strings.Contains(out, "<script") {
			t.Errorf("%s: not a clean document", name)
		}
	}
}

func TestBuiltinCoverage(t *testing.T) {
	for _, d := range DocTypes() {
		if _, _, ok := BuiltinTemplate(d.DocType, d.DefaultPaper); !ok && d.DocType != DocSalesOrder && d.DocType != DocPurchaseReturn {
			// sales orders and purchase returns share the trade document template
			t.Errorf("%s has no built-in template on %s", d.DocType, d.DefaultPaper)
		}
		if _, ok := SampleData(d.DocType, "en"); !ok {
			t.Errorf("%s has no sample data", d.DocType)
		}
		if f, ok := Schema(d.DocType); !ok || len(f) < 10 {
			t.Errorf("%s schema: %d fields", d.DocType, len(f))
		}
		if len(PrintPermissions(d.DocType)) == 0 {
			t.Errorf("%s has no print permission", d.DocType)
		}
	}
	if _, _, ok := BuiltinTemplate(DocPayslip, PaperThermal58); ok {
		t.Error("payslip on a receipt roll should have no built-in template")
	}
	f, _ := Schema(DocSalesInvoice)
	paths := map[string]string{}
	for _, x := range f {
		paths[x.Path] = x.Type
	}
	if paths["lines[].qty"] != "number" || paths["company.name"] != "text" || paths["date"] != "date" || paths["lines"] != "list" {
		t.Fatalf("schema paths: %v", paths)
	}
}

func TestRTLAndLocale(t *testing.T) {
	data, _ := SampleData(DocSalesInvoice, "ur")
	out, err := RenderBuiltin(DocSalesInvoice, PaperA4, "", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`<html lang="ur" dir="rtl">`, "ٹیکس انوائس", "کل رقم", "ذیلی میزان"} {
		if !strings.Contains(out, s) {
			t.Errorf("urdu invoice is missing %q", s)
		}
	}
	en, _ := SampleData(DocSalesInvoice, "en")
	out, _ = RenderBuiltin(DocSalesInvoice, PaperA4, "en", en)
	if !strings.Contains(out, `<html lang="en" dir="ltr">`) || !strings.Contains(out, ">Tax Invoice<") {
		t.Error("english invoice is not ltr")
	}
	// an explicit rtl flag wins for a template in a left-to-right language
	h, err := RenderSource(Source{DocType: DocSalesInvoice, Paper: PaperA4, Locale: "en", RTL: true, HTML: "<p>{{doc_no}}</p>"}, en)
	if err != nil || !strings.Contains(h, `dir="rtl"`) || !strings.Contains(h, "@page{size:A4;margin:12mm}") {
		t.Fatalf("rtl flag: %v", err)
	}
	ar, _ := SampleData(DocPOSReceipt, "ar")
	h, _ = RenderBuiltin(DocPOSReceipt, PaperThermal58, "", ar)
	if !strings.Contains(h, `dir="rtl"`) || !strings.Contains(h, "@page{size:58mm auto;margin:0}") || !strings.Contains(h, "إيصال") {
		t.Fatal("arabic 58 mm receipt")
	}
}

func TestBuiltinEscapesData(t *testing.T) {
	data, _ := SampleData(DocSalesInvoice, "en")
	data["customer"].(map[string]any)["name"] = `<script>alert(1)</script><img src=x onerror=alert(2)>`
	data["lines"].([]any)[0].(map[string]any)["name"] = `"><svg onload=alert(3)>`
	data["company"].(map[string]any)["logo_url"] = `javascript:alert(4)`
	data["company"].(map[string]any)["color"] = `red;}</style><script>alert(5)</script>`
	out, err := RenderBuiltin(DocSalesInvoice, PaperA4, "en", data)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"<script>alert(1)", "<img src=x", "<svg onload", "javascript:", "alert(5)"} {
		if strings.Contains(out, bad) {
			t.Errorf("output contains %q", bad)
		}
	}
	if !strings.Contains(out, "&lt;script&gt;alert(1)&lt;/script&gt;") || !strings.Contains(out, "--brand:#1f2937") {
		t.Error("escaped name or default brand colour missing")
	}
}

func TestUnsafeTemplateSource(t *testing.T) {
	for _, src := range []string{`<script>x</script>`, `<a href="javascript:x">`, `<div onclick="x">`, `<iframe src=a>`, `<img src=x OnError=y>`, `<link rel=stylesheet href=x>`, `<meta http-equiv=refresh>`} {
		if UnsafeHTML(src) == "" {
			t.Errorf("%s passed", src)
		}
	}
	for _, src := range []string{`<p class="online">{{name}}</p>`, `<td data-x="1">`, `<span>Click on the button</span>`} {
		if bad := UnsafeHTML(src); bad != "" {
			t.Errorf("%s rejected (%s)", src, bad)
		}
	}
	for _, css := range []string{`</style><script>`, `@import url(x)`, `a{width:expression(alert(1))}`} {
		if UnsafeCSS(css) == "" {
			t.Errorf("css %s passed", css)
		}
	}
	_, err := RenderSource(Source{DocType: DocSalesInvoice, HTML: "x", CSS: "</style>"}, nil)
	if apperr.Code(err) != "unsafe_css" {
		t.Fatal(err)
	}
}

func TestLabelCopies(t *testing.T) {
	l := sampleLabels("en")
	l.Items[0].Copies = 3
	l.Items[1].Copies = 0
	out, err := RenderBuiltin(DocLabel, PaperLabel, "en", l)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out, `<div class="label">`); n != 5 {
		t.Fatalf("%d labels, want 5", n)
	}
	if strings.Count(out, `class="barcode"`) != 5 || !strings.Contains(out, "@page{size:50mm 25mm;margin:0}") {
		t.Fatal("label barcodes or page size")
	}
	if n := len(l.ExpandCopies().Items); n != 5 {
		t.Fatalf("ExpandCopies: %d", n)
	}
}
