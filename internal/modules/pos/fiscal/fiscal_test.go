package fiscal_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/pos/fiscal"
	"github.com/erp/erp/internal/shared/dec"
)

func receipt() fiscal.Invoice {
	return fiscal.Invoice{
		ID: uuid.MustParse("01900000-0000-7000-8000-000000000001"), DocNo: "POS-000123", Currency: "PKR",
		IssuedAt:  time.Date(2026, 12, 12, 10, 15, 0, 0, time.UTC),
		BuyerName: "Ali", BuyerTaxID: "1234567-8",
		Net: dec.S("640"), Discount: dec.S("20"), Tax: dec.S("96"), Total: dec.S("736"), PaymentMode: "cash",
		Lines: []fiscal.Line{{Code: "SH200", Name: "Shampoo 200ml", HSCode: "33051000", Qty: dec.S("2"), UnitPrice: dec.S("330"),
			Net: dec.S("640"), Discount: dec.S("20"), Tax: dec.S("96"), TaxRate: dec.S("15")}},
	}
}

// The FBR adapter posts the documented PostData body with the bearer token, keeps amounts as JSON
// numbers, and returns the fiscal invoice number; a 5xx is retryable, a refused invoice is not.
func TestFBR(t *testing.T) {
	var got map[string]any
	var auth string
	fail := 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&got); err != nil {
			t.Errorf("body: %v", err)
		}
		if fail > 0 {
			fail--
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"busy"}`))
			return
		}
		if got["USIN"] == "POS-REJECT" {
			_, _ = w.Write([]byte(`{"InvoiceNumber":"","Code":"401","Response":"Unauthorized POS","Errors":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"InvoiceNumber":"123456ABCD1234567890","Code":"100","Response":"Fiscal Invoice Number generated successfully.","Errors":null}`))
	}))
	defer srv.Close()
	p, err := fiscal.New(fiscal.Config{Provider: fiscal.ProviderFBR, Endpoint: srv.URL, POSID: "123456", Credentials: "tok-1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Submit(context.Background(), receipt())
	if err == nil || !fiscal.Retryable(err) {
		t.Fatalf("503 should be retryable, got %v", err)
	}
	res, err := p.Submit(context.Background(), receipt())
	if err != nil {
		t.Fatal(err)
	}
	if res.FiscalNo != "123456ABCD1234567890" || res.QR != res.FiscalNo || len(res.Response) == 0 {
		t.Fatalf("result %+v", res)
	}
	if auth != "Bearer tok-1" {
		t.Errorf("auth %q", auth)
	}
	want := map[string]string{"USIN": "POS-000123", "DateTime": "2026-12-12 10:15:00", "TotalBillAmount": "736", "TotalSaleValue": "640",
		"TotalTaxCharged": "96", "TotalQuantity": "2", "Discount": "20", "PaymentMode": "1", "InvoiceType": "1", "POSID": "123456", "BuyerNTN": "1234567-8"}
	for k, v := range want {
		if s := strings.Trim(jsonString(got[k]), `"`); s != v {
			t.Errorf("%s = %s, want %s", k, s, v)
		}
	}
	items, _ := got["Items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items %v", got["Items"])
	}
	it := items[0].(map[string]any)
	for k, v := range map[string]string{"ItemCode": "SH200", "PCTCode": "33051000", "Quantity": "2", "TaxRate": "15", "SaleValue": "640",
		"TotalAmount": "736", "TaxCharged": "96"} {
		if s := strings.Trim(jsonString(it[k]), `"`); s != v {
			t.Errorf("item %s = %s, want %s", k, s, v)
		}
	}
	if _, isNum := it["SaleValue"].(json.Number); !isNum {
		t.Errorf("amounts must be JSON numbers, got %T", it["SaleValue"])
	}

	rej := receipt()
	rej.DocNo = "POS-REJECT"
	_, err = p.Submit(context.Background(), rej)
	if err == nil || fiscal.Retryable(err) || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a refused invoice is not retried: %v", err)
	}
	bad, _ := fiscal.New(fiscal.Config{Provider: fiscal.ProviderFBR, Endpoint: srv.URL, POSID: "R1"})
	if _, err := bad.Submit(context.Background(), receipt()); err == nil || fiscal.Retryable(err) {
		t.Fatalf("a bad POS ID is a configuration error: %v", err)
	}
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// The ZATCA adapter reports the UBL invoice base64-encoded with its SHA-256 hash and the V2 headers,
// and builds the TLV QR; NOT_REPORTED is a rejection.
func TestZATCA(t *testing.T) {
	var body fiscal.ZATCARequest
	var hdr http.Header
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr, path = r.Header.Clone(), r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body: %v", err)
		}
		if body.UUID == "01900000-0000-7000-8000-000000000002" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"validationResults":{"status":"ERROR","errorMessages":[{"code":"BR-01"}]},"reportingStatus":"NOT_REPORTED"}`))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"validationResults":{"status":"PASS"},"reportingStatus":"REPORTED"}`))
	}))
	defer srv.Close()
	cfg := fiscal.Config{Provider: fiscal.ProviderZATCA, Endpoint: srv.URL + "/e-invoicing/core", Credentials: "BST:s3cret",
		SellerName: "Shop", SellerTaxID: "300000000000003"}
	p, err := fiscal.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	inv := receipt()
	inv.Counter = 7
	res, err := p.Submit(context.Background(), inv)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/e-invoicing/core/invoices/reporting/single" || hdr.Get("Accept-Version") != "V2" || hdr.Get("Clearance-Status") != "0" {
		t.Errorf("path %s headers %v", path, hdr)
	}
	if hdr.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("BST:s3cret")) {
		t.Errorf("auth %q", hdr.Get("Authorization"))
	}
	xmlDoc, err := base64.StdEncoding.DecodeString(body.Invoice)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(xmlDoc)
	if body.InvoiceHash != base64.StdEncoding.EncodeToString(sum[:]) || res.Hash != body.InvoiceHash || body.UUID != inv.ID.String() {
		t.Errorf("hash %s / %s, uuid %s", body.InvoiceHash, res.Hash, body.UUID)
	}
	for _, s := range []string{"<cbc:ID>POS-000123</cbc:ID>", "<cbc:PayableAmount currencyID=\"PKR\">736.00</cbc:PayableAmount>",
		"<cbc:UUID>7</cbc:UUID>", fiscal.ZATCAFirstPIH, "<cbc:Percent>15.00</cbc:Percent>"} {
		if !bytes.Contains(xmlDoc, []byte(s)) {
			t.Errorf("invoice XML lacks %s", s)
		}
	}
	qr, err := base64.StdEncoding.DecodeString(res.QR)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[byte]string{}
	for i := 0; i+2 <= len(qr); {
		tag, n := qr[i], int(qr[i+1])
		tags[tag] = string(qr[i+2 : i+2+n])
		i += 2 + n
	}
	if tags[1] != "Shop" || tags[2] != "300000000000003" || tags[4] != "736.00" || tags[5] != "96.00" || tags[6] != res.Hash {
		t.Errorf("QR tags %v", tags)
	}

	inv.ID = uuid.MustParse("01900000-0000-7000-8000-000000000002")
	if _, err := p.Submit(context.Background(), inv); err == nil || fiscal.Retryable(err) {
		t.Fatalf("NOT_REPORTED is a rejection: %v", err)
	}
}

func TestMockAndUnknown(t *testing.T) {
	p, err := fiscal.New(fiscal.Config{Provider: fiscal.ProviderMock})
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Submit(context.Background(), receipt())
	if err != nil || res.FiscalNo != "MOCK-POS-000123" || res.QR == "" {
		t.Fatalf("mock %+v %v", res, err)
	}
	if _, err := fiscal.New(fiscal.Config{Provider: "x"}); err == nil {
		t.Error("unknown provider accepted")
	}
	if _, err := fiscal.New(fiscal.Config{Provider: fiscal.ProviderZATCA}); err == nil {
		t.Error("ZATCA without an endpoint accepted")
	}
}
