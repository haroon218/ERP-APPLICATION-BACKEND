package jobs

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/ids"
)

func TestMain(m *testing.M) { testdb.Main(m) }

// ---------------------------------------------------------------------------------------------
// helpers

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := testdb.Get(t).Owner.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func newTenant(t *testing.T, status string) uuid.UUID {
	id := ids.New()
	exec(t, `INSERT INTO platform.tenants (id, name, slug, status) VALUES ($1, 'Jobs test', $2, $3)`, id, "jobs-"+id.String(), status)
	return id
}

func newCompany(t *testing.T, tenant uuid.UUID, tz string) uuid.UUID {
	id := ids.New()
	exec(t, `INSERT INTO core.companies (id, tenant_id, code, name, timezone) VALUES ($1, $2, $3, 'Jobs Co', $4)`, id, tenant, "C"+id.String()[24:], tz)
	return id
}

// scheduler returns a scheduler on the app pool limited to the given tenants.
func scheduler(t *testing.T, clock *fakeClock, tenants ...uuid.UUID) *Scheduler {
	s := New(testdb.Get(t).App, nil)
	s.Now = clock.Now
	set := map[uuid.UUID]bool{}
	for _, id := range tenants {
		set[id] = true
	}
	s.Filter = func(id uuid.UUID) bool { return set[id] }
	return s
}

func register(t *testing.T, s *Scheduler, jobs ...Job) {
	t.Helper()
	if err := s.Register(jobs...); err != nil {
		t.Fatal(err)
	}
}

