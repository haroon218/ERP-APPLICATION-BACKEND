package registry_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/erp/erp/internal/platform/jobs/registry"
	"github.com/erp/erp/internal/testkit"
)

// TestEnsureFuturePartitions extends every monthly partitioned table three months past the last
// partition the migrations made, through the application role (which owns no table), then checks
// that a second call creates nothing and that the new ledger partitions are not writable in place.
func TestEnsureFuturePartitions(t *testing.T) {
	f := testkit.StandardCompany(t)
	ctx := context.Background()

	var cur, last time.Time
	if err := f.Owner.QueryRow(ctx, `SELECT date_trunc('month', current_date)::date`).Scan(&cur); err != nil {
		t.Fatal(err)
	}
	if err := f.Owner.QueryRow(ctx, `
		SELECT max(to_date(substring(c.relname from '_y([0-9]{4}m[0-9]{2})$'), 'YYYY"m"MM'))
		FROM pg_inherits h JOIN pg_class c ON c.oid = h.inhrelid
		WHERE h.inhparent = 'inventory.stock_moves'::regclass AND c.relname ~ '_y[0-9]{4}m[0-9]{2}$'`).Scan(&last); err != nil {
		t.Fatal(err)
	}
	target := last.AddDate(0, 3, 0)
	months := (target.Year()-cur.Year())*12 + int(target.Month()-cur.Month()) + 1
	if months > 120 {
		t.Skipf("the migrations' partitions reach %s, more than ten years ahead", last.Format("2006-01"))
	}

	if _, err := registry.EnsureFuturePartitions(ctx, f.Pool, 0); err == nil {
		t.Error("months = 0 was accepted")
	}

	rs, err := registry.EnsureFuturePartitions(ctx, f.Pool, months)
	if err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprintf("_y%04dm%02d", target.Year(), int(target.Month()))
	for _, r := range rs {
		if r.Status != "created" {
			t.Errorf("%s: %s %s", r.Partition, r.Status, r.Detail)
		}
	}
	for _, tbl := range []string{"inventory.stock_moves", "acct.journal_lines", "audit.audit_log", "hr.attendance_logs", "sales.invoices", "sales.invoice_lines"} {
		var exists bool
		if err := f.Owner.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, tbl+suffix).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("%s has no partition %s", tbl, suffix)
		}
	}

	// Rows dated in the new month land in its partition, not in the DEFAULT one.
	var bound string
	if err := f.Owner.QueryRow(ctx, `SELECT pg_get_expr(c.relpartbound, c.oid) FROM pg_class c WHERE c.oid = to_regclass($1)`,
		"inventory.stock_moves"+suffix).Scan(&bound); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("FOR VALUES FROM ('%s') TO ('%s')", target.Format("2006-01-02"), target.AddDate(0, 1, 0).Format("2006-01-02")); bound != want {
		t.Errorf("bound %q, want %q", bound, want)
	}

	// The ledgers stay append-only in their new partitions.
	for _, tbl := range []string{"inventory.stock_moves", "acct.journal_lines", "audit.audit_log"} {
		var canUpdate bool
		if err := f.Owner.QueryRow(ctx, `SELECT has_table_privilege('erp_app', $1, 'UPDATE') OR has_table_privilege('erp_app', $1, 'DELETE')`,
			tbl+suffix).Scan(&canUpdate); err != nil {
			t.Fatal(err)
		}
		if canUpdate {
			t.Errorf("the application role can change rows of %s%s", tbl, suffix)
		}
	}

	again, err := registry.EnsureFuturePartitions(ctx, f.Pool, months)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Errorf("the second call created %d partitions", len(again))
	}
}
