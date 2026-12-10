package templates

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// HTTP serves the template and printing endpoints.
type HTTP struct {
	Svc *Service
	// PDF converts printed HTML. ERP_GOTENBERG_URL selects Gotenberg; unset, PDFs come back as HTML.
	PDF PDFRenderer
	// CountryCode is put in front of national phone numbers in WhatsApp links (ERP_WHATSAPP_COUNTRY_CODE, default 92).
	CountryCode string
}

// NewHTTP wires the module from the shared dependencies and the environment.
func NewHTTP(d httpx.Deps) *HTTP {
	cc := strings.TrimSpace(os.Getenv("ERP_WHATSAPP_COUNTRY_CODE"))
	if cc == "" {
		cc = "92"
	}
	return &HTTP{Svc: &Service{Pool: d.Pool}, PDF: NewPDFRenderer(os.Getenv("ERP_GOTENBERG_URL")), CountryCode: cc}
}

// Mount registers the endpoints on the /api/v1 router. It satisfies httpx.Module.
func Mount(r chi.Router, d httpx.Deps) { NewHTTP(d).mount(r) }

// Routes returns the endpoints as a router of their own, for mounting under an authenticated router.
func (h *HTTP) Routes() chi.Router {
	r := chi.NewRouter()
	h.mount(r)
	return r
}

func (h *HTTP) mount(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireCompany)
		r.Route("/print-templates", func(r chi.Router) {
			r.With(auth.Require(PermTemplateView)).Get("/", h.list)
			r.With(auth.Require(PermTemplateCreate)).Post("/", h.create)
			r.With(auth.Require(PermTemplateView)).Get("/builtin", h.builtin)
			r.With(auth.Require(PermTemplateView)).Post("/preview", h.previewNew)
			r.With(auth.Require(PermTemplateView)).Get("/{id}", h.get)
			r.With(auth.Require(PermTemplateEdit)).Patch("/{id}", h.update)
			r.With(auth.Require(PermTemplateDelete)).Delete("/{id}", h.delete)
			r.With(auth.Require(PermTemplateView)).Get("/{id}/versions", h.versions)
			r.With(auth.Require(PermTemplateEdit)).Post("/{id}/restore", h.restore)
			r.With(auth.Require(PermTemplateView)).Post("/{id}/preview", h.previewSaved)
		})
		r.With(auth.Require(PermTemplateView)).Get("/print-data/doc-types", h.docTypes)
		r.With(auth.Require(PermTemplateView)).Get("/print-data/{doc_type}/schema", h.schema)
		r.Post("/print", h.print)
		r.Post("/print/share", h.share)
		r.With(auth.Require(PermLabelPrint)).Post("/labels/print", h.labels)
	})
}

// ---- templates ----

func (h *HTTP) list(w http.ResponseWriter, r *http.Request) {
	branch, err := httpx.QueryUUID(r, "branch_id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	after, err := httpx.QueryUUID(r, "cursor")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	limit, err := httpx.Limit(r, 100, 200)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	q := r.URL.Query()
	items, next, err := h.Svc.List(r.Context(), ListFilter{DocType: q.Get("doc_type"), Paper: q.Get("paper"), BranchID: branch, After: after, Limit: limit})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.Page[TemplateSummary]{Items: items}
	if next != uuid.Nil {
		page.NextCursor = next.String()
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *HTTP) create(w http.ResponseWriter, r *http.Request) {
	var in TemplateInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	t, err := h.Svc.Create(r.Context(), in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, t)
}

func (h *HTTP) get(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	t, err := h.Svc.Get(r.Context(), id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, t)
}

func (h *HTTP) update(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var p TemplatePatch
	if err := httpx.Decode(w, r, &p); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if p.Version <= 0 {
		httpx.Error(w, r, versionRequired())
		return
	}
	t, err := h.Svc.Update(r.Context(), id, p)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, t)
}

func versionRequired() error {
	e := apperr.Validation("version_required", "Send the version of the template you read.")
	e.Fields = map[string]string{"version": "required"}
	return e
}

func (h *HTTP) delete(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	v, _ := strconv.Atoi(r.URL.Query().Get("version"))
	if v <= 0 {
		httpx.Error(w, r, versionRequired())
		return
	}
	if err := h.Svc.Delete(r.Context(), id, v); err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *HTTP) versions(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	vs, err := h.Svc.Versions(r.Context(), id)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": vs})
}

func (h *HTTP) restore(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var in struct {
		Version     int `json:"version"`
		FromVersion int `json:"from_version"`
	}
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if in.Version <= 0 || in.FromVersion <= 0 {
		httpx.Error(w, r, versionRequired())
		return
	}
	t, err := h.Svc.Restore(r.Context(), id, in.Version, in.FromVersion)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, t)
}

