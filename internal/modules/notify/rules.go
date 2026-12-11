// Package notify turns outbox events into notifications (docs/05 §4, docs/04 core.notification_rules).
//
// A rule belongs to a company and says: when an event of this type arrives and its payload matches
// the condition, tell these recipients (users, the users of roles, extra e-mail addresses, or the
// user named in a payload field) in the app and/or by e-mail. The consumer (Handle) runs for every
// outbox event inside the dispatcher's transaction, in a savepoint, and records each event a rule
// handled in core.notification_events, so a redelivered event notifies nobody twice.
//
// In-app notifications land in core.notifications (the inbox, GET /core/notifications). E-mail is
// queued in core.mail_queue in the same transaction and sent by the worker's mail job through the
// configured mailer (internal/platform/mailer); QueueMail is also how scheduled reports send their
// files.
package notify

import (
	"context"
	"errors"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/shopspring/decimal"
)

// Permissions (the notification_rule resource of internal/modules/core/permissions.go). The inbox
// needs none beyond an active company: everyone reads their own notifications.
const (
	PermRuleView   = "core.notification_rule.view"
	PermRuleCreate = "core.notification_rule.create"
	PermRuleEdit   = "core.notification_rule.edit"
	PermRuleDelete = "core.notification_rule.delete"
)

// Channels.
const (
	ChannelInApp = "in_app"
	ChannelEmail = "email"
)

// Condition operators.
var operators = map[string]bool{"eq": true, "ne": true, "gt": true, "gte": true, "lt": true, "lte": true, "contains": true, "exists": true, "in": true}

// Limits.
const (
	maxConditions = 10
	maxRecipients = 100
	maxTitle      = 200
	maxBody       = 4000
)

var (
	eventTypeRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_]+)+$`)
	fieldRe     = regexp.MustCompile(`^[A-Za-z0-9_]+(\.[A-Za-z0-9_]+)*$`)
)

// Service runs rules, the inbox and the mail queue.
type Service struct {
	Pool *pgxpool.Pool
}

// Condition is one test on the event payload (plus the fields the consumer adds, see EventTypes).
// Field is a dotted path; Value is compared as a number for gt/gte/lt/lte (and for eq/ne when both
// sides are numbers), as text otherwise; "in" takes a comma-separated list; "exists" ignores Value.
type Condition struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value"`
}

// Recipients of a rule. Users must have a role in the rule's company to receive anything. Emails
// are extra addresses for the e-mail channel. PayloadUser names a payload field holding a user id
// (for example "owner_id" of reports.schedule.done) to notify that user too.
type Recipients struct {
	UserIDs     []uuid.UUID `json:"user_ids"`
	RoleCodes   []string    `json:"role_codes"`
	Emails      []string    `json:"emails"`
	PayloadUser string      `json:"payload_user,omitempty"`
}

func (r Recipients) count() int {
	n := len(r.UserIDs) + len(r.RoleCodes) + len(r.Emails)
	if r.PayloadUser != "" {
		n++
	}
	return n
}

// Rule is a notification rule.
type Rule struct {
	ID         uuid.UUID   `json:"id"`
	CompanyID  uuid.UUID   `json:"company_id"`
	Name       string      `json:"name"`
	EventType  string      `json:"event_type"`
	Condition  []Condition `json:"condition"`
	Recipients Recipients  `json:"recipients"`
	Channels   []string    `json:"channels"`
	Title      string      `json:"title"`
	Body       string      `json:"body"`
	IsActive   bool        `json:"is_active"`
	UpdatedAt  time.Time   `json:"updated_at"`
	Version    int         `json:"version"`
}

// RuleInput creates or replaces a rule.
type RuleInput struct {
	Name       string      `json:"name"`
	EventType  string      `json:"event_type"`
	Condition  []Condition `json:"condition"`
	Recipients Recipients  `json:"recipients"`
	Channels   []string    `json:"channels"`
	Title      string      `json:"title"`
	Body       string      `json:"body"`
	IsActive   *bool       `json:"is_active"`
	Version    int         `json:"version"` // required on update
}

func activeCompany(ctx context.Context) (tenancy.Identity, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return id, tenancy.ErrNoIdentity
	}
	if id.CompanyID == uuid.Nil {
		return id, apperr.Validation("company_required", "Send the active company in the X-Company-Id header.")
	}
	return id, nil
}

