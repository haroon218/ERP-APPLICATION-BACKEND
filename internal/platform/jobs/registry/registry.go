// Package registry lists the scheduled jobs of the business modules. It is the composition root for
// jobs, as cmd/api/server/modules.go is for routes: package jobs itself imports no module.
package registry

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/reports"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/jobs"
)

// Job names, as recorded in job_runs.job.
const (
	RepostQueue         = "inventory.repost_queue"
	ReleaseReservations = "inventory.release_expired_reservations"
	ReorderSuggestions  = "inventory.reorder_suggestions"
	StockSnapshot       = "inventory.daily_stock_snapshot"
	LateFees            = "sales.late_fees"
	ScheduledReports    = "reports.scheduled_runs"
)

// RepostBatch is how many queued reposts one run of the repost job processes.
const RepostBatch = 200

// Standard returns the jobs every worker runs. The manufacturing module has no scheduled jobs.
func Standard(pool *pgxpool.Pool) []jobs.Job {
	inv := &inventory.Service{Pool: pool}
	sal := &sales.Service{Pool: pool}
	return []jobs.Job{
		{
			// The repost queue belongs to the tenant (requests of all its companies), and each repost
			// must run in its own top-level transaction (acct.journal_line_guard), so this job opens
			// its own transactions.
			Name: RepostQueue, Scope: jobs.PerTenant, Every: 5 * time.Minute,
			Func: func(ctx context.Context, r jobs.Run) (int64, error) {
				n, err := inventory.RunRepostQueue(ctx, r.Pool, RepostBatch)
				return int64(n), err
			},
		},
		{
			Name: ReleaseReservations, Scope: jobs.PerCompany, Every: 15 * time.Minute,
			Tx: func(ctx context.Context, tx pgx.Tx, r jobs.Run) (int64, error) {
				n, err := inventory.ReleaseExpired(ctx, tx, r.CompanyID, r.Now)
				return int64(n), err
			},
		},
		{
			Name: ReorderSuggestions, Scope: jobs.PerCompany, DailyAt: "06:00",
			Tx: func(ctx context.Context, _ pgx.Tx, r jobs.Run) (int64, error) {
				n, err := inv.GenerateReorderSuggestions(ctx, r.CompanyID) // joins the job's transaction
				return int64(n), err
			},
		},
		{
			// The snapshot records the balances as they are when it runs, under the slot's date, so a
			// slot more than two hours late is skipped rather than recorded under the wrong day.
			Name: StockSnapshot, Scope: jobs.PerCompany, DailyAt: "23:55", MaxLate: 2 * time.Hour,
			Tx: func(ctx context.Context, tx pgx.Tx, r jobs.Run) (int64, error) {
				return inventory.SnapshotDaily(ctx, tx, r.CompanyID, r.Date())
			},
		},
		{
			Name: LateFees, Scope: jobs.PerCompany, DailyAt: "01:00",
			Tx: func(ctx context.Context, _ pgx.Tx, r jobs.Run) (int64, error) {
				fees, err := sal.ChargeLateFees(ctx, r.CompanyID, r.Date()) // joins the job's transaction
				return int64(len(fees)), err
			},
		},
		{
			// RunDue finds the tenants with due report schedules itself and claims each schedule
			// with FOR UPDATE SKIP LOCKED.
			Name: ScheduledReports, Scope: jobs.Global, Every: time.Minute,
			Func: func(ctx context.Context, r jobs.Run) (int64, error) {
				n, err := reports.RunDue(ctx, r.Pool, r.Now)
				return int64(n), err
			},
		},
	}
}