func (h *HTTP) builtin(w http.ResponseWriter, r *http.Request) {
	docType, paper := r.URL.Query().Get("doc_type"), r.URL.Query().Get("paper")
	if paper == "" {
		paper = DefaultPaper(docType)
	}
	src, css, ok := BuiltinTemplate(docType, paper)
	if !ok {
		httpx.Error(w, r, apperr.NotFound("A built-in template for this document type and paper"))
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"doc_type": docType, "paper": paper, "html": src, "css": css,
		"note": "The css shown is the built-in style sheet for this paper; it is always included, so a copy needs only its own changes."})
}

func (h *HTTP) previewNew(w http.ResponseWriter, r *http.Request) {
	var in PreviewInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	in.TemplateID = uuid.Nil
	h.preview(w, r, in)
}

func (h *HTTP) previewSaved(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var in PreviewInput
	if r.ContentLength != 0 {
		if err := httpx.Decode(w, r, &in); err != nil {
			httpx.Error(w, r, err)
			return
		}
	}
	in.TemplateID = id
	h.preview(w, r, in)
}

func (h *HTTP) preview(w http.ResponseWriter, r *http.Request, in PreviewInput) {
	out, err := h.Svc.Preview(r.Context(), in)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	writeFile(w, "text/html; charset=utf-8", "preview.html", []byte(out))
}

func (h *HTTP) docTypes(w http.ResponseWriter, _ *http.Request) {
	httpx.JSON(w, http.StatusOK, map[string]any{
		"doc_types": DocTypes(), "papers": Papers(), "locales": Locales(), "helpers": HelperNames(), "partials": BuiltinPartials(),
	})
}

func (h *HTTP) schema(w http.ResponseWriter, r *http.Request) {
	docType := chi.URLParam(r, "doc_type")
	fields, ok := Schema(docType)
	if !ok {
		httpx.Error(w, r, apperr.NotFound("The document type"))
		return
	}
	locale := r.URL.Query().Get("locale")
	sample, _ := SampleData(docType, locale)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"doc_type": docType, "fields": fields, "sample": sample, "helpers": HelperNames(), "partials": BuiltinPartials(),
		"labels": LabelSet(locale), "default_paper": DefaultPaper(docType),
	})
}

// ---- printing ----

func checkPrint(ctx context.Context, docType string) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	perms := printPerms[docType]
	if len(perms) == 0 {
		return apperr.Validation("bad_doc_type", "Document type %q cannot be printed.", docType)
	}
	for _, p := range perms {
		if id.Can(p) {
			return nil
		}
	}
	return apperr.Forbidden("forbidden", "You do not have permission to print this document.")
}

type printRequest struct {
	DocType    string    `json:"doc_type"`
	ID         uuid.UUID `json:"id"`
	Paper      string    `json:"paper"`
	TemplateID uuid.UUID `json:"template_id"`
	Locale     string    `json:"locale"`
	Output     string    `json:"output"` // html (default), pdf, escpos
	Copies     int       `json:"copies"`
	Reprint    bool      `json:"reprint"`
	// ESC/POS only.
	Width      int    `json:"width"`
	CodePage   string `json:"code_page"`
	OpenDrawer bool   `json:"open_drawer"`
}

// loadData reads a document through its loader and marks reprints. It returns the loader's value
// and its map form.
func loadData(ctx context.Context, tx pgx.Tx, docType string, id uuid.UUID, reprint bool) (any, map[string]any, error) {
	if id == uuid.Nil {
		e := apperr.Validation("id_required", "Send the id of the document to print.")
		e.Fields = map[string]string{"id": "required"}
		return nil, nil, e
	}
	load, ok := LoaderFor(docType)
	if !ok {
		return nil, nil, apperr.Validation("not_printable_yet", "Printing %s by id is not available yet.", docType)
	}
	v, err := load(ctx, tx, id)
	if err != nil {
		return nil, nil, err
	}
	m := ToMap(v)
	if reprint {
		m["copy"] = Label(fmt.Sprint(m["locale"]), "duplicate")
	}
	return v, m, nil
}

// asDocument reads a loader value as the trade document contract.
func asDocument(v any) (Document, error) {
	switch d := v.(type) {
	case Document:
		return d, nil
	case *Document:
		return *d, nil
	}
	var doc Document
	b, err := json.Marshal(v)
	if err == nil {
		err = json.Unmarshal(b, &doc)
	}
	if err != nil {
		return doc, apperr.Validation("bad_print_data", "The document data does not match the receipt contract: %s", err.Error())
	}
	return doc, nil
}