// validateRule checks and normalises a rule. Users and roles are checked against the company.
func validateRule(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, in *RuleInput) error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 200 {
		return apperr.Validation("invalid_name", "Give the rule a name (at most 200 characters).")
	}
	in.EventType = strings.TrimSpace(in.EventType)
	if !eventTypeRe.MatchString(in.EventType) || len(in.EventType) > 100 {
		return apperr.Validation("invalid_event_type", "%q is not an event type (e.g. inventory.stock.low).", in.EventType)
	}
	if len(in.Condition) > maxConditions {
		return apperr.Validation("invalid_condition", "At most %d conditions.", maxConditions)
	}
	if in.Condition == nil {
		in.Condition = []Condition{}
	}
	for i := range in.Condition {
		c := &in.Condition[i]
		c.Field, c.Op = strings.TrimSpace(c.Field), strings.ToLower(strings.TrimSpace(c.Op))
		if !fieldRe.MatchString(c.Field) || len(c.Field) > 100 {
			return apperr.Validation("invalid_condition", "%q is not a field path (e.g. warning.after).", c.Field)
		}
		if !operators[c.Op] {
			return apperr.Validation("invalid_condition", "Unknown operator %q (eq, ne, gt, gte, lt, lte, contains, in, exists).", c.Op)
		}
		if len(c.Value) > 500 {
			return apperr.Validation("invalid_condition", "A condition value is at most 500 characters.")
		}
		switch c.Op {
		case "gt", "gte", "lt", "lte":
			if _, err := decimal.NewFromString(strings.TrimSpace(c.Value)); err != nil {
				return apperr.Validation("invalid_condition", "Operator %s needs a number, not %q.", c.Op, c.Value)
			}
		}
	}
	if len(in.Channels) == 0 {
		in.Channels = []string{ChannelInApp}
	}
	seen := map[string]bool{}
	for _, ch := range in.Channels {
		if ch != ChannelInApp && ch != ChannelEmail {
			return apperr.Validation("invalid_channels", "Channel %q is not in_app or email.", ch)
		}
		if seen[ch] {
			return apperr.Validation("invalid_channels", "Channel %q is listed twice.", ch)
		}
		seen[ch] = true
	}
	rc := &in.Recipients
	if rc.count() == 0 {
		return apperr.Validation("invalid_recipients", "Choose at least one recipient.")
	}
	if rc.count() > maxRecipients {
		return apperr.Validation("invalid_recipients", "At most %d recipients.", maxRecipients)
	}
	if rc.UserIDs == nil {
		rc.UserIDs = []uuid.UUID{}
	}
	if rc.RoleCodes == nil {
		rc.RoleCodes = []string{}
	}
	if rc.Emails == nil {
		rc.Emails = []string{}
	}
	if rc.PayloadUser != "" && !fieldRe.MatchString(rc.PayloadUser) {
		return apperr.Validation("invalid_recipients", "%q is not a field path.", rc.PayloadUser)
	}
	for i, e := range rc.Emails {
		e = strings.TrimSpace(e)
		if a, err := mail.ParseAddress(e); err != nil || a.Address != e {
			return apperr.Validation("invalid_recipients", "%q is not an e-mail address.", e)
		}
		rc.Emails[i] = e
	}
	if len(rc.Emails) > 0 && !seen[ChannelEmail] {
		return apperr.Validation("invalid_recipients", "E-mail addresses need the email channel.")
	}
	in.Title, in.Body = strings.TrimSpace(in.Title), strings.TrimSpace(in.Body)
	if len(in.Title) > maxTitle || len(in.Body) > maxBody {
		return apperr.Validation("invalid_template", "The title is at most %d characters and the body at most %d.", maxTitle, maxBody)
	}
	if len(rc.UserIDs) > 0 {
		var n int
		if err := tx.QueryRow(ctx, `
			SELECT count(DISTINCT u.id) FROM core.users u
			WHERE u.id = ANY($1) AND u.deleted_at IS NULL
			  AND EXISTS (SELECT 1 FROM core.user_roles ur WHERE ur.user_id = u.id AND (ur.company_id IS NULL OR ur.company_id = $2))`,
			rc.UserIDs, companyID).Scan(&n); err != nil {
			return err
		}
		if n != len(uniqueUUIDs(rc.UserIDs)) {
			return apperr.Validation("invalid_recipients", "Every user must exist and have a role in this company.")
		}
	}
	if len(rc.RoleCodes) > 0 {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(DISTINCT code) FROM core.roles WHERE code = ANY($1)`, rc.RoleCodes).Scan(&n); err != nil {
			return err
		}
		if n != len(uniqueStrings(rc.RoleCodes)) {
			return apperr.Validation("invalid_recipients", "Unknown role code in %v.", rc.RoleCodes)
		}
	}
	return nil
}

func uniqueUUIDs(in []uuid.UUID) map[uuid.UUID]bool {
	m := map[uuid.UUID]bool{}
	for _, x := range in {
		m[x] = true
	}
	return m
}

func uniqueStrings(in []string) map[string]bool {
	m := map[string]bool{}
	for _, x := range in {
		m[x] = true
	}
	return m
}

const ruleCols = `id, company_id, name, event_type, condition, recipients, channels, title, body, is_active, updated_at, version`

func scanRule(r pgx.CollectableRow) (Rule, error) {
	var x Rule
	err := r.Scan(&x.ID, &x.CompanyID, &x.Name, &x.EventType, &x.Condition, &x.Recipients, &x.Channels, &x.Title, &x.Body,
		&x.IsActive, &x.UpdatedAt, &x.Version)
	return x, err
}

func ruleConflict(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return apperr.Conflict("duplicate_name", "A rule with this name already exists in this company.")
	}
	return err
}

// CreateRule saves a rule in the active company.
func (s *Service) CreateRule(ctx context.Context, in RuleInput) (Rule, error) {
	var out Rule
	who, err := activeCompany(ctx)
	if err != nil {
		return out, err
	}
	active := in.IsActive == nil || *in.IsActive
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := validateRule(ctx, tx, who.CompanyID, &in); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			INSERT INTO core.notification_rules (id, tenant_id, company_id, name, event_type, condition, recipients, channels, title, body,
				is_active, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)
			RETURNING `+ruleCols,
			ids.New(), who.TenantID, who.CompanyID, in.Name, in.EventType, in.Condition, in.Recipients, in.Channels, in.Title, in.Body,
			active, nullUUID(who.UserID))
		if err != nil {
			return err
		}
		if out, err = pgx.CollectExactlyOneRow(rows, scanRule); err != nil {
			return ruleConflict(err)
		}
		return audit.Write(ctx, tx, "core.notification_rule", out.ID, "create", nil, out)
	})
	return out, err
}

