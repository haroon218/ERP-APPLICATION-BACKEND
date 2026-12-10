package templates

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func mustRender(t *testing.T, src string, data any, opt *RenderOptions) string {
	t.Helper()
	tpl, err := Parse("test", src)
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	out, err := tpl.Render(data, opt)
	if err != nil {
		t.Fatalf("render %q: %v", src, err)
	}
	return out
}

func TestParseErrorPositions(t *testing.T) {
	cases := []struct {
		src       string
		line, col int
		msg       string
	}{
		{"Hello {{name", 1, 7, "missing }}"},
		{"Hi {{{raw}}", 1, 4, "missing }}}"},
		{"line1\n  {{#each lines}}x", 2, 3, "{{#each}} is not closed"},
		{"{{#if a}}x{{/each}}", 1, 11, "expected {{/if}} but found {{/each}}"},
		{"ok\n\n{{/if}}", 3, 1, "no block is open"},
		{"{{else}}", 1, 1, "no block is open"},
		{"ab\n{{money total \"x}}", 2, 15, "string is not closed"},
		{"{{#each}}", 1, 1, "needs a value"},
		{"{{#bogus x}}", 1, 1, "unknown block"},
		{"  {{foo bar}}", 1, 5, "unknown helper foo"},
		{"{{#if (gt a 1}}x{{/if}}", 1, 7, "( is not closed"},
		{"{{@foo}}", 1, 3, "unknown variable @foo"},
		{"{{> }}", 1, 1, "partial needs one name"},
		{"{{a $}}", 1, 5, "unexpected character"},
		{"{{#with x}}a{{else}}b{{/with}}", 1, 13, "not allowed in {{#with}}"},
		{"{{}}", 1, 1, "empty tag"},
	}
	for _, c := range cases {
		_, err := Parse("t", c.src)
		var pe *ParseError
		if !errors.As(err, &pe) {
			t.Errorf("%q: want ParseError, got %v", c.src, err)
			continue
		}
		if pe.Line != c.line || pe.Col != c.col || !strings.Contains(pe.Msg, c.msg) {
			t.Errorf("%q: got %d:%d %q, want %d:%d containing %q", c.src, pe.Line, pe.Col, pe.Msg, c.line, c.col, c.msg)
		}
	}
}

func TestParseDepthAndSize(t *testing.T) {
	deep := strings.Repeat("{{#if a}}", MaxDepth+2) + strings.Repeat("{{/if}}", MaxDepth+2)
	if _, err := Parse("deep", deep); err == nil || !strings.Contains(err.Error(), "nested too deeply") {
		t.Fatalf("deep nesting: %v", err)
	}
	if _, err := Parse("big", strings.Repeat("x", MaxTemplateBytes+1)); err == nil {
		t.Fatal("oversized template was accepted")
	}
	if _, err := Parse("comment", "a{{! a comment with }} inside? no: }}b"); err != nil {
		// {{! … }} ends at the first }}; the rest is plain text
		t.Fatal(err)
	}
	out := mustRender(t, "a{{!-- {{#if}} }} --}}b", nil, nil)
	if out != "ab" {
		t.Fatalf("block comment: %q", out)
	}
}

func TestEscaping(t *testing.T) {
	data := map[string]any{"customer": map[string]any{"name": `<script>alert("x")</script> & 'co'`}}
	out := mustRender(t, `<b>{{customer.name}}</b>|{{{customer.name}}}`, data, nil)
	esc, raw, _ := strings.Cut(out, "|")
	if strings.Contains(esc, "<script>") || esc != `<b>&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt; &amp; &#39;co&#39;</b>` {
		t.Fatalf("escaped: %s", esc)
	}
	if raw != `<script>alert("x")</script> & 'co'` {
		t.Fatalf("raw: %s", raw)
	}
	// helper output is escaped too, except barcode/qr SVG
	out = mustRender(t, `{{upper name}}`, map[string]any{"name": "<i>a</i>"}, nil)
	if out != "&lt;I&gt;A&lt;/I&gt;" {
		t.Fatalf("helper output: %s", out)
	}
	out = mustRender(t, `{{barcode code}}`, map[string]any{"code": `A"<B>`}, nil)
	if !strings.HasPrefix(out, "<svg") || strings.Contains(out, `"<B>`) || !strings.Contains(out, "&lt;B&gt;") {
		t.Fatalf("barcode text not escaped: %s", out)
	}
}

