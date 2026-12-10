package templates

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/apperr"
)

// expandLabelCopies repeats each label item "copies" times (at least once; 500 labels at most).
func expandLabelCopies(m map[string]any) {
	items, ok := m["items"].([]any)
	if !ok {
		return
	}
	out := make([]any, 0, len(items))
	for _, it := range items {
		n := 1
		if im, ok := it.(map[string]any); ok {
			if c, ok := toDecimal(im["copies"]); ok && c.IntPart() > 1 {
				n = int(min(c.IntPart(), 500))
			}
		}
		for i := 0; i < n && len(out) < 500; i++ {
			out = append(out, it)
		}
	}
	m["items"] = out
}

// ---- PDF ----

// PDFRenderer turns a rendered HTML document into the file sent to the user.
type PDFRenderer interface {
	// RenderPDF converts html for the given paper.
	RenderPDF(ctx context.Context, html, paper string) ([]byte, error)
	// ContentType is the media type RenderPDF produces.
	ContentType() string
}

// NewPDFRenderer returns a Gotenberg renderer when url is set, else the HTML fallback.
func NewPDFRenderer(gotenbergURL string) PDFRenderer {
	if strings.TrimSpace(gotenbergURL) == "" {
		return HTMLFallback{}
	}
	return &Gotenberg{URL: strings.TrimRight(gotenbergURL, "/")}
}

// HTMLFallback is the development renderer: there is no PDF service on a machine without Docker,
// so it returns the print-ready HTML itself (the browser prints it, or saves it as PDF).
type HTMLFallback struct{}

// RenderPDF returns html unchanged.
func (HTMLFallback) RenderPDF(_ context.Context, html, _ string) ([]byte, error) {
	return []byte(html), nil
}

// ContentType is text/html.
func (HTMLFallback) ContentType() string { return "text/html; charset=utf-8" }

// Gotenberg converts HTML with a Gotenberg 8 server (Chromium route).
type Gotenberg struct {
	URL    string       // for example http://gotenberg:3000
	Client *http.Client // nil uses a client with a 30 s timeout
}

// ContentType is application/pdf.
func (g *Gotenberg) ContentType() string { return "application/pdf" }

// MaxPDFBytes caps the size of a PDF read back from the service.
const MaxPDFBytes = 50 << 20

// RenderPDF posts the document to /forms/chromium/convert/html. A4, Letter and label pages take
// their size from the CSS @page rule; thermal rolls are printed as one long page of the roll width.
func (g *Gotenberg) RenderPDF(ctx context.Context, html, paper string) ([]byte, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	fw, err := w.CreateFormFile("files", "index.html")
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(fw, html); err != nil {
		return nil, err
	}
	fields := map[string]string{"printBackground": "true", "marginTop": "0", "marginBottom": "0", "marginLeft": "0", "marginRight": "0"}
	switch paper {
	case PaperThermal58, PaperThermal80:
		fields["paperWidth"] = map[string]string{PaperThermal58: "58mm", PaperThermal80: "80mm"}[paper]
		fields["paperHeight"] = "297mm"
		fields["singlePage"] = "true"
		fields["preferCssPageSize"] = "false"
	default:
		fields["preferCssPageSize"] = "true"
	}
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.URL+"/forms/chromium/convert/html", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, pdfUnavailable(err.Error())
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, MaxPDFBytes+1))
	if err != nil {
		return nil, pdfUnavailable(err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, pdfUnavailable(fmt.Sprintf("status %d: %s", resp.StatusCode, msg))
	}
	if len(out) > MaxPDFBytes {
		return nil, pdfUnavailable("the PDF is too large")
	}
	if !bytes.HasPrefix(out, []byte("%PDF")) {
		return nil, pdfUnavailable("the response is not a PDF")
	}
	return out, nil
}

func pdfUnavailable(detail string) error {
	return &apperr.Error{Status: http.StatusServiceUnavailable, Code: "pdf_unavailable", Title: "PDF service unavailable",
		Detail: "The PDF could not be made (" + detail + "). Print the HTML version instead."}
}

// ---- sharing ----

