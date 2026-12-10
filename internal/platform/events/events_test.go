package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
)

func TestMain(m *testing.M) { testdb.Main(m) }

func newTenant(t *testing.T, db *testdb.DB) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := db.Owner.Exec(context.Background(),
		`INSERT INTO platform.tenants (id, name, slug, status) VALUES ($1, $2, $3, 'active')`, id, "Events "+id.String()[:8], "ev-"+id.String()[:8]); err != nil {
		t.Fatal(err)
	}
	return id
}

func emit(t *testing.T, db *testdb.DB, tenantID uuid.UUID, eventType string, payload any) uuid.UUID {
	t.Helper()
	agg := uuid.New()
	ctx := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: tenantID})
	if err := tenancy.WithTx(ctx, db.App, func(ctx context.Context, tx pgx.Tx) error {
		return events.Emit(ctx, tx, eventType, "test.thing", agg, payload)
	}); err != nil {
		t.Fatal(err)
	}
	return agg
}

func TestEmitRollsBackWithTheTransaction(t *testing.T) {
	db := testdb.Get(t)
	tenantID := newTenant(t, db)
	ctx := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: tenantID})
	boom := errors.New("business failure")
	err := tenancy.WithTx(ctx, db.App, func(ctx context.Context, tx pgx.Tx) error {
		if err := events.Emit(ctx, tx, "test.rolled_back", "test.thing", uuid.New(), nil); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	var n int
	if err := db.Owner.QueryRow(context.Background(), `SELECT count(*) FROM core.outbox WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d outbox rows survived a rolled-back transaction", n)
	}
}

func TestDispatchDeliversOnceAndRetriesFailures(t *testing.T) {
	db := testdb.Get(t)
	bg := context.Background()
	tenantA, tenantB := newTenant(t, db), newTenant(t, db)

	var mu sync.Mutex
	got := map[uuid.UUID]events.Event{}
	failures := 0
	bus := events.NewInProcess()
	bus.Subscribe("test.ok", func(_ context.Context, e events.Event) error {
		mu.Lock()
		defer mu.Unlock()
		got[e.AggregateID] = e
		return nil
	})
	bus.Subscribe("test.fails", func(context.Context, events.Event) error {
		mu.Lock()
		defer mu.Unlock()
		failures++
		return errors.New("handler is down")
	})
	bus.Subscribe("test.panics", func(context.Context, events.Event) error { panic("handler bug") })
	all := 0
	bus.Subscribe("*", func(context.Context, events.Event) error {
		mu.Lock()
		defer mu.Unlock()
		all++
		return nil
	})

	aggA := emit(t, db, tenantA, "test.ok", map[string]any{"n": 1})
	aggB := emit(t, db, tenantB, "test.ok", map[string]any{"n": 2})
	aggFail := emit(t, db, tenantA, "test.fails", nil)
	aggPanic := emit(t, db, tenantA, "test.panics", nil)

	d := events.NewDispatcher(db.App, bus, nil)
	d.MaxAttempts = 2
	if _, err := d.DispatchOnce(bg); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	ea, okA := got[aggA]
	eb, okB := got[aggB]
	mu.Unlock()
	if !okA || !okB {
		t.Fatalf("events of both tenants must be delivered: A=%v B=%v", okA, okB)
	}
	if ea.TenantID != tenantA || eb.TenantID != tenantB || ea.Type != "test.ok" || ea.AggregateType != "test.thing" {
		t.Fatalf("event fields wrong: %+v %+v", ea, eb)
	}
	var payload struct{ N int }
	if err := json.Unmarshal(ea.Payload, &payload); err != nil || payload.N != 1 {
		t.Fatalf("payload: %s err=%v", ea.Payload, err)
	}

	state := func(agg uuid.UUID) (published bool, attempts int, lastErr *string) {
		t.Helper()
		if err := db.Owner.QueryRow(bg, `SELECT published_at IS NOT NULL, attempts, last_error FROM core.outbox WHERE aggregate_id = $1`, agg).
			Scan(&published, &attempts, &lastErr); err != nil {
			t.Fatal(err)
		}
		return
	}
	if pub, attempts, _ := state(aggA); !pub || attempts != 1 {
		t.Fatalf("delivered event: published=%v attempts=%d", pub, attempts)
	}
	if pub, attempts, lastErr := state(aggFail); pub || attempts != 1 || lastErr == nil {
		t.Fatalf("failed event after first pass: published=%v attempts=%d last_error=%v", pub, attempts, lastErr)
	}
	if pub, attempts, lastErr := state(aggPanic); pub || attempts != 1 || lastErr == nil {
		t.Fatalf("panicking handler must count as a failure: published=%v attempts=%d last_error=%v", pub, attempts, lastErr)
	}

	// Second pass: delivered events are not sent again; failed ones are retried up to MaxAttempts.
	mu.Lock()
	got = map[uuid.UUID]events.Event{}
	mu.Unlock()
	if _, err := d.DispatchOnce(bg); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	_, redelivered := got[aggA]
	f := failures
	mu.Unlock()
	if redelivered {
		t.Fatal("a published event was delivered twice")
	}
	if f != 2 {
		t.Fatalf("failing handler called %d times, want 2", f)
	}
	if _, attempts, _ := state(aggFail); attempts != 2 {
		t.Fatalf("attempts after retry = %d, want 2", attempts)
	}
	// Third pass: attempts reached MaxAttempts, so the event is parked.
	if _, err := d.DispatchOnce(bg); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	f = failures
	mu.Unlock()
	if f != 2 {
		t.Fatalf("event past MaxAttempts was retried (%d calls)", f)
	}
}

func TestAppRoleCannotReadOtherTenantsOutbox(t *testing.T) {
	db := testdb.Get(t)
	tenantA, tenantB := newTenant(t, db), newTenant(t, db)
	emit(t, db, tenantB, "test.private", nil)
	ctx := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: tenantA})
	var n int
	if err := tenancy.WithTx(ctx, db.App, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM core.outbox WHERE event_type = 'test.private'`).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("tenant A sees %d outbox rows of tenant B", n)
	}
}
