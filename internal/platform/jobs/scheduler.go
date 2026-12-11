package jobs

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
)

// Scheduler runs registered jobs. Several schedulers (in one or more worker processes) can run
// against the same database: the advisory locks and the run records keep each slot to one run.
type Scheduler struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
	// Now is the clock; nil means time.Now. Tests set a fixed clock.
	Now func() time.Time
	// Filter, when set, limits the tenants this scheduler serves (tests, or sharding tenants across
	// workers). Global jobs are not filtered.
	Filter func(tenantID uuid.UUID) bool
	// Concurrency is how many runs go at once (default 4). A run holds up to two pool connections,
	// one for its lock and one for its work, so it is capped at (pool size - 1) / 2.
	Concurrency int
	// Retention is how long runs stay in job_runs (default 30 days). Older runs of a job are pruned
	// when the job next runs.
	Retention time.Duration
	// Worker names this process in the runs it records (default host:pid).
	Worker string
	// Observer, when set, gets the duration of every run (metrics.Registry: erp_job_duration_seconds).
	// When it is also a tenancy.PostingObserver, documents posted by jobs are measured as well.
	Observer JobObserver

	mu   sync.Mutex
	jobs []Job
	next map[unitKey]time.Time // earliest time a job can be due again for a target, as last seen
	locs map[string]*time.Location
}

// JobObserver receives the duration and status of each run.
type JobObserver interface {
	ObserveJob(job, status string, d time.Duration)
}

// New returns a scheduler with no jobs.
func New(pool *pgxpool.Pool, log *slog.Logger) *Scheduler {
	return &Scheduler{Pool: pool, Log: log}
}

// Register adds jobs. Names must be unique.
func (s *Scheduler) Register(jobs ...Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range jobs {
		if err := j.validate(); err != nil {
			return err
		}
		for _, have := range s.jobs {
			if have.Name == j.Name {
				return fmt.Errorf("jobs: %s is registered twice", j.Name)
			}
		}
		s.jobs = append(s.jobs, j)
	}
	return nil
}

// Jobs returns the registered jobs.
func (s *Scheduler) Jobs() []Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Job(nil), s.jobs...)
}

// Result counts what one Tick did.
type Result struct {
	Ran     int // runs that succeeded
	Failed  int // runs that failed (error, panic, timeout) or could not start
	Skipped int // daily slots skipped because they were later than MaxLate
	Busy    int // runs another worker held the lock for
}

func (r *Result) add(o outcome) {
	switch o {
	case ran:
		r.Ran++
	case failed:
		r.Failed++
	case skipped:
		r.Skipped++
	case busy:
		r.Busy++
	}
}

type outcome int

const (
	idle outcome = iota // not due
	ran
	failed
	skipped
	busy
)

// Run calls Tick now and then every interval until ctx is done.
func (s *Scheduler) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			s.log().Error("jobs: tick failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick runs every registered job that is due for every company (or tenant) and waits for the
// runs. A failing run is recorded and counted; Tick returns an error only when it cannot list the
// companies.
func (s *Scheduler) Tick(ctx context.Context) (Result, error) {
	var res Result
	now := s.clock().Truncate(time.Microsecond) // the precision job_runs keeps
	jobs := s.Jobs()
	units, err := s.units(ctx, jobs)
	if err != nil {
		return res, err
	}
	sem := make(chan struct{}, s.concurrency())
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, u := range units {
		if !s.mayBeDue(u.key(), now) {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(u unit) {
			defer wg.Done()
			defer func() { <-sem }()
			o := s.runUnit(ctx, u, now)
			mu.Lock()
			res.add(o)
			mu.Unlock()
		}(u)
	}
	wg.Wait()
	return res, nil
}

// unit is one job for one target.
type unit struct {
	job     Job
	tenant  uuid.UUID
	company uuid.UUID
	loc     *time.Location
}

type unitKey struct {
	job    string
	target uuid.UUID
}

func (u unit) target() uuid.UUID {
	if u.company != uuid.Nil {
		return u.company
	}
	return u.tenant
}

func (u unit) key() unitKey { return unitKey{u.job.Name, u.target()} }

// lockKey is the advisory lock key of the unit: a hash of the job name and the company (or tenant).
func (u unit) lockKey() int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("erp.jobs:" + u.job.Name + ":"))
	t := u.target()
	_, _ = h.Write(t[:])
	return int64(h.Sum64())
}