func TestEachIfUnlessWith(t *testing.T) {
	data := map[string]any{
		"company": map[string]any{"name": "ACME"},
		"lines": []any{
			map[string]any{"name": "a", "qty": decimal.NewFromInt(2), "tags": []any{"x", "y"}},
			map[string]any{"name": "b", "qty": decimal.Zero},
			map[string]any{"name": "c", "qty": decimal.NewFromInt(1)},
		},
		"empty": []any{},
		"party": map[string]any{"name": "Rahim", "phone": ""},
		"flag":  true,
	}
	cases := map[string]string{
		`{{#each lines}}{{@index}}:{{name}}{{#if @first}}F{{/if}}{{#if @last}}L{{/if}},{{/each}}`: "0:aF,1:b,2:cL,",
		`{{#each lines}}{{@number}}{{/each}}`:                                                     "123",
		`{{#each lines}}{{#if qty}}{{name}}{{else}}-{{/if}}{{/each}}`:                             "a-c",
		`{{#each lines}}{{#unless qty}}{{name}}{{/unless}}{{/each}}`:                              "b",
		`{{#each empty}}x{{else}}none{{/each}}`:                                                   "none",
		`{{#each missing}}x{{else}}none{{/each}}`:                                                 "none",
		`{{#each lines}}{{company.name}}{{/each}}`:                                                "ACMEACMEACME",
		`{{#each lines}}{{#each tags}}{{../name}}{{this}}{{/each}}{{/each}}`:                      "axay",
		`{{#with party}}{{name}}/{{company.name}}{{/with}}`:                                       "Rahim/ACME",
		`{{#with nothing}}x{{/with}}.`:                                                            ".",
		`{{#if party.phone}}p{{else}}no phone{{/if}}`:                                             "no phone",
		`{{#if (and flag (gt (count lines) 2))}}many{{/if}}`:                                      "many",
		`{{#if (eq party.name "Rahim")}}yes{{/if}}{{#if (not flag)}}no{{/if}}`:                    "yes",
		`{{#each lines}}{{#if (lt qty 1)}}{{name}}{{/if}}{{/each}}`:                               "b",
		`{{default party.phone "n/a"}}|{{default party.name "n/a"}}`:                              "n/a|Rahim",
		`{{lines.1.name}}{{lines.9.name}}`:                                                        "b",
		`{{#each party}}{{@key}}={{this}};{{/each}}`:                                              "name=Rahim;phone=;",
	}
	for src, want := range cases {
		if got := mustRender(t, src, data, nil); got != want {
			t.Errorf("%s\n got %q\nwant %q", src, got, want)
		}
	}
}

func TestPartials(t *testing.T) {
	head, _ := Parse("head", `<h1>{{company.name}}</h1>`)
	loop, _ := Parse("loop", `[{{> loop}}]`)
	opt := &RenderOptions{Partials: func(n string) (*Template, bool) {
		switch n {
		case "head":
			return head, true
		case "loop":
			return loop, true
		}
		return nil, false
	}}
	out := mustRender(t, `{{> head}}{{#each items}}{{> "head"}}{{/each}}`, map[string]any{"company": map[string]any{"name": "X"}, "items": []any{1, 2}}, opt)
	if out != "<h1>X</h1><h1>X</h1><h1>X</h1>" {
		t.Fatalf("partials: %q", out)
	}
	tpl, _ := Parse("t", "{{> loop}}")
	if _, err := tpl.Render(nil, opt); err == nil || !strings.Contains(err.Error(), "nested too deeply") {
		t.Fatalf("recursive partial: %v", err)
	}
	tpl, _ = Parse("t", "a\n {{> nope}}")
	_, err := tpl.Render(nil, opt)
	var re *RenderError
	if !errors.As(err, &re) || re.Line != 2 || re.Col != 2 || !strings.Contains(re.Msg, `"nope" was not found`) {
		t.Fatalf("missing partial: %v", err)
	}
}

