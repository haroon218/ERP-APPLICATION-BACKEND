// Package jobs runs scheduled background jobs: for every active company (or tenant) on an interval
// or once a day at a time in the company's timezone, plus platform-wide jobs.
//
// Guarantees:
//   - A Postgres advisory lock per (job, company) means two workers never run the same job for the
//     same company at once. The due check runs under that lock and the run is recorded before the
//     lock is released, so racing workers run each slot once.
//   - Every run is recorded in core.job_runs (platform.job_runs for Global jobs) with its status,
//     error and row count. A run left "running" by a worker that died is marked "abandoned".
//   - A job that fails, panics or times out is recorded as failed; the other jobs still run.
//   - Company and tenant jobs run with the tenant identity (tenancy.WithTx); the user is uuid.Nil
//     (the system) and every permission is allowed.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"
	_ "time/tzdata" // company time zones on hosts without a zoneinfo database

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Scope says what one run of a job covers.
type Scope int

const (
	// PerCompany runs the job once for every active company, with the company in the identity.
	PerCompany Scope = iota
	// PerTenant runs the job once for every active tenant; the identity carries no company.
	PerTenant
	// Global runs the job once for the platform with no identity: the job finds its tenants itself.
	Global
)

func (s Scope) String() string {
	switch s {
	case PerCompany:
		return "company"
	case PerTenant:
		return "tenant"
	case Global:
		return "global"
	}
	return fmt.Sprintf("Scope(%d)", int(s))
}

// Run tells a job what it is running for.
type Run struct {
	Job       string
	TenantID  uuid.UUID // uuid.Nil for a Global job
	CompanyID uuid.UUID // uuid.Nil for PerTenant and Global jobs
	// Now is the scheduler clock in Location. Slot is the scheduled time the run is for: the day's
	// DailyAt time for a daily job (earlier than Now when the run is late), Now for an interval job.
	Now      time.Time
	Slot     time.Time
	Location *time.Location
	Pool     *pgxpool.Pool
}

// Date is the calendar day of the slot in the company's timezone, as midnight UTC (the form
// document dates take in this code base).
func (r Run) Date() time.Time {
	return time.Date(r.Slot.Year(), r.Slot.Month(), r.Slot.Day(), 0, 0, 0, 0, time.UTC)
}

// Job is a scheduled job. Give exactly one of Every and DailyAt, and exactly one of Tx and Func.
type Job struct {
	Name  string
	Scope Scope

	// Every runs the job when this long has passed since its last run started (failed runs too).
	Every time.Duration
	// DailyAt ("HH:MM") runs the job once a day at that time in the company's timezone (UTC for
	// PerTenant and Global jobs). A worker that was down at that time runs the day's slot when it
	// comes back, unless MaxLate says the slot is too old.
	DailyAt string
	// MaxLate skips (and records as skipped) a daily slot that would start more than this long after
	// its time. Zero never skips: the slot runs whenever a worker is up before the next one.
	MaxLate time.Duration
	// RetryAfter is how long a daily job waits after a failed run before it retries the same slot.
	// Default 15 minutes. An interval job waits Every after a failed run, unless RetryAfter is set
	// and shorter: a monthly job then retries a failure within the hour, not a month later.
	RetryAfter time.Duration
	// Timeout bounds one run. Default 10 minutes.
	Timeout time.Duration

	// Tx runs the job inside one tenant transaction opened by the scheduler: its writes commit
	// together, or roll back when it returns an error. Not for Global jobs.
	Tx func(ctx context.Context, tx pgx.Tx, r Run) (rows int64, err error)
	// Func runs the job with the identity in ctx and no open transaction, for jobs that commit in
	// their own transactions.
	Func func(ctx context.Context, r Run) (rows int64, err error)

	at int // DailyAt in minutes after midnight
}

const (
	defaultRetryAfter = 15 * time.Minute
	defaultTimeout    = 10 * time.Minute
)

func (j Job) daily() bool { return j.DailyAt != "" }

