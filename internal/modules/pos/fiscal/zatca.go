package fiscal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/erp/erp/internal/shared/dec"
)

// ZATCA Fatoora (Saudi Arabia), phase 2 reporting of simplified tax invoices (B2C): the receipt is
// written as a UBL 2.1 invoice, hashed (SHA-256) and reported within 24 hours.
//
//	POST {endpoint}/invoices/reporting/single
//	Authorization: Basic base64(binarySecurityToken:secret)   Accept-Version: V2   Clearance-Status: 0
//	{"invoiceHash": "<base64 SHA-256 of the XML>", "uuid": "<invoice uuid>", "invoice": "<base64 XML>"}
//	→ 200/202 {"validationResults": {"status": "PASS" | "WARNING", ...}, "reportingStatus": "REPORTED"}
//	→ 400     {"validationResults": {"status": "ERROR", "errorMessages": [...]}, "reportingStatus": "NOT_REPORTED"}
//
// The QR on the receipt is the TLV (tag, length, UTF-8 value) list base64-encoded: 1 seller name,
// 2 VAT number, 3 time stamp, 4 total with VAT, 5 VAT total, 6 invoice hash.
//
// Not done here (ADR-0021): the XAdES signature with the EGS unit's private key and the signature
// tags 7–9 of the QR. The adapter reports to the endpoint configured, which in development is the
// simulation portal or the mock.
type ZATCA struct{ cfg Config }

// Code implements Provider.
func (*ZATCA) Code() string { return ProviderZATCA }

// ZATCARequest is the reporting request body.
type ZATCARequest struct {
	InvoiceHash string `json:"invoiceHash"`
	UUID        string `json:"uuid"`
	Invoice     string `json:"invoice"`
}

// ZATCAResponse is the reporting answer.
type ZATCAResponse struct {
	ValidationResults struct {
		Status          string            `json:"status"`
		InfoMessages    []json.RawMessage `json:"infoMessages"`
		WarningMessages []json.RawMessage `json:"warningMessages"`
		ErrorMessages   []json.RawMessage `json:"errorMessages"`
	} `json:"validationResults"`
	ReportingStatus string `json:"reportingStatus"`
}

// ZATCAFirstPIH is the previous-invoice hash of the first invoice of an EGS unit: base64 of the
// hex SHA-256 of "0".
var ZATCAFirstPIH = func() string {
	h := sha256.Sum256([]byte("0"))
	return base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(h[:])))
}()

func esc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func amt(d dec.Decimal) string { return d.StringFixed(2) }

