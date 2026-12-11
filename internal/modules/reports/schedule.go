package reports

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	_ "time/tzdata" // schedule time zones on hosts without a zoneinfo database

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/notify"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Scheduled reports (doc 13 §1.4): a schedule is a catalog report with saved filters, a cron
// expression, a time zone, a format and recipients. RunDue runs the schedules that are due as their
// owner (with the owner's current permissions), renders CSV and records a run with the output.
//
// Delivery: the run queues one e-mail per recipient (core.mail_queue, the CSV attached from
// core.report_runs.output) and emits reports.schedule.done for notification rules, in the
// transaction that records the result; the worker's mail job sends the queue (notify.SendPending).

// maxRunOutput caps the CSV kept per run; a larger result fails the run with a clear error.
const maxRunOutput = 20 << 20

// Schedule is a saved, recurring report.
type Schedule struct {
	ID         uuid.UUID  `json:"id"`
	CompanyID  uuid.UUID  `json:"company_id"`
	Name       string     `json:"name"`
	ReportID   string     `json:"report_id"`
	Params     Params     `json:"params"`
	Cron       string     `json:"cron"`
	Timezone   string     `json:"timezone"`
	Format     string     `json:"format"`
	Recipients []string   `json:"recipients"`
	OwnerID    uuid.UUID  `json:"owner_id"`
	IsActive   bool       `json:"is_active"`
	LastRunAt  *time.Time `json:"last_run_at"`
	NextRunAt  time.Time  `json:"next_run_at"`
	Version    int        `json:"version"`
}

// ScheduleInput creates or replaces a schedule.
type ScheduleInput struct {
	Name       string   `json:"name"`
	ReportID   string   `json:"report_id"`
	Params     Params   `json:"params"`
	Cron       string   `json:"cron"`
	Timezone   string   `json:"timezone"`
	Format     string   `json:"format"`
	Recipients []string `json:"recipients"`
	IsActive   *bool    `json:"is_active"`
	Version    int      `json:"version"` // required on update
}

// Run is one execution of a schedule.
type Run struct {
	ID          uuid.UUID  `json:"id"`
	ScheduleID  *uuid.UUID `json:"schedule_id"`
	ReportID    string     `json:"report_id"`
	Params      Params     `json:"params"`
	StartedAt   time.Time  `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at"`
	Status      string     `json:"status"`
	RowCount    int        `json:"row_count"`
	Bytes       int        `json:"bytes"`
	Error       *string    `json:"error"`
	DeliveredTo []string   `json:"delivered_to"`
}

// validate checks the input and returns the parsed cron, the location and the next run after now.
func (s *Service) validateSchedule(ctx context.Context, in *ScheduleInput, now time.Time) (time.Time, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 200 {
		return time.Time{}, apperr.Validation("invalid_name", "Give the schedule a name (at most 200 characters).")
	}
	if in.Format == "" {
		in.Format = "csv"
	}
	if in.Format != "csv" {
		return time.Time{}, apperr.Validation("invalid_format", "Only CSV is supported for scheduled reports.")
	}
	if in.Timezone == "" {
		in.Timezone = "UTC"
	}
	loc, err := time.LoadLocation(in.Timezone)
	if err != nil {
		return time.Time{}, apperr.Validation("invalid_timezone", "Unknown time zone %q.", in.Timezone)
	}
	spec, err := parseCron(in.Cron)
	if err != nil {
		return time.Time{}, err
	}
	next := spec.next(now, loc)
	if next.IsZero() {
		return time.Time{}, apperr.Validation("invalid_cron", "The schedule %q never runs.", in.Cron)
	}
	if len(in.Recipients) > 50 {
		return time.Time{}, apperr.Validation("invalid_recipients", "At most 50 recipients.")
	}
	for i, r := range in.Recipients {
		r = strings.TrimSpace(r)
		if !strings.Contains(r, "@") || strings.ContainsAny(r, " ,;") {
			return time.Time{}, apperr.Validation("invalid_recipients", "%q is not an e-mail address.", r)
		}
		in.Recipients[i] = r
	}
	if in.Recipients == nil {
		in.Recipients = []string{}
	}
	if in.Params == nil {
		in.Params = Params{}
	}
	r, err := lookup(in.ReportID)
	if err != nil {
		return time.Time{}, err
	}
	if !can(ctx, r.Permission) || !can(ctx, PermExport) {
		return time.Time{}, apperr.Forbidden("forbidden", "You cannot schedule report %s.", in.ReportID)
	}
	// Run one row so a bad filter is rejected now, not at 3 a.m.
	if _, err := r.json(ctx, s, in.Params, PageReq{Limit: 1}); err != nil {
		return time.Time{}, err
	}
	return next, nil
}

