package templates

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

//go:embed defaults/*
var defaultsFS embed.FS

func mustDefault(name string) string {
	b, err := defaultsFS.ReadFile("defaults/" + name)
	if err != nil {
		panic(err) // the file is compiled in
	}
	return string(b)
}

var builtinPartialFiles = map[string]string{
	"company_header": "company_header.html",
	"party_block":    "party_block.html",
	"fiscal_qr":      "fiscal_qr.html",
}

// BuiltinPartials lists the partials every template can include with {{> name}}.
func BuiltinPartials() []string { return []string{"company_header", "fiscal_qr", "party_block"} }

var builtinCache sync.Map // file name → *Template

func builtinParsed(file string) (*Template, error) {
	if t, ok := builtinCache.Load(file); ok {
		return t.(*Template), nil
	}
	t, err := Parse("builtin/"+file, mustDefault(file))
	if err != nil {
		return nil, err
	}
	builtinCache.Store(file, t)
	return t, nil
}

func builtinPartial(name string) (*Template, bool) {
	file, ok := builtinPartialFiles[name]
	if !ok {
		return nil, false
	}
	t, err := builtinParsed(file)
	return t, err == nil
}

func isTradeDoc(docType string) bool {
	switch docType {
	case DocPOSReceipt, DocSalesInvoice, DocQuotation, DocSalesOrder, DocDeliveryNote, DocCreditNote,
		DocPurchaseOrder, DocGRN, DocPurchaseReturn, DocVendorBill:
		return true
	}
	return false
}

// builtinFile picks the built-in template file and style sheet for a document type and paper.
func builtinFile(docType, paper string) (file, css string, ok bool) {
	switch paper {
	case PaperThermal58, PaperThermal80:
		switch {
		case isTradeDoc(docType) && paper == PaperThermal58:
			return "pos_receipt_58.html", "thermal.css", true
		case isTradeDoc(docType):
			return "pos_receipt_80.html", "thermal.css", true
		case docType == DocPayment:
			return "payment_thermal.html", "thermal.css", true
		case docType == DocXReport || docType == DocZReport:
			return "shift_report_thermal.html", "thermal.css", true
		case docType == DocKOT:
			return "kot_thermal.html", "thermal.css", true
		case docType == DocPackingSlip:
			return "packing_slip_thermal.html", "thermal.css", true
		}
	case PaperA4, PaperLetter:
		switch {
		case isTradeDoc(docType):
			return "document_a4.html", "a4.css", true
		case docType == DocPayment:
			return "payment_a4.html", "a4.css", true
		case docType == DocStatement:
			return "statement_a4.html", "a4.css", true
		case docType == DocPayslip:
			return "payslip_a4.html", "a4.css", true
		case docType == DocPickList:
			return "pick_list_a4.html", "a4.css", true
		case docType == DocPackingSlip:
			return "packing_slip_a4.html", "a4.css", true
		}
	case PaperLabel:
		if docType == DocLabel {
			return "label.html", "label.css", true
		}
	}
	return "", "", false
}

// BuiltinTemplate returns the source of the built-in template for a document type and paper, so a
// company can copy it and change it. ok is false when there is none for that combination.
func BuiltinTemplate(docType, paper string) (htmlSrc, css string, ok bool) {
	file, cssFile, ok := builtinFile(docType, paper)
	if !ok {
		return "", "", false
	}
	return mustDefault(file), mustDefault(cssFile), true
}

// DefaultPaper returns the usual paper of a document type.
func DefaultPaper(docType string) string {
	for _, d := range docTypes {
		if d.DocType == docType {
			return d.DefaultPaper
		}
	}
	return PaperA4
}

var docLabelKeys = map[string]string{
	DocPOSReceipt: "receipt", DocSalesInvoice: "tax_invoice", DocQuotation: "quotation", DocSalesOrder: "sales_order",
	DocDeliveryNote: "delivery_note", DocCreditNote: "credit_note", DocPurchaseOrder: "purchase_order", DocGRN: "grn",
	DocPurchaseReturn: "purchase_return", DocPayment: "payment_receipt", DocStatement: "statement", DocPayslip: "payslip",
	DocPickList: "pick_list", DocLabel: "items", DocVendorBill: "vendor_bill",
	DocPackingSlip: "packing_slip", DocXReport: "x_report", DocZReport: "z_report", DocKOT: "kot",
}