func branchOf(m map[string]any) uuid.UUID {
	if b, ok := m["branch"].(map[string]any); ok {
		if s, _ := b["id"].(string); s != "" {
			if id, err := uuid.Parse(s); err == nil {
				return id
			}
		}
	}
	return uuid.Nil
}

func (h *HTTP) print(w http.ResponseWriter, r *http.Request) {
	var in printRequest
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := checkPrint(r.Context(), in.DocType); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if in.Output == "" {
		in.Output = "html"
	}
	if in.Output != "html" && in.Output != "pdf" && in.Output != "escpos" {
		httpx.Error(w, r, apperr.Validation("bad_output", "output must be html, pdf or escpos"))
		return
	}
	if in.Output == "escpos" && !isTradeDoc(in.DocType) {
		httpx.Error(w, r, apperr.Validation("bad_output", "ESC/POS printing is available for receipts and invoices; print %s as html or pdf", in.DocType))
		return
	}
	var (
		out  Rendered
		raw  any
		data map[string]any
	)
	err := tenancy.WithTx(r.Context(), h.Svc.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if raw, data, err = loadData(ctx, tx, in.DocType, in.ID, in.Reprint); err != nil {
			return err
		}
		if in.Output != "escpos" {
			out, err = RenderDoc(ctx, tx, RenderRequest{DocType: in.DocType, Paper: in.Paper, BranchID: branchOf(data), TemplateID: in.TemplateID, Locale: in.Locale, Data: data})
			if err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, in.DocType, in.ID, audit.ActionPrint, nil, map[string]any{
			"output": in.Output, "paper": out.Paper, "template_id": out.TemplateID, "template_source": out.Source, "copies": max(in.Copies, 1), "reprint": in.Reprint,
		})
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	docNo, _ := data["doc_no"].(string)
	switch in.Output {
	case "escpos":
		doc, err := asDocument(raw)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		cp, ok := CodePageByName(in.CodePage)
		if !ok {
			httpx.Error(w, r, apperr.Validation("bad_code_page", "code_page must be cp437, cp1252 or utf8"))
			return
		}
		width := in.Width
		if width <= 0 {
			width = Chars80mm
			if in.Paper == PaperThermal58 {
				width = Chars58mm
			}
		}
		job := ReceiptESCPOS(doc, ESCPOSOptions{Width: clamp(width, 24, 64), CodePage: cp, OpenDrawer: in.OpenDrawer, Copies: in.Copies})
		writeFile(w, "application/octet-stream", firstNonEmpty(docNo, "receipt")+".bin", job)
	case "pdf":
		body, err := h.PDF.RenderPDF(r.Context(), out.HTML, out.Paper)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		writeFile(w, h.PDF.ContentType(), firstNonEmpty(docNo, "document")+extFor(h.PDF.ContentType()), body)
	default:
		writeFile(w, "text/html; charset=utf-8", firstNonEmpty(docNo, "document")+".html", []byte(out.HTML))
	}
}

type shareRequest struct {
	DocType string    `json:"doc_type"`
	ID      uuid.UUID `json:"id"`
	Channel string    `json:"channel"` // whatsapp or email
	To      string    `json:"to"`      // phone or comma-separated e-mail addresses; empty uses the party's
	Paper   string    `json:"paper"`
	Message string    `json:"message"`
}

func partyOf(m map[string]any) map[string]any {
	for _, k := range []string{"customer", "party", "vendor", "employee"} {
		if p, ok := m[k].(map[string]any); ok {
			if n, _ := p["name"].(string); n != "" {
				return p
			}
		}
	}
	return map[string]any{}
}

func (h *HTTP) share(w http.ResponseWriter, r *http.Request) {
	var in shareRequest
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := checkPrint(r.Context(), in.DocType); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if in.Channel != "whatsapp" && in.Channel != "email" {
		httpx.Error(w, r, apperr.Validation("bad_channel", "channel must be whatsapp or email"))
		return
	}
	var (
		out  Rendered
		data map[string]any
	)
	err := tenancy.WithTx(r.Context(), h.Svc.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if _, data, err = loadData(ctx, tx, in.DocType, in.ID, false); err != nil {
			return err
		}
		if in.Channel == "email" {
			if out, err = RenderDoc(ctx, tx, RenderRequest{DocType: in.DocType, Paper: firstNonEmpty(in.Paper, PaperA4), BranchID: branchOf(data), Data: data}); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, in.DocType, in.ID, audit.ActionExport, nil, map[string]any{"channel": in.Channel, "to": in.To})
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	company, _ := data["company"].(map[string]any)
	companyName, _ := company["name"].(string)
	currency, _ := company["currency"].(string)
	docNo, _ := data["doc_no"].(string)
	label := Label(fmt.Sprint(data["locale"]), docLabelKeys[in.DocType])
	if t, _ := data["title"].(string); t != "" {
		label = t
	}
	amount, ok := toDecimal(data["total"])
	if !ok {
		amount, _ = toDecimal(data["amount"])
	}
	msg := in.Message
	if msg == "" {
		msg = ShareMessage(label, docNo, companyName, amount, currency)
	}
	party := partyOf(data)
	if in.Channel == "whatsapp" {
		phone := firstNonEmpty(in.To, fmt.Sprint(nz(party["phone"])))
		link, err := WhatsAppLink(phone, h.CountryCode, msg)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"channel": "whatsapp", "url": link, "message": msg})
		return
	}
	file, err := h.PDF.RenderPDF(r.Context(), out.HTML, out.Paper)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	to := strings.Split(firstNonEmpty(in.To, fmt.Sprint(nz(party["email"]))), ",")
	payload, err := BuildEmail(to, label, docNo, companyName, msg, file, h.PDF.ContentType())
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"channel": "email", "email": payload})
}

