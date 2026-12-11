package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/jobs"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/webhook"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Webhooks (docs/16 §8, ADR-0028). A company subscribes an https URL to event types. The outbox
// subscriber (SubscribeWebhooks) queues one delivery per matching webhook and event; the worker job
// (WebhookJob) sends due deliveries signed with the webhook's secret, retries failures with back-off
// and logs every attempt.

// Webhook permissions (catalog: core.webhook.*).
const (
	PermWebhookView   = "core.webhook.view"
	PermWebhookCreate = "core.webhook.create"
	PermWebhookEdit   = "core.webhook.edit"
	PermWebhookDelete = "core.webhook.delete"
)

// Delivery settings.
const (
	// WebhookMaxAttempts is how many times one delivery is tried before it is marked failed.
	WebhookMaxAttempts = 8
	// WebhookDisableAfter is how long a webhook may fail without a success before it is switched off.
	WebhookDisableAfter = 72 * time.Hour
	// WebhookSecretOverlap is how long a rotated-out secret keeps signing.
	WebhookSecretOverlap = 24 * time.Hour
	// WebhookTestEvent is the type of the ping sent by POST /core/webhooks/{id}/test.
	WebhookTestEvent = "core.webhook.test"
	webhookJobName   = "core.webhook_deliver"
	webhookBatch     = 50
	webhookLease     = 5 * time.Minute
)

// webhookBackoff is the wait after failed attempt n (1-based): 1 m, 5 m, 30 m, 2 h, 6 h, 12 h, 24 h.
var webhookBackoff = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour}

// WebhookRetryDelay returns the wait after failed attempt n, with ±10 % jitter.
func WebhookRetryDelay(attempt int) time.Duration {
	i := min(max(attempt-1, 0), len(webhookBackoff)-1)
	d := webhookBackoff[i]
	return d + time.Duration((rand.Float64()*0.2-0.1)*float64(d))
}

// Webhook is a subscription. The secret is shown only when the webhook is created or rotated.
type Webhook struct {
	ID              uuid.UUID  `json:"id"`
	CompanyID       uuid.UUID  `json:"company_id"`
	Name            string     `json:"name"`
	URL             string     `json:"url"`
	Events          []string   `json:"events"`
	IsActive        bool       `json:"is_active"`
	IncludeCost     bool       `json:"include_cost"`
	IncludeProfit   bool       `json:"include_profit"`
	FailingSince    *time.Time `json:"failing_since,omitempty"`
	DisabledReason  *string    `json:"disabled_reason,omitempty"`
	PrevSecretUntil *time.Time `json:"previous_secret_valid_until,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	CreatedBy       uuid.UUID  `json:"created_by"`
	UpdatedAt       time.Time  `json:"updated_at"`
	Version         int        `json:"version"`
}

// WebhookWithSecret carries the signing secret, shown once.
type WebhookWithSecret struct {
	Webhook
	Secret string `json:"secret"`
}

// WebhookInput creates or (with Version) updates a webhook. Events are event types or wildcards:
// "sales.invoice.posted", "sales.*" (everything under sales) or "*".
type WebhookInput struct {
	Name     string   `json:"name"`
	URL      string   `json:"url"`
	Events   []string `json:"events"`
	IsActive *bool    `json:"is_active"`
	Version  int      `json:"version"`
}

// WebhookDelivery is one event queued for one webhook.
type WebhookDelivery struct {
	ID             uuid.UUID       `json:"id"`
	WebhookID      uuid.UUID       `json:"webhook_id"`
	EventID        uuid.UUID       `json:"event_id"`
	EventType      string          `json:"event_type"`
	Status         string          `json:"status"` // pending, succeeded, failed
	Attempts       int             `json:"attempts"`
	NextAttemptAt  *time.Time      `json:"next_attempt_at,omitempty"`
	LastStatusCode *int            `json:"last_status_code,omitempty"`
	LastError      *string         `json:"last_error,omitempty"`
	LastAttemptAt  *time.Time      `json:"last_attempt_at,omitempty"`
	DeliveredAt    *time.Time      `json:"delivered_at,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	Payload        json.RawMessage `json:"payload,omitempty"`
}

// WebhookAttempt is one line of the delivery log.
type WebhookAttempt struct {
	Attempt     int       `json:"attempt"`
	StatusCode  *int      `json:"status_code,omitempty"`
	Error       *string   `json:"error,omitempty"`
	Response    *string   `json:"response,omitempty"`
	DurationMS  int       `json:"duration_ms"`
	AttemptedAt time.Time `json:"attempted_at"`
}

var eventPatternRe = regexp.MustCompile(`^(\*|[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*(\.\*)?)$`)