const scheduleCols = `id, company_id, name, report_id, params, cron, timezone, format, recipients, owner_id, is_active, last_run_at, next_run_at, version`

func scanSchedule(r pgx.CollectableRow) (Schedule, error) {
	var x Schedule
	err := r.Scan(&x.ID, &x.CompanyID, &x.Name, &x.ReportID, &x.Params, &x.Cron, &x.Timezone, &x.Format, &x.Recipients, &x.OwnerID,
		&x.IsActive, &x.LastRunAt, &x.NextRunAt, &x.Version)
	return x, err
}

// CreateSchedule saves a schedule owned by the caller.
func (s *Service) CreateSchedule(ctx context.Context, companyID uuid.UUID, in ScheduleInput) (Schedule, error) {
	var out Schedule
	co, err := company(ctx, companyID)
	if err != nil {
		return out, err
	}
	id, _ := tenancy.From(ctx)
	if id.UserID == uuid.Nil {
		return out, apperr.Validation("owner_required", "A schedule needs a signed-in owner.")
	}
	next, err := s.validateSchedule(ctx, &in, time.Now())
	if err != nil {
		return out, err
	}
	active := in.IsActive == nil || *in.IsActive
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			INSERT INTO core.report_schedules (id, tenant_id, company_id, name, report_id, params, cron, timezone, format, recipients,
				owner_id, is_active, next_run_at, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $11, $11)
			RETURNING `+scheduleCols,
			ids.New(), id.TenantID, co, in.Name, in.ReportID, in.Params, in.Cron, in.Timezone, in.Format, in.Recipients, id.UserID, active, next)
		if err != nil {
			return err
		}
		if out, err = pgx.CollectExactlyOneRow(rows, scanSchedule); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.report_schedule", out.ID, "create", nil, out)
	})
	return out, err
}

// UpdateSchedule replaces a schedule's settings (optimistic lock on version).
func (s *Service) UpdateSchedule(ctx context.Context, scheduleID uuid.UUID, in ScheduleInput) (Schedule, error) {
	var out Schedule
	before, err := s.GetSchedule(ctx, scheduleID)
	if err != nil {
		return out, err
	}
	next, err := s.validateSchedule(ctx, &in, time.Now())
	if err != nil {
		return out, err
	}
	active := in.IsActive == nil || *in.IsActive
	id, _ := tenancy.From(ctx)
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE core.report_schedules SET name = $3, report_id = $4, params = $5, cron = $6, timezone = $7, format = $8,
				recipients = $9, is_active = $10, next_run_at = $11, updated_at = now(), updated_by = $12, version = version + 1
			WHERE id = $1 AND version = $2
			RETURNING `+scheduleCols,
			scheduleID, in.Version, in.Name, in.ReportID, in.Params, in.Cron, in.Timezone, in.Format, in.Recipients, active, next, nullUUID(id.UserID))
		if err != nil {
			return err
		}
		out, err = pgx.CollectExactlyOneRow(rows, scanSchedule)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.Conflict("version_conflict", "Someone else changed this schedule. Reload and try again.")
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.report_schedule", out.ID, "update", before, out)
	})
	return out, err
}

// DeleteSchedule removes a schedule. Its runs are kept (detached) as history.
func (s *Service) DeleteSchedule(ctx context.Context, scheduleID uuid.UUID) error {
	before, err := s.GetSchedule(ctx, scheduleID)
	if err != nil {
		return err
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE core.report_runs SET schedule_id = NULL WHERE schedule_id = $1`, scheduleID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM core.report_schedules WHERE id = $1`, scheduleID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.report_schedule", scheduleID, "delete", before, nil)
	})
}

// GetSchedule reads one schedule of the active company.
func (s *Service) GetSchedule(ctx context.Context, scheduleID uuid.UUID) (Schedule, error) {
	var out Schedule
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return out, err
	}
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+scheduleCols+` FROM core.report_schedules WHERE id = $1 AND company_id = $2`, scheduleID, co)
		if err != nil {
			return err
		}
		out, err = pgx.CollectExactlyOneRow(rows, scanSchedule)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The schedule")
		}
		return err
	})
	return out, err
}

type nameCursor struct {
	Name string    `json:"n"`
	ID   uuid.UUID `json:"i"`
}

// ListSchedules lists the company's schedules by name.
func (s *Service) ListSchedules(ctx context.Context, companyID uuid.UUID, pg PageReq) (Page[Schedule], error) {
	var out Page[Schedule]
	co, err := company(ctx, companyID)
	if err != nil {
		return out, err
	}
	var cur nameCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+scheduleCols+` FROM core.report_schedules
			WHERE company_id = $1 AND (NOT $2 OR (name, id) > ($3, $4)) ORDER BY name, id LIMIT $5`, co, after, cur.Name, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, scanSchedule)
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x Schedule) any { return nameCursor{x.Name, x.ID} })
	return out, nil
}

