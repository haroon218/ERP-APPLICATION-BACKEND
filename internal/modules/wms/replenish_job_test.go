package wms_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/platform/jobs"
	"github.com/erp/erp/internal/platform/jobs/registry"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// TestReplenishmentJobIsScheduled runs the registered wms.replenishment job through the scheduler:
// a pick face below its minimum gets one task per company run, and the next run, five minutes
// later, creates nothing more while that task is open. (TestMain of package wms sets up the
// database for this external test package too.)
func TestReplenishmentJobIsScheduled(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	s := &wms.Service{Pool: f.Pool}
	mk := func(code, typ string, seq int) wms.Bin {
		t.Helper()
		b, err := s.CreateBin(f.Ctx, wms.BinInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Level: "bin", Code: code, BinType: typ, PickSequence: seq})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	face, bulk := mk("P-01", wms.BinPick, 1), mk("BLK-01", wms.BinBulk, 10)
	it := f.Item(inventory.ItemInput{Code: "JOB", Name: "Job item", Uom: "pcs", CostPrice: dec.I(10), SalePrice: dec.I(20)})
	f.Stock(it.ID, uuid.Nil, dec.I(100), dec.Zero, dec.I(1000))
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return wms.ReceiveIntoBin(ctx, tx, wms.PlaceInput{CompanyID: f.CompanyID, BinID: bulk.ID, ItemID: it.ID, Qty: dec.I(100)})
	})
	if err := s.SetReplenishmentRule(f.Ctx, wms.ReplenishRuleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: it.ID,
		PickBinID: face.ID, Min: dec.I(5), Max: dec.I(25)}); err != nil {
		t.Fatal(err)
	}

	var job jobs.Job
	for _, j := range registry.Standard(f.Pool) {
		if j.Name == registry.Replenishment {
			job = j
		}
	}
	if job.Name == "" || job.Scope != jobs.PerCompany || job.Every <= 0 || job.Every > 15*time.Minute {
		t.Fatalf("replenishment job = %+v, want a per-company job every few minutes", job)
	}
	sched := jobs.New(f.Pool, nil)
	now := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)
	sched.Now = func() time.Time { return now }
	sched.Filter = func(id uuid.UUID) bool { return id == f.TenantID }
	if err := sched.Register(job); err != nil {
		t.Fatal(err)
	}
	tick := func() jobs.Result {
		t.Helper()
		r, err := sched.Tick(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := tick(); r.Ran != 1 || r.Failed != 0 {
		t.Fatalf("first tick: %+v", r)
	}
	count := func() (n int, qty dec.Decimal) {
		t.Helper()
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(qty), 0) FROM wms.tasks WHERE task_type = 'replenish' AND to_bin_id = $1 AND status = 'open'`, face.ID).Scan(&n, &qty)
		})
		return n, qty
	}
	if n, qty := count(); n != 1 || !qty.Equal(dec.I(25)) {
		t.Fatalf("after the first run: %d open replenishment tasks for %s, want 1 for 25", n, qty.String())
	}
	now = now.Add(job.Every)
	if r := tick(); r.Ran != 1 || r.Failed != 0 {
		t.Fatalf("second tick: %+v", r)
	}
	if n, _ := count(); n != 1 {
		t.Fatalf("after the second run: %d open replenishment tasks, want 1", n)
	}
	var rows []int64
	// Job runs are read as the owner, as the registry tests do.
	r, err := f.Owner.Query(context.Background(), `SELECT rows FROM core.job_runs WHERE tenant_id = $1 AND job = $2 AND company_id = $3 AND status = $4 ORDER BY started_at, id`,
		f.TenantID, registry.Replenishment, f.CompanyID, jobs.StatusSucceeded)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var n int64
		if err := r.Scan(&n); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, n)
	}
	r.Close()
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0] != 1 || rows[1] != 0 {
		t.Fatalf("job runs created %v tasks, want [1 0]", rows)
	}
}