// EventMatches reports whether an event type matches a webhook's pattern.
func EventMatches(pattern, eventType string) bool {
	if pattern == "*" {
		return true
	}
	if p, ok := strings.CutSuffix(pattern, ".*"); ok {
		return strings.HasPrefix(eventType, p+".")
	}
	return pattern == eventType
}

func (s *Service) keys() (*auth.Keyring, error) {
	if s.Auth == nil || s.Auth.Keys == nil {
		return nil, errors.New("core: webhooks need the application key ring")
	}
	return s.Auth.Keys, nil
}

func webhookAAD(id uuid.UUID) []byte { return []byte("core.webhooks.secret:" + id.String()) }

func (in *WebhookInput) validate(ctx context.Context, res webhook.Resolver) error {
	in.Name = strings.TrimSpace(in.Name)
	in.URL = strings.TrimSpace(in.URL)
	fields := map[string]string{}
	if in.Name == "" || len(in.Name) > 100 {
		fields["name"] = "1 to 100 characters"
	}
	if err := webhook.CheckURL(ctx, in.URL, res); err != nil {
		fields["url"] = strings.TrimPrefix(err.Error(), webhook.ErrUnsafeURL.Error()+": ")
	}
	seen := map[string]bool{}
	evs := make([]string, 0, len(in.Events))
	for _, e := range in.Events {
		e = strings.TrimSpace(e)
		if len(e) > 100 || !eventPatternRe.MatchString(e) {
			fields["events"] = fmt.Sprintf("%q is not an event type or pattern like sales.*", e)
			continue
		}
		if !seen[e] {
			seen[e] = true
			evs = append(evs, e)
		}
	}
	if len(evs) == 0 && fields["events"] == "" {
		fields["events"] = "give at least one event type"
	}
	if len(evs) > 50 {
		fields["events"] = "at most 50 event types"
	}
	in.Events = evs
	if len(fields) > 0 {
		e := apperr.Validation("invalid_webhook", "The webhook is not valid.")
		e.Fields = fields
		return e
	}
	return nil
}

const webhookCols = `id, company_id, name, url, events, is_active, include_cost, include_profit, failing_since, disabled_reason,
	prev_secret_until, created_at, created_by, updated_at, version`

func scanWebhook(row pgx.Row) (Webhook, error) {
	var w Webhook
	err := row.Scan(&w.ID, &w.CompanyID, &w.Name, &w.URL, &w.Events, &w.IsActive, &w.IncludeCost, &w.IncludeProfit, &w.FailingSince,
		&w.DisabledReason, &w.PrevSecretUntil, &w.CreatedAt, &w.CreatedBy, &w.UpdatedAt, &w.Version)
	return w, err
}

func (s *Service) getWebhook(ctx context.Context, tx pgx.Tx, id uuid.UUID, lock bool) (Webhook, error) {
	who, _ := tenancy.From(ctx)
	q := `SELECT ` + webhookCols + ` FROM core.webhooks WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL`
	if lock {
		q += ` FOR UPDATE`
	}
	w, err := scanWebhook(tx.QueryRow(ctx, q, id, who.CompanyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return w, apperr.NotFound("The webhook")
	}
	return w, err
}

// CreateWebhook subscribes a URL of the active company and returns its new signing secret.
func (s *Service) CreateWebhook(ctx context.Context, in WebhookInput) (WebhookWithSecret, error) {
	if err := in.validate(ctx, s.Resolver); err != nil {
		return WebhookWithSecret{}, err
	}
	keys, err := s.keys()
	if err != nil {
		return WebhookWithSecret{}, err
	}
	secret, err := webhook.NewSecret()
	if err != nil {
		return WebhookWithSecret{}, err
	}
	who, _ := tenancy.From(ctx)
	id := ids.New()
	sealed, err := keys.Seal([]byte(secret), webhookAAD(id))
	if err != nil {
		return WebhookWithSecret{}, err
	}
	active := in.IsActive == nil || *in.IsActive
	var out WebhookWithSecret
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		w, err := scanWebhook(tx.QueryRow(ctx, `
			INSERT INTO core.webhooks (id, tenant_id, company_id, name, url, events, secret_sealed, include_cost, include_profit, is_active, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)
			RETURNING `+webhookCols,
			id, who.TenantID, who.CompanyID, in.Name, in.URL, in.Events, sealed,
			who.Can("inventory.cost.view"), who.Can("sales.profit.view"), active, who.UserID))
		if err != nil {
			return err
		}
		out = WebhookWithSecret{Webhook: w, Secret: secret}
		return audit.Write(ctx, tx, "core.webhook", id, audit.ActionCreate, nil, w)
	})
	return out, err
}