func (u unit) identity() tenancy.Identity {
	return tenancy.Identity{TenantID: u.tenant, CompanyID: u.company, UserID: uuid.Nil}
}

func (u unit) logAttrs() []any {
	a := []any{"job", u.job.Name}
	if u.tenant != uuid.Nil {
		a = append(a, "tenant_id", u.tenant.String())
	}
	if u.company != uuid.Nil {
		a = append(a, "company_id", u.company.String())
	}
	return a
}

// scope returns the run table of the unit and the condition that selects its runs, with the
// arguments for $1..$n.
func (u unit) scope() (table, where string, args []any) {
	switch {
	case u.job.Scope == Global:
		return "platform.job_runs", "job = $1", []any{u.job.Name}
	case u.company == uuid.Nil:
		return "core.job_runs", "tenant_id = $1 AND job = $2 AND company_id IS NULL", []any{u.tenant, u.job.Name}
	default:
		return "core.job_runs", "tenant_id = $1 AND job = $2 AND company_id = $3", []any{u.tenant, u.job.Name, u.company}
	}
}

type target struct {
	tenant  uuid.UUID
	company uuid.UUID
	tz      string
}

// units lists every (job, target) pair, companies in id order.
func (s *Scheduler) units(ctx context.Context, jobs []Job) ([]unit, error) {
	var targets []target
	needTargets := false
	for _, j := range jobs {
		needTargets = needTargets || j.Scope != Global
	}
	if needTargets {
		rows, err := s.Pool.Query(ctx, `SELECT tenant_id, company_id, timezone FROM core.job_targets()`)
		if err != nil {
			return nil, fmt.Errorf("jobs: list companies: %w", err)
		}
		all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (target, error) {
			var t target
			err := r.Scan(&t.tenant, &t.company, &t.tz)
			return t, err
		})
		if err != nil {
			return nil, fmt.Errorf("jobs: list companies: %w", err)
		}
		for _, t := range all {
			if s.Filter == nil || s.Filter(t.tenant) {
				targets = append(targets, t)
			}
		}
	}
	var out []unit
	for _, j := range jobs {
		switch j.Scope {
		case Global:
			out = append(out, unit{job: j, loc: time.UTC})
		case PerTenant:
			seen := map[uuid.UUID]bool{}
			for _, t := range targets {
				if !seen[t.tenant] {
					seen[t.tenant] = true
					out = append(out, unit{job: j, tenant: t.tenant, loc: time.UTC})
				}
			}
		case PerCompany:
			for _, t := range targets {
				out = append(out, unit{job: j, tenant: t.tenant, company: t.company, loc: s.location(t.tz)})
			}
		}
	}
	return out, nil
}