// BuildZATCAXML writes inv as a UBL 2.1 simplified tax invoice.
func BuildZATCAXML(c Config, inv Invoice) []byte {
	c = c.forInvoice(inv)
	cur := inv.Currency
	if cur == "" {
		cur = "SAR"
	}
	pih := inv.PrevHash
	if pih == "" {
		pih = ZATCAFirstPIH
	}
	var b strings.Builder
	w := func(s ...string) {
		for _, x := range s {
			b.WriteString(x)
		}
	}
	w(`<?xml version="1.0" encoding="UTF-8"?>`, "\n")
	w(`<Invoice xmlns="urn:oasis:names:specification:ubl:schema:xsd:Invoice-2"`,
		` xmlns:cac="urn:oasis:names:specification:ubl:schema:xsd:CommonAggregateComponents-2"`,
		` xmlns:cbc="urn:oasis:names:specification:ubl:schema:xsd:CommonBasicComponents-2">`)
	w(`<cbc:ProfileID>reporting:1.0</cbc:ProfileID>`)
	w(`<cbc:ID>`, esc(inv.DocNo), `</cbc:ID>`)
	w(`<cbc:UUID>`, inv.ID.String(), `</cbc:UUID>`)
	w(`<cbc:IssueDate>`, inv.IssuedAt.UTC().Format("2006-01-02"), `</cbc:IssueDate>`)
	w(`<cbc:IssueTime>`, inv.IssuedAt.UTC().Format("15:04:05"), `</cbc:IssueTime>`)
	w(`<cbc:InvoiceTypeCode name="0200000">388</cbc:InvoiceTypeCode>`)
	w(`<cbc:DocumentCurrencyCode>`, esc(cur), `</cbc:DocumentCurrencyCode>`)
	w(`<cbc:TaxCurrencyCode>`, esc(cur), `</cbc:TaxCurrencyCode>`)
	w(`<cac:AdditionalDocumentReference><cbc:ID>ICV</cbc:ID><cbc:UUID>`, strconv.FormatInt(inv.Counter, 10), `</cbc:UUID></cac:AdditionalDocumentReference>`)
	w(`<cac:AdditionalDocumentReference><cbc:ID>PIH</cbc:ID><cac:Attachment><cbc:EmbeddedDocumentBinaryObject mimeCode="text/plain">`,
		esc(pih), `</cbc:EmbeddedDocumentBinaryObject></cac:Attachment></cac:AdditionalDocumentReference>`)
	w(`<cac:AccountingSupplierParty><cac:Party><cac:PartyTaxScheme><cbc:CompanyID>`, esc(c.SellerTaxID),
		`</cbc:CompanyID><cac:TaxScheme><cbc:ID>VAT</cbc:ID></cac:TaxScheme></cac:PartyTaxScheme>`,
		`<cac:PartyLegalEntity><cbc:RegistrationName>`, esc(c.SellerName), `</cbc:RegistrationName></cac:PartyLegalEntity></cac:Party></cac:AccountingSupplierParty>`)
	w(`<cac:AccountingCustomerParty><cac:Party><cac:PartyLegalEntity><cbc:RegistrationName>`, esc(inv.BuyerName),
		`</cbc:RegistrationName></cac:PartyLegalEntity></cac:Party></cac:AccountingCustomerParty>`)
	if inv.Discount.IsPositive() {
		w(`<cac:AllowanceCharge><cbc:ChargeIndicator>false</cbc:ChargeIndicator><cbc:Amount currencyID="`, esc(cur), `">`, amt(inv.Discount), `</cbc:Amount></cac:AllowanceCharge>`)
	}
	w(`<cac:TaxTotal><cbc:TaxAmount currencyID="`, esc(cur), `">`, amt(inv.Tax), `</cbc:TaxAmount></cac:TaxTotal>`)
	w(`<cac:LegalMonetaryTotal>`,
		`<cbc:LineExtensionAmount currencyID="`, esc(cur), `">`, amt(inv.Net), `</cbc:LineExtensionAmount>`,
		`<cbc:TaxExclusiveAmount currencyID="`, esc(cur), `">`, amt(inv.Net), `</cbc:TaxExclusiveAmount>`,
		`<cbc:TaxInclusiveAmount currencyID="`, esc(cur), `">`, amt(inv.Net.Add(inv.Tax)), `</cbc:TaxInclusiveAmount>`,
		`<cbc:PayableAmount currencyID="`, esc(cur), `">`, amt(inv.Total), `</cbc:PayableAmount>`,
		`</cac:LegalMonetaryTotal>`)
	for i, l := range inv.Lines {
		w(`<cac:InvoiceLine><cbc:ID>`, strconv.Itoa(i+1), `</cbc:ID>`,
			`<cbc:InvoicedQuantity unitCode="PCE">`, l.Qty.String(), `</cbc:InvoicedQuantity>`,
			`<cbc:LineExtensionAmount currencyID="`, esc(cur), `">`, amt(l.Net), `</cbc:LineExtensionAmount>`,
			`<cac:TaxTotal><cbc:TaxAmount currencyID="`, esc(cur), `">`, amt(l.Tax), `</cbc:TaxAmount>`,
			`<cbc:RoundingAmount currencyID="`, esc(cur), `">`, amt(l.Net.Add(l.Tax)), `</cbc:RoundingAmount></cac:TaxTotal>`,
			`<cac:Item><cbc:Name>`, esc(l.Name), `</cbc:Name><cac:ClassifiedTaxCategory><cbc:ID>S</cbc:ID><cbc:Percent>`, l.TaxRate.StringFixed(2),
			`</cbc:Percent><cac:TaxScheme><cbc:ID>VAT</cbc:ID></cac:TaxScheme></cac:ClassifiedTaxCategory></cac:Item>`,
			`<cac:Price><cbc:PriceAmount currencyID="`, esc(cur), `">`, l.UnitPrice.StringFixed(2), `</cbc:PriceAmount></cac:Price>`,
			`</cac:InvoiceLine>`)
	}
	w(`</Invoice>`)
	return []byte(b.String())
}