func tick(t *testing.T, s *Scheduler) Result {
	t.Helper()
	r, err := s.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

type runRow struct {
	company uuid.UUID
	status  string
	err     string
	rows    int64
	slot    time.Time
}

// runs returns the recorded runs of a job in a tenant, oldest first.
func runs(t *testing.T, tenant uuid.UUID, job string) []runRow {
	t.Helper()
	rows, err := testdb.Get(t).Owner.Query(context.Background(), `
		SELECT coalesce(company_id, '00000000-0000-0000-0000-000000000000'), status, coalesce(error, ''), rows, slot_at
		FROM core.job_runs WHERE tenant_id = $1 AND job = $2 ORDER BY started_at, id`, tenant, job)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (runRow, error) {
		var x runRow
		err := r.Scan(&x.company, &x.status, &x.err, &x.rows, &x.slot)
		return x, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func notifications(t *testing.T, tenant uuid.UUID, kind string) int {
	t.Helper()
	var n int
	if err := testdb.Get(t).Owner.QueryRow(context.Background(),
		`SELECT count(*) FROM core.notifications WHERE tenant_id = $1 AND kind = $2`, tenant, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// notify writes a notification in the job's transaction, so a test can see whether it committed.
func notify(ctx context.Context, tx pgx.Tx, r Run, kind string) error {
	_, err := tx.Exec(ctx, `INSERT INTO core.notifications (id, tenant_id, company_id, kind, title) VALUES ($1, $2, $3, $4, 'job test')`,
		ids.New(), r.TenantID, r.CompanyID, kind)
	return err
}

// counter counts calls per key and the most calls running at once for one key.
type counter struct {
	mu      sync.Mutex
	calls   map[uuid.UUID]int
	running map[uuid.UUID]int
	maxRun  int
}

func newCounter() *counter {
	return &counter{calls: map[uuid.UUID]int{}, running: map[uuid.UUID]int{}}
}

func (c *counter) enter(k uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[k]++
	c.running[k]++
	if c.running[k] > c.maxRun {
		c.maxRun = c.running[k]
	}
}

func (c *counter) leave(k uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running[k]--
}

func (c *counter) get(k uuid.UUID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[k]
}

// ---------------------------------------------------------------------------------------------
// tests

func TestTwoSchedulersRunEachJobOncePerCompany(t *testing.T) {
	a, b, c := newTenant(t, "active"), newTenant(t, "trial"), newTenant(t, "suspended")
	a1, a2 := newCompany(t, a, "Asia/Karachi"), newCompany(t, a, "Europe/London")
	gone := newCompany(t, a, "Asia/Karachi")
	exec(t, `UPDATE core.companies SET deleted_at = now() WHERE id = $1`, gone)
	b1, c1 := newCompany(t, b, "UTC"), newCompany(t, c, "UTC")

	perCompany, perTenant, global := newCounter(), newCounter(), newCounter()
	globalName := "test.global." + a.String()[24:]
	jobs := []Job{
		{Name: "test.count", Every: 5 * time.Minute, Tx: func(ctx context.Context, tx pgx.Tx, r Run) (int64, error) {
			who, _ := tenancy.From(ctx)
			if who.TenantID != r.TenantID || who.CompanyID != r.CompanyID || who.UserID != uuid.Nil {
				return 0, errors.New("wrong identity")
			}
			perCompany.enter(r.CompanyID)
			defer perCompany.leave(r.CompanyID)
			time.Sleep(30 * time.Millisecond) // let the other scheduler reach the same company
			return 1, notify(ctx, tx, r, "test.count")
		}},
		{Name: "test.tenant", Scope: PerTenant, Every: 5 * time.Minute, Func: func(ctx context.Context, r Run) (int64, error) {
			who, _ := tenancy.From(ctx)
			if who.TenantID != r.TenantID || who.CompanyID != uuid.Nil || r.CompanyID != uuid.Nil {
				return 0, errors.New("wrong identity")
			}
			perTenant.enter(r.TenantID)
			defer perTenant.leave(r.TenantID)
			time.Sleep(30 * time.Millisecond)
			return 0, nil
		}},
		{Name: globalName, Scope: Global, Every: 5 * time.Minute, Func: func(ctx context.Context, r Run) (int64, error) {
			if _, ok := tenancy.From(ctx); ok {
				return 0, errors.New("a global job has no identity")
			}
			global.enter(uuid.Nil)
			defer global.leave(uuid.Nil)
			time.Sleep(30 * time.Millisecond)
			return 0, nil
		}},
	}
	clock := &fakeClock{t: time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)}
	s1, s2 := scheduler(t, clock, a, b, c), scheduler(t, clock, a, b, c)
	register(t, s1, jobs...)
	register(t, s2, jobs...)

	// Three rounds of both schedulers racing at the same moment.
	var total Result
	for round := 0; round < 3; round++ {
		var wg sync.WaitGroup
		results := make([]Result, 2)
		for i, s := range []*Scheduler{s1, s2} {
			wg.Add(1)
			go func(i int, s *Scheduler) {
				defer wg.Done()
				var err error
				if results[i], err = s.Tick(context.Background()); err != nil {
					t.Error(err)
				}
			}(i, s)
		}
		wg.Wait()
		for _, r := range results {
			total.Ran += r.Ran
			total.Failed += r.Failed
			total.Busy += r.Busy
		}
	}
	if total.Ran != 6 || total.Failed != 0 {
		t.Fatalf("ran %d failed %d busy %d, want 6 runs (3 companies, 2 tenants, 1 global)", total.Ran, total.Failed, total.Busy)
	}
	for _, co := range []uuid.UUID{a1, a2, b1} {
		if n := perCompany.get(co); n != 1 {
			t.Errorf("company %s ran %d times", co, n)
		}
	}
	if perCompany.get(gone) != 0 || perCompany.get(c1) != 0 {
		t.Error("a deleted company or a suspended tenant got a run")
	}
	if perTenant.get(a) != 1 || perTenant.get(b) != 1 || perTenant.get(c) != 0 {
		t.Errorf("tenant runs a=%d b=%d c=%d", perTenant.get(a), perTenant.get(b), perTenant.get(c))
	}
	if global.get(uuid.Nil) != 1 {
		t.Errorf("global job ran %d times", global.get(uuid.Nil))
	}
	if perCompany.maxRun > 1 || perTenant.maxRun > 1 || global.maxRun > 1 {
		t.Error("the same job ran twice at once for one target")
	}

	got := runs(t, a, "test.count")
	if len(got) != 2 || got[0].status != StatusSucceeded || got[0].rows != 1 || got[1].status != StatusSucceeded {
		t.Fatalf("runs of tenant a: %+v", got)
	}
	if notifications(t, a, "test.count") != 2 || notifications(t, b, "test.count") != 1 {
		t.Error("job transactions did not commit")
	}
	if tr := runs(t, a, "test.tenant"); len(tr) != 1 || tr[0].company != uuid.Nil {
		t.Errorf("tenant job runs: %+v", tr)
	}
	var globalRuns int
	if err := testdb.Get(t).Owner.QueryRow(context.Background(),
		`SELECT count(*) FROM platform.job_runs WHERE job = $1 AND status = 'succeeded'`, globalName).Scan(&globalRuns); err != nil {
		t.Fatal(err)
	}
	if globalRuns != 1 {
		t.Errorf("platform.job_runs has %d runs", globalRuns)
	}

	// Five minutes later each job is due again, once.
	clock.Add(5 * time.Minute)
	var wg sync.WaitGroup
	for _, s := range []*Scheduler{s1, s2} {
		wg.Add(1)
		go func(s *Scheduler) {
			defer wg.Done()
			if _, err := s.Tick(context.Background()); err != nil {
				t.Error(err)
			}
		}(s)
	}
	wg.Wait()
	if perCompany.get(a1) != 2 || perCompany.get(b1) != 2 || perTenant.get(a) != 2 || global.get(uuid.Nil) != 2 {
		t.Errorf("second slot: a1=%d b1=%d tenant a=%d global=%d", perCompany.get(a1), perCompany.get(b1), perTenant.get(a), global.get(uuid.Nil))
	}
}

func TestLockHeldByAnotherWorker(t *testing.T) {
	tn := newTenant(t, "active")
	co := newCompany(t, tn, "UTC")
	calls := newCounter()
	job := Job{Name: "test.locked", Every: time.Hour, Tx: func(ctx context.Context, tx pgx.Tx, r Run) (int64, error) {
		calls.enter(r.CompanyID)
		calls.leave(r.CompanyID)
		return 0, nil
	}}
	clock := &fakeClock{t: time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)}
	s := scheduler(t, clock, tn)
	register(t, s, job)

	// Another worker holds the lock of (test.locked, company).
	ctx := context.Background()
	conn, err := testdb.Get(t).Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	key := unit{job: s.Jobs()[0], tenant: tn, company: co}.lockKey()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		t.Fatal(err)
	}
	if r := tick(t, s); r.Busy != 1 || r.Ran != 0 || calls.get(co) != 0 {
		t.Fatalf("while locked: %+v, calls %d", r, calls.get(co))
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key); err != nil {
		t.Fatal(err)
	}
	if r := tick(t, s); r.Ran != 1 || calls.get(co) != 1 {
		t.Fatalf("after unlock: %+v, calls %d", r, calls.get(co))
	}
	// The scheduler released its own lock: another session can take it.
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&got); err != nil || !got {
		t.Fatalf("lock not released: %v %v", got, err)
	}
	_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key)
}