// runUnit runs one job for one target if it is due: lock, claim, run, record, unlock.
func (s *Scheduler) runUnit(ctx context.Context, u unit, now time.Time) outcome {
	log := s.log().With(u.logAttrs()...)
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Error("jobs: no connection for the lock", "error", err.Error())
		}
		return failed
	}
	key := u.lockKey()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
		conn.Release()
		if ctx.Err() == nil {
			log.Error("jobs: lock failed", "error", err.Error())
		}
		return failed
	}
	if !locked {
		conn.Release()
		return busy
	}
	defer unlock(conn, key, log)

	c, err := s.claim(ctx, u, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Error("jobs: could not start the run", "error", err.Error())
		}
		return failed
	}
	switch c.verdict {
	case notDue:
		s.setNext(u.key(), c.next)
		return idle
	case skip:
		s.setNext(u.key(), c.next)
		log.Warn("jobs: slot skipped, more than MaxLate after its time", "slot", c.slot.Format(time.RFC3339))
		return skipped
	}

	r := Run{Job: u.job.Name, TenantID: u.tenant, CompanyID: u.company, Now: now.In(u.loc), Slot: c.slot.In(u.loc), Location: u.loc, Pool: s.Pool}
	began := time.Now()
	ectx := ctx
	if po, ok := s.Observer.(tenancy.PostingObserver); ok {
		ectx = tenancy.WithPostingObserver(ctx, po)
	}
	rows, runErr := s.execute(ectx, u, r, log)
	status, errText := StatusSucceeded, ""
	if runErr != nil {
		status, errText = StatusFailed, truncate(runErr.Error(), 2000)
		rows = 0
	}
	if s.Observer != nil {
		s.Observer.ObserveJob(u.job.Name, status, time.Since(began))
	}
	// Record the end even when the worker is shutting down: the lock is still held, so no other
	// worker can have started the job meanwhile.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := s.finish(fctx, u, c.runID, status, errText, rows); err != nil {
		log.Error("jobs: could not record the end of the run", "run_id", c.runID.String(), "error", err.Error())
	}
	next := c.next // interval: now + Every; daily: the next day's slot
	if runErr != nil && (u.job.daily() || u.job.RetryAfter > 0) {
		if retry := now.Add(u.job.retryAfter()); retry.Before(next) {
			next = retry
		}
	}
	s.setNext(u.key(), next)
	took := time.Since(began).Round(time.Millisecond).String()
	if runErr != nil {
		log.Error("jobs: run failed", "run_id", c.runID.String(), "took", took, "error", errText)
		return failed
	}
	if rows > 0 {
		log.Info("jobs: run finished", "run_id", c.runID.String(), "rows", rows, "took", took)
	} else {
		log.Debug("jobs: run finished", "run_id", c.runID.String(), "rows", rows, "took", took)
	}
	return ran
}

type claimed struct {
	verdict verdict
	runID   uuid.UUID
	slot    time.Time
	next    time.Time
}

// claim runs under the unit's lock. It closes runs a stopped worker left open, prunes old runs,
// decides whether the job is due and, if so, records the run as started (or the slot as skipped).
func (s *Scheduler) claim(ctx context.Context, u unit, now time.Time) (claimed, error) {
	var c claimed
	table, where, args := u.scope()
	n := len(args)
	with := func(extra ...any) []any { return append(append([]any{}, args...), extra...) }
	err := s.inTx(ctx, u, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET status = '%s', finished_at = $%d,
			error = 'the worker stopped before the run finished' WHERE %s AND status = '%s'`,
			table, StatusAbandoned, n+1, where, StatusRunning), with(now)...); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE %s AND started_at < $%d`, table, where, n+1),
			with(now.Add(-s.retention()))...); err != nil {
			return err
		}
		var last lastRun
		err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT slot_at, started_at, status FROM %s WHERE %s
			ORDER BY started_at DESC, id DESC LIMIT 1`, table, where), args...).Scan(&last.slot, &last.started, &last.status)
		var lp *lastRun
		switch {
		case err == nil:
			lp = &last
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		c.verdict, c.slot, c.next = u.job.decide(now, u.loc, lp)
		if c.verdict == notDue {
			return nil
		}
		c.runID = ids.New()
		status, finished, errText := StatusRunning, (*time.Time)(nil), (*string)(nil)
		if c.verdict == skip {
			msg := "skipped: no worker ran the job within MaxLate of its time"
			status, finished, errText = StatusSkipped, &now, &msg
		}
		if u.job.Scope == Global {
			_, err = tx.Exec(ctx, `INSERT INTO platform.job_runs (id, job, slot_at, started_at, finished_at, status, error, worker)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, c.runID, u.job.Name, c.slot, now, finished, status, errText, s.worker())
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO core.job_runs (id, tenant_id, company_id, job, slot_at, started_at, finished_at, status, error, worker)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				c.runID, u.tenant, nullUUID(u.company), u.job.Name, c.slot, now, finished, status, errText, s.worker())
		}
		return err
	})
	return c, err
}