// WhatsAppLink builds a click-to-chat link (https://wa.me/<number>?text=…). phone may be written
// with spaces, dashes, a leading + or 00; a national number starting with 0 gets countryCode
// (digits only, e.g. "92") in place of the 0.
func WhatsAppLink(phone, countryCode, message string) (string, error) {
	p := strings.TrimSpace(phone)
	intl := strings.HasPrefix(p, "+")
	var digits strings.Builder
	for _, c := range p {
		if c >= '0' && c <= '9' {
			digits.WriteRune(c)
		} else if !strings.ContainsRune(" -().+/", c) {
			return "", apperr.Validation("bad_phone", "%q is not a phone number", phone)
		}
	}
	n := digits.String()
	switch {
	case intl:
	case strings.HasPrefix(n, "00"):
		n = n[2:]
	case strings.HasPrefix(n, "0"):
		cc := strings.TrimLeft(strings.TrimPrefix(countryCode, "+"), "0")
		if cc == "" {
			return "", apperr.Validation("bad_phone", "%q has no country code", phone)
		}
		n = cc + n[1:]
	}
	if len(n) < 8 || len(n) > 15 {
		return "", apperr.Validation("bad_phone", "%q is not a full international phone number", phone)
	}
	u := "https://wa.me/" + n
	if message != "" {
		u += "?text=" + url.QueryEscape(message)
	}
	return u, nil
}

// ShareMessage is the short text sent with a shared document.
func ShareMessage(docLabel, docNo, companyName string, total decimal.Decimal, currency string) string {
	var sb strings.Builder
	sb.WriteString(strings.TrimSpace(docLabel + " " + docNo))
	if companyName != "" {
		sb.WriteString(" from " + companyName)
	}
	if !total.IsZero() {
		sb.WriteString(". Amount: ")
		if currency != "" {
			sb.WriteString(currency + " ")
		}
		sb.WriteString(formatNumber(total, 2, false, true, &RenderOptions{}))
	}
	sb.WriteString(".")
	return sb.String()
}

// Attachment is a file of an e-mail.
type Attachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Content     []byte `json:"content"` // base64 in JSON
}

// EmailPayload is a ready-to-send e-mail. The notification module sends it.
type EmailPayload struct {
	To          []string     `json:"to"`
	Subject     string       `json:"subject"`
	Text        string       `json:"text"`
	HTML        string       `json:"html"`
	Attachments []Attachment `json:"attachments"`
}

// BuildEmail prepares the e-mail of a printed document: the document is the attachment (PDF, or
// HTML when no PDF service is configured) and the body is a short message.
func BuildEmail(to []string, docLabel, docNo, companyName, message string, file []byte, contentType string) (EmailPayload, error) {
	var clean []string
	for _, a := range to {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		addr, err := mail.ParseAddress(a)
		if err != nil {
			return EmailPayload{}, apperr.Validation("bad_email", "%q is not an e-mail address", a)
		}
		clean = append(clean, addr.Address)
	}
	if len(clean) == 0 {
		return EmailPayload{}, apperr.Validation("bad_email", "There is no e-mail address to send to.")
	}
	if len(clean) > 20 {
		return EmailPayload{}, apperr.Validation("bad_email", "At most 20 recipients.")
	}
	subject := strings.TrimSpace(docLabel + " " + docNo)
	if companyName != "" {
		subject += " — " + companyName
	}
	ext := ".html"
	if strings.HasPrefix(contentType, "application/pdf") {
		ext = ".pdf"
	}
	name := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r == '"' || r < 32 {
			return '-'
		}
		return r
	}, firstNonEmpty(docNo, "document")) + ext
	text := message + "\n\nThe document is attached.\n" + companyName
	return EmailPayload{
		To: clean, Subject: subject, Text: text,
		HTML:        "<p>" + escapeText(message) + "</p><p>The document is attached.</p><p>" + escapeText(companyName) + "</p>",
		Attachments: []Attachment{{Filename: name, ContentType: contentType, Content: file}},
	}, nil
}

func escapeText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;").Replace(s)
}
