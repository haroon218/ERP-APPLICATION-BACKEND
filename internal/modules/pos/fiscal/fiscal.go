// Package fiscal submits POS receipts to a tax authority's fiscal service (docs/10 §10, ADR-0021).
//
// A Provider turns a posted receipt (Invoice) into the authority's request, sends it and returns the
// fiscal invoice number and the QR payload printed on the receipt. Three providers exist:
//
//	mock   for development and tests: answers at once, never calls out.
//	fbr    Pakistan FBR POS integration (PostData: JSON invoice, bearer token, fiscal number back).
//	zatca  Saudi ZATCA Fatoora reporting of simplified invoices (UBL 2.1 XML, base64, hash, QR TLV).
//
// The POS module queues one submission per receipt from the outbox and calls Submit outside any
// database transaction; failures it may retry are told apart from rejections with Retryable.
package fiscal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/shared/dec"
)

// Provider codes.
const (
	ProviderMock  = "mock"
	ProviderFBR   = "fbr"
	ProviderZATCA = "zatca"
)

// Invoice is a posted receipt as the fiscal service needs it.
type Invoice struct {
	ID       uuid.UUID
	DocNo    string
	IssuedAt time.Time
	Currency string

	SellerName  string
	SellerTaxID string // NTN (FBR), VAT registration number (ZATCA)
	POSID       string // the registered POS / EGS unit

	BuyerName  string
	BuyerTaxID string
	BuyerPhone string

	Net      dec.Decimal // sum of the lines without tax (after discounts)
	Discount dec.Decimal
	Tax      dec.Decimal
	Total    dec.Decimal // what the customer pays
	// PaymentMode: cash, card, wallet, bank, cheque, gift_card, store_credit, points, credit or
	// mixed (more than one method).
	PaymentMode string
	Lines       []Line

	// Chain of a provider that links invoices (ZATCA): this invoice's counter and the hash of the
	// invoice reported before it (empty for the first).
	Counter  int64
	PrevHash string
}

// Line is one receipt line.
type Line struct {
	Code      string
	Name      string
	HSCode    string
	Qty       dec.Decimal
	UnitPrice dec.Decimal // without tax
	Net       dec.Decimal // without tax, after the discount
	Discount  dec.Decimal
	Tax       dec.Decimal
	TaxRate   dec.Decimal // percent
}

// Result is the service's answer to an accepted submission.
type Result struct {
	FiscalNo string
	QR       string
	// Hash is the provider's hash of the submitted document (ZATCA), kept for the chain.
	Hash     string
	Request  json.RawMessage
	Response json.RawMessage
}

// Provider submits receipts to one fiscal service.
type Provider interface {
	Code() string
	Submit(ctx context.Context, inv Invoice) (Result, error)
}

// Error is a submission the service refused or could not take.
type Error struct {
	// Retry: a temporary failure (network, timeout, 5xx, 429); otherwise a rejection that will not
	// pass unchanged (validation, credentials).
	Retry    bool
	Status   int
	Msg      string
	Request  json.RawMessage
	Response json.RawMessage
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("fiscal: HTTP %d: %s", e.Status, e.Msg)
	}
	return "fiscal: " + e.Msg
}

// Retryable says whether a failed submission should be tried again later. Errors that are not an
// *Error (network failures, cancelled contexts) are temporary.
func Retryable(err error) bool {
	var fe *Error
	if errors.As(err, &fe) {
		return fe.Retry
	}
	return err != nil
}

// Config selects and sets up a provider.
type Config struct {
	Provider    string
	Endpoint    string // the service URL (FBR PostData URL, ZATCA API base); mock ignores it
	POSID       string
	SellerName  string
	SellerTaxID string
	// Credentials: FBR the bearer token, ZATCA "binarySecurityToken:secret".
	Credentials string
	HTTP        *http.Client
}

// New returns the provider for c.
func New(c Config) (Provider, error) {
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	switch c.Provider {
	case ProviderMock:
		return Mock{}, nil
	case ProviderFBR:
		if c.Endpoint == "" {
			c.Endpoint = FBRProductionURL
		}
		return &FBR{cfg: c}, nil
	case ProviderZATCA:
		if c.Endpoint == "" {
			return nil, errors.New("fiscal: the ZATCA endpoint is required")
		}
		return &ZATCA{cfg: c}, nil
	}
	return nil, fmt.Errorf("fiscal: unknown provider %q", c.Provider)
}

// httpFailure classifies an HTTP answer that is not a success.
func httpFailure(status int, body []byte, req json.RawMessage) *Error {
	msg := strings.TrimSpace(string(body))
	if len(msg) > 500 {
		msg = msg[:500]
	}
	e := &Error{Status: status, Msg: msg, Request: req}
	if json.Valid(body) {
		e.Response = body
	}
	e.Retry = status >= 500 || status == http.StatusTooManyRequests || status == http.StatusRequestTimeout
	return e
}

// num writes a decimal as a JSON number without going through float64.
func num(d dec.Decimal) json.Number { return json.Number(d.String()) }

// Mock is the development provider: every receipt is accepted at once.
type Mock struct{}

// Code implements Provider.
func (Mock) Code() string { return ProviderMock }

// Submit implements Provider.
func (Mock) Submit(_ context.Context, inv Invoice) (Result, error) {
	req, _ := json.Marshal(map[string]any{"doc_no": inv.DocNo, "total": num(inv.Total)})
	no := "MOCK-" + inv.DocNo
	resp, _ := json.Marshal(map[string]any{"fiscal_no": no})
	return Result{FiscalNo: no, QR: no + "|" + inv.Total.StringFixed(2), Request: req, Response: resp}, nil
}

// forInvoice returns c with the seller fields the invoice carries: a queued submission keeps the
// seller and POS as they were when the receipt was issued, whatever the settings say later.
func (c Config) forInvoice(inv Invoice) Config {
	if inv.SellerName != "" {
		c.SellerName = inv.SellerName
	}
	if inv.SellerTaxID != "" {
		c.SellerTaxID = inv.SellerTaxID
	}
	if inv.POSID != "" {
		c.POSID = inv.POSID
	}
	return c
}