// intervalAfter is how long an interval job waits after a run that ended with status: Every, or an
// explicitly set shorter RetryAfter after a failed or abandoned run.
func (j Job) intervalAfter(status string) time.Duration {
	if j.RetryAfter > 0 && j.RetryAfter < j.Every && (status == StatusFailed || status == StatusAbandoned) {
		return j.RetryAfter
	}
	return j.Every
}

func (j Job) retryAfter() time.Duration {
	if j.RetryAfter > 0 {
		return j.RetryAfter
	}
	return defaultRetryAfter
}

func (j Job) timeout() time.Duration {
	if j.Timeout > 0 {
		return j.Timeout
	}
	return defaultTimeout
}

// validate checks the definition and parses DailyAt.
func (j *Job) validate() error {
	switch {
	case j.Name == "" || len(j.Name) > 100:
		return errors.New("jobs: a job needs a name of at most 100 characters")
	case (j.Every > 0) == (j.DailyAt != ""):
		return fmt.Errorf("jobs: %s: give exactly one of Every and DailyAt", j.Name)
	case j.Every < 0:
		return fmt.Errorf("jobs: %s: Every cannot be negative", j.Name)
	case (j.Tx != nil) == (j.Func != nil):
		return fmt.Errorf("jobs: %s: give exactly one of Tx and Func", j.Name)
	case j.Scope == Global && j.Tx != nil:
		return fmt.Errorf("jobs: %s: a global job has no tenant transaction; use Func", j.Name)
	case j.Scope < PerCompany || j.Scope > Global:
		return fmt.Errorf("jobs: %s: unknown scope %d", j.Name, int(j.Scope))
	}
	if j.daily() {
		t, err := time.Parse("15:04", j.DailyAt)
		if err != nil {
			return fmt.Errorf("jobs: %s: DailyAt must be HH:MM, got %q", j.Name, j.DailyAt)
		}
		j.at = t.Hour()*60 + t.Minute()
	}
	return nil
}

// slot returns the latest daily slot at or before now, in loc.
func (j Job) slot(now time.Time, loc *time.Location) time.Time {
	l := now.In(loc)
	s := time.Date(l.Year(), l.Month(), l.Day(), j.at/60, j.at%60, 0, 0, loc)
	if l.Before(s) {
		s = time.Date(l.Year(), l.Month(), l.Day()-1, j.at/60, j.at%60, 0, 0, loc)
	}
	return s
}

// nextSlot returns the slot the day after slot.
func (j Job) nextSlot(slot time.Time, loc *time.Location) time.Time {
	s := slot.In(loc)
	return time.Date(s.Year(), s.Month(), s.Day()+1, j.at/60, j.at%60, 0, 0, loc)
}

// Run statuses as stored in job_runs.status.
const (
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusAbandoned = "abandoned"
	StatusSkipped   = "skipped"
)

// lastRun is the newest recorded run of a job for one target.
type lastRun struct {
	slot    time.Time
	started time.Time
	status  string
}

type verdict int

const (
	notDue verdict = iota
	due
	skip
)

// decide says whether a job is due at now given its last run, which slot the run is for, and the
// earliest time it can be due again.
func (j Job) decide(now time.Time, loc *time.Location, last *lastRun) (v verdict, slot, next time.Time) {
	if !j.daily() {
		if last != nil {
			if again := last.started.Add(j.intervalAfter(last.status)); now.Before(again) {
				return notDue, time.Time{}, again
			}
		}
		return due, now, now.Add(j.Every)
	}
	slot = j.slot(now, loc)
	next = j.nextSlot(slot, loc)
	if last != nil && last.slot.Equal(slot) {
		switch last.status {
		case StatusSucceeded, StatusSkipped:
			return notDue, slot, next
		case StatusFailed, StatusAbandoned:
			if retry := last.started.Add(j.retryAfter()); now.Before(retry) {
				if retry.Before(next) {
					return notDue, slot, retry
				}
				return notDue, slot, next
			}
		}
	}
	if j.MaxLate > 0 && now.Sub(slot) > j.MaxLate {
		return skip, slot, next
	}
	return due, slot, next
}