// ListWebhooks returns the company's webhooks, newest first.
func (s *Service) ListWebhooks(ctx context.Context, beforeAt time.Time, beforeID uuid.UUID, limit int) ([]Webhook, error) {
	var before *time.Time
	if !beforeAt.IsZero() {
		before = &beforeAt
	}
	out := []Webhook{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		rows, err := tx.Query(ctx, `SELECT `+webhookCols+` FROM core.webhooks
			WHERE company_id = $1 AND deleted_at IS NULL AND ($2::timestamptz IS NULL OR (created_at, id) < ($2, $3))
			ORDER BY created_at DESC, id DESC LIMIT $4`, who.CompanyID, before, beforeID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			w, err := scanWebhook(rows)
			if err != nil {
				return err
			}
			out = append(out, w)
		}
		return rows.Err()
	})
	return out, err
}

// GetWebhook returns one webhook of the active company.
func (s *Service) GetWebhook(ctx context.Context, id uuid.UUID) (Webhook, error) {
	var out Webhook
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.getWebhook(ctx, tx, id, false)
		return err
	})
	return out, err
}

// UpdateWebhook changes name, URL, events and the active flag (optimistic locking on Version).
// Switching a webhook back on clears its failure record.
func (s *Service) UpdateWebhook(ctx context.Context, id uuid.UUID, in WebhookInput) (Webhook, error) {
	if err := in.validate(ctx, s.Resolver); err != nil {
		return Webhook{}, err
	}
	var out Webhook
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := s.getWebhook(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if in.Version != before.Version {
			return apperr.Conflict("version_conflict", "The webhook was changed by someone else. Reload and try again.")
		}
		active := before.IsActive
		if in.IsActive != nil {
			active = *in.IsActive
		}
		if out, err = scanWebhook(tx.QueryRow(ctx, `
			UPDATE core.webhooks SET name = $2, url = $3, events = $4, is_active = $5,
			  failing_since = CASE WHEN $5 AND NOT is_active THEN NULL ELSE failing_since END,
			  disabled_reason = CASE WHEN $5 THEN NULL ELSE disabled_reason END,
			  updated_at = now(), updated_by = $6, version = version + 1
			WHERE id = $1 RETURNING `+webhookCols, id, in.Name, in.URL, in.Events, active, optUUID(who.UserID))); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.webhook", id, audit.ActionUpdate, before, out)
	})
	return out, err
}

// DeleteWebhook removes a webhook; its pending deliveries are dropped as failed, the log stays.
func (s *Service) DeleteWebhook(ctx context.Context, id uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := s.getWebhook(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.webhooks SET deleted_at = now(), is_active = false, updated_by = $2, version = version + 1 WHERE id = $1`,
			id, optUUID(who.UserID)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.webhook_deliveries SET status = 'failed', last_error = 'webhook deleted' WHERE webhook_id = $1 AND status = 'pending'`, id); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.webhook", id, audit.ActionDelete, before, nil)
	})
}

// RotateWebhookSecret issues a new secret. The previous one keeps signing (a second v1) for 24 hours
// so receivers can switch over without losing deliveries.
func (s *Service) RotateWebhookSecret(ctx context.Context, id uuid.UUID) (WebhookWithSecret, error) {
	keys, err := s.keys()
	if err != nil {
		return WebhookWithSecret{}, err
	}
	secret, err := webhook.NewSecret()
	if err != nil {
		return WebhookWithSecret{}, err
	}
	sealed, err := keys.Seal([]byte(secret), webhookAAD(id))
	if err != nil {
		return WebhookWithSecret{}, err
	}
	var out WebhookWithSecret
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if _, err := s.getWebhook(ctx, tx, id, true); err != nil {
			return err
		}
		w, err := scanWebhook(tx.QueryRow(ctx, `
			UPDATE core.webhooks SET prev_secret_sealed = secret_sealed, prev_secret_until = now() + make_interval(secs => $3), secret_sealed = $2,
			  updated_at = now(), updated_by = $4, version = version + 1
			WHERE id = $1 RETURNING `+webhookCols, id, sealed, WebhookSecretOverlap.Seconds(), optUUID(who.UserID)))
		if err != nil {
			return err
		}
		out = WebhookWithSecret{Webhook: w, Secret: secret}
		return audit.Write(ctx, tx, "core.webhook", id, audit.ActionUpdate, nil, map[string]any{"event": "secret_rotated"})
	})
	return out, err
}

