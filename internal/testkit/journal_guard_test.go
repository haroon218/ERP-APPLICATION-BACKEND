package testkit_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

// A journal posted inside a savepoint (as a per-row CSV import does) must accept its own lines.
// A line added to a journal from an earlier, committed transaction must still be refused.
func TestJournalGuardSavepoints(t *testing.T) {
	f := testkit.StandardCompany(t)
	expense := func(amount int64) acct.Journal {
		return acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(1), SourceType: "test", SourceID: ids.New(),
			Lines: []acct.Line{acct.Dr(acct.RoleCOGS, dec.I(amount)), acct.Cr(acct.RoleCash, dec.I(amount))}}
	}

	var posted uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		// Released savepoint: the journal survives with its lines.
		sp, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		if posted, err = acct.Post(ctx, sp, expense(100)); err != nil {
			t.Fatalf("post inside a savepoint: %v", err)
		}
		if err := sp.Commit(ctx); err != nil {
			return err
		}
		// Rolled-back savepoint: nothing from it survives.
		sp2, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := acct.Post(ctx, sp2, expense(999)); err != nil {
			t.Fatalf("post inside a second savepoint: %v", err)
		}
		return sp2.Rollback(ctx)
	})
	if got := f.AccountBalance("5100"); !got.Equal(dec.I(100)) {
		t.Fatalf("COGS = %s, want 100 (rolled-back savepoint must leave nothing)", got)
	}
	f.AssertInvariants()

	// A later transaction may not add lines to the committed journal.
	err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO acct.journal_lines (id, tenant_id, company_id, journal_id, doc_date, line_no, account_id, debit, credit)
			SELECT $1, tenant_id, company_id, id, doc_date, 99,
			       (SELECT account_id FROM acct.journal_lines WHERE journal_id = $2 LIMIT 1), 5, 0
			FROM acct.journals WHERE id = $2`, ids.New(), posted)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "already posted") {
		t.Fatalf("adding a line to a posted journal: err = %v, want \"already posted\"", err)
	}
}