// execute runs the job with a deadline and turns a panic into an error.
func (s *Scheduler) execute(ctx context.Context, u unit, r Run, log *slog.Logger) (rows int64, err error) {
	defer func() {
		if p := recover(); p != nil {
			rows, err = 0, fmt.Errorf("panic: %v", p)
			log.Error("jobs: run panicked", "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, u.job.timeout())
	defer cancel()
	if u.job.Scope != Global {
		ctx = tenancy.WithIdentity(ctx, u.identity())
	}
	if u.job.Func != nil {
		rows, err = u.job.Func(ctx, r)
	} else {
		err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			rows, err = u.job.Tx(ctx, tx, r)
			return err
		})
	}
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("timed out after %s: %w", u.job.timeout(), err)
	}
	return rows, err
}

// finish records how the run ended.
func (s *Scheduler) finish(ctx context.Context, u unit, runID uuid.UUID, status, errText string, rows int64) error {
	table, _, _ := u.scope()
	var e *string
	if errText != "" {
		e = &errText
	}
	return s.inTx(ctx, u, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE `+table+` SET finished_at = $2, status = $3, error = $4, rows = $5 WHERE id = $1`,
			runID, s.clock().Truncate(time.Microsecond), status, e, rows)
		return err
	})
}

// inTx runs fn in a tenant transaction for company and tenant jobs, and in a plain transaction for
// global jobs (platform.job_runs holds no tenant data).
func (s *Scheduler) inTx(ctx context.Context, u unit, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if u.job.Scope == Global {
		return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error { return fn(ctx, tx) })
	}
	return tenancy.WithTx(tenancy.WithIdentity(ctx, u.identity()), s.Pool, fn)
}

// unlock releases the advisory lock. A connection that may still hold it is closed, never handed
// back to the pool.
func unlock(conn *pgxpool.Conn, key int64, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, key).Scan(&ok); err != nil || !ok {
		if err != nil {
			log.Warn("jobs: unlock failed; closing the connection", "error", err.Error())
		}
		_ = conn.Hijack().Close(ctx)
		return
	}
	conn.Release()
}

func (s *Scheduler) mayBeDue(k unitKey, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, ok := s.next[k]
	return !ok || !now.Before(next)
}

func (s *Scheduler) setNext(k unitKey, t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next == nil {
		s.next = map[unitKey]time.Time{}
	}
	s.next[k] = t
}

// location loads a company timezone once; an unknown one falls back to UTC with a warning.
func (s *Scheduler) location(tz string) *time.Location {
	s.mu.Lock()
	defer s.mu.Unlock()
	if loc, ok := s.locs[tz]; ok {
		return loc
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		s.log().Warn("jobs: unknown company timezone, using UTC", "timezone", tz)
		loc = time.UTC
	}
	if s.locs == nil {
		s.locs = map[string]*time.Location{}
	}
	s.locs[tz] = loc
	return loc
}

func (s *Scheduler) clock() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Scheduler) concurrency() int {
	c := s.Concurrency
	if c <= 0 {
		c = 4
	}
	if s.Pool != nil {
		if max := int(s.Pool.Config().MaxConns-1) / 2; max >= 1 && c > max {
			c = max
		} else if max < 1 {
			c = 1
		}
	}
	return c
}

func (s *Scheduler) retention() time.Duration {
	if s.Retention > 0 {
		return s.Retention
	}
	return 30 * 24 * time.Hour
}

var defaultWorker = func() string {
	host, _ := os.Hostname()
	return fmt.Sprintf("%s:%d", host, os.Getpid())
}()

func (s *Scheduler) worker() string {
	if s.Worker != "" {
		return s.Worker
	}
	return defaultWorker
}

func (s *Scheduler) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func nullUUID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

// truncate cuts s to at most n bytes without splitting a UTF-8 character.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}