// TestWebhook queues a core.webhook.test ping for the webhook and returns the delivery.
func (s *Service) TestWebhook(ctx context.Context, id uuid.UUID) (WebhookDelivery, error) {
	var out WebhookDelivery
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		w, err := s.getWebhook(ctx, tx, id, false)
		if err != nil {
			return err
		}
		e := events.Event{ID: ids.New(), TenantID: who.TenantID, CompanyID: who.CompanyID, Type: WebhookTestEvent,
			AggregateType: "core.webhook", AggregateID: w.ID, OccurredAt: time.Now().UTC(), Payload: json.RawMessage(`{"ping":true}`)}
		did, err := queueDelivery(ctx, tx, w.ID, w.IncludeCost, w.IncludeProfit, e)
		if err != nil {
			return err
		}
		out, err = getDelivery(ctx, tx, did, true)
		return err
	})
	return out, err
}

const deliveryCols = `id, webhook_id, event_id, event_type, status, attempts, next_attempt_at, last_status_code, last_error,
	last_attempt_at, delivered_at, created_at`

func scanDelivery(row pgx.Row, withPayload bool) (WebhookDelivery, error) {
	var d WebhookDelivery
	var next time.Time
	dst := []any{&d.ID, &d.WebhookID, &d.EventID, &d.EventType, &d.Status, &d.Attempts, &next, &d.LastStatusCode, &d.LastError,
		&d.LastAttemptAt, &d.DeliveredAt, &d.CreatedAt}
	var payload []byte
	if withPayload {
		dst = append(dst, &payload)
	}
	err := row.Scan(dst...)
	if d.Status == "pending" {
		d.NextAttemptAt = &next
	}
	d.Payload = payload
	return d, err
}

func getDelivery(ctx context.Context, tx pgx.Tx, id uuid.UUID, withPayload bool) (WebhookDelivery, error) {
	who, _ := tenancy.From(ctx)
	q := `SELECT ` + deliveryCols
	if withPayload {
		q += `, payload`
	}
	d, err := scanDelivery(tx.QueryRow(ctx, q+` FROM core.webhook_deliveries WHERE id = $1 AND company_id = $2`, id, who.CompanyID), withPayload)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, apperr.NotFound("The delivery")
	}
	return d, err
}

