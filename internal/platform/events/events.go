// Package events implements the transactional outbox and an in-process event bus (ADR-0004).
//
// Events are for side effects only (cache invalidation, summary tables, notifications, webhooks).
// Stock and GL posting never go through events.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
)

// Event is one published fact.
type Event struct {
	ID       uuid.UUID `json:"id"`
	TenantID uuid.UUID `json:"tenant_id"`
	// CompanyID is the active company of the transaction that emitted the event (uuid.Nil when it had none).
	CompanyID     uuid.UUID       `json:"company_id"`
	Type          string          `json:"type"`
	AggregateType string          `json:"aggregate_type"`
	AggregateID   uuid.UUID       `json:"aggregate_id"`
	Payload       json.RawMessage `json:"payload"`
	OccurredAt    time.Time       `json:"occurred_at"`
}

// Emit writes an event to core.outbox inside the business transaction. It is published after commit
// by the Dispatcher, at least once: handlers must be idempotent (use Event.ID to de-duplicate).
func Emit(ctx context.Context, tx pgx.Tx, eventType, aggregateType string, aggregateID uuid.UUID, payload any) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	body := []byte("{}")
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("events: marshal payload: %w", err)
		}
		body = b
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core.outbox (id, tenant_id, company_id, event_type, aggregate_type, aggregate_id, payload)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		ids.New(), id.TenantID, nullUUID(id.CompanyID), eventType, aggregateType, aggregateID, body)
	return err
}

// Handler consumes an event. Returning an error makes the dispatcher retry the event later.
type Handler func(ctx context.Context, e Event) error

// Bus delivers events to subscribers. The in-process implementation can be replaced by NATS JetStream.
type Bus interface {
	Publish(ctx context.Context, e Event) error
	// Subscribe registers a handler for an event type. "*" receives every event.
	Subscribe(eventType string, h Handler)
}

// InProcess is a synchronous Bus: Publish calls every matching handler in registration order.
type InProcess struct {
	mu       sync.RWMutex
	handlers map[string][]Handler
}

// NewInProcess returns an empty bus.
func NewInProcess() *InProcess { return &InProcess{handlers: make(map[string][]Handler)} }

// Subscribe registers a handler.
func (b *InProcess) Subscribe(eventType string, h Handler) {
	b.mu.Lock()
	b.handlers[eventType] = append(b.handlers[eventType], h)
	b.mu.Unlock()
}

// Publish runs the handlers. All handlers run even if one fails; the errors are joined.
func (b *InProcess) Publish(ctx context.Context, e Event) error {
	b.mu.RLock()
	hs := append(append([]Handler{}, b.handlers[e.Type]...), b.handlers["*"]...)
	b.mu.RUnlock()
	var errs []error
	for _, h := range hs {
		if err := safeCall(ctx, h, e); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func safeCall(ctx context.Context, h Handler, e Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("events: handler panic: %v", r)
		}
	}()
	return h(ctx, e)
}

// Dispatcher moves events from core.outbox to the Bus.
type Dispatcher struct {
	Pool        *pgxpool.Pool
	Bus         Bus
	Log         *slog.Logger
	BatchSize   int
	MaxAttempts int
}

// NewDispatcher returns a dispatcher with default batch size 100 and 10 attempts per event.
func NewDispatcher(pool *pgxpool.Pool, bus Bus, log *slog.Logger) *Dispatcher {
	if log == nil {
		log = slog.Default()
	}
	return &Dispatcher{Pool: pool, Bus: bus, Log: log, BatchSize: 100, MaxAttempts: 10}
}

// Run polls until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := d.DispatchOnce(ctx); err != nil && ctx.Err() == nil {
			d.Log.Error("outbox dispatch failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// DispatchOnce publishes one batch per tenant that has pending events and returns how many were published.
// Rows are locked with FOR UPDATE SKIP LOCKED, so several dispatchers can run side by side.
func (d *Dispatcher) DispatchOnce(ctx context.Context) (int, error) {
	rows, err := d.Pool.Query(ctx, `SELECT core.outbox_pending_tenants($1)`, d.MaxAttempts)
	if err != nil {
		return 0, err
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, err
	}
	total := 0
	var errs []error
	for _, tenantID := range tenants {
		n, err := d.dispatchTenant(ctx, tenantID)
		total += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

func (d *Dispatcher) dispatchTenant(ctx context.Context, tenantID uuid.UUID) (int, error) {
	published := 0
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID})
	err := tenancy.WithTx(tctx, d.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, tenant_id, coalesce(company_id, '00000000-0000-0000-0000-000000000000'), event_type, aggregate_type, aggregate_id, payload, occurred_at
			FROM core.outbox
			WHERE published_at IS NULL AND attempts < $1
			ORDER BY occurred_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED`, d.MaxAttempts, d.BatchSize)
		if err != nil {
			return err
		}
		var batch []Event
		for rows.Next() {
			var e Event
			var payload []byte
			if err := rows.Scan(&e.ID, &e.TenantID, &e.CompanyID, &e.Type, &e.AggregateType, &e.AggregateID, &payload, &e.OccurredAt); err != nil {
				rows.Close()
				return err
			}
			e.Payload = payload
			batch = append(batch, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, e := range batch {
			if perr := d.Bus.Publish(ctx, e); perr != nil {
				d.Log.Warn("event handler failed; will retry", "event_id", e.ID, "type", e.Type, "error", perr)
				if _, err := tx.Exec(ctx, `UPDATE core.outbox SET attempts = attempts + 1, last_error = $2 WHERE id = $1`, e.ID, perr.Error()); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE core.outbox SET published_at = now(), attempts = attempts + 1, last_error = NULL WHERE id = $1`, e.ID); err != nil {
				return err
			}
			published++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return published, nil
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}
