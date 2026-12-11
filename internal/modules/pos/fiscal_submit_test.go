package pos_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/pos/fiscal"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/events"
)

// fakeAuthority answers like the FBR PostData service or the ZATCA reporting API. status is the HTTP
// status of the next answers (200 = accepted).
type fakeAuthority struct {
	mu     sync.Mutex
	status int
	calls  int
	bodies []map[string]any
	auth   []string
}

func (a *fakeAuthority) setStatus(s int) { a.mu.Lock(); a.status = s; a.mu.Unlock() }

func (a *fakeAuthority) seen() (int, []map[string]any, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls, a.bodies, a.auth
}

func (a *fakeAuthority) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	a.bodies = append(a.bodies, body)
	a.auth = append(a.auth, r.Header.Get("Authorization"))
	w.Header().Set("Content-Type", "application/json")
	if a.status != http.StatusOK {
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(`{"message":"not now"}`))
		return
	}
	if strings.HasSuffix(r.URL.Path, "/invoices/reporting/single") {
		_, _ = w.Write([]byte(`{"validationResults":{"status":"PASS"},"reportingStatus":"REPORTED"}`))
		return
	}
	_, _ = w.Write([]byte(`{"InvoiceNumber":"FBR-` + body["USIN"].(string) + `","Code":"100","Response":"Fiscal Invoice Number generated successfully."}`))
}