// ListDeliveries returns a webhook's deliveries, newest first.
func (s *Service) ListDeliveries(ctx context.Context, webhookID uuid.UUID, status string, beforeAt time.Time, beforeID uuid.UUID, limit int) ([]WebhookDelivery, error) {
	if status != "" && status != "pending" && status != "succeeded" && status != "failed" {
		return nil, apperr.Validation("invalid_query", "status must be pending, succeeded or failed.")
	}
	var before *time.Time
	if !beforeAt.IsZero() {
		before = &beforeAt
	}
	out := []WebhookDelivery{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := s.getWebhook(ctx, tx, webhookID, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+deliveryCols+` FROM core.webhook_deliveries
			WHERE webhook_id = $1 AND ($2 = '' OR status = $2) AND ($3::timestamptz IS NULL OR (created_at, id) < ($3, $4))
			ORDER BY created_at DESC, id DESC LIMIT $5`, webhookID, status, before, beforeID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			d, err := scanDelivery(rows, false)
			if err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// DeliveryAttempts returns the log of one delivery with its payload.
func (s *Service) DeliveryAttempts(ctx context.Context, id uuid.UUID) (WebhookDelivery, []WebhookAttempt, error) {
	var d WebhookDelivery
	out := []WebhookAttempt{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if d, err = getDelivery(ctx, tx, id, true); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT attempt, status_code, error, response, duration_ms, attempted_at
			FROM core.webhook_attempts WHERE delivery_id = $1 ORDER BY attempt LIMIT 100`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a WebhookAttempt
			if err := rows.Scan(&a.Attempt, &a.StatusCode, &a.Error, &a.Response, &a.DurationMS, &a.AttemptedAt); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return d, out, err
}

// RetryDelivery sends a delivery again at once: a failed one gets a fresh set of attempts.
func (s *Service) RetryDelivery(ctx context.Context, id uuid.UUID) (WebhookDelivery, error) {
	var out WebhookDelivery
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		d, err := getDelivery(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if d.Status == "succeeded" {
			return apperr.Conflict("already_delivered", "This delivery already succeeded.")
		}
		var active bool
		if err := tx.QueryRow(ctx, `SELECT is_active AND deleted_at IS NULL FROM core.webhooks WHERE id = $1`, d.WebhookID).Scan(&active); err != nil {
			return err
		}
		if !active {
			return apperr.Conflict("webhook_inactive", "Switch the webhook on before retrying its deliveries.")
		}
		if _, err := tx.Exec(ctx, `UPDATE core.webhook_deliveries SET status = 'pending', next_attempt_at = now(),
			attempts = CASE WHEN status = 'failed' THEN 0 ELSE attempts END WHERE id = $1`, id); err != nil {
			return err
		}
		out, err = getDelivery(ctx, tx, id, false)
		return err
	})
	return out, err
}

// ---- queueing from the outbox ----

var (
	costKeyRe   = regexp.MustCompile(`(?i)cost|cogs|valuation`)
	profitKeyRe = regexp.MustCompile(`(?i)profit|margin`)
)

// stripSensitive removes cost and profit fields the webhook's creator could not see.
func stripSensitive(v any, cost, profit bool) any {
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			if (!cost && costKeyRe.MatchString(k)) || (!profit && profitKeyRe.MatchString(k)) {
				delete(x, k)
				continue
			}
			x[k] = stripSensitive(c, cost, profit)
		}
	case []any:
		for i, c := range x {
			x[i] = stripSensitive(c, cost, profit)
		}
	}
	return v
}

type webhookBody struct {
	ID         uuid.UUID       `json:"id"`
	Type       string          `json:"type"`
	OccurredAt time.Time       `json:"occurred_at"`
	TenantID   uuid.UUID       `json:"tenant_id"`
	CompanyID  uuid.UUID       `json:"company_id"`
	Data       json.RawMessage `json:"data"`
}

func queueDelivery(ctx context.Context, tx pgx.Tx, webhookID uuid.UUID, cost, profit bool, e events.Event) (uuid.UUID, error) {
	data := json.RawMessage(e.Payload)
	if len(data) == 0 {
		data = json.RawMessage("{}")
	}
	if !cost || !profit {
		var v any
		if err := json.Unmarshal(data, &v); err == nil {
			if b, err := json.Marshal(stripSensitive(v, cost, profit)); err == nil {
				data = b
			}
		}
	}
	body, err := json.Marshal(webhookBody{ID: e.ID, Type: e.Type, OccurredAt: e.OccurredAt.UTC(), TenantID: e.TenantID, CompanyID: e.CompanyID, Data: data})
	if err != nil {
		return uuid.Nil, err
	}
	id := ids.New()
	tag, err := tx.Exec(ctx, `
		INSERT INTO core.webhook_deliveries (id, tenant_id, company_id, webhook_id, event_id, event_type, payload)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (tenant_id, webhook_id, event_id) DO NOTHING`,
		id, e.TenantID, e.CompanyID, webhookID, e.ID, e.Type, body)
	if err != nil || tag.RowsAffected() == 0 {
		return uuid.Nil, err
	}
	return id, nil
}

// QueueWebhookDeliveries queues an outbox event for every active webhook of its company that
// subscribes to its type. It is idempotent: a redelivered event is queued once per webhook.
func QueueWebhookDeliveries(ctx context.Context, pool *pgxpool.Pool, e events.Event) error {
	if e.CompanyID == uuid.Nil {
		var p struct {
			CompanyID uuid.UUID `json:"company_id"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		e.CompanyID = p.CompanyID
	}
	if e.CompanyID == uuid.Nil || e.TenantID == uuid.Nil || strings.HasPrefix(e.Type, "core.webhook.") {
		return nil
	}
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: e.TenantID, CompanyID: e.CompanyID})
	return tenancy.WithTx(tctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, events, include_cost, include_profit FROM core.webhooks
			WHERE company_id = $1 AND is_active AND deleted_at IS NULL ORDER BY id`, e.CompanyID)
		if err != nil {
			return err
		}
		type hook struct {
			id           uuid.UUID
			events       []string
			cost, profit bool
		}
		hooks, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (hook, error) {
			var h hook
			err := r.Scan(&h.id, &h.events, &h.cost, &h.profit)
			return h, err
		})
		if err != nil {
			return err
		}
		for _, h := range hooks {
			match := false
			for _, p := range h.events {
				if EventMatches(p, e.Type) {
					match = true
					break
				}
			}
			if !match {
				continue
			}
			if _, err := queueDelivery(ctx, tx, h.id, h.cost, h.profit, e); err != nil {
				return err
			}
		}
		return nil
	})
}

// SubscribeWebhooks registers the outbox consumer that queues webhook deliveries.
func SubscribeWebhooks(bus events.Bus, pool *pgxpool.Pool) {
	bus.Subscribe("*", func(ctx context.Context, e events.Event) error { return QueueWebhookDeliveries(ctx, pool, e) })
}

// ---- sending ----

// WebhookSender sends due deliveries. Several workers can run it: deliveries are claimed with
// FOR UPDATE SKIP LOCKED and leased for five minutes while they are sent outside any transaction.
type WebhookSender struct {
	Pool   *pgxpool.Pool
	Keys   *auth.Keyring
	Client *http.Client // nil: webhook.NewClient(10 s)
	Log    *slog.Logger
}

type claimedDelivery struct {
	id, webhookID, ownerID, companyID uuid.UUID
	eventID                           uuid.UUID
	eventType                         string
	payload                           []byte
	attempt                           int
	url                               string
	secret, prevSecret                *string
	prevUntil                         *time.Time
	active                            bool
}

// SendPending sends what is due at now across all tenants and returns how many deliveries succeeded.
func (ws *WebhookSender) SendPending(ctx context.Context, now time.Time) (int, error) {
	rows, err := ws.Pool.Query(ctx, `SELECT core.webhook_pending_tenants($1)`, now)
	if err != nil {
		return 0, err
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, err
	}
	total := 0
	var errs []error
	for _, t := range tenants {
		n, err := ws.sendTenant(ctx, t, now)
		total += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

func (ws *WebhookSender) log() *slog.Logger {
	if ws.Log != nil {
		return ws.Log
	}
	return slog.Default()
}

func (ws *WebhookSender) sendTenant(ctx context.Context, tenantID uuid.UUID, now time.Time) (int, error) {
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID})
	var batch []claimedDelivery
	err := tenancy.WithTx(tctx, ws.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT d.id, d.webhook_id, w.created_by, d.company_id, d.event_id, d.event_type, d.payload::text, d.attempts + 1,
			       w.url, w.secret_sealed, w.prev_secret_sealed, w.prev_secret_until, w.is_active AND w.deleted_at IS NULL
			FROM core.webhook_deliveries d JOIN core.webhooks w ON w.id = d.webhook_id
			WHERE d.status = 'pending' AND d.next_attempt_at <= $1
			ORDER BY d.next_attempt_at, d.id LIMIT $2
			FOR UPDATE OF d SKIP LOCKED`, now, webhookBatch)
		if err != nil {
			return err
		}
		batch, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (claimedDelivery, error) {
			var c claimedDelivery
			var payload string
			err := r.Scan(&c.id, &c.webhookID, &c.ownerID, &c.companyID, &c.eventID, &c.eventType, &payload, &c.attempt,
				&c.url, &c.secret, &c.prevSecret, &c.prevUntil, &c.active)
			// jsonb prints with spaces; receivers get the compact form, exactly the signed bytes.
			var compact bytes.Buffer
			if json.Compact(&compact, []byte(payload)) == nil {
				c.payload = compact.Bytes()
			} else {
				c.payload = []byte(payload)
			}
			return c, err
		})
		if err != nil {
			return err
		}
		for _, c := range batch {
			if !c.active {
				if _, err := tx.Exec(ctx, `UPDATE core.webhook_deliveries SET status = 'failed', last_error = 'webhook switched off' WHERE id = $1`, c.id); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE core.webhook_deliveries SET attempts = attempts + 1, last_attempt_at = $2, next_attempt_at = $3 WHERE id = $1`,
				c.id, now, now.Add(webhookLease)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	client := ws.Client
	if client == nil {
		client = webhook.NewClient(10*time.Second, nil)
	}
	sent := 0
	var errs []error
	for _, c := range batch {
		if !c.active {
			continue
		}
		res := ws.send(ctx, client, c, now)
		if res.OK() {
			sent++
		}
		if err := ws.record(tctx, c, res, now); err != nil {
			errs = append(errs, err)
		}
	}
	return sent, errors.Join(errs...)
}

func (ws *WebhookSender) send(ctx context.Context, client *http.Client, c claimedDelivery, now time.Time) webhook.Result {
	if ws.Keys == nil {
		return webhook.Result{Err: errors.New("no key ring to open the webhook secret")}
	}
	var secrets [][]byte
	for _, s := range []*string{c.secret, c.prevSecret} {
		if s == nil || (s == c.prevSecret && (c.prevUntil == nil || !c.prevUntil.After(now))) {
			continue
		}
		plain, _, err := ws.Keys.Open(*s, webhookAAD(c.webhookID))
		if err != nil {
			return webhook.Result{Err: fmt.Errorf("open the webhook secret: %w", err)}
		}
		secrets = append(secrets, plain)
	}
	return webhook.Send(ctx, client, webhook.Delivery{URL: c.url, Body: c.payload, EventID: c.eventID.String(), EventType: c.eventType,
		Attempt: c.attempt, Secrets: secrets}, now)
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (ws *WebhookSender) record(ctx context.Context, c claimedDelivery, res webhook.Result, now time.Time) error {
	ctx = tenancy.WithIdentity(context.WithoutCancel(ctx), tenancy.Identity{TenantID: mustTenant(ctx), CompanyID: c.companyID})
	return tenancy.WithTx(ctx, ws.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		var code *int
		if res.StatusCode != 0 {
			code = &res.StatusCode
		}
		var errText *string
		if res.Err != nil {
			s := truncateText(res.Err.Error(), 1000)
			errText = &s
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO core.webhook_attempts (id, tenant_id, delivery_id, attempt, status_code, error, response, duration_ms, attempted_at)
			VALUES ($1, $2, $3, $4, $5, $6, nullif($7, ''), $8, $9)`,
			ids.New(), who.TenantID, c.id, c.attempt, code, errText, truncateText(res.Response, 1024), res.Duration.Milliseconds(), now); err != nil {
			return err
		}
		if res.OK() {
			if _, err := tx.Exec(ctx, `UPDATE core.webhook_deliveries SET status = 'succeeded', delivered_at = $2, last_status_code = $3, last_error = NULL
				WHERE id = $1`, c.id, now, code); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE core.webhooks SET failing_since = NULL WHERE id = $1 AND failing_since IS NOT NULL`, c.webhookID)
			return err
		}
		status, next := "pending", now.Add(WebhookRetryDelay(c.attempt))
		if c.attempt >= WebhookMaxAttempts {
			status = "failed"
		}
		if _, err := tx.Exec(ctx, `UPDATE core.webhook_deliveries SET status = $2, next_attempt_at = $3, last_status_code = $4, last_error = $5
			WHERE id = $1`, c.id, status, next, code, errText); err != nil {
			return err
		}
		var failingSince time.Time
		var name string
		if err := tx.QueryRow(ctx, `UPDATE core.webhooks SET failing_since = coalesce(failing_since, $2) WHERE id = $1 RETURNING failing_since, name`,
			c.webhookID, now).Scan(&failingSince, &name); err != nil {
			return err
		}
		ws.log().Warn("webhook delivery failed", "tenant", who.TenantID, "delivery", c.id, "attempt", c.attempt, "status", status, "error", res.Err)
		if status == "failed" {
			if err := notifyOwner(ctx, tx, c, "Webhook delivery failed",
				fmt.Sprintf("Webhook %q could not deliver %s after %d attempts.", name, c.eventType, c.attempt)); err != nil {
				return err
			}
		}
		if now.Sub(failingSince) >= WebhookDisableAfter {
			tag, err := tx.Exec(ctx, `UPDATE core.webhooks SET is_active = false, disabled_reason = 'failing for 3 days', version = version + 1
				WHERE id = $1 AND is_active`, c.webhookID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				return notifyOwner(ctx, tx, c, "Webhook switched off",
					fmt.Sprintf("Webhook %q failed for 3 days and was switched off. Fix the receiver and switch it on again.", name))
			}
		}
		return nil
	})
}

func mustTenant(ctx context.Context) uuid.UUID {
	id, _ := tenancy.From(ctx)
	return id.TenantID
}

// notifyOwner puts a message in the inbox of the user who created the webhook.
func notifyOwner(ctx context.Context, tx pgx.Tx, c claimedDelivery, title, body string) error {
	who, _ := tenancy.From(ctx)
	_, err := tx.Exec(ctx, `
		INSERT INTO core.notifications (id, tenant_id, company_id, user_id, kind, title, body, entity, entity_id)
		VALUES ($1, $2, $3, $4, 'webhook', $5, $6, 'core.webhook', $7)`,
		ids.New(), who.TenantID, c.companyID, c.ownerID, title, body, c.webhookID)
	return err
}

// WebhookJob is the worker job that sends due webhook deliveries.
func WebhookJob(ws *WebhookSender) jobs.Job {
	return jobs.Job{
		Name: webhookJobName, Scope: jobs.Global, Every: 30 * time.Second,
		Func: func(ctx context.Context, r jobs.Run) (int64, error) {
			if ws.Pool == nil {
				ws.Pool = r.Pool
			}
			n, err := ws.SendPending(ctx, r.Now)
			return int64(n), err
		},
	}
}

// ---- HTTP ----

func (h *HTTP) mountWebhooks(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireCompany)
		r.With(auth.Require(PermWebhookView)).Get("/core/webhooks", h.listWebhooks)
		r.With(auth.Require(PermWebhookCreate)).Post("/core/webhooks", h.createWebhook)
		r.With(auth.Require(PermWebhookView)).Get("/core/webhooks/{id}", h.getWebhookHTTP)
		r.With(auth.Require(PermWebhookEdit)).Put("/core/webhooks/{id}", h.updateWebhook)
		r.With(auth.Require(PermWebhookDelete)).Delete("/core/webhooks/{id}", h.deleteWebhook)
		r.With(auth.Require(PermWebhookEdit)).Post("/core/webhooks/{id}/rotate-secret", h.rotateWebhookSecret)
		r.With(auth.Require(PermWebhookEdit)).Post("/core/webhooks/{id}/test", h.testWebhook)
		r.With(auth.Require(PermWebhookView)).Get("/core/webhooks/{id}/deliveries", h.listDeliveries)
		r.With(auth.Require(PermWebhookView)).Get("/core/webhook-deliveries/{id}", h.getDeliveryLog)
		r.With(auth.Require(PermWebhookEdit)).Post("/core/webhook-deliveries/{id}/retry", h.retryDelivery)
	})
}

type createdCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

func pageParams(w http.ResponseWriter, r *http.Request) (createdCursor, int, bool) {
	limit, err := httpx.Limit(r, 50, 200)
	if err != nil {
		httpx.Error(w, r, err)
		return createdCursor{}, 0, false
	}
	var cur createdCursor
	if _, err := httpx.DecodeCursor(r, &cur); err != nil {
		httpx.Error(w, r, err)
		return createdCursor{}, 0, false
	}
	return cur, limit, true
}

func writePage[T any](w http.ResponseWriter, items []T, limit int, at func(T) (time.Time, uuid.UUID)) {
	page := httpx.Page[T]{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		t, id := at(page.Items[limit-1])
		page.NextCursor = httpx.EncodeCursor(createdCursor{At: t, ID: id})
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *HTTP) listWebhooks(w http.ResponseWriter, r *http.Request) {
	cur, limit, ok := pageParams(w, r)
	if !ok {
		return
	}
	items, err := h.Svc.ListWebhooks(r.Context(), cur.At, cur.ID, limit+1)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	writePage(w, items, limit, func(x Webhook) (time.Time, uuid.UUID) { return x.CreatedAt, x.ID })
}

func (h *HTTP) createWebhook(w http.ResponseWriter, r *http.Request) {
	var in WebhookInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := h.Svc.CreateWebhook(r.Context(), in)
	if err == nil {
		w.Header().Set("Cache-Control", "no-store")
	}
	respond(w, r, http.StatusCreated, out, err)
}

func (h *HTTP) withID(w http.ResponseWriter, r *http.Request, fn func(id uuid.UUID) (int, any, error)) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	status, v, err := fn(id)
	respond(w, r, status, v, err)
}

func (h *HTTP) getWebhookHTTP(w http.ResponseWriter, r *http.Request) {
	h.withID(w, r, func(id uuid.UUID) (int, any, error) {
		out, err := h.Svc.GetWebhook(r.Context(), id)
		return http.StatusOK, out, err
	})
}

func (h *HTTP) updateWebhook(w http.ResponseWriter, r *http.Request) {
	var in WebhookInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	h.withID(w, r, func(id uuid.UUID) (int, any, error) {
		out, err := h.Svc.UpdateWebhook(r.Context(), id, in)
		return http.StatusOK, out, err
	})
}

func (h *HTTP) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	h.withID(w, r, func(id uuid.UUID) (int, any, error) {
		return http.StatusNoContent, nil, h.Svc.DeleteWebhook(r.Context(), id)
	})
}

func (h *HTTP) rotateWebhookSecret(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	h.withID(w, r, func(id uuid.UUID) (int, any, error) {
		out, err := h.Svc.RotateWebhookSecret(r.Context(), id)
		return http.StatusOK, out, err
	})
}

func (h *HTTP) testWebhook(w http.ResponseWriter, r *http.Request) {
	h.withID(w, r, func(id uuid.UUID) (int, any, error) {
		out, err := h.Svc.TestWebhook(r.Context(), id)
		return http.StatusAccepted, out, err
	})
}

func (h *HTTP) listDeliveries(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	cur, limit, ok := pageParams(w, r)
	if !ok {
		return
	}
	items, err := h.Svc.ListDeliveries(r.Context(), id, r.URL.Query().Get("status"), cur.At, cur.ID, limit+1)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	writePage(w, items, limit, func(x WebhookDelivery) (time.Time, uuid.UUID) { return x.CreatedAt, x.ID })
}

// WebhookDeliveryLog is a delivery with its payload and every attempt.
type WebhookDeliveryLog struct {
	WebhookDelivery
	AttemptLog []WebhookAttempt `json:"attempt_log"`
}

func (h *HTTP) getDeliveryLog(w http.ResponseWriter, r *http.Request) {
	h.withID(w, r, func(id uuid.UUID) (int, any, error) {
		d, attempts, err := h.Svc.DeliveryAttempts(r.Context(), id)
		return http.StatusOK, WebhookDeliveryLog{WebhookDelivery: d, AttemptLog: attempts}, err
	})
}

func (h *HTTP) retryDelivery(w http.ResponseWriter, r *http.Request) {
	h.withID(w, r, func(id uuid.UUID) (int, any, error) {
		out, err := h.Svc.RetryDelivery(r.Context(), id)
		return http.StatusOK, out, err
	})
}
