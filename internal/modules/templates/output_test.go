package templates

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/apperr"
)

func TestWhatsAppLink(t *testing.T) {
	cases := []struct{ phone, want string }{
		{"0300-1234567", "https://wa.me/923001234567?text=Invoice+INV-1+%26+more"},
		{"+971 50 123 4567", "https://wa.me/971501234567?text=Invoice+INV-1+%26+more"},
		{"0092 (300) 1234567", "https://wa.me/923001234567?text=Invoice+INV-1+%26+more"},
	}
	for _, c := range cases {
		got, err := WhatsAppLink(c.phone, "92", "Invoice INV-1 & more")
		if err != nil || got != c.want {
			t.Errorf("%s: %s %v", c.phone, got, err)
		}
	}
	for _, bad := range []string{"", "abc", "0300", "+1234567890123456"} {
		if _, err := WhatsAppLink(bad, "92", ""); apperr.Code(err) != "bad_phone" {
			t.Errorf("%q accepted: %v", bad, err)
		}
	}
	if got, _ := WhatsAppLink("+92 300 1234567", "", ""); got != "https://wa.me/923001234567" {
		t.Error(got)
	}
	msg := ShareMessage("Tax Invoice", "INV-1", "Demo Traders", decimal.RequireFromString("9710"), "PKR")
	if msg != "Tax Invoice INV-1 from Demo Traders. Amount: PKR 9,710.00." {
		t.Error(msg)
	}
}

func TestBuildEmail(t *testing.T) {
	p, err := BuildEmail([]string{" Rahim <rahim@example.com> ", "", "a@b.co"}, "Tax Invoice", "INV/1", "Demo <Traders>", "Hello", []byte("%PDF"), "application/pdf")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.To, ",") != "rahim@example.com,a@b.co" || p.Subject != "Tax Invoice INV/1 — Demo <Traders>" {
		t.Fatalf("%+v", p)
	}
	if p.Attachments[0].Filename != "INV-1.pdf" || strings.Contains(p.HTML, "<Traders>") {
		t.Fatalf("attachment %q html %q", p.Attachments[0].Filename, p.HTML)
	}
	if _, err := BuildEmail([]string{"not an address"}, "", "", "", "", nil, ""); apperr.Code(err) != "bad_email" {
		t.Fatal(err)
	}
	if _, err := BuildEmail(nil, "", "", "", "", nil, ""); apperr.Code(err) != "bad_email" {
		t.Fatal(err)
	}
}

func TestGotenbergRenderer(t *testing.T) {
	var gotFields map[string]string
	var gotFile string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/forms/chromium/convert/html" || r.Method != http.MethodPost {
			http.Error(w, "wrong route", http.StatusNotFound)
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotFields = map[string]string{}
		for k, v := range r.MultipartForm.Value {
			gotFields[k] = v[0]
		}
		f, h, err := r.FormFile("files")
		if err != nil || h.Filename != "index.html" {
			http.Error(w, "no index.html", http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(f)
		gotFile = string(b)
		if strings.Contains(gotFile, "FAIL") {
			http.Error(w, "chromium crashed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = io.WriteString(w, "%PDF-1.7 fake")
	}))
	defer srv.Close()

	r := NewPDFRenderer(srv.URL + "/")
	if r.ContentType() != "application/pdf" {
		t.Fatal(r.ContentType())
	}
	pdf, err := r.RenderPDF(context.Background(), "<html>A4</html>", PaperA4)
	if err != nil || string(pdf) != "%PDF-1.7 fake" {
		t.Fatalf("%q %v", pdf, err)
	}
	if gotFile != "<html>A4</html>" || gotFields["preferCssPageSize"] != "true" || gotFields["printBackground"] != "true" {
		t.Fatalf("request %q %v", gotFile, gotFields)
	}
	if _, err := r.RenderPDF(context.Background(), "<html>roll</html>", PaperThermal80); err != nil {
		t.Fatal(err)
	}
	if gotFields["paperWidth"] != "80mm" || gotFields["singlePage"] != "true" || gotFields["preferCssPageSize"] != "false" {
		t.Fatalf("thermal fields %v", gotFields)
	}
	_, err = r.RenderPDF(context.Background(), "FAIL", PaperA4)
	var ae *apperr.Error
	if apperr.Code(err) != "pdf_unavailable" || !asErr(err, &ae) || ae.Status != http.StatusServiceUnavailable || !strings.Contains(ae.Detail, "chromium crashed") {
		t.Fatalf("failure: %v", err)
	}
	down := NewPDFRenderer("http://127.0.0.1:1")
	if _, err := down.RenderPDF(context.Background(), "x", PaperA4); apperr.Code(err) != "pdf_unavailable" {
		t.Fatalf("unreachable: %v", err)
	}
	fb := NewPDFRenderer("")
	if b, err := fb.RenderPDF(context.Background(), "<html>x</html>", PaperA4); err != nil || string(b) != "<html>x</html>" || !strings.HasPrefix(fb.ContentType(), "text/html") {
		t.Fatalf("fallback %q %v", b, err)
	}
}

func asErr(err error, target **apperr.Error) bool {
	e, ok := err.(*apperr.Error)
	if ok {
		*target = e
	}
	return ok
}
