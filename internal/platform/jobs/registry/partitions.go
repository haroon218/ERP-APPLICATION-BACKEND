package registry

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PartitionMonthsAhead is how many months ahead, from the current month, every monthly
// partitioned table keeps its partitions.
const PartitionMonthsAhead = 24

// PartitionResult is one partition the run created, or could not create.
type PartitionResult struct {
	Parent    string
	Partition string
	Status    string // created or failed
	Detail    string
}

// EnsureFuturePartitions creates the monthly partitions of every partitioned table (stock moves,
// journal lines, audit log, attendance, sales invoices and their lines, and any table partitioned
// the same way later) for the current month and the months-1 after it, through the SECURITY
// DEFINER function core.ensure_future_partitions (migration 0013): the application role does not
// own the tables. Existing partitions are left alone, so the call is cheap when nothing is missing.
//
// It touches no tenant rows, so it runs on the pool outside tenancy.WithTx. It returns every
// partition created or refused; the error lists the refused ones (a month whose rows already sit
// in the DEFAULT partition, or a lock not granted within 5 seconds). The other partitions are
// created all the same.
func EnsureFuturePartitions(ctx context.Context, pool *pgxpool.Pool, months int) ([]PartitionResult, error) {
	rows, err := pool.Query(ctx, `SELECT parent, partition_name, status, coalesce(detail, '') FROM core.ensure_future_partitions($1)`, months)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PartitionResult
	var failed []string
	for rows.Next() {
		var r PartitionResult
		if err := rows.Scan(&r.Parent, &r.Partition, &r.Status, &r.Detail); err != nil {
			return out, err
		}
		out = append(out, r)
		if r.Status != "created" {
			failed = append(failed, r.Partition+" ("+r.Detail+")")
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(failed) > 0 {
		return out, fmt.Errorf("could not create %d partition(s): %s", len(failed), strings.Join(failed, "; "))
	}
	return out, nil
}

// createdCount counts the partitions a run created.
func createdCount(rs []PartitionResult) int64 {
	var n int64
	for _, r := range rs {
		if r.Status == "created" {
			n++
		}
	}
	return n
}