func nz(v any) any {
	if v == nil {
		return ""
	}
	return v
}

type labelsRequest struct {
	Items      []LabelItem `json:"items"`
	BranchID   uuid.UUID   `json:"branch_id"`
	Paper      string      `json:"paper"`
	TemplateID uuid.UUID   `json:"template_id"`
	Locale     string      `json:"locale"`
	Output     string      `json:"output"` // html (default) or pdf
}

func (h *HTTP) labels(w http.ResponseWriter, r *http.Request) {
	var in labelsRequest
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	total := 0
	for i, it := range in.Items {
		if strings.TrimSpace(it.Name) == "" || it.Copies < 0 || it.Copies > 500 {
			e := apperr.Validation("bad_label", "Label %d needs a name and 0 to 500 copies.", i+1)
			e.Fields = map[string]string{fmt.Sprintf("items[%d]", i): "name required, copies 0–500"}
			httpx.Error(w, r, e)
			return
		}
		total += max(it.Copies, 1)
	}
	if len(in.Items) == 0 || total > 500 {
		httpx.Error(w, r, apperr.Validation("bad_labels", "Print 1 to 500 labels at a time."))
		return
	}
	if in.Output == "" {
		in.Output = "html"
	}
	if in.Output != "html" && in.Output != "pdf" {
		httpx.Error(w, r, apperr.Validation("bad_output", "output must be html or pdf"))
		return
	}
	who, _ := tenancy.From(r.Context())
	var out Rendered
	err := tenancy.WithTx(r.Context(), h.Svc.Pool, func(ctx context.Context, tx pgx.Tx) error {
		head, err := CompanyHeader(ctx, tx, who.CompanyID, in.BranchID)
		if err != nil {
			return err
		}
		if in.Locale != "" {
			head.Locale = in.Locale
		}
		out, err = RenderDoc(ctx, tx, RenderRequest{DocType: DocLabel, Paper: firstNonEmpty(in.Paper, PaperLabel), BranchID: in.BranchID,
			TemplateID: in.TemplateID, Data: Labels{Header: head, DocType: DocLabel, Items: in.Items}})
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, DocLabel, uuid.Nil, audit.ActionPrint, nil, map[string]any{"labels": total, "paper": out.Paper, "template_id": out.TemplateID})
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if in.Output == "pdf" {
		body, err := h.PDF.RenderPDF(r.Context(), out.HTML, out.Paper)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		writeFile(w, h.PDF.ContentType(), "labels"+extFor(h.PDF.ContentType()), body)
		return
	}
	writeFile(w, "text/html; charset=utf-8", "labels.html", []byte(out.HTML))
}

func extFor(contentType string) string {
	if strings.HasPrefix(contentType, "application/pdf") {
		return ".pdf"
	}
	return ".html"
}

// writeFile sends a printed document. HTML is locked down: no scripts, no plugins, no network
// except images, and it runs sandboxed when opened directly.
func writeFile(w http.ResponseWriter, contentType, filename string, body []byte) {
	name := strings.Map(func(r rune) rune {
		if r < 32 || r > 126 || strings.ContainsRune(`"\/:;`, r) {
			return '-'
		}
		return r
	}, filename)
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", `inline; filename="`+name+`"`)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if strings.HasPrefix(contentType, "text/html") {
		h.Set("Content-Security-Policy", "default-src 'none'; img-src https: http: data:; style-src 'unsafe-inline'; font-src data:; sandbox")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
