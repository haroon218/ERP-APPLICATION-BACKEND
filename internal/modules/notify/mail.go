package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/jobs"
	"github.com/erp/erp/internal/platform/mailer"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Mail is one queued message to one address.
type Mail struct {
	CompanyID   uuid.UUID
	To          string
	Subject     string
	Body        string
	ReportRunID uuid.UUID // attach this scheduled run's output (CSV)
	RuleID      uuid.UUID
	EventID     uuid.UUID
}

// Mail job settings.
const (
	MailJobName     = "notify.send_mail"
	mailBatch       = 50
	maxMailAttempts = 8
)

// QueueMail queues a message in the caller's transaction; the mail job sends it after commit.
func QueueMail(ctx context.Context, tx pgx.Tx, m Mail) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	m.To = strings.TrimSpace(m.To)
	if err := mailer.Validate(mailer.Message{To: []string{m.To}, Subject: m.Subject}); err != nil {
		return apperr.Validation("invalid_mail", "Cannot send e-mail to %q.", m.To)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core.mail_queue (id, tenant_id, company_id, to_addr, subject, body, report_run_id, rule_id, event_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		ids.New(), id.TenantID, nullUUID(m.CompanyID), m.To, m.Subject, m.Body, nullUUID(m.ReportRunID), nullUUID(m.RuleID), nullUUID(m.EventID))
	return err
}

// backoff is the wait before attempt n+1 (1, 2, 4 … minutes, at most 6 hours).
func backoff(attempts int) time.Duration {
	d := time.Minute << uint(attempts)
	if d > 6*time.Hour || d <= 0 {
		d = 6 * time.Hour
	}
	return d
}

// SendPending sends the queued mail that is due, across all tenants, and returns how many messages
// were sent. Rows are claimed with FOR UPDATE SKIP LOCKED, so several workers can run it. A message
// the mailer rejects as invalid, or that failed maxMailAttempts times, is marked failed.
func SendPending(ctx context.Context, pool *pgxpool.Pool, m mailer.Mailer, now time.Time) (int, error) {
	rows, err := pool.Query(ctx, `SELECT core.mail_pending_tenants($1)`, now)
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
		n, err := sendTenant(ctx, pool, m, t, now)
		total += n
		if err != nil {
			errs = append(errs, fmt.Errorf("notify: tenant %s: %w", t, err))
		}
	}
	return total, errors.Join(errs...)
}

type queued struct {
	id       uuid.UUID
	to       string
	subject  string
	body     string
	runID    *uuid.UUID
	attempts int
}

func sendTenant(ctx context.Context, pool *pgxpool.Pool, m mailer.Mailer, tenantID uuid.UUID, now time.Time) (int, error) {
	sent := 0
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID})
	err := tenancy.WithTx(tctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, to_addr, subject, body, report_run_id, attempts FROM core.mail_queue
			WHERE status = 'pending' AND next_attempt_at <= $1
			ORDER BY next_attempt_at, id LIMIT $2 FOR UPDATE SKIP LOCKED`, now, mailBatch)
		if err != nil {
			return err
		}
		batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (queued, error) {
			var q queued
			err := r.Scan(&q.id, &q.to, &q.subject, &q.body, &q.runID, &q.attempts)
			return q, err
		})
		if err != nil {
			return err
		}
		for _, q := range batch {
			msg := mailer.Message{To: []string{q.to}, Subject: q.subject, Text: q.body}
			if q.runID != nil {
				a, err := runAttachment(ctx, tx, *q.runID)
				if err != nil {
					return err
				}
				if a != nil {
					msg.Attachments = []mailer.Attachment{*a}
				}
			}
			serr := m.Send(ctx, msg)
			if serr == nil {
				if _, err := tx.Exec(ctx, `UPDATE core.mail_queue SET status = 'sent', sent_at = now(), attempts = attempts + 1, last_error = NULL WHERE id = $1`, q.id); err != nil {
					return err
				}
				sent++
				continue
			}
			status := "pending"
			if errors.Is(serr, mailer.ErrInvalid) || q.attempts+1 >= maxMailAttempts {
				status = "failed"
			}
			slog.WarnContext(ctx, "mail not sent", "tenant", tenantID, "mail", q.id, "attempt", q.attempts+1, "status", status, "error", serr)
			if _, err := tx.Exec(ctx, `UPDATE core.mail_queue SET status = $2, attempts = attempts + 1, last_error = $3, next_attempt_at = $4 WHERE id = $1`,
				q.id, status, serr.Error(), now.Add(backoff(q.attempts))); err != nil {
				return err
			}
		}
		return nil
	})
	return sent, err
}

// runAttachment returns a scheduled report run's output as a CSV attachment (nil if it has none).
func runAttachment(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (*mailer.Attachment, error) {
	var reportID string
	var started time.Time
	var output *string
	err := tx.QueryRow(ctx, `SELECT report_id, started_at, output FROM core.report_runs WHERE id = $1`, runID).Scan(&reportID, &started, &output)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && output == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	name := strings.ReplaceAll(reportID, ".", "-") + "-" + started.UTC().Format("20060102-1504") + ".csv"
	return &mailer.Attachment{Name: name, ContentType: "text/csv; charset=utf-8", Data: []byte(*output)}, nil
}

// MailJob is the worker job that sends the mail queue every minute.
func MailJob(pool *pgxpool.Pool, m mailer.Mailer) jobs.Job {
	return jobs.Job{
		Name: MailJobName, Scope: jobs.Global, Every: time.Minute,
		Func: func(ctx context.Context, r jobs.Run) (int64, error) {
			n, err := SendPending(ctx, r.Pool, m, r.Now)
			return int64(n), err
		},
	}
}
