package reports

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Audit reports of doc 13 §3.10, over audit.audit_log and audit.login_history. Both tables are
// keyed by a timestamp; the date range is read as whole days in the company's time zone, and the
// bounds are computed once (an init plan), so partitions of audit_log outside the range are pruned
// at run time. Lists run newest first.

// AuditFilter is the common filter of the audit reports.
type AuditFilter struct {
	CompanyID uuid.UUID
	Range     Range
	UserID    uuid.UUID
	Entity    string
	Action    string
}

// tzFrom and tzTo turn the date parameters $2 and $3 into the company's local day bounds.
const (
	tzFrom = `($2::date::timestamp AT TIME ZONE (SELECT c.timezone FROM core.companies c WHERE c.id = $1))`
	tzTo   = `(($3::date + 1)::timestamp AT TIME ZONE (SELECT c.timezone FROM core.companies c WHERE c.id = $1))`
)

func (s *Service) auditArgs(ctx context.Context, f AuditFilter) ([]any, error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return nil, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return nil, err
	}
	return []any{co, rg.From, rg.To}, nil
}

// ---------------------------------------------------------------------------------------------
// User activity

// ActivityRow is one audited action.
type ActivityRow struct {
	At           time.Time  `json:"at"`
	ID           uuid.UUID  `json:"id"`
	UserID       *uuid.UUID `json:"user_id"`
	User         *string    `json:"user"`
	Impersonator *string    `json:"impersonator"`
	Action       string     `json:"action"`
	Entity       string     `json:"entity"`
	EntityID     *uuid.UUID `json:"entity_id"`
	Document     *string    `json:"document"`
	IP           *string    `json:"ip"`
	Device       *string    `json:"device"`
	RequestID    *string    `json:"request_id"`
}

// ActivityTotals count the actions in the range.
type ActivityTotals struct {
	Events int64 `json:"events"`
	Users  int64 `json:"users"`
}

const activityWhere = `
	WHERE a.occurred_at >= ` + tzFrom + ` AND a.occurred_at < ` + tzTo + `
	  AND (a.company_id = $1 OR a.company_id IS NULL)
	  AND ($4::uuid IS NULL OR a.user_id = $4) AND ($5 = '' OR a.entity = $5) AND ($6 = '' OR a.action = $6)`

const activitySQL = `
	SELECT a.occurred_at, a.id, a.user_id, u.full_name, im.full_name, a.action, a.entity, a.entity_id,
	       coalesce(a.after ->> 'doc_no', a.before ->> 'doc_no', a.after ->> 'code', a.before ->> 'code'), a.ip, a.user_agent, a.request_id
	FROM audit.audit_log a
	LEFT JOIN core.users u ON u.id = a.user_id
	LEFT JOIN core.users im ON im.id = a.impersonator_id` + activityWhere + `
	  AND (NOT $7 OR (a.occurred_at, a.id) < ($8, $9))
	ORDER BY a.occurred_at DESC, a.id DESC
	LIMIT $10`