// ZATCAQR is the receipt's QR payload: TLV tags 1–6, base64.
func ZATCAQR(c Config, inv Invoice, hash string) string {
	c = c.forInvoice(inv)
	var buf bytes.Buffer
	tlv := func(tag byte, v string) {
		buf.WriteByte(tag)
		buf.WriteByte(byte(len(v)))
		buf.WriteString(v)
	}
	tlv(1, c.SellerName)
	tlv(2, c.SellerTaxID)
	tlv(3, inv.IssuedAt.UTC().Format("2006-01-02T15:04:05Z"))
	tlv(4, amt(inv.Total))
	tlv(5, amt(inv.Tax))
	tlv(6, hash)
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// ZATCAHash is the invoice hash of inv (base64 SHA-256 of its XML). The next invoice of the EGS unit
// carries it as its previous-invoice hash, so the POS module works it out when it queues the receipt.
func ZATCAHash(c Config, inv Invoice) string {
	sum := sha256.Sum256(BuildZATCAXML(c, inv))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// Submit implements Provider.
func (p *ZATCA) Submit(ctx context.Context, inv Invoice) (Result, error) {
	doc := BuildZATCAXML(p.cfg, inv)
	sum := sha256.Sum256(doc)
	hash := base64.StdEncoding.EncodeToString(sum[:])
	req, err := json.Marshal(ZATCARequest{InvoiceHash: hash, UUID: inv.ID.String(), Invoice: base64.StdEncoding.EncodeToString(doc)})
	if err != nil {
		return Result{}, err
	}
	url := strings.TrimRight(p.cfg.Endpoint, "/") + "/invoices/reporting/single"
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(req))
	if err != nil {
		return Result{}, &Error{Msg: err.Error(), Request: req}
	}
	token, secret, _ := strings.Cut(p.cfg.Credentials, ":")
	hr.SetBasicAuth(token, secret)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Accept", "application/json")
	hr.Header.Set("Accept-Language", "en")
	hr.Header.Set("Accept-Version", "V2")
	hr.Header.Set("Clearance-Status", "0")
	resp, err := p.cfg.HTTP.Do(hr)
	if err != nil {
		return Result{}, &Error{Retry: true, Msg: err.Error(), Request: req}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Result{}, &Error{Retry: true, Msg: err.Error(), Request: req}
	}
	if resp.StatusCode/100 != 2 {
		return Result{}, httpFailure(resp.StatusCode, raw, req)
	}
	var out ZATCAResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return Result{}, &Error{Retry: true, Status: resp.StatusCode, Msg: "unreadable answer: " + err.Error(), Request: req}
	}
	if out.ReportingStatus != "REPORTED" {
		return Result{}, &Error{Status: resp.StatusCode, Msg: "ZATCA reporting status " + out.ReportingStatus, Request: req, Response: raw}
	}
	return Result{FiscalNo: inv.ID.String(), QR: ZATCAQR(p.cfg, inv, hash), Hash: hash, Request: req, Response: raw}, nil
}
