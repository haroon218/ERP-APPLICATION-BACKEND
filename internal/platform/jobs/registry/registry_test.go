package registry_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/jobs"
	"github.com/erp/erp/internal/platform/jobs/registry"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type run struct {
	status string
	err    string
	rows   int64
}

func runs(t *testing.T, f *testkit.Fixture, job string) []run {
	t.Helper()
	rows, err := f.Owner.Query(context.Background(),
		`SELECT status, coalesce(error, ''), rows FROM core.job_runs WHERE tenant_id = $1 AND job = $2 ORDER BY started_at, id`, f.TenantID, job)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []run
	for rows.Next() {
		var r run
		if err := rows.Scan(&r.status, &r.err, &r.rows); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func tick(t *testing.T, s *jobs.Scheduler) jobs.Result {
	t.Helper()
	r, err := s.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestStandardJobsAndLateFeeOnce runs every registered job on a real company for two days. The
// late-fee job charges the overdue installment on the first day and nothing on the second.
func TestStandardJobsAndLateFeeOnce(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := f.Item(inventory.ItemInput{Name: "Widget", SalePrice: dec.I(100)})
	f.Stock(w.ID, uuid.Nil, dec.I(100), dec.Zero, dec.I(6000))
	k := f.Customer("Kamran", dec.Zero, 0)
	s := &sales.Service{Pool: f.Pool}
	// 9,000 on credit in three monthly installments of 3,000 (due 1 Feb, 1 Mar, 1 Apr 2027), with a
	// late fee of 200 per installment.
	if _, err := s.CreateSale(f.Ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, CustomerID: k, Date: testkit.Day(1),
		Lines:        []sales.SaleLine{{ItemID: w.ID, Qty: dec.I(90)}},
		Installments: &sales.InstallmentInput{Frequency: "monthly", Count: 3, LateFee: dec.I(200)}}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	testkit.Eq(t, "receivable", f.PartyBalance(k, "ar"), "9000")

	std := registry.Standard(f.Pool)
	sched := jobs.New(f.Pool, nil)
	// 23:59 on 10 February in Karachi (the company timezone): every daily slot of the day is due.
	c := &clock{t: time.Date(2027, 2, 10, 18, 59, 0, 0, time.UTC)}
	sched.Now = c.Now
	sched.Filter = func(id uuid.UUID) bool { return id == f.TenantID }
	if err := sched.Register(std...); err != nil {
		t.Fatal(err)
	}

	if r := tick(t, sched); r.Ran != len(std) || r.Failed != 0 || r.Skipped != 0 {
		t.Fatalf("day 1: %+v", r)
	}
	f.AssertInvariants()
	testkit.Eq(t, "late fee income", f.AccountBalance("4200"), "-200")
	testkit.Eq(t, "receivable with the fee", f.PartyBalance(k, "ar"), "9200")
	var snap int
	if err := f.Owner.QueryRow(context.Background(), `SELECT count(*) FROM inventory.daily_stock_snapshot
		WHERE company_id = $1 AND snapshot_date = '2027-02-10' AND item_id = $2 AND qty = 10`, f.CompanyID, w.ID).Scan(&snap); err != nil {
		t.Fatal(err)
	}
	if snap != 1 {
		t.Errorf("the snapshot of 10 February has %d rows for the widget", snap)
	}

	// Nothing more is due at the same moment.
	if r := tick(t, sched); r != (jobs.Result{}) {
		t.Fatalf("same moment: %+v", r)
	}

	// The next day every daily and shorter job runs again (the monthly partition job does not); the
	// installment already carries its fee.
	monthly := 0
	for _, j := range std {
		if j.Every > 24*time.Hour {
			monthly++
		}
	}
	c.Add(24 * time.Hour)
	if r := tick(t, sched); r.Ran != len(std)-monthly || r.Failed != 0 {
		t.Fatalf("day 2: %+v", r)
	}
	f.AssertInvariants()
	testkit.Eq(t, "late fee income unchanged", f.AccountBalance("4200"), "-200")
	testkit.Eq(t, "receivable unchanged", f.PartyBalance(k, "ar"), "9200")

	fees := runs(t, f, registry.LateFees)
	if len(fees) != 2 || fees[0] != (run{jobs.StatusSucceeded, "", 1}) || fees[1] != (run{jobs.StatusSucceeded, "", 0}) {
		t.Fatalf("late-fee runs: %+v", fees)
	}
	for _, j := range std {
		if j.Scope == jobs.Global {
			continue
		}
		for _, r := range runs(t, f, j.Name) {
			if r.status != jobs.StatusSucceeded {
				t.Errorf("%s: %+v", j.Name, r)
			}
		}
		if n := len(runs(t, f, j.Name)); n != 2 {
			t.Errorf("%s ran %d times over two days", j.Name, n)
		}
	}
}
