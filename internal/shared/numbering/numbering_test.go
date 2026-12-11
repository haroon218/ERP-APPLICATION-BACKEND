package numbering_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/numbering"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

// numbering.Next promises unique and gapless numbers: the series row stays locked until the
// transaction ends and a rollback also rolls back the counter (package doc; docs/20 "Concurrent
// requests get gapless, unique numbers"; docs/22 M1 acceptance "Numbering is gapless under
// concurrency").
//
// 50 workers start together on a series that does not exist yet and take 20 numbers each, one per
// transaction; every fourth transaction rolls back. The committed numbers must be exactly 1..N,
// each once, and the series must go on at N+1.
func TestNextGaplessUniqueUnderConcurrency(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	const (
		workers   = 50
		perWorker = 20
		docType   = "test.concurrency"
		prefix    = "TC"
	)
	errRollback := errors.New("rolled back on purpose")

	var (
		mu         sync.Mutex
		committed  = map[string]int{} // number → times committed
		rolledBack int
		failed     []error
		wg         sync.WaitGroup
	)
	start := make(chan struct{})
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < perWorker; i++ {
				rollback := (w*perWorker+i)%4 == 3
				var no string
				err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
					var err error
					if no, err = numbering.Next(ctx, tx, f.CompanyID, docType, prefix); err != nil {
						return err
					}
					if rollback {
						return errRollback
					}
					return nil
				})
				mu.Lock()
				switch {
				case errors.Is(err, errRollback):
					rolledBack++
				case err != nil:
					failed = append(failed, err)
				default:
					committed[no]++
				}
				mu.Unlock()
			}
		}(w)
	}
	close(start)
	wg.Wait()

	if len(failed) > 0 {
		t.Fatalf("%d transactions failed; first: %v", len(failed), failed[0])
	}
	n := workers*perWorker - rolledBack
	if want := workers * perWorker * 3 / 4; n != want {
		t.Fatalf("%d transactions committed, want %d", n, want)
	}
	for no, times := range committed {
		if times != 1 {
			t.Errorf("number %s was issued to %d committed transactions", no, times)
		}
	}
	missing := 0
	for k := 1; k <= n; k++ {
		if want := fmt.Sprintf("%s-%06d", prefix, k); committed[want] == 0 {
			if missing++; missing <= 5 {
				t.Errorf("gap: %s was never committed", want)
			}
		}
	}
	if missing > 5 {
		t.Errorf("… %d gaps in all", missing)
	}
	if len(committed) != n {
		t.Errorf("%d distinct committed numbers, want %d (1..%d)", len(committed), n, n)
	}

	// The series goes on right after the last committed number.
	var next string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		next, err = numbering.Next(ctx, tx, f.CompanyID, docType, prefix)
		return err
	})
	if want := fmt.Sprintf("%s-%06d", prefix, n+1); next != want {
		t.Errorf("next number after the run = %s, want %s", next, want)
	}
}