func TestOutputLimit(t *testing.T) {
	items := make([]any, MaxOutputBytes/1000+10)
	for i := range items {
		items[i] = strings.Repeat("x", 1000)
	}
	tpl, _ := Parse("big", "{{#each items}}{{this}}{{/each}}")
	if _, err := tpl.Render(map[string]any{"items": items}, nil); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("output limit: %v", err)
	}
}

func TestMoneyAndQty(t *testing.T) {
	data := map[string]any{
		"big": decimal.RequireFromString("1234567.891"), "neg": decimal.RequireFromString("-0.004"), "half": decimal.RequireFromString("2.345"),
		"minus": decimal.RequireFromString("-1500.5"), "q": decimal.RequireFromString("2.500000"), "k": decimal.NewFromInt(1000),
		"tiny": decimal.RequireFromString("0.0004"), "s": "12.5", "w": decimal.RequireFromString("6.350"),
	}
	cases := []struct {
		src, locale, want string
		native            bool
	}{
		{"{{money big}}", "en", "1,234,567.89", false},
		{"{{money neg}}", "en", "0.00", false},
		{"{{money half}}", "en", "2.35", false},
		{"{{money minus}}", "en", "-1,500.50", false},
		{"{{money big decimals=0}}", "en", "1,234,568", false},
		{`{{money big currency="PKR"}}`, "en", "PKR 1,234,567.89", false},
		{"{{money s}}", "en", "12.50", false},
		{"{{money missing}}", "en", "0.00", false},
		{"{{money zero blank_zero=true}}", "en", "", false},
		{"{{money big}}", "hi-IN", "12,34,567.89", false},
		{"{{money big}}", "en-IN", "12,34,567.89", false},
		{"{{money big}}", "de", "1.234.567,89", false},
		{"{{money big}}", "fr", "1 234 567,89", false},
		{"{{money big}}", "ar", "١٬٢٣٤٬٥٦٧٫٨٩", true},
		{"{{money big}}", "ur", "۱٬۲۳۴٬۵۶۷٫۸۹", true},
		{"{{money big}}", "ur", "1,234,567.89", false},
		{"{{qty q}}", "en", "2.5", false},
		{"{{qty k}}", "en", "1,000", false},
		{"{{qty tiny}}", "en", "0", false},
		{`{{qty w uom="kg"}}`, "en", "6.35 kg", false},
		{"{{qty q decimals=2}}", "en", "2.50", false},
		{"{{qty q}}", "de", "2,5", false},
		{"{{num big decimals=1}}", "en", "1234567.9", false},
		{"{{sum 1 2 s}}", "en", "15.5", false},
	}
	for _, c := range cases {
		got := mustRender(t, c.src, data, &RenderOptions{Locale: c.locale, NativeDigits: c.native})
		if got != c.want {
			t.Errorf("%s [%s]: got %q want %q", c.src, c.locale, got, c.want)
		}
	}
	tpl, _ := Parse("t", "{{money name}}")
	if _, err := tpl.Render(map[string]any{"name": "abc"}, nil); err == nil || !strings.Contains(err.Error(), "not a number") {
		t.Fatalf("money of text: %v", err)
	}
}