func TestFailingJobsAreRecordedAndOthersRun(t *testing.T) {
	tn := newTenant(t, "active")
	newCompany(t, tn, "Asia/Karachi")
	dailyCalls := 0
	jobs := []Job{
		{Name: "test.fail", Every: 10 * time.Minute, Tx: func(ctx context.Context, tx pgx.Tx, r Run) (int64, error) {
			if err := notify(ctx, tx, r, "test.fail"); err != nil {
				return 0, err
			}
			return 5, errors.New("boom")
		}},
		{Name: "test.panic", Every: 10 * time.Minute, Func: func(ctx context.Context, r Run) (int64, error) {
			panic("kaboom")
		}},
		{Name: "test.timeout", Every: 10 * time.Minute, Timeout: 50 * time.Millisecond, Func: func(ctx context.Context, r Run) (int64, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}},
		{Name: "test.daily", DailyAt: "06:00", RetryAfter: 10 * time.Minute, Tx: func(ctx context.Context, tx pgx.Tx, r Run) (int64, error) {
			dailyCalls++
			if dailyCalls == 1 {
				return 0, errors.New("first try fails")
			}
			return 3, notify(ctx, tx, r, "test.daily")
		}},
		{Name: "test.ok", Every: 10 * time.Minute, Tx: func(ctx context.Context, tx pgx.Tx, r Run) (int64, error) {
			return 1, notify(ctx, tx, r, "test.ok")
		}},
	}
	// 09:00 in Karachi (UTC+5): the 06:00 slot of the day is due.
	clock := &fakeClock{t: time.Date(2027, 3, 1, 4, 0, 0, 0, time.UTC)}
	s := scheduler(t, clock, tn)
	s.Concurrency = 1 // one after the other: a failure must not stop the jobs after it
	register(t, s, jobs...)

	if r := tick(t, s); r.Ran != 1 || r.Failed != 4 {
		t.Fatalf("first tick: %+v", r)
	}
	want := map[string]struct{ status, err string }{
		"test.fail":    {StatusFailed, "boom"},
		"test.panic":   {StatusFailed, "panic: kaboom"},
		"test.timeout": {StatusFailed, "timed out after 50ms"},
		"test.daily":   {StatusFailed, "first try fails"},
		"test.ok":      {StatusSucceeded, ""},
	}
	for job, w := range want {
		got := runs(t, tn, job)
		if len(got) != 1 || got[0].status != w.status || !strings.HasPrefix(got[0].err, w.err) {
			t.Errorf("%s: %+v, want %s %q", job, got, w.status, w.err)
		}
		if w.status == StatusFailed && got[0].rows != 0 {
			t.Errorf("%s: a failed run records no rows, got %d", job, got[0].rows)
		}
	}
	if notifications(t, tn, "test.fail") != 0 {
		t.Error("the failed job's writes were committed")
	}
	if notifications(t, tn, "test.ok") != 1 {
		t.Error("the good job did not commit")
	}
	slot := runs(t, tn, "test.daily")[0].slot
	if !slot.Equal(time.Date(2027, 3, 1, 1, 0, 0, 0, time.UTC)) { // 06:00 Karachi
		t.Errorf("daily slot %s", slot.UTC())
	}

	// Five minutes later nothing is due: interval jobs wait 10 minutes, the daily job waits RetryAfter.
	clock.Add(5 * time.Minute)
	if r := tick(t, s); r != (Result{}) {
		t.Fatalf("second tick: %+v", r)
	}
	// Eleven minutes after the failure the daily job retries the same slot and succeeds.
	clock.Add(6 * time.Minute)
	if r := tick(t, s); r.Ran != 2 || r.Failed != 3 { // ok + daily; fail, panic, timeout again
		t.Fatalf("third tick: %+v", r)
	}
	daily := runs(t, tn, "test.daily")
	if len(daily) != 2 || daily[1].status != StatusSucceeded || daily[1].rows != 3 || !daily[1].slot.Equal(slot) {
		t.Fatalf("daily runs: %+v", daily)
	}
	// Later the same day it does not run again; the next day it does.
	clock.Add(10 * time.Hour)
	tick(t, s)
	if dailyCalls != 2 {
		t.Fatalf("daily job ran %d times on one day", dailyCalls)
	}
	clock.Add(14 * time.Hour)
	tick(t, s)
	if dailyCalls != 3 || notifications(t, tn, "test.daily") != 2 {
		t.Fatalf("next day: %d calls", dailyCalls)
	}
}

