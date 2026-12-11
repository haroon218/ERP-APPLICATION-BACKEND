package inventory_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// postWith posts moves on Day(1) in the fixture's warehouse with ctx (which may carry a warnings
// collector).
func postWith(ctx context.Context, f *testkit.Fixture, moves ...inventory.Move) ([]inventory.Posted, error) {
	var out []inventory.Posted
	src := ids.New()
	for i := range moves {
		moves[i].Date = testkit.Day(1)
		moves[i].WarehouseID = f.WarehouseID
		moves[i].SourceType, moves[i].SourceID = "test", src
	}
	err := tenancy.WithTx(ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = inventory.Post(ctx, tx, f.CompanyID, moves)
		return err
	})
	return out, err
}

func negativeEvents(t *testing.T, f *testkit.Fixture) int {
	t.Helper()
	var n int
	if err := f.Owner.QueryRow(context.Background(), `SELECT count(*) FROM core.outbox WHERE tenant_id = $1 AND event_type = $2`,
		f.TenantID, inventory.EventStockNegative).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Under the "warn" policy a sale of 8 from a stock of 5 passes, leaves -3 and says so: on the
// posted move, in the request's collector and as an outbox event. A second move that is still
// covered gives no warning.
func TestNegativeStockWarnReturnsWarning(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{NegativeStock: "warn"})
	it := newItem(t, f, inventory.ItemInput{Name: "Shampoo"})
	if _, err := post(f, in(it.ID, "5", "500")); err != nil {
		t.Fatal(err)
	}

	ctx, ws := inventory.WithWarnings(f.Ctx)
	p, err := postWith(ctx, f, out(it.ID, "8"))
	if err != nil {
		t.Fatalf("warn policy refused the move: %v", err)
	}
	testkit.Eq(t, "balance", f.StockQty(it.ID), "-3")
	if p[0].Warning == nil {
		t.Fatal("the posted move carries no warning")
	}
	w := p[0].Warning
	if w.Code != inventory.WarningNegativeStock || w.ItemID != it.ID || w.WarehouseID != f.WarehouseID {
		t.Errorf("warning: %+v", *w)
	}
	testkit.Eq(t, "before", w.Before, "5")
	testkit.Eq(t, "after", w.After, "-3")
	if got := ws.List(); len(got) != 1 || got[0].Code != inventory.WarningNegativeStock {
		t.Errorf("collector: %+v", got)
	}
	if n := negativeEvents(t, f); n != 1 {
		t.Errorf("%d %s events, want 1", n, inventory.EventStockNegative)
	}

	// Stock comes back in: no warning.
	p, err = postWith(ctx, f, in(it.ID, "10", "1000"))
	if err != nil {
		t.Fatal(err)
	}
	if p[0].Warning != nil || len(ws.List()) != 1 {
		t.Errorf("an incoming move warned: %+v", ws.List())
	}

	// A nested WithWarnings shares the outer collector.
	inner, ws2 := inventory.WithWarnings(ctx)
	if ws2 != ws || inventory.WarningsFrom(inner) != ws {
		t.Error("nested WithWarnings made a new collector")
	}

	// Without a collector the move still warns on Posted and in the outbox.
	p, err = postWith(f.Ctx, f, out(it.ID, "9"))
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "balance", f.StockQty(it.ID), "-2")
	if p[0].Warning == nil {
		t.Error("no warning without a collector")
	}
	if n := negativeEvents(t, f); n != 2 {
		t.Errorf("%d %s events, want 2", n, inventory.EventStockNegative)
	}
}

// Under "allow" the same move passes silently; under "block" it fails (TestNegativeStockBlocked).
func TestNegativeStockAllowIsSilent(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{NegativeStock: "allow"})
	it := newItem(t, f, inventory.ItemInput{Name: "Soap"})
	if _, err := post(f, in(it.ID, "5", "500")); err != nil {
		t.Fatal(err)
	}
	ctx, ws := inventory.WithWarnings(f.Ctx)
	p, err := postWith(ctx, f, out(it.ID, "8"))
	if err != nil {
		t.Fatal(err)
	}
	if p[0].Warning != nil || len(ws.List()) != 0 || negativeEvents(t, f) != 0 {
		t.Errorf("allow policy warned: %+v", ws.List())
	}
}

// The middleware sends the warnings of a successful request in X-Stock-Warnings, ASCII only, and
// none on an error response.
func TestWarningsMiddleware(t *testing.T) {
	w := inventory.Warning{Code: inventory.WarningNegativeStock, Message: "Chaï ☕: stock goes below zero", ItemName: "Chaï ☕",
		Before: dec.I(1), After: dec.I(-1)}
	h := inventory.WarningsMiddleware(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		inventory.WarningsFrom(r.Context()).Add(w)
		if r.URL.Path == "/fail" {
			http.Error(rw, "no", http.StatusConflict)
			return
		}
		_, _ = rw.Write([]byte(`{}`))
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/ok", nil))
	v := rec.Header().Get(inventory.WarningsHeader)
	if v == "" {
		t.Fatal("no warnings header on success")
	}
	for i := 0; i < len(v); i++ {
		if v[i] >= 0x80 || v[i] < 0x20 {
			t.Fatalf("header byte %d is not printable ASCII: %q", i, v)
		}
	}
	var got []inventory.Warning
	if err := json.Unmarshal([]byte(v), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ItemName != "Chaï ☕" {
		t.Errorf("decoded %+v", got)
	}
	if out := inventory.EncodeWarnings([]inventory.Warning{{ItemName: "😀"}}); json.Unmarshal([]byte(out), &got) != nil || got[0].ItemName != "😀" {
		t.Errorf("astral character: %s", out)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/fail", nil))
	if rec.Code != http.StatusConflict || rec.Header().Get(inventory.WarningsHeader) != "" {
		t.Errorf("error response: %d %q", rec.Code, rec.Header().Get(inventory.WarningsHeader))
	}
}