// TestFiscalSubmission: posted receipts reach the fiscal provider through the outbox and the
// scheduled submission (ADR-0021). A temporary failure is retried after its backoff, a rejection
// fails at once and can be retried by hand, the mock answers at once, and ZATCA receipts are chained.
func TestFiscalSubmission(t *testing.T) {
	sh := newShop(t)
	f, s := sh.f, sh.s
	shift := sh.open(t, "1000")
	bus := events.NewInProcess()
	s.Subscribe(bus)
	dispatch := func() {
		t.Helper()
		if _, err := events.NewDispatcher(f.Pool, bus, nil).DispatchOnce(context.Background()); err != nil {
			t.Fatalf("dispatch: %v", err)
		}
	}
	sell := func() pos.SaleResult {
		return sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cash", "")}})
	}
	submissions := func() int { return count(t, f, `SELECT count(*) FROM pos.fiscal_submissions`) }

	// Without fiscal settings nothing is queued.
	r0 := sell()
	dispatch()
	if n := submissions(); n != 0 {
		t.Fatalf("submissions without settings: %d", n)
	}
	if _, err := s.GetFiscalSettings(f.Ctx); err == nil {
		t.Fatal("settings found before they were saved")
	}
	if n, err := pos.SubmitFiscalDue(f.Ctx, f.Pool, f.CompanyID, time.Now()); err != nil || n != 0 {
		t.Fatalf("submit without settings: %d, %v", n, err)
	}

	auth := &fakeAuthority{status: http.StatusServiceUnavailable}
	srv := httptest.NewServer(auth)
	defer srv.Close()

	// Settings are checked; credentials are sealed and never returned.
	token := "fbr-token-123"
	_, err := s.SaveFiscalSettings(f.Ctx, pos.FiscalSettingsInput{Provider: "xyz", IsActive: true})
	wantCode(t, err, "bad_provider")
	_, err = s.SaveFiscalSettings(f.Ctx, pos.FiscalSettingsInput{Provider: "fbr", POSID: "abc", Credentials: &token, IsActive: true})
	wantCode(t, err, "bad_pos_id")
	_, err = s.SaveFiscalSettings(f.Ctx, pos.FiscalSettingsInput{Provider: "fbr", POSID: "123456", IsActive: true})
	wantCode(t, err, "credentials_required")
	_, err = s.SaveFiscalSettings(f.Ctx, pos.FiscalSettingsInput{Provider: "fbr", Endpoint: "ftp://x", POSID: "123456", Credentials: &token, IsActive: true})
	wantCode(t, err, "bad_endpoint")
	set := must(s.SaveFiscalSettings(f.Ctx, pos.FiscalSettingsInput{Provider: "fbr", Endpoint: srv.URL, POSID: "123456",
		SellerName: "Ali Traders", SellerTaxID: "1234567-8", Credentials: &token, IsActive: true}))
	if !set.HasCredentials || set.Provider != "fbr" || set.MaxAttempts != 10 || set.Version != 1 {
		t.Fatalf("settings: %+v", set)
	}
	if n := count(t, f, `SELECT count(*) FROM pos.fiscal_settings WHERE credentials LIKE '%' || $1 || '%'`, token); n != 0 {
		t.Fatal("the credentials are stored in plain text")
	}

	// A receipt is queued once, however often its event is delivered.
	r1 := sell()
	dispatch()
	if n := submissions(); n != 1 {
		t.Fatalf("submissions after the first receipt: %d", n)
	}
	var evID uuid.UUID
	var payload []byte
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id, payload FROM core.outbox WHERE event_type = 'sales.invoice.posted' AND aggregate_id = $1`, r1.ID).Scan(&evID, &payload)
	})
	again := events.Event{ID: evID, TenantID: f.TenantID, Type: pos.EventInvoicePosted, AggregateID: r1.ID, Payload: payload}
	if err := s.OnInvoicePosted(context.Background(), again); err != nil {
		t.Fatal(err)
	}
	if n := submissions(); n != 1 {
		t.Fatalf("a redelivered event queued the receipt again: %d submissions", n)
	}
	if _, err := s.ReceiptFiscal(f.Ctx, r0.ID); err == nil {
		t.Fatal("the receipt sold before the settings was queued")
	}
	sub := must(s.ReceiptFiscal(f.Ctx, r1.ID))
	if sub.Status != pos.FiscalPending || sub.Attempts != 0 || sub.DocNo != r1.DocNo || sub.Provider != "fbr" {
		t.Fatalf("queued: %+v", sub)
	}

	// The service is down: the attempt is kept and retried after its backoff.
	now := time.Now()
	if n := must(pos.SubmitFiscalDue(f.Ctx, f.Pool, f.CompanyID, now)); n != 0 {
		t.Fatalf("accepted while the service is down: %d", n)
	}
	sub = must(s.ReceiptFiscal(f.Ctx, r1.ID))
	if sub.Status != pos.FiscalPending || sub.Attempts != 1 || !strings.Contains(sub.LastError, "503") || sub.NextAttemptAt == nil ||
		sub.NextAttemptAt.Sub(now) < 29*time.Second || sub.NextAttemptAt.Sub(now) > 31*time.Second {
		t.Fatalf("after a 503: %+v", sub)
	}
	must(pos.SubmitFiscalDue(f.Ctx, f.Pool, f.CompanyID, now.Add(10*time.Second))) // not due yet
	if calls, _, _ := auth.seen(); calls != 1 {
		t.Fatalf("the service was called %d times before the backoff passed", calls)
	}

	auth.setStatus(http.StatusOK)
	if n := must(pos.SubmitFiscalDue(f.Ctx, f.Pool, f.CompanyID, now.Add(31*time.Second))); n != 1 {
		t.Fatalf("accepted after the backoff: %d", n)
	}
	sub = must(s.ReceiptFiscal(f.Ctx, r1.ID))
	if sub.Status != pos.FiscalSubmitted || sub.Attempts != 2 || sub.FiscalNo != "FBR-"+r1.DocNo || sub.QR == "" || sub.LastError != "" || sub.SubmittedAt == nil {
		t.Fatalf("after success: %+v", sub)
	}
	calls, bodies, auths := auth.seen()
	if calls != 2 || auths[1] != "Bearer "+token {
		t.Fatalf("calls %d, authorization %q", calls, auths)
	}
	b := bodies[1]
	if b["USIN"] != r1.DocNo || b["POSID"] != float64(123456) || b["TotalBillAmount"] != float64(320) || b["PaymentMode"] != float64(1) {
		t.Fatalf("FBR request: %v", b)
	}
	if n := count(t, f, `SELECT count(*) FROM core.outbox WHERE event_type = $1 AND aggregate_id = $2`, pos.EventReceiptFiscalized, sub.ID); n != 1 {
		t.Fatalf("fiscalized events: %d", n)
	}
	if _, err := s.RetryFiscal(f.Ctx, sub.ID); err == nil {
		t.Fatal("a submitted receipt was sent again")
	}

	// A rejection (401) fails at once; once fixed, a supervisor sends it again.
	auth.setStatus(http.StatusUnauthorized)
	r2 := sell()
	dispatch()
	must(pos.SubmitFiscalDue(f.Ctx, f.Pool, f.CompanyID, time.Now()))
	sub2 := must(s.ReceiptFiscal(f.Ctx, r2.ID))
	if sub2.Status != pos.FiscalFailed || sub2.Attempts != 1 || !strings.Contains(sub2.LastError, "401") {
		t.Fatalf("after a 401: %+v", sub2)
	}
	if n := count(t, f, `SELECT count(*) FROM core.outbox WHERE event_type = $1 AND aggregate_id = $2`, pos.EventFiscalFailed, sub2.ID); n != 1 {
		t.Fatalf("failed events: %d", n)
	}
	failed := must2(s.ListFiscal(f.Ctx, pos.FiscalFilter{Status: pos.FiscalFailed}))
	if len(failed) != 1 || failed[0].ID != sub2.ID {
		t.Fatalf("failed list: %+v", failed)
	}
	auth.setStatus(http.StatusOK)
	sub2 = must(s.RetryFiscal(f.Ctx, sub2.ID))
	if sub2.Status != pos.FiscalSubmitted || sub2.Attempts != 1 || sub2.FiscalNo != "FBR-"+r2.DocNo {
		t.Fatalf("after retry: %+v", sub2)
	}

	// The list pages newest first.
	page1, next, err := s.ListFiscal(f.Ctx, pos.FiscalFilter{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 1 || page1[0].ID != sub2.ID || next == nil {
		t.Fatalf("page 1: %+v, %v", page1, next)
	}
	page2, next, err := s.ListFiscal(f.Ctx, pos.FiscalFilter{Limit: 1, After: next})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 1 || page2[0].ID != sub.ID || next != nil {
		t.Fatalf("page 2: %+v, %v", page2, next)
	}

	// The mock accepts at once. Credentials are kept when left out.
	set = must(s.SaveFiscalSettings(f.Ctx, pos.FiscalSettingsInput{Provider: "mock", IsActive: true, Version: set.Version}))
	if !set.HasCredentials || set.Provider != "mock" {
		t.Fatalf("mock settings: %+v", set)
	}
	r3 := sell()
	dispatch()
	if n := must(pos.SubmitFiscalDue(f.Ctx, f.Pool, f.CompanyID, time.Now())); n != 1 {
		t.Fatalf("mock accepted %d", n)
	}
	if sub3 := must(s.ReceiptFiscal(f.Ctx, r3.ID)); sub3.FiscalNo != "MOCK-"+r3.DocNo || sub3.Provider != "mock" {
		t.Fatalf("mock: %+v", sub3)
	}

	// ZATCA: each receipt carries the counter and the hash of the one before (a new chain starts).
	secret := "token:secret"
	set = must(s.SaveFiscalSettings(f.Ctx, pos.FiscalSettingsInput{Provider: "zatca", Endpoint: srv.URL, POSID: "EGS-1",
		SellerName: "Ali Traders", SellerTaxID: "300000000000003", Credentials: &secret, IsActive: true, Version: set.Version}))
	if set.ChainCounter != 0 {
		t.Fatalf("a new provider kept the chain: %+v", set)
	}
	r4, r5 := sell(), sell()
	dispatch()
	if n := must(pos.SubmitFiscalDue(f.Ctx, f.Pool, f.CompanyID, time.Now())); n != 2 {
		t.Fatalf("ZATCA accepted %d", n)
	}
	z4, z5 := must(s.ReceiptFiscal(f.Ctx, r4.ID)), must(s.ReceiptFiscal(f.Ctx, r5.ID))
	if z4.Counter == nil || *z4.Counter != 1 || z5.Counter == nil || *z5.Counter != 2 || z4.Status != pos.FiscalSubmitted || z5.Status != pos.FiscalSubmitted {
		t.Fatalf("ZATCA chain: %+v / %+v", z4, z5)
	}
	if z4.FiscalNo != r4.ID.String() || z4.QR == "" || z4.InvoiceHash == "" {
		t.Fatalf("ZATCA answer: %+v", z4)
	}
	var prev4, prev5 string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT prev_hash FROM pos.fiscal_submissions WHERE id = $1`, z4.ID).Scan(&prev4); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT prev_hash FROM pos.fiscal_submissions WHERE id = $1`, z5.ID).Scan(&prev5)
	})
	if prev4 != fiscal.ZATCAFirstPIH || prev5 != z4.InvoiceHash {
		t.Fatalf("ZATCA previous hashes: %q, %q (hash of the first %q)", prev4, prev5, z4.InvoiceHash)
	}
	_, _, auths = auth.seen()
	if last := auths[len(auths)-1]; !strings.HasPrefix(last, "Basic ") {
		t.Fatalf("ZATCA authorization %q", last)
	}
	if set = must(s.GetFiscalSettings(f.Ctx)); set.ChainCounter != 2 {
		t.Fatalf("chain counter %d", set.ChainCounter)
	}
}