func TestAbandonedRunAndSkippedSlot(t *testing.T) {
	tn := newTenant(t, "active")
	co := newCompany(t, tn, "UTC")
	clock := &fakeClock{t: time.Date(2027, 3, 1, 3, 0, 0, 0, time.UTC)}
	// A worker died during a run an hour ago: its run is still marked running.
	exec(t, `INSERT INTO core.job_runs (id, tenant_id, company_id, job, slot_at, started_at, status) VALUES ($1, $2, $3, 'test.revived', $4, $4, 'running')`,
		ids.New(), tn, co, clock.t.Add(-time.Hour))
	snapCalls := 0
	s := scheduler(t, clock, tn)
	register(t, s,
		Job{Name: "test.revived", Every: 30 * time.Minute, Tx: func(context.Context, pgx.Tx, Run) (int64, error) { return 0, nil }},
		// 23:55 yesterday is three hours ago: past MaxLate, so the slot is skipped.
		Job{Name: "test.snapshot", DailyAt: "23:55", MaxLate: 2 * time.Hour, Tx: func(context.Context, pgx.Tx, Run) (int64, error) {
			snapCalls++
			return 0, nil
		}},
	)
	if r := tick(t, s); r.Ran != 1 || r.Skipped != 1 {
		t.Fatalf("tick: %+v", r)
	}
	revived := runs(t, tn, "test.revived")
	if len(revived) != 2 || revived[0].status != StatusAbandoned || revived[1].status != StatusSucceeded {
		t.Fatalf("revived: %+v", revived)
	}
	snap := runs(t, tn, "test.snapshot")
	if snapCalls != 0 || len(snap) != 1 || snap[0].status != StatusSkipped || !snap[0].slot.Equal(time.Date(2027, 2, 28, 23, 55, 0, 0, time.UTC)) {
		t.Fatalf("snapshot: calls %d, runs %+v", snapCalls, snap)
	}
	// Tonight's slot runs on time.
	clock.Add(20*time.Hour + 56*time.Minute)
	if r := tick(t, s); r.Ran != 2 || snapCalls != 1 {
		t.Fatalf("tonight: %+v, calls %d", r, snapCalls)
	}
}