// GetRule reads a rule of the active company.
func (s *Service) GetRule(ctx context.Context, ruleID uuid.UUID) (Rule, error) {
	var out Rule
	who, err := activeCompany(ctx)
	if err != nil {
		return out, err
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+ruleCols+` FROM core.notification_rules WHERE id = $1 AND company_id = $2`, ruleID, who.CompanyID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectExactlyOneRow(rows, scanRule)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The notification rule")
		}
		return err
	})
	return out, err
}

// UpdateRule replaces a rule (optimistic lock on version).
func (s *Service) UpdateRule(ctx context.Context, ruleID uuid.UUID, in RuleInput) (Rule, error) {
	var out Rule
	before, err := s.GetRule(ctx, ruleID)
	if err != nil {
		return out, err
	}
	who, _ := tenancy.From(ctx)
	active := in.IsActive == nil || *in.IsActive
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := validateRule(ctx, tx, before.CompanyID, &in); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			UPDATE core.notification_rules SET name = $3, event_type = $4, condition = $5, recipients = $6, channels = $7, title = $8,
				body = $9, is_active = $10, updated_at = now(), updated_by = $11, version = version + 1
			WHERE id = $1 AND version = $2
			RETURNING `+ruleCols,
			ruleID, in.Version, in.Name, in.EventType, in.Condition, in.Recipients, in.Channels, in.Title, in.Body, active, nullUUID(who.UserID))
		if err != nil {
			return err
		}
		out, err = pgx.CollectExactlyOneRow(rows, scanRule)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.Conflict("version_conflict", "Someone else changed this rule. Reload and try again.")
		}
		if err != nil {
			return ruleConflict(err)
		}
		return audit.Write(ctx, tx, "core.notification_rule", out.ID, "update", before, out)
	})
	return out, err
}

// DeleteRule removes a rule. Notifications it sent stay in the inboxes.
func (s *Service) DeleteRule(ctx context.Context, ruleID uuid.UUID) error {
	before, err := s.GetRule(ctx, ruleID)
	if err != nil {
		return err
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM core.notification_rules WHERE id = $1`, ruleID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.notification_rule", ruleID, "delete", before, nil)
	})
}

type nameCursor struct {
	Name string    `json:"n"`
	ID   uuid.UUID `json:"i"`
}

// ListRules lists the active company's rules by name (optionally of one event type).
func (s *Service) ListRules(ctx context.Context, eventType string, pg PageReq) (Page[Rule], error) {
	var out Page[Rule]
	who, err := activeCompany(ctx)
	if err != nil {
		return out, err
	}
	var cur nameCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+ruleCols+` FROM core.notification_rules
			WHERE company_id = $1 AND ($2 = '' OR event_type = $2) AND (NOT $3 OR (name, id) > ($4, $5))
			ORDER BY name, id LIMIT $6`, who.CompanyID, eventType, after, cur.Name, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, scanRule)
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x Rule) any { return nameCursor{x.Name, x.ID} })
	return out, nil
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}