func pageCSS(paper string) string {
	switch paper {
	case PaperThermal58:
		return "@page{size:58mm auto;margin:0}"
	case PaperThermal80:
		return "@page{size:80mm auto;margin:0}"
	case PaperLetter:
		return "@page{size:Letter;margin:12mm}"
	case PaperLabel:
		return "@page{size:50mm 25mm;margin:0}"
	}
	return "@page{size:A4;margin:12mm}"
}

// ---- safety checks ----

var (
	unsafeHTMLRe = regexp.MustCompile(`(?i)<\s*/?\s*(script|iframe|object|embed|link|meta|base|form|frame|frameset|applet)\b|javascript\s*:|vbscript\s*:|\son[a-z]+\s*=|data\s*:\s*text/html|srcdoc\s*=`)
	unsafeCSSRe  = regexp.MustCompile(`(?i)</|<!--|<\s*script|@import|expression\s*\(|javascript\s*:|behavior\s*:|-moz-binding`)
	colorRe      = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)
)

// UnsafeHTML reports the first construct in template source that could run code or load another
// page (script, iframe, event handler attributes, javascript: links). A print template never needs
// them. Empty means the source passed.
func UnsafeHTML(src string) string {
	return strings.TrimSpace(unsafeHTMLRe.FindString(src))
}

// UnsafeCSS is UnsafeHTML for style sheets: it finds anything that could close the style element
// or load remote rules.
func UnsafeCSS(css string) string {
	return strings.TrimSpace(unsafeCSSRe.FindString(css))
}

func safeLogoURL(u string) string {
	l := strings.ToLower(strings.TrimSpace(u))
	for _, p := range []string{"https://", "http://", "data:image/png", "data:image/jpeg", "data:image/gif", "data:image/webp", "/"} {
		if strings.HasPrefix(l, p) {
			return strings.TrimSpace(u)
		}
	}
	return ""
}

const defaultBrand = "#1f2937"

// ---- rendering a full document ----

// Source is one template to render: its body and style sheet plus how the page is set up.
type Source struct {
	DocType string
	Paper   string
	Locale  string
	RTL     bool
	Name    string // for error messages
	HTML    string
	CSS     string
	// BaseCSS is the built-in style sheet the body's class names rely on ("" for none). Stored
	// templates get the one that matches their paper.
	BaseCSS string
	// Partials finds extra partials (the company's own); built-in partials are always available.
	Partials func(name string) (*Template, bool)
}

func baseCSSFor(paper string) string {
	switch paper {
	case PaperThermal58, PaperThermal80:
		return mustDefault("thermal.css")
	case PaperLabel:
		return mustDefault("label.css")
	}
	return mustDefault("a4.css")
}

// RenderSource renders a template body against data and wraps it in a complete, print-ready HTML
// document: page size, direction, language, brand colour and style sheets. It does not touch the
// database, so it also serves previews of unsaved templates.
func RenderSource(src Source, data any) (string, error) {
	if src.Paper == "" {
		src.Paper = DefaultPaper(src.DocType)
	}
	if !ValidPaper(src.Paper) {
		return "", apperr.Validation("bad_paper", "paper %q is not known", src.Paper)
	}
	if bad := UnsafeCSS(src.CSS); bad != "" {
		return "", apperr.Validation("unsafe_css", "the style sheet contains %q, which is not allowed", bad)
	}
	tpl, err := Parse(firstNonEmpty(src.Name, "template"), src.HTML)
	if err != nil {
		return "", err
	}
	return renderParsed(src, tpl, data)
}

