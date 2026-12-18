// Package registry lists the scheduled jobs of the business modules. It is the composition root for
// jobs, as cmd/api/server/modules.go is for routes: package jobs itself imports no module.
package registry

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/reports"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/platform/jobs"
)

// Job names, as recorded in job_runs.job.
const (
	RepostQueue         = "inventory.repost_queue"
	ReleaseReservations = "inventory.release_expired_reservations"
	ReorderSuggestions  = "inventory.reorder_suggestions"
	StockSnapshot       = "inventory.daily_stock_snapshot"
	LateFees            = "sales.late_fees"
	RecurringInvoices   = "sales.recurring_invoices"
	ScheduledReports    = "reports.scheduled_runs"
	ExpireLots          = "inventory.expire_lots"
	FuturePartitions    = "platform.future_partitions"
	Replenishment       = "wms.replenishment"
	MRP                 = mfg.MRPJob
	FiscalSubmissions   = "pos.fiscal_submissions"
)

// RepostBatch is how many queued reposts one run of the repost job processes.
const RepostBatch = 200

// Standard returns the jobs every worker runs. The future-partitions job runs monthly; all others
// run at least daily.
func Standard(pool *pgxpool.Pool) []jobs.Job {
	inv := &inventory.Service{Pool: pool}
	sal := &sales.Service{Pool: pool}
	return []jobs.Job{
		{
			// Each company works through its own repost requests, so one company's backlog does not
			// hold up another's. Each repost must run in its own top-level transaction
			// (acct.journal_line_guard), so this job opens its own transactions.
			Name: RepostQueue, Scope: jobs.PerCompany, Every: 5 * time.Minute,
			Func: func(ctx context.Context, r jobs.Run) (int64, error) {
				n, err := inventory.RunRepostQueueForCompany(ctx, r.Pool, r.CompanyID, RepostBatch)
				return int64(n), err
			},
		},
		{
			// Lots past their expiry date are marked expired shortly after midnight in the company's
			// timezone, so no automatic pick takes them; one notification lists those with stock.
			Name: ExpireLots, Scope: jobs.PerCompany, DailyAt: "00:10",
			Tx: func(ctx context.Context, tx pgx.Tx, r jobs.Run) (int64, error) {
				return inventory.ExpireLots(ctx, tx, r.CompanyID, r.Date())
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
			Name: RecurringInvoices, Scope: jobs.PerCompany, DailyAt: "01:30",
			Tx: func(ctx context.Context, _ pgx.Tx, r jobs.Run) (int64, error) {
				made, err := sal.RunRecurring(ctx, r.CompanyID, r.Date()) // joins the job's transaction
				return int64(len(made)), err
			},
		},
		{
			// Pick faces below their minimum get a replenishment task from bulk or reserve. A face never
			// has two open tasks (unique index), so a run that overlaps a manual run creates nothing twice.
			Name: Replenishment, Scope: jobs.PerCompany, Every: 5 * time.Minute,
			Tx: func(ctx context.Context, tx pgx.Tx, r jobs.Run) (int64, error) {
				return wms.RunReplenishmentForCompany(ctx, tx, r.CompanyID)
			},
		},
		{
			// Nightly MRP: a company that makes things gets fresh suggestions every morning (ADR-0022).
			Name: MRP, Scope: jobs.PerCompany, DailyAt: "02:00",
			Tx: func(ctx context.Context, tx pgx.Tx, r jobs.Run) (int64, error) {
				return mfg.RunScheduledMRP(ctx, tx, r.CompanyID, r.Date())
			},
		},
		{
			// POS receipts queued for the tax authority (ADR-0021) are sent outside any transaction; a
			// failed submission waits for its backoff. A company without fiscal settings returns at once.
			Name: FiscalSubmissions, Scope: jobs.PerCompany, Every: time.Minute,
			Func: func(ctx context.Context, r jobs.Run) (int64, error) {
				n, err := pos.SubmitFiscalDue(ctx, r.Pool, r.CompanyID, r.Now)
				return int64(n), err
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
		{
			// Monthly partitions for the next 24 months of every partitioned table (KNOWN-ISSUES #11).
			// The function only creates what is missing, so the run is cheap; a failed run (a lock
			// not granted, or rows already in a DEFAULT partition) retries after an hour.
			Name: FuturePartitions, Scope: jobs.Global, Every: 30 * 24 * time.Hour, RetryAfter: time.Hour,
			Func: func(ctx context.Context, r jobs.Run) (int64, error) {
				rs, err := EnsureFuturePartitions(ctx, r.Pool, PartitionMonthsAhead)
				return createdCount(rs), err
			},
		},
	}
}