func TestDecide(t *testing.T) {
	kar, err := time.LoadLocation("Asia/Karachi")
	if err != nil {
		t.Fatal(err)
	}
	j := Job{Name: "d", DailyAt: "01:00", Tx: func(context.Context, pgx.Tx, Run) (int64, error) { return 0, nil }}
	if err := j.validate(); err != nil {
		t.Fatal(err)
	}
	// 00:30 Karachi on 10 March: the latest slot is 01:00 on 9 March.
	now := time.Date(2027, 3, 9, 19, 30, 0, 0, time.UTC)
	v, slot, next := j.decide(now, kar, nil)
	if v != due || !slot.Equal(time.Date(2027, 3, 9, 1, 0, 0, 0, kar)) || !next.Equal(time.Date(2027, 3, 10, 1, 0, 0, 0, kar)) {
		t.Errorf("first run: %v %s %s", v, slot, next)
	}
	if d := (Run{Slot: slot}).Date(); !d.Equal(time.Date(2027, 3, 9, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("run date %s", d)
	}
	v, _, _ = j.decide(now, kar, &lastRun{slot: slot, started: now.Add(-time.Hour), status: StatusSucceeded})
	if v != notDue {
		t.Error("a succeeded slot ran again")
	}
	v, _, _ = j.decide(now, kar, &lastRun{slot: slot.AddDate(0, 0, -1), started: now.Add(-24 * time.Hour), status: StatusSucceeded})
	if v != due {
		t.Error("the new day's slot is not due")
	}

	iv := Job{Name: "i", Every: 5 * time.Minute, Func: func(context.Context, Run) (int64, error) { return 0, nil }}
	v, _, next = iv.decide(now, time.UTC, &lastRun{started: now.Add(-4 * time.Minute)})
	if v != notDue || !next.Equal(now.Add(time.Minute)) {
		t.Errorf("interval: %v %s", v, next)
	}
	if v, _, _ = iv.decide(now, time.UTC, &lastRun{started: now.Add(-5 * time.Minute)}); v != due {
		t.Error("interval job not due after Every")
	}
	// Without RetryAfter an interval job waits Every after a failure too.
	if v, _, _ = iv.decide(now, time.UTC, &lastRun{started: now.Add(-4 * time.Minute), status: StatusFailed}); v != notDue {
		t.Error("an interval job without RetryAfter retried a failure early")
	}

	// A monthly job with RetryAfter retries a failed or abandoned run after an hour, and waits the
	// full month after a success.
	mo := Job{Name: "m", Every: 30 * 24 * time.Hour, RetryAfter: time.Hour, Func: func(context.Context, Run) (int64, error) { return 0, nil }}
	for _, st := range []string{StatusFailed, StatusAbandoned} {
		v, _, next = mo.decide(now, time.UTC, &lastRun{started: now.Add(-30 * time.Minute), status: st})
		if v != notDue || !next.Equal(now.Add(30*time.Minute)) {
			t.Errorf("monthly after %s, 30 minutes later: %v %s", st, v, next)
		}
		if v, _, _ = mo.decide(now, time.UTC, &lastRun{started: now.Add(-time.Hour), status: st}); v != due {
			t.Errorf("monthly after %s: not retried after an hour", st)
		}
	}
	v, _, next = mo.decide(now, time.UTC, &lastRun{started: now.Add(-time.Hour), status: StatusSucceeded})
	if v != notDue || !next.Equal(now.Add(-time.Hour).Add(30*24*time.Hour)) {
		t.Errorf("monthly after a success: %v %s", v, next)
	}
}

func TestRegisterRejectsBadJobs(t *testing.T) {
	fn := func(context.Context, Run) (int64, error) { return 0, nil }
	tx := func(context.Context, pgx.Tx, Run) (int64, error) { return 0, nil }
	bad := []Job{
		{Every: time.Minute, Func: fn},
		{Name: "both", Every: time.Minute, DailyAt: "01:00", Func: fn},
		{Name: "neither", Func: fn},
		{Name: "time", DailyAt: "25:00", Func: fn},
		{Name: "two-funcs", Every: time.Minute, Func: fn, Tx: tx},
		{Name: "global-tx", Scope: Global, Every: time.Minute, Tx: tx},
	}
	for _, j := range bad {
		if err := New(nil, nil).Register(j); err == nil {
			t.Errorf("%q was accepted", j.Name)
		}
	}
	s := New(nil, nil)
	if err := s.Register(Job{Name: "x", Every: time.Minute, Func: fn}); err != nil {
		t.Fatal(err)
	}
	if err := s.Register(Job{Name: "x", Every: time.Minute, Func: fn}); err == nil {
		t.Error("a duplicate name was accepted")
	}
}