func renderParsed(src Source, tpl *Template, data any) (string, error) {
	m, _ := Normalize(data).(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	locale := src.Locale
	if locale == "" {
		locale, _ = m["locale"].(string)
	}
	if locale == "" {
		locale = "en"
	}
	rtl := src.RTL || IsRTL(locale)

	company, _ := m["company"].(map[string]any)
	brand := defaultBrand
	currency := ""
	if company != nil {
		c := make(map[string]any, len(company))
		for k, v := range company {
			c[k] = v
		}
		if s, _ := c["color"].(string); colorRe.MatchString(s) {
			brand = s
		} else {
			c["color"] = brand
		}
		if s, _ := c["logo_url"].(string); s != "" {
			c["logo_url"] = safeLogoURL(s)
		}
		currency, _ = c["currency"].(string)
		m["company"] = c
	}
	title, _ := m["title"].(string)
	label := title
	if key, ok := docLabelKeys[src.DocType]; ok && (title == "" || langOf(locale) != "en") {
		label = Label(locale, key)
	}
	if src.DocType == DocLabel {
		expandLabelCopies(m)
	}
	m["doc_label"] = label
	m["locale"] = locale
	m["rtl"] = rtl
	m["paper"] = src.Paper

	opt := &RenderOptions{
		Locale: locale, Currency: currency,
		Partials: func(name string) (*Template, bool) {
			if src.Partials != nil {
				if t, ok := src.Partials(name); ok {
					return t, true
				}
			}
			return builtinPartial(name)
		},
	}
	body, err := tpl.Render(m, opt)
	if err != nil {
		return "", err
	}

	docNo, _ := m["doc_no"].(string)
	dir := "ltr"
	if rtl {
		dir = "rtl"
	}
	var sb strings.Builder
	sb.Grow(len(body) + len(src.CSS) + 8192)
	fmt.Fprintf(&sb, "<!DOCTYPE html>\n<html lang=\"%s\" dir=\"%s\">\n<head>\n<meta charset=\"utf-8\">\n<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n<title>%s</title>\n<style>\n",
		html.EscapeString(locale), dir, html.EscapeString(strings.TrimSpace(label+" "+docNo)))
	sb.WriteString(pageCSS(src.Paper))
	fmt.Fprintf(&sb, "\n:root{--brand:%s}\n", brand)
	sb.WriteString(mustDefault("base.css"))
	if src.BaseCSS != "" {
		sb.WriteString(src.BaseCSS)
	}
	if src.CSS != "" {
		sb.WriteString("\n")
		sb.WriteString(src.CSS)
	}
	fmt.Fprintf(&sb, "\n</style>\n</head>\n<body class=\"paper-%s doc-%s\">\n", src.Paper, strings.NewReplacer(".", "-", "_", "-").Replace(src.DocType))
	sb.WriteString(body)
	sb.WriteString("\n</body>\n</html>\n")
	if sb.Len() > MaxOutputBytes {
		return "", apperr.Validation("output_too_large", "the printed document is larger than %d bytes", MaxOutputBytes)
	}
	return sb.String(), nil
}

// RenderBuiltin renders the built-in template of a document type and paper, without the database.
func RenderBuiltin(docType, paper, locale string, data any) (string, error) {
	if paper == "" {
		paper = DefaultPaper(docType)
	}
	file, cssFile, ok := builtinFile(docType, paper)
	if !ok {
		return "", apperr.Validation("no_template", "there is no built-in template for %s on %s paper", docType, paper)
	}
	tpl, err := builtinParsed(file)
	if err != nil {
		return "", err
	}
	return renderParsed(Source{DocType: docType, Paper: paper, Locale: locale, Name: "builtin/" + file, BaseCSS: mustDefault(cssFile)}, tpl, data)
}

// RenderRequest asks for a document to be rendered with the template that applies.
type RenderRequest struct {
	DocType    string
	Paper      string    // "" uses the document type's usual paper
	CompanyID  uuid.UUID // Nil uses the caller's active company
	BranchID   uuid.UUID // Nil skips branch templates
	TemplateID uuid.UUID // a specific stored template instead of the default
	Locale     string    // overrides the template's language
	Data       any
}

// Rendered is a finished document and where its template came from.
type Rendered struct {
	HTML         string    `json:"html"`
	Source       string    `json:"source"` // branch, company or builtin
	TemplateID   uuid.UUID `json:"template_id"`
	TemplateName string    `json:"template_name"`
	Paper        string    `json:"paper"`
	Locale       string    `json:"locale"`
	RTL          bool      `json:"rtl"`
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// Render renders data with the template that applies to the caller's company: the branch default,
// else the company default, else the built-in template. The branch is read from data
// (branch.id). The result is a complete HTML document ready to print or to turn into a PDF.
func Render(ctx context.Context, tx pgx.Tx, docType, paper string, data any) (string, error) {
	req := RenderRequest{DocType: docType, Paper: paper, Data: data}
	if m, ok := Normalize(data).(map[string]any); ok {
		req.Data = m
		if b, ok := m["branch"].(map[string]any); ok {
			if s, _ := b["id"].(string); s != "" {
				if id, err := uuid.Parse(s); err == nil {
					req.BranchID = id
				}
			}
		}
	}
	out, err := RenderDoc(ctx, tx, req)
	return out.HTML, err
}

// RenderDoc is Render with every choice explicit.
func RenderDoc(ctx context.Context, tx pgx.Tx, req RenderRequest) (Rendered, error) {
	if !ValidDocType(req.DocType) || req.DocType == DocPartial {
		return Rendered{}, apperr.Validation("bad_doc_type", "document type %q cannot be printed", req.DocType)
	}
	if req.Paper == "" {
		req.Paper = DefaultPaper(req.DocType)
	}
	if !ValidPaper(req.Paper) {
		return Rendered{}, apperr.Validation("bad_paper", "paper %q is not known", req.Paper)
	}
	if req.CompanyID == uuid.Nil {
		id, _ := tenancy.From(ctx)
		req.CompanyID = id.CompanyID
	}
	if req.CompanyID == uuid.Nil {
		return Rendered{}, apperr.Validation("company_required", "the active company is not set")
	}

	var (
		st       PrintTemplate
		found    bool
		err      error
		branchID *uuid.UUID
	)
	if req.TemplateID != uuid.Nil {
		st, err = getTemplate(ctx, tx, req.CompanyID, req.TemplateID)
		if err != nil {
			return Rendered{}, err
		}
		if st.DocType != req.DocType {
			return Rendered{}, apperr.Validation("wrong_template", "template %q is for %s, not %s", st.Name, st.DocType, req.DocType)
		}
		found = true
		req.Paper = st.Paper
	} else {
		row := tx.QueryRow(ctx, `
			SELECT `+templateCols+`
			FROM core.print_templates
			WHERE company_id = $1 AND doc_type = $2 AND paper = $3 AND is_default AND deleted_at IS NULL
			  AND (branch_id IS NULL OR branch_id = $4::uuid)
			ORDER BY (branch_id IS NULL)
			LIMIT 1`, req.CompanyID, req.DocType, req.Paper, nullUUID(req.BranchID))
		st, err = scanTemplate(row)
		switch {
		case err == nil:
			found = true
		case !errors.Is(err, pgx.ErrNoRows):
			return Rendered{}, err
		}
	}

	if !found {
		locale := req.Locale
		h, err := RenderBuiltin(req.DocType, req.Paper, locale, req.Data)
		if err != nil {
			return Rendered{}, asValidation(err, "data")
		}
		if locale == "" {
			if m, ok := Normalize(req.Data).(map[string]any); ok {
				locale, _ = m["locale"].(string)
			}
		}
		if locale == "" {
			locale = "en"
		}
		return Rendered{HTML: h, Source: "builtin", TemplateName: "Built-in", Paper: req.Paper, Locale: locale, RTL: IsRTL(locale)}, nil
	}

	branchID = st.BranchID
	if branchID == nil {
		branchID = nullUUID(req.BranchID)
	}
	src := Source{
		DocType: req.DocType, Paper: st.Paper, Locale: firstNonEmpty(req.Locale, st.Locale), RTL: st.RTL && req.Locale == "",
		Name: st.Name, HTML: st.HTML, CSS: st.CSS, BaseCSS: baseCSSFor(st.Paper),
		Partials: companyPartials(ctx, tx, req.CompanyID, branchID, st.Paper),
	}
	h, err := RenderSource(src, req.Data)
	if err != nil {
		return Rendered{}, asValidation(err, "html")
	}
	out := Rendered{HTML: h, Source: "company", TemplateID: st.ID, TemplateName: st.Name, Paper: st.Paper, Locale: src.Locale, RTL: src.RTL || IsRTL(src.Locale)}
	if st.BranchID != nil {
		out.Source = "branch"
	}
	return out, nil
}

// companyPartials returns a lookup of the company's own partials. They are read once, on the first
// lookup. A branch partial wins over a company one, and one for the same paper wins over one for
// another paper. A partial that no longer parses is skipped (it was valid when it was saved).
func companyPartials(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, branchID *uuid.UUID, paper string) func(string) (*Template, bool) {
	var (
		loaded bool
		set    map[string]*Template
	)
	return func(name string) (*Template, bool) {
		if !loaded {
			loaded = true
			set = map[string]*Template{}
			rows, err := tx.Query(ctx, `
				SELECT name, html
				FROM core.print_templates
				WHERE company_id = $1 AND doc_type = 'partial' AND deleted_at IS NULL AND (branch_id IS NULL OR branch_id = $2::uuid)
				ORDER BY (branch_id IS NULL) DESC, (paper = $3), updated_at`, companyID, branchID, paper)
			if err != nil {
				return nil, false
			}
			defer rows.Close()
			for rows.Next() {
				var n, h string
				if rows.Scan(&n, &h) != nil {
					continue
				}
				if t, err := Parse("partial/"+n, h); err == nil {
					set[n] = t // later rows are more specific and replace earlier ones
				}
			}
		}
		t, ok := set[name]
		return t, ok
	}
}