func TestDatesTextAndOtherHelpers(t *testing.T) {
	ts := time.Date(2027, 1, 15, 14, 30, 5, 0, time.UTC)
	data := map[string]any{
		"date": ts, "s": "2027-01-15", "name": "Rahim Store", "n": decimal.RequireFromString("1250.5"),
		"lines": []any{map[string]any{"t": decimal.NewFromInt(10)}, map[string]any{"t": decimal.RequireFromString("2.5")}, map[string]any{"x": 1}},
	}
	cases := []struct{ src, want string }{
		{"{{date date}}", "15 Jan 2027"},
		{`{{date date format="dd/MM/yyyy"}}`, "15/01/2027"},
		{`{{date s format="yyyy-MM-dd EEE"}}`, "2027-01-15 Fri"},
		{"{{datetime date}}", "15 Jan 2027 14:30"},
		{`{{datetime date format="hh:mm a 'on' d MMMM"}}`, "02:30 PM on 15 January"},
		{"{{date}}", "15 Jan 2027"}, // a helper name alone is a field
		{"{{upper name}}|{{lower name}}", "RAHIM STORE|rahim store"},
		{"[{{pad name 14}}]", "[Rahim Store   ]"},
		{"[{{pad name -14}}]", "[   Rahim Store]"},
		{`[{{pad name 15 align="center" char="*"}}]`, "[**Rahim Store**]"},
		{"[{{pad name 5}}]", "[Rahim]"},
		{"{{truncate name 6}}", "Rahim…"},
		{"{{truncate name 60}}", "Rahim Store"},
		{`{{sum lines "t"}}`, "12.5"},
		{"{{count lines}}", "3"},
		{"{{words n}}", "One thousand two hundred fifty and 50/100 only"},
		{`{{words n currency="PKR"}}`, "PKR One thousand two hundred fifty and 50/100 only"},
		{`{{#if (gt "10" 9)}}num{{/if}}{{#if (gt "b" "a")}}str{{/if}}{{#if (lte n 1250.5)}}lte{{/if}}`, "numstrlte"},
		{`{{t "total"}}`, "Total"},
	}
	for _, c := range cases {
		if got := mustRender(t, c.src, data, nil); got != c.want {
			t.Errorf("%s: got %q want %q", c.src, got, c.want)
		}
	}
	if got := mustRender(t, `{{t "total"}}|{{t "nope"}}`, nil, &RenderOptions{Locale: "ur"}); got != "کل رقم|nope" {
		t.Errorf("urdu label: %q", got)
	}
	if got := mustRender(t, `{{t "total"}}`, nil, &RenderOptions{Locale: "ar-SA"}); got != "الإجمالي" {
		t.Errorf("arabic label: %q", got)
	}
	if got := mustRender(t, "{{date date}}", data, &RenderOptions{Locale: "ar", NativeDigits: true}); got != "١٥ Jan ٢٠٢٧" {
		t.Errorf("native digits in date: %q", got)
	}
	if AmountInWords(decimal.RequireFromString("1000000.05"), "") != "One million and 05/100 only" {
		t.Error(AmountInWords(decimal.RequireFromString("1000000.05"), ""))
	}
	if AmountInWords(decimal.Zero, "") != "Zero only" {
		t.Error(AmountInWords(decimal.Zero, ""))
	}
	if AmountInWords(decimal.RequireFromString("-21.9"), "") != "Minus twenty-one and 90/100 only" {
		t.Error(AmountInWords(decimal.RequireFromString("-21.9"), ""))
	}
}

func TestNormalizeStructs(t *testing.T) {
	type inner struct {
		Amount decimal.Decimal `json:"amount"`
	}
	type outer struct {
		Header
		Name   string  `json:"name"`
		Hidden string  `json:"-"`
		Items  []inner `json:"items"`
		Ptr    *inner  `json:"ptr"`
		Count  int     `json:"count"`
	}
	m := ToMap(outer{Header: Header{Company: Company{Name: "C"}}, Name: "n", Hidden: "h", Items: []inner{{decimal.NewFromInt(5)}}, Count: 3})
	if m["name"] != "n" || m["Hidden"] != nil || m["-"] != nil || m["ptr"] != nil {
		t.Fatalf("map: %#v", m)
	}
	if c, _ := m["company"].(map[string]any); c["name"] != "C" {
		t.Fatalf("embedded header was not flattened: %#v", m)
	}
	out := mustRender(t, "{{#each items}}{{money amount}}{{/each}}/{{count}}", m, nil)
	if out != "5.00/3" {
		t.Fatalf("struct render: %q", out)
	}
}
