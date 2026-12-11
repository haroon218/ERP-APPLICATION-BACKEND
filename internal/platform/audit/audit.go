// Package audit writes and reads the append-only audit log (audit.audit_log).
package audit

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
)

// Actions recorded in the log.
const (
	ActionCreate   = "create"
	ActionUpdate   = "update"
	ActionDelete   = "delete"
	ActionPost     = "post"
	ActionCancel   = "cancel"
	ActionApprove  = "approve"
	ActionLogin    = "login"
	ActionExport   = "export"
	ActionPrint    = "print"
	ActionOverride = "override"
)

// RequestInfo is where a request came from. The HTTP layer puts it in the context.
type RequestInfo struct {
	IP        string
	UserAgent string
	RequestID string
	// APIKeyID is the API key the request authenticated with (uuid.Nil for a user session).
	APIKeyID uuid.UUID
}

type infoKey struct{}

// WithRequestInfo returns a context carrying the request origin.
func WithRequestInfo(ctx context.Context, info RequestInfo) context.Context {
	return context.WithValue(ctx, infoKey{}, info)
}

// RequestInfoFrom returns the request origin, or a zero value for background work.
func RequestInfoFrom(ctx context.Context) RequestInfo {
	info, _ := ctx.Value(infoKey{}).(RequestInfo)
	return info
}

// Write appends one audit row inside the caller's transaction, so the row commits or rolls back
// with the change it describes. before and after are any JSON-serialisable values (nil = none).
// Never pass secrets (password hashes, tokens) in before or after.
func Write(ctx context.Context, tx pgx.Tx, entity string, entityID uuid.UUID, action string, before, after any) error {
	id, _ := tenancy.From(ctx)
	info := RequestInfoFrom(ctx)
	b, err := toJSON(before)
	if err != nil {
		return err
	}
	a, err := toJSON(after)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO audit.audit_log (id, tenant_id, company_id, user_id, entity, entity_id, action, before, after, ip, user_agent, request_id, api_key_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		ids.New(), id.TenantID, nullUUID(id.CompanyID), nullUUID(id.UserID), entity, nullUUID(entityID), action,
		b, a, nullStr(info.IP), nullStr(info.UserAgent), nullStr(info.RequestID), nullUUID(info.APIKeyID))
	return err
}

func toJSON(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	return json.Marshal(v)
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Entry is one row of the audit log.
type Entry struct {
	ID         uuid.UUID       `json:"id"`
	OccurredAt time.Time       `json:"occurred_at"`
	CompanyID  *uuid.UUID      `json:"company_id,omitempty"`
	UserID     *uuid.UUID      `json:"user_id,omitempty"`
	Entity     string          `json:"entity"`
	EntityID   *uuid.UUID      `json:"entity_id,omitempty"`
	Action     string          `json:"action"`
	Before     json.RawMessage `json:"before,omitempty"`
	After      json.RawMessage `json:"after,omitempty"`
	IP         *string         `json:"ip,omitempty"`
	UserAgent  *string         `json:"user_agent,omitempty"`
	RequestID  *string         `json:"request_id,omitempty"`
	APIKeyID   *uuid.UUID      `json:"api_key_id,omitempty"`
}

// Filter narrows a List call. Zero values mean "any".
type Filter struct {
	Entity   string
	EntityID uuid.UUID
	UserID   uuid.UUID
	Action   string
	From     time.Time
	To       time.Time
	// Keyset position: rows strictly older than (BeforeAt, BeforeID).
	BeforeAt time.Time
	BeforeID uuid.UUID
	Limit    int
}

// List returns audit rows newest first using keyset pagination on (occurred_at, id).
func List(ctx context.Context, tx pgx.Tx, f Filter) ([]Entry, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	rows, err := tx.Query(ctx, `
		SELECT id, occurred_at, company_id, user_id, entity, entity_id, action, before, after, ip, user_agent, request_id, api_key_id
		FROM audit.audit_log
		WHERE ($1 = '' OR entity = $1)
		  AND ($2::uuid IS NULL OR entity_id = $2)
		  AND ($3::uuid IS NULL OR user_id = $3)
		  AND ($4 = '' OR action = $4)
		  AND ($5::timestamptz IS NULL OR occurred_at >= $5)
		  AND ($6::timestamptz IS NULL OR occurred_at < $6)
		  AND ($7::timestamptz IS NULL OR (occurred_at, id) < ($7, $8::uuid))
		ORDER BY occurred_at DESC, id DESC
		LIMIT $9`,
		f.Entity, nullUUID(f.EntityID), nullUUID(f.UserID), f.Action, nullTime(f.From), nullTime(f.To),
		nullTime(f.BeforeAt), f.BeforeID, f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Entry, 0, f.Limit)
	for rows.Next() {
		var e Entry
		var before, after []byte
		if err := rows.Scan(&e.ID, &e.OccurredAt, &e.CompanyID, &e.UserID, &e.Entity, &e.EntityID, &e.Action,
			&before, &after, &e.IP, &e.UserAgent, &e.RequestID, &e.APIKeyID); err != nil {
			return nil, err
		}
		e.Before, e.After = before, after
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
