package fiscal

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/erp/erp/internal/shared/dec"
)

// FBR POS integration (Pakistan): the receipt is posted as JSON to PostData with the POS's bearer
// token; the answer carries the fiscal invoice number, printed on the receipt with its QR code.
//
//	POST {endpoint}            Authorization: Bearer {token}
//	{"InvoiceNumber": "", "POSID": 123456, "USIN": "POS-000123", "DateTime": "2026-12-12 10:15:00",
//	 "BuyerNTN": "", "BuyerCNIC": "", "BuyerName": "", "BuyerPhoneNumber": "",
//	 "TotalBillAmount": 736, "TotalQuantity": 2, "TotalSaleValue": 640, "TotalTaxCharged": 96,
//	 "Discount": 0, "FurtherTax": 0, "PaymentMode": 1, "RefUSIN": null, "InvoiceType": 1,
//	 "Items": [{"ItemCode": "SH200", "ItemName": "Shampoo", "Quantity": 2, "PCTCode": "33051000",
//	            "TaxRate": 15, "SaleValue": 640, "TotalAmount": 736, "TaxCharged": 96, "Discount": 0,
//	            "FurtherTax": 0, "InvoiceType": 1, "RefUSIN": null}]}
//	→ {"InvoiceNumber": "123456ABCD1234567890", "Code": "100", "Response": "Fiscal Invoice Number generated successfully.", "Errors": null}
//
// Code "100" is success; any other code is a rejection.
const (
	FBRProductionURL = "https://gw.fbr.gov.pk/imsp/v1/api/Live/PostData"
	FBRSandboxURL    = "https://esp.fbr.gov.pk:8244/FBR/v1/api/Live/PostData"
)

// FBR is the Pakistan FBR provider.
type FBR struct{ cfg Config }

// Code implements Provider.
func (*FBR) Code() string { return ProviderFBR }

type fbrItem struct {
	ItemCode    string      `json:"ItemCode"`
	ItemName    string      `json:"ItemName"`
	Quantity    json.Number `json:"Quantity"`
	PCTCode     string      `json:"PCTCode"`
	TaxRate     json.Number `json:"TaxRate"`
	SaleValue   json.Number `json:"SaleValue"`
	TotalAmount json.Number `json:"TotalAmount"`
	TaxCharged  json.Number `json:"TaxCharged"`
	Discount    json.Number `json:"Discount"`
	FurtherTax  json.Number `json:"FurtherTax"`
	InvoiceType int         `json:"InvoiceType"`
	RefUSIN     *string     `json:"RefUSIN"`
}

// FBRInvoice is the PostData request body.
type FBRInvoice struct {
	InvoiceNumber    string      `json:"InvoiceNumber"`
	POSID            int64       `json:"POSID"`
	USIN             string      `json:"USIN"`
	DateTime         string      `json:"DateTime"`
	BuyerNTN         string      `json:"BuyerNTN"`
	BuyerCNIC        string      `json:"BuyerCNIC"`
	BuyerName        string      `json:"BuyerName"`
	BuyerPhoneNumber string      `json:"BuyerPhoneNumber"`
	TotalBillAmount  json.Number `json:"TotalBillAmount"`
	TotalQuantity    json.Number `json:"TotalQuantity"`
	TotalSaleValue   json.Number `json:"TotalSaleValue"`
	TotalTaxCharged  json.Number `json:"TotalTaxCharged"`
	Discount         json.Number `json:"Discount"`
	FurtherTax       json.Number `json:"FurtherTax"`
	PaymentMode      int         `json:"PaymentMode"`
	RefUSIN          *string     `json:"RefUSIN"`
	InvoiceType      int         `json:"InvoiceType"`
	Items            []fbrItem   `json:"Items"`
}

// FBRResponse is the PostData answer.
type FBRResponse struct {
	InvoiceNumber string          `json:"InvoiceNumber"`
	Code          string          `json:"Code"`
	Response      string          `json:"Response"`
	Errors        json.RawMessage `json:"Errors"`
}

// fbrPaymentMode maps a payment method to FBR's: 1 cash, 2 card, 3 gift voucher, 4 loyalty card,
// 5 mixed, 6 cheque.
func fbrPaymentMode(m string) int {
	switch m {
	case "card", "wallet":
		return 2
	case "gift_card", "store_credit":
		return 3
	case "points":
		return 4
	case "mixed":
		return 5
	case "cheque", "bank":
		return 6
	}
	return 1
}

// BuildFBR is the request body for inv.
func BuildFBR(c Config, inv Invoice) (FBRInvoice, error) {
	c = c.forInvoice(inv)
	posID, err := strconv.ParseInt(c.POSID, 10, 64)
	if err != nil {
		return FBRInvoice{}, &Error{Msg: "the FBR POS ID must be a number, got " + strconv.Quote(c.POSID)}
	}
	qty := dec.Zero
	items := make([]fbrItem, 0, len(inv.Lines))
	for _, l := range inv.Lines {
		qty = qty.Add(l.Qty)
		items = append(items, fbrItem{
			ItemCode: l.Code, ItemName: l.Name, Quantity: num(l.Qty), PCTCode: l.HSCode, TaxRate: num(l.TaxRate),
			SaleValue: num(l.Net), TotalAmount: num(l.Net.Add(l.Tax)), TaxCharged: num(l.Tax), Discount: num(l.Discount),
			FurtherTax: num(dec.Zero), InvoiceType: 1,
		})
	}
	return FBRInvoice{
		POSID: posID, USIN: inv.DocNo, DateTime: inv.IssuedAt.Format("2006-01-02 15:04:05"),
		BuyerNTN: inv.BuyerTaxID, BuyerName: inv.BuyerName, BuyerPhoneNumber: inv.BuyerPhone,
		TotalBillAmount: num(inv.Total), TotalQuantity: num(qty), TotalSaleValue: num(inv.Net), TotalTaxCharged: num(inv.Tax),
		Discount: num(inv.Discount), FurtherTax: num(dec.Zero), PaymentMode: fbrPaymentMode(inv.PaymentMode), InvoiceType: 1, Items: items,
	}, nil
}

// Submit implements Provider.
func (p *FBR) Submit(ctx context.Context, inv Invoice) (Result, error) {
	body, err := BuildFBR(p.cfg, inv)
	if err != nil {
		return Result{}, err
	}
	req, err := json.Marshal(body)
	if err != nil {
		return Result{}, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.Endpoint, bytes.NewReader(req))
	if err != nil {
		return Result{}, &Error{Msg: err.Error(), Request: req}
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Accept", "application/json")
	hr.Header.Set("Authorization", "Bearer "+p.cfg.Credentials)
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
	var out FBRResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return Result{}, &Error{Retry: true, Status: resp.StatusCode, Msg: "unreadable answer: " + err.Error(), Request: req}
	}
	if out.Code != "100" || out.InvoiceNumber == "" {
		return Result{}, &Error{Status: resp.StatusCode, Msg: "FBR code " + out.Code + ": " + out.Response, Request: req, Response: raw}
	}
	return Result{FiscalNo: out.InvoiceNumber, QR: out.InvoiceNumber, Request: req, Response: raw}, nil
}
