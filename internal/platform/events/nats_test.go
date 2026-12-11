package events_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"

	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
)

// startNATS runs an embedded NATS server with JetStream (no Docker).
func startNATS(t *testing.T) string {
	t.Helper()
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server did not start")
	}
	t.Cleanup(func() { ns.Shutdown(); ns.WaitForShutdown() })
	return ns.ClientURL()
}

type natsProbe struct {
	mu        sync.Mutex
	ok        map[uuid.UUID]int // deliveries per event id, over both processes
	okEvent   events.Event
	identity  bool
	flaky     int
	flakyDone bool
	all       int
}

func (p *natsProbe) subscribe(bus events.Bus) {
	bus.Subscribe("test.nats.ok", func(ctx context.Context, e events.Event) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.ok[e.ID]++
		p.okEvent = e
		id, ok := tenancy.From(ctx)
		p.identity = ok && id.TenantID == e.TenantID
		return nil
	})
	bus.Subscribe("test.nats.flaky", func(context.Context, events.Event) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.flaky++
		if p.flaky < 3 {
			return errors.New("downstream is down")
		}
		p.flakyDone = true
		return nil
	})
	bus.Subscribe("*", func(_ context.Context, e events.Event) error {
		if e.Type == "test.nats.ok" || e.Type == "test.nats.flaky" {
			p.mu.Lock()
			p.all++
			p.mu.Unlock()
		}
		return nil
	})
}

func (p *natsProbe) wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		done := cond()
		p.mu.Unlock()
		if done {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestNATSBus(t *testing.T) {
	db := testdb.Get(t)
	url := startNATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Two processes (the API and a worker) with the same handlers share the durable consumers.
	probe := &natsProbe{ok: map[uuid.UUID]int{}}
	var buses []*events.NATS
	for range 2 {
		b, err := events.DialNATS(ctx, url, &events.NATS{Durable: "test", AckWait: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		probe.subscribe(b)
		if err := b.Start(ctx); err != nil {
			t.Fatal(err)
		}
		buses = append(buses, b)
		defer b.Close()
	}

	tenantID := newTenant(t, db)
	emit(t, db, tenantID, "test.nats.ok", map[string]any{"n": 1})
	emit(t, db, tenantID, "test.nats.flaky", nil)
	if _, err := events.NewDispatcher(db.App, buses[0], nil).DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := db.Owner.QueryRow(ctx, `SELECT count(*) FROM core.outbox WHERE tenant_id = $1 AND published_at IS NULL`, tenantID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("%d outbox rows not published to the stream", pending)
	}

	probe.wait(t, "the ok handler", func() bool { return len(probe.ok) == 1 })
	probe.wait(t, "the flaky handler to succeed after retries", func() bool { return probe.flakyDone })
	probe.wait(t, "the catch-all handler", func() bool { return probe.all == 2 })
	probe.mu.Lock()
	e := probe.okEvent
	if !probe.identity || e.TenantID != tenantID || string(e.Payload) != `{"n": 1}` && string(e.Payload) != `{"n":1}` {
		t.Fatalf("event %+v, identity %v", e, probe.identity)
	}
	if probe.flaky != 3 {
		t.Fatalf("flaky handler ran %d times, want 3", probe.flaky)
	}
	probe.mu.Unlock()

	// The outbox is at least once: the same event published again is dropped by the stream.
	if err := buses[1].Publish(ctx, e); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if n := probe.ok[e.ID]; n != 1 {
		t.Fatalf("event handled %d times across both processes, want once", n)
	}
	if probe.all != 2 {
		t.Fatalf("catch-all saw %d events, want 2", probe.all)
	}
}
