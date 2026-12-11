package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/erp/erp/internal/platform/tenancy"
)

// NATS is a Bus on NATS JetStream (ADR-0030). The outbox dispatcher still reads core.outbox and
// publishes; Publish returns once the stream has stored the event (de-duplicated by event id), so
// the outbox row is marked published even if no handler runs yet. Every Subscribe call is a durable
// consumer shared by all processes: each event reaches one instance of each handler, which acks it
// on success and asks for redelivery with back-off on error (MaxDeliver times at most).
//
// Handlers run outside the dispatcher's transaction, with the event's tenant as identity, and must
// be idempotent (as with InProcess, delivery is at least once).
type NATS struct {
	Stream     string        // default "ERP_EVENTS"
	Subject    string        // subject prefix, default "erp.events."
	Durable    string        // consumer name prefix, default "erp"
	MaxDeliver int           // default 10
	AckWait    time.Duration // default 1 minute
	MaxAge     time.Duration // how long the stream keeps events, default 7 days
	Log        *slog.Logger

	nc *nats.Conn
	js jetstream.JetStream

	mu      sync.Mutex
	started context.Context
	subs    []natsSub
	running []jetstream.ConsumeContext
	counts  map[string]int
}

type natsSub struct {
	eventType, durable string
	h                  Handler
}

// DialNATS connects to url and makes sure the stream exists.
func DialNATS(ctx context.Context, url string, b *NATS, opts ...nats.Option) (*NATS, error) {
	if b == nil {
		b = &NATS{}
	}
	b.defaults()
	opts = append([]nats.Option{nats.Name("erp"), nats.MaxReconnects(-1)}, opts...)
	nc, err := nats.Connect(url, opts...)
	if err != nil {
		return nil, fmt.Errorf("events: nats connect: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("events: jetstream: %w", err)
	}
	b.nc, b.js = nc, js
	if _, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       b.Stream,
		Subjects:   []string{b.Subject + ">"},
		Storage:    jetstream.FileStorage,
		Retention:  jetstream.LimitsPolicy,
		MaxAge:     b.MaxAge,
		Duplicates: 10 * time.Minute, // a re-published outbox row inside this window is dropped
	}); err != nil {
		nc.Close()
		return nil, fmt.Errorf("events: nats stream %s: %w", b.Stream, err)
	}
	return b, nil
}

func (b *NATS) defaults() {
	if b.Stream == "" {
		b.Stream = "ERP_EVENTS"
	}
	if b.Subject == "" {
		b.Subject = "erp.events."
	}
	if b.Durable == "" {
		b.Durable = "erp"
	}
	if b.MaxDeliver <= 0 {
		b.MaxDeliver = 10
	}
	if b.AckWait <= 0 {
		b.AckWait = time.Minute
	}
	if b.MaxAge <= 0 {
		b.MaxAge = 7 * 24 * time.Hour
	}
	if b.Log == nil {
		b.Log = slog.Default()
	}
	if b.counts == nil {
		b.counts = map[string]int{}
	}
}

// Publish stores the event in the stream.
func (b *NATS) Publish(ctx context.Context, e Event) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = b.js.Publish(ctx, b.Subject+e.Type, data, jetstream.WithMsgID(e.ID.String()))
	if err != nil {
		return fmt.Errorf("events: nats publish %s: %w", e.Type, err)
	}
	return nil
}

// Subscribe registers a handler. The consumer starts with Start (or at once, after Start). The
// durable name comes from the event type and the registration order, so every process that
// registers the same handlers in the same order shares the same consumers.
func (b *NATS) Subscribe(eventType string, h Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.defaults()
	name := strings.NewReplacer(".", "_", "*", "all", ">", "all", " ", "_").Replace(eventType)
	b.counts[name]++
	s := natsSub{eventType: eventType, durable: fmt.Sprintf("%s_%s_%d", b.Durable, name, b.counts[name]), h: h}
	b.subs = append(b.subs, s)
	if b.started != nil {
		if err := b.consume(b.started, s); err != nil {
			b.Log.Error("events: nats subscribe failed", "type", eventType, "error", err)
		}
	}
}

// Start creates the durable consumers and runs the handlers until ctx ends or Close.
func (b *NATS) Start(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.started = ctx
	var errs []error
	for _, s := range b.subs {
		errs = append(errs, b.consume(ctx, s))
	}
	return errors.Join(errs...)
}

func (b *NATS) consume(ctx context.Context, s natsSub) error {
	filter := b.Subject + s.eventType
	if s.eventType == "*" {
		filter = b.Subject + ">"
	}
	c, err := b.js.CreateOrUpdateConsumer(ctx, b.Stream, jetstream.ConsumerConfig{
		Durable:       s.durable,
		FilterSubject: filter,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       b.AckWait,
		MaxDeliver:    b.MaxDeliver,
		// A handler added later starts with the events published after it, not the stream's history.
		DeliverPolicy: jetstream.DeliverNewPolicy,
	})
	if err != nil {
		return fmt.Errorf("events: nats consumer %s: %w", s.durable, err)
	}
	cc, err := c.Consume(func(m jetstream.Msg) { b.handle(ctx, s, m) })
	if err != nil {
		return fmt.Errorf("events: nats consume %s: %w", s.durable, err)
	}
	b.running = append(b.running, cc)
	return nil
}

func (b *NATS) handle(ctx context.Context, s natsSub, m jetstream.Msg) {
	var e Event
	if err := json.Unmarshal(m.Data(), &e); err != nil {
		b.Log.Error("events: undecodable message dropped", "consumer", s.durable, "error", err)
		_ = m.Term()
		return
	}
	hctx := tenancy.WithIdentity(context.WithoutCancel(ctx), tenancy.Identity{TenantID: e.TenantID})
	if err := safeCall(hctx, s.h, e); err != nil {
		attempt := uint64(1)
		if md, mdErr := m.Metadata(); mdErr == nil {
			attempt = md.NumDelivered
		}
		b.Log.Warn("event handler failed; will retry", "event_id", e.ID, "type", e.Type, "consumer", s.durable,
			"attempt", attempt, "error", err)
		_ = m.NakWithDelay(natsRetryDelay(attempt))
		return
	}
	_ = m.Ack()
}

// natsRetryDelay doubles from one second up to five minutes.
func natsRetryDelay(attempt uint64) time.Duration {
	attempt = max(attempt, 1)
	d := time.Second << min(attempt-1, 9)
	return min(d, 5*time.Minute)
}

// Close stops the consumers and closes the connection after the handlers in flight finish.
func (b *NATS) Close() {
	b.mu.Lock()
	for _, cc := range b.running {
		cc.Stop()
	}
	b.running = nil
	b.mu.Unlock()
	if b.nc != nil {
		_ = b.nc.Drain()
	}
}