const runCols = `id, schedule_id, report_id, params, started_at, finished_at, status, row_count, bytes, error, delivered_to`

func scanRun(r pgx.CollectableRow) (Run, error) {
	var x Run
	err := r.Scan(&x.ID, &x.ScheduleID, &x.ReportID, &x.Params, &x.StartedAt, &x.FinishedAt, &x.Status, &x.RowCount, &x.Bytes, &x.Error, &x.DeliveredTo)
	return x, err
}

type timeCursor struct {
	At time.Time `json:"t"`
	ID uuid.UUID `json:"i"`
}

// ListRuns lists the runs of a schedule, newest first (without their output).
func (s *Service) ListRuns(ctx context.Context, scheduleID uuid.UUID, pg PageReq) (Page[Run], error) {
	var out Page[Run]
	if _, err := s.GetSchedule(ctx, scheduleID); err != nil {
		return out, err
	}
	var cur timeCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+runCols+` FROM core.report_runs
			WHERE schedule_id = $1 AND (NOT $2 OR (started_at, id) < ($3, $4)) ORDER BY started_at DESC, id DESC LIMIT $5`,
			scheduleID, after, cur.At, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, scanRun)
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x Run) any { return timeCursor{x.StartedAt, x.ID} })
	return out, nil
}

// RunOutput returns the CSV a run produced.
func (s *Service) RunOutput(ctx context.Context, runID uuid.UUID) (Run, string, error) {
	var run Run
	var output *string
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return run, "", err
	}
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+runCols+`, output FROM core.report_runs WHERE id = $1 AND company_id = $2`, runID, co)
		if err != nil {
			return err
		}
		run, err = pgx.CollectExactlyOneRow(rows, func(r pgx.CollectableRow) (Run, error) {
			var x Run
			err := r.Scan(&x.ID, &x.ScheduleID, &x.ReportID, &x.Params, &x.StartedAt, &x.FinishedAt, &x.Status, &x.RowCount, &x.Bytes,
				&x.Error, &x.DeliveredTo, &output)
			return x, err
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The report run")
		}
		return err
	})
	if err != nil {
		return run, "", err
	}
	if r, ok := catalog[run.ReportID]; ok && !can(ctx, r.Permission) {
		return run, "", apperr.Forbidden("forbidden", "You do not have permission %s.", r.Permission)
	}
	if output == nil {
		return run, "", nil
	}
	return run, *output, nil
}

// ---------------------------------------------------------------------------------------------
// Worker

type claimed struct {
	runID      uuid.UUID
	schedule   Schedule
	startedAt  time.Time
	recipients []string
}

// RunDue runs every active schedule whose next run is at or before now, across all tenants, and
// returns how many runs it recorded. Schedules are claimed with FOR UPDATE SKIP LOCKED and moved to
// their next run in the claiming transaction, so several workers can run side by side and a
// schedule runs once per slot. A failing report is recorded as a failed run; RunDue itself fails
// only on database errors.
func RunDue(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int, error) {
	rows, err := pool.Query(ctx, `SELECT core.report_schedules_due_tenants($1)`, now)
	if err != nil {
		return 0, err
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, err
	}
	s := &Service{Pool: pool}
	authz := &auth.Service{Pool: pool, Cache: cache.NewMemory(64)}
	total := 0
	for _, tenantID := range tenants {
		n, err := s.runTenant(ctx, authz, tenantID, now)
		total += n
		if err != nil {
			return total, fmt.Errorf("reports: tenant %s: %w", tenantID, err)
		}
	}
	return total, nil
}