// UserActivity lists what users did, newest first.
func (s *Service) UserActivity(ctx context.Context, f AuditFilter, pg PageReq) (Page[ActivityRow], error) {
	args, err := s.auditArgs(ctx, f)
	if err != nil {
		return Page[ActivityRow]{}, err
	}
	var cur eventCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[ActivityRow]{}, err
	}
	base := append(args, nullUUID(f.UserID), f.Entity, f.Action)
	return listQuery(ctx, s, pg, activitySQL, append(append([]any{}, base...), after, cur.T, cur.ID),
		func(r pgx.CollectableRow) (ActivityRow, error) {
			var x ActivityRow
			err := r.Scan(&x.At, &x.ID, &x.UserID, &x.User, &x.Impersonator, &x.Action, &x.Entity, &x.EntityID, &x.Document, &x.IP, &x.Device, &x.RequestID)
			return x, err
		},
		func(x ActivityRow) any { return eventCursor{T: x.At, ID: x.ID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t ActivityTotals
			err := tx.QueryRow(ctx, `SELECT count(*), count(DISTINCT a.user_id) FROM audit.audit_log a`+activityWhere, base...).Scan(&t.Events, &t.Users)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Document history

// HistoryRow is one changed field of one audited action (one row with an empty field when the
// action carried no field values).
type HistoryRow struct {
	At     time.Time       `json:"at"`
	ID     uuid.UUID       `json:"id"`
	User   *string         `json:"user"`
	Action string          `json:"action"`
	Field  string          `json:"field"`
	Before json.RawMessage `json:"before"`
	After  json.RawMessage `json:"after"`
}

// The fields are the keys of the before and after objects whose values differ.
const historySQL = `
	SELECT a.occurred_at, a.id, u.full_name, a.action, coalesce(f.k, ''),
	       CASE WHEN f.k IS NULL THEN NULL ELSE a.before -> f.k END, CASE WHEN f.k IS NULL THEN NULL ELSE a.after -> f.k END
	FROM audit.audit_log a
	LEFT JOIN core.users u ON u.id = a.user_id
	LEFT JOIN LATERAL (
		SELECT ks.k FROM (
			SELECT jsonb_object_keys(CASE WHEN jsonb_typeof(a.before) = 'object' THEN a.before ELSE '{}'::jsonb END) AS k
			UNION
			SELECT jsonb_object_keys(CASE WHEN jsonb_typeof(a.after) = 'object' THEN a.after ELSE '{}'::jsonb END)) ks
		WHERE (a.before -> ks.k) IS DISTINCT FROM (a.after -> ks.k)) f ON true
	WHERE a.entity = $2 AND a.entity_id = $3 AND (a.company_id = $1 OR a.company_id IS NULL)
	  AND (NOT $4 OR (a.occurred_at, a.id, coalesce(f.k, '')) > ($5, $6, $7))
	ORDER BY a.occurred_at, a.id, coalesce(f.k, '')
	LIMIT $8`

// DocumentHistory lists every recorded change to one document, field by field, oldest first.
func (s *Service) DocumentHistory(ctx context.Context, companyID uuid.UUID, entity string, entityID uuid.UUID, pg PageReq) (Page[HistoryRow], error) {
	co, err := company(ctx, companyID)
	if err != nil {
		return Page[HistoryRow]{}, err
	}
	if entity == "" || entityID == uuid.Nil {
		return Page[HistoryRow]{}, apperr.Validation("document_required", "entity and entity_id are required")
	}
	var cur eventCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[HistoryRow]{}, err
	}
	return listQuery(ctx, s, pg, historySQL, []any{co, entity, entityID, after, cur.T, cur.ID, cur.K},
		func(r pgx.CollectableRow) (HistoryRow, error) {
			var x HistoryRow
			var b, a []byte
			err := r.Scan(&x.At, &x.ID, &x.User, &x.Action, &x.Field, &b, &a)
			if b != nil {
				x.Before = json.RawMessage(b)
			}
			if a != nil {
				x.After = json.RawMessage(a)
			}
			return x, err
		},
		func(x HistoryRow) any { return eventCursor{T: x.At, ID: x.ID, K: x.Field} }, nil)
}

// ---------------------------------------------------------------------------------------------
// Login history

// LoginRow is one sign-in attempt. Result is success, failed or mfa_pending (password accepted,
// second factor still to come).
type LoginRow struct {
	At        time.Time  `json:"at"`
	ID        uuid.UUID  `json:"id"`
	UserID    *uuid.UUID `json:"user_id"`
	User      *string    `json:"user"`
	Email     *string    `json:"email"`
	IP        *string    `json:"ip"`
	UserAgent *string    `json:"user_agent"`
	Result    string     `json:"result"`
	Reason    *string    `json:"reason"`
}

// LoginTotals count the attempts.
type LoginTotals struct {
	Attempts int64 `json:"attempts"`
	Failed   int64 `json:"failed"`
}

// Sign-ins belong to the tenant, not to a company: the company only gives the time zone.
const loginWhere = `
	WHERE h.occurred_at >= ` + tzFrom + ` AND h.occurred_at < ` + tzTo + `
	  AND ($4::uuid IS NULL OR h.user_id = $4) AND ($5::boolean IS NULL OR (h.success AND h.reason IS NULL) = $5)`

const loginSQL = `
	SELECT h.occurred_at, h.id, h.user_id, u.full_name, h.email, h.ip, h.user_agent,
	       CASE WHEN h.success AND h.reason IS NULL THEN 'success' WHEN h.reason = 'mfa_pending' THEN 'mfa_pending' ELSE 'failed' END, h.reason
	FROM audit.login_history h
	LEFT JOIN core.users u ON u.id = h.user_id` + loginWhere + `
	  AND (NOT $6 OR (h.occurred_at, h.id) < ($7, $8))
	ORDER BY h.occurred_at DESC, h.id DESC
	LIMIT $9`

// LoginHistory lists sign-ins and failed attempts, newest first. success filters on the outcome
// (nil = all).
func (s *Service) LoginHistory(ctx context.Context, f AuditFilter, success *bool, pg PageReq) (Page[LoginRow], error) {
	args, err := s.auditArgs(ctx, f)
	if err != nil {
		return Page[LoginRow]{}, err
	}
	var cur eventCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[LoginRow]{}, err
	}
	base := append(args, nullUUID(f.UserID), success)
	return listQuery(ctx, s, pg, loginSQL, append(append([]any{}, base...), after, cur.T, cur.ID),
		func(r pgx.CollectableRow) (LoginRow, error) {
			var x LoginRow
			err := r.Scan(&x.At, &x.ID, &x.UserID, &x.User, &x.Email, &x.IP, &x.UserAgent, &x.Result, &x.Reason)
			return x, err
		},
		func(x LoginRow) any { return eventCursor{T: x.At, ID: x.ID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t LoginTotals
			err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE NOT h.success) FROM audit.login_history h`+loginWhere, base...).
				Scan(&t.Attempts, &t.Failed)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Deleted and voided documents

// DeletedRow is one deleted draft or cancelled document.
type DeletedRow struct {
	At       time.Time    `json:"at"`
	ID       uuid.UUID    `json:"id"`
	Action   string       `json:"action"`
	Entity   string       `json:"entity"`
	EntityID *uuid.UUID   `json:"entity_id"`
	Document *string      `json:"document"`
	Amount   *dec.Decimal `json:"amount"`
	User     *string      `json:"user"`
	Reason   *string      `json:"reason"`
}

// DeletedTotals count the rows.
type DeletedTotals struct {
	Deleted   int64 `json:"deleted"`
	Cancelled int64 `json:"cancelled"`
}

// Document number, amount and reason come from the audited before/after values. A cancelled
// document's number is also looked up on the voids of the pos module, whose audit row carries the
// invoice id only.
const deletedWhere = `
	WHERE a.action IN ('delete', 'cancel') AND a.occurred_at >= ` + tzFrom + ` AND a.occurred_at < ` + tzTo + `
	  AND (a.company_id = $1 OR a.company_id IS NULL)
	  AND ($4::uuid IS NULL OR a.user_id = $4) AND ($5 = '' OR a.entity = $5)`

const deletedSQL = `
	SELECT a.occurred_at, a.id, a.action, a.entity, a.entity_id,
	       coalesce(a.after ->> 'doc_no', a.before ->> 'doc_no', a.before ->> 'code', a.after ->> 'code'),
	       CASE WHEN coalesce(a.after ->> 'total', a.before ->> 'total') ~ '^-?[0-9]+(\.[0-9]+)?$'
	            THEN coalesce(a.after ->> 'total', a.before ->> 'total')::numeric END,
	       u.full_name,
	       coalesce(a.after ->> 'reason', a.after ->> 'cancel_reason', a.before ->> 'reason')
	FROM audit.audit_log a
	LEFT JOIN core.users u ON u.id = a.user_id` + deletedWhere + `
	  AND (NOT $6 OR (a.occurred_at, a.id) < ($7, $8))
	ORDER BY a.occurred_at DESC, a.id DESC
	LIMIT $9`

// DeletedVoided lists deleted drafts and cancelled documents, newest first.
func (s *Service) DeletedVoided(ctx context.Context, f AuditFilter, pg PageReq) (Page[DeletedRow], error) {
	args, err := s.auditArgs(ctx, f)
	if err != nil {
		return Page[DeletedRow]{}, err
	}
	var cur eventCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[DeletedRow]{}, err
	}
	base := append(args, nullUUID(f.UserID), f.Entity)
	return listQuery(ctx, s, pg, deletedSQL, append(append([]any{}, base...), after, cur.T, cur.ID),
		func(r pgx.CollectableRow) (DeletedRow, error) {
			var x DeletedRow
			err := r.Scan(&x.At, &x.ID, &x.Action, &x.Entity, &x.EntityID, &x.Document, &x.Amount, &x.User, &x.Reason)
			return x, err
		},
		func(x DeletedRow) any { return eventCursor{T: x.At, ID: x.ID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t DeletedTotals
			err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE a.action = 'delete'), count(*) FILTER (WHERE a.action = 'cancel')
				FROM audit.audit_log a`+deletedWhere, base...).Scan(&t.Deleted, &t.Cancelled)
			return t, err
		})
}
