package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/shared/apperr"
)

func TestDetectFileType(t *testing.T) {
	zip := append([]byte("PK\x03\x04"), bytes.Repeat([]byte{0}, 40)...)
	ole := append(append([]byte(nil), oleMagic...), bytes.Repeat([]byte{0}, 40)...)
	cases := []struct {
		name string
		head []byte
		want string // "" means refused
	}{
		{"photo.png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), "image/png"},
		{"scan.JPG", []byte("\xff\xd8\xff\xe0\x00\x10JFIF"), "image/jpeg"},
		{"bill.pdf", []byte("%PDF-1.7\n"), "application/pdf"},
		{"items.csv", []byte("code,name\nA1,Rice\n"), "text/csv; charset=utf-8"},
		{"notes.txt", []byte("hello"), "text/plain; charset=utf-8"},
		{"book.xlsx", zip, zipTypes[".xlsx"]},
		{"letter.docx", zip, zipTypes[".docx"]},
		{"old.xls", ole, "application/vnd.ms-excel"},
		// Refused: active content, unknown containers, executables, mismatched extensions.
		{"page.html", []byte("<html><body>hi</body></html>"), ""},
		{"invoice.pdf", []byte("<html><script>alert(1)</script>"), ""},
		{"logo.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), ""},
		{"data.xml", []byte(`<?xml version="1.0"?><a/>`), ""},
		{"archive.zip", zip, ""},
		{"tool.exe", []byte("MZ\x90\x00\x03\x00"), ""},
		{"fake.xls", []byte("MZ\x90\x00\x03\x00"), ""},
		{"script.js", []byte("alert(1)"), ""},
	}
	for _, c := range cases {
		got, ok := detectFileType(c.head, c.name)
		if c.want == "" {
			if ok {
				t.Errorf("%s: accepted as %q, want refused", c.name, got)
			}
			continue
		}
		if !ok || got != c.want {
			t.Errorf("%s: got %q (ok=%v), want %q", c.name, got, ok, c.want)
		}
	}
}

func TestCleanFileName(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd":          "passwd",
		`C:\Users\me\report.pdf`:    "report.pdf",
		"  .hidden.txt ":            "hidden.txt",
		"":                          "file",
		"...":                       "file",
		"bad\x00na\nme.pdf":         "badname.pdf",
		"Rechnung März 2026.pdf":    "Rechnung März 2026.pdf",
		"فاتورة.pdf":                "فاتورة.pdf",
		"quote\"d.pdf":              "quote\"d.pdf",
		"folder/sub/inner name.png": "inner name.png",
	}
	for in, want := range cases {
		if got := cleanFileName(in); got != want {
			t.Errorf("cleanFileName(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("ä", 300) + ".pdf"
	got := cleanFileName(long)
	if len(got) > maxFileNameBytes || !strings.HasSuffix(got, ".pdf") || !strings.HasPrefix(got, "ää") {
		t.Fatalf("long name: %d bytes, %q…", len(got), got[:10])
	}
}

func TestCapReader(t *testing.T) {
	r := &capReader{r: strings.NewReader("0123456789"), left: 10}
	b, err := io.ReadAll(r)
	if err != nil || string(b) != "0123456789" {
		t.Fatalf("exactly at the limit: %q %v", b, err)
	}
	r = &capReader{r: strings.NewReader("0123456789x"), left: 10}
	if _, err := io.ReadAll(r); !errors.Is(err, errFileTooLarge) {
		t.Fatalf("over the limit: %v, want errFileTooLarge", err)
	}
}

func TestFileTokens(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	tenant, company, att := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()
	tok := signFileToken(key, tenant, company, att, now.Add(time.Minute))

	gt, gc, ga, err := parseFileToken(key, tok, now)
	if err != nil || gt != tenant || gc != company || ga != att {
		t.Fatalf("round trip: %v %v %v %v", gt, gc, ga, err)
	}
	code := func(err error) string {
		var ae *apperr.Error
		if errors.As(err, &ae) {
			return ae.Code
		}
		return ""
	}
	if _, _, _, err := parseFileToken(key, tok, now.Add(2*time.Minute)); code(err) != "link_expired" {
		t.Fatalf("expired token: %v", err)
	}
	if _, _, _, err := parseFileToken(bytes.Repeat([]byte{8}, 32), tok, now); code(err) != "not_found" {
		t.Fatalf("token checked with another key: %v", err)
	}
	// Flip one character of the payload: the signature no longer matches.
	p, s, _ := strings.Cut(tok, ".")
	flipped := []byte(p)
	if flipped[3] == 'A' {
		flipped[3] = 'B'
	} else {
		flipped[3] = 'A'
	}
	for _, bad := range []string{string(flipped) + "." + s, p, p + ".", "", "x.y", tok + "x"} {
		if _, _, _, err := parseFileToken(key, bad, now); code(err) != "not_found" {
			t.Errorf("token %q accepted or wrong error: %v", bad, err)
		}
	}
}

func TestAttachmentEntityPermissions(t *testing.T) {
	e, err := attachmentEntityFor("core.branch")
	if err != nil || e.View != PermBranchView || e.Edit != PermBranchEdit || e.Exists == nil {
		t.Fatalf("core.branch: %+v %v", e, err)
	}
	// Not registered, but the catalog has inventory.item.view and inventory.item.edit.
	e, err = attachmentEntityFor("inventory.item")
	if err != nil || e.View != "inventory.item.view" || e.Edit != "inventory.item.edit" {
		t.Fatalf("inventory.item: %+v %v", e, err)
	}
	for _, bad := range []string{"", "nope", "Core.Branch", "core.attachment", "core..branch", "core.branch;drop", "x.y"} {
		if _, err := attachmentEntityFor(bad); err == nil {
			t.Errorf("entity %q accepted", bad)
		}
	}
}

func TestIndustryTemplateSettingsPatch(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	tmpl := &industryTemplate{code: "pharmacy", sections: map[string]json.RawMessage{
		"modules":       raw(`["pos", "credit"]`),
		"item_defaults": raw(`{"features": ["lot", "expiry"], "mandatory": ["lot"]}`),
		// "modules" inside settings is ignored: the modules section is the only source.
		"settings": raw(`{"valuation_method": "fefo", "modules": {"wms": true}}`),
	}}
	patch, err := tmpl.companySettingsPatch()
	if err != nil {
		t.Fatal(err)
	}
	mods := patch["modules"].(map[string]bool)
	if len(mods) != len(ModuleKeys) || !mods["pos"] || !mods["credit"] || !mods["quick_flows"] || mods["wms"] {
		t.Fatalf("modules: %v", mods)
	}
	if patch["valuation_method"] != "fefo" {
		t.Fatalf("settings not merged: %v", patch)
	}
	d := patch["item_defaults"].(map[string]any)
	if f := d["features"].([]string); len(f) != 2 {
		t.Fatalf("item defaults: %v", d)
	}

	for name, sections := range map[string]map[string]json.RawMessage{
		"unknown module":  {"modules": raw(`["teleport"]`)},
		"modules object":  {"modules": raw(`{"pos": true}`)},
		"unknown feature": {"item_defaults": raw(`{"features": ["x-ray"]}`)},
		"settings array":  {"settings": raw(`[1]`)},
	} {
		bad := &industryTemplate{code: name, sections: sections}
		if _, err := bad.companySettingsPatch(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