func (s *Service) runTenant(ctx context.Context, authz *auth.Service, tenantID uuid.UUID, now time.Time) (int, error) {
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID})
	var jobs []claimed
	err := tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+scheduleCols+` FROM core.report_schedules
			WHERE is_active AND next_run_at <= $1 ORDER BY next_run_at, id LIMIT 100 FOR UPDATE SKIP LOCKED`, now)
		if err != nil {
			return err
		}
		due, err := pgx.CollectRows(rows, scanSchedule)
		if err != nil {
			return err
		}
		for _, sc := range due {
			next := time.Time{}
			loc, lerr := time.LoadLocation(sc.Timezone)
			spec, cerr := parseCron(sc.Cron)
			if lerr == nil && cerr == nil {
				next = spec.next(now, loc)
			}
			active := !next.IsZero()
			if !active {
				next = now // the schedule can no longer run: deactivate it
			}
			if _, err := tx.Exec(ctx, `UPDATE core.report_schedules SET last_run_at = $2, next_run_at = $3, is_active = $4 WHERE id = $1`,
				sc.ID, now, next, active); err != nil {
				return err
			}
			params := resolveParams(sc.Params, now, sc.Timezone)
			runID := ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO core.report_runs (id, tenant_id, company_id, schedule_id, report_id, params, started_at, status)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 'running')`, runID, tenantID, sc.CompanyID, sc.ID, sc.ReportID, params, now); err != nil {
				return err
			}
			sc.Params = params
			jobs = append(jobs, claimed{runID: runID, schedule: sc, startedAt: now, recipients: sc.Recipients})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, j := range jobs {
		if err := s.runOne(ctx, authz, tenantID, j); err != nil {
			return 0, err
		}
	}
	return len(jobs), nil
}

// resolveParams pins a relative range ("range": "last_month") to dates as of the run, so the run
// records exactly what it reported on.
func resolveParams(p Params, now time.Time, tz string) Params {
	out := Params{}
	for k, v := range p {
		out[k] = v
	}
	if rel := out.str("range"); rel != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			loc = time.UTC
		}
		local := now.In(loc)
		if r, err := relativeRange(rel, time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)); err == nil {
			delete(out, "range")
			out["from"], out["to"] = r.From.Format(time.DateOnly), r.To.Format(time.DateOnly)
		}
	}
	return out
}

// runOne renders one claimed schedule as its owner and records the result.
func (s *Service) runOne(ctx context.Context, authz *auth.Service, tenantID uuid.UUID, j claimed) error {
	sc := j.schedule
	var buf bytes.Buffer
	rowsN := 0
	az, err := authz.Resolve(ctx, tenantID, sc.OwnerID, sc.CompanyID)
	if err == nil && (!az.Active || !az.HasAccess) {
		err = apperr.Forbidden("owner_inactive", "The schedule's owner can no longer open this company.")
	}
	if err == nil {
		octx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID, CompanyID: sc.CompanyID, UserID: sc.OwnerID, Permissions: az.Permissions})
		octx = auth.WithScope(octx, az.Scope)
		rowsN, err = s.WriteCSV(octx, &buf, nil, sc.ReportID, sc.Params)
		if err == nil && buf.Len() > maxRunOutput {
			err = fmt.Errorf("the report is %d bytes, more than the %d kept for a scheduled run; narrow its filters", buf.Len(), maxRunOutput)
		}
	}
	status, output, errText := "done", any(buf.String()), any(nil)
	delivered := j.recipients
	if err != nil {
		status, output, errText, delivered = "failed", nil, err.Error(), []string{}
		slog.Warn("scheduled report failed", "tenant", tenantID, "schedule", sc.ID, "report", sc.ReportID, "error", err)
	} else {
		slog.Info("scheduled report rendered; e-mail queued", "tenant", tenantID, "schedule", sc.ID,
			"report", sc.ReportID, "rows", rowsN, "bytes", buf.Len(), "recipients", len(delivered))
	}
	if delivered == nil {
		delivered = []string{}
	}
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID, CompanyID: sc.CompanyID})
	return tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		dj, _ := json.Marshal(delivered)
		if _, err := tx.Exec(ctx, `
			UPDATE core.report_runs SET status = $2, finished_at = $3, row_count = $4, bytes = $5, output = $6, error = $7, delivered_to = $8
			WHERE id = $1`, j.runID, status, time.Now(), rowsN, buf.Len(), output, errText, dj); err != nil {
			return err
		}
		// E-mail delivery: one queued message per recipient with the CSV attached from the run; the
		// worker's mail job sends them (notify.SendPending). delivered_to lists the queued addresses.
		for _, to := range delivered {
			if err := notify.QueueMail(ctx, tx, notify.Mail{CompanyID: sc.CompanyID, To: to, ReportRunID: j.runID,
				Subject: "Scheduled report: " + sc.Name,
				Body: fmt.Sprintf("The scheduled report %q (%s) ran at %s with %d rows. The file is attached.",
					sc.Name, sc.ReportID, j.startedAt.UTC().Format("2006-01-02 15:04 UTC"), rowsN)}); err != nil {
				var ae *apperr.Error
				if errors.As(err, &ae) { // an address the mailer can never use: skip it, keep the run
					slog.Warn("scheduled report recipient skipped", "schedule", sc.ID, "to", to, "error", err)
					continue
				}
				return err
			}
		}
		// Notification rules on reports.schedule.done (for example: tell the owner when a run fails).
		e := ""
		if errText != nil {
			e = errText.(string)
		}
		return events.Emit(ctx, tx, notify.EventScheduleDone, "core.report_schedule", sc.ID, map[string]any{
			"company_id": sc.CompanyID, "schedule_id": sc.ID, "run_id": j.runID, "name": sc.Name, "report_id": sc.ReportID,
			"status": status, "rows": rowsN, "error": e, "owner_id": sc.OwnerID, "recipients": len(delivered)})
	})
}
