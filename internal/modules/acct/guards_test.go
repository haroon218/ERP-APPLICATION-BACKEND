package acct_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// wantPg asserts err is a PostgreSQL error with the given SQLSTATE whose message contains text.
func wantPg(t *testing.T, err error, code, text string) {
	t.Helper()
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		t.Fatalf("want PostgreSQL error %s (%q), got %v", code, text, err)
	}
	if pe.Code != code || !strings.Contains(pe.Message, text) {
		t.Fatalf("want PostgreSQL error %s containing %q, got %s: %s", code, text, pe.Code, pe.Message)
	}
}

// journalCount counts the company's journals, to prove a refused posting left nothing behind.
func journalCount(t *testing.T, f *testkit.Fixture) int {
	t.Helper()
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM acct.journals WHERE company_id = $1`, f.CompanyID).Scan(&n)
	})
	return n
}

// rawJournal writes a journal and its lines with plain SQL, bypassing acct.Post, so the database
// rules are tested on their own. Each line is {account code, debit, credit}.
func rawJournal(ctx context.Context, tx pgx.Tx, f *testkit.Fixture, date time.Time, lines [][3]string) error {
	jid := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.journals (id, tenant_id, company_id, doc_no, doc_date, kind, source_type, source_id)
		VALUES ($1, $2, $3, $4, $5, 'manual', 'test.raw', $6)`,
		jid, f.TenantID, f.CompanyID, "RAW-"+jid.String()[24:], date, ids.New()); err != nil {
		return err
	}
	for i, l := range lines {
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.journal_lines (id, tenant_id, company_id, journal_id, doc_date, line_no, account_id, debit, credit)
			SELECT $1, $2, $3, $4, $5, $6, a.id, $8::numeric, $9::numeric FROM acct.accounts a WHERE a.company_id = $3 AND a.code = $7`,
			ids.New(), f.TenantID, f.CompanyID, jid, date, i+1, l[0], l[1], l[2]); err != nil {
			return err
		}
		// Keep the period summary in step, as acct.Post does, so the invariants still hold.
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.gl_period_balances (tenant_id, company_id, account_id, period_start, debit, credit)
			SELECT $1, $2, a.id, date_trunc('month', $4::date)::date, $5::numeric, $6::numeric FROM acct.accounts a WHERE a.company_id = $2 AND a.code = $3
			ON CONFLICT (tenant_id, company_id, account_id, period_start, branch_id)
			DO UPDATE SET debit = acct.gl_period_balances.debit + EXCLUDED.debit, credit = acct.gl_period_balances.credit + EXCLUDED.credit`,
			f.TenantID, f.CompanyID, l[0], date, l[1], l[2]); err != nil {
			return err
		}
	}
	return nil
}

// TestUnbalancedJournalRefused: acct.Post refuses an unbalanced journal, and if one is written
// around it, the deferred journals_balanced trigger refuses it at commit.
func TestUnbalancedJournalRefused(t *testing.T) {
	f := testkit.StandardCompany(t)
	before := journalCount(t, f)
	post := func(lines ...acct.Line) error {
		return tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: day(5), SourceType: "test.unbalanced", SourceID: ids.New(), Lines: lines})
			return err
		})
	}

	// In Go, before anything is written.
	wantCode(t, post(acct.Dr(acct.RoleCash, d("100")), acct.Cr(acct.RoleSales, d("90"))), "journal_unbalanced")
	wantCode(t, post(acct.Dr(acct.RoleCash, d("100.0001")), acct.Cr(acct.RoleSales, d("100"))), "journal_unbalanced") // rounds to 100.0001 vs 100
	wantCode(t, post(acct.Dr(acct.RoleCash, d("100")), acct.Cr(acct.RoleSales, d("0"))), "journal_unbalanced")        // the zero line is dropped
	if err := post(acct.Line{Role: acct.RoleCash, Debit: d("5"), Credit: d("5")}, acct.Cr(acct.RoleSales, d("0"))); err == nil {
		t.Fatal("a line with both a debit and a credit was accepted")
	}

	// In the database, at commit: an unbalanced pair, a single line, and a journal with no lines.
	raw := func(lines [][3]string) error {
		return tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
			return rawJournal(ctx, tx, f, day(5), lines)
		})
	}
	wantPg(t, raw([][3]string{{"1100", "100", "0"}, {"4100", "0", "90"}}), "23514", "is not balanced")
	wantPg(t, raw([][3]string{{"1100", "100", "0"}}), "23514", "is not balanced")
	wantPg(t, raw(nil), "23514", "is not balanced")

	// A balanced raw journal commits, so the trigger is not refusing everything.
	if err := raw([][3]string{{"1100", "100", "0"}, {"4100", "0", "60"}, {"4100", "0", "40"}}); err != nil {
		t.Fatalf("balanced raw journal refused: %v", err)
	}
	if got := journalCount(t, f); got != before+1 {
		t.Fatalf("journals: %d, want %d (only the balanced one)", got, before+1)
	}
	f.AssertInvariants()
}

// TestClosedPeriodRefused: nothing can be posted into a closed period, through acct.Post, through
// the manual-journal service, or around them; the open month next to it still takes postings.
func TestClosedPeriodRefused(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	closedDay := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		yearID := ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO core.fiscal_years (id, tenant_id, company_id, name, start_date, end_date)
			VALUES ($1, $2, $3, 'FY test Dec 2026', date '2026-12-01', date '2026-12-31')`, yearID, f.TenantID, f.CompanyID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO core.fiscal_periods (id, tenant_id, company_id, fiscal_year_id, period_no, start_date, end_date, status)
			VALUES ($1, $2, $3, $4, 1, date '2026-12-01', date '2026-12-31', 'closed')
			ON CONFLICT (tenant_id, company_id, start_date) DO UPDATE SET status = 'closed', end_date = EXCLUDED.end_date`,
			ids.New(), f.TenantID, f.CompanyID, yearID)
		return err
	})
	before := journalCount(t, f)

	// acct.Post, used by every module.
	err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: closedDay, SourceType: "test.closed", SourceID: ids.New(),
			Lines: []acct.Line{acct.Dr(acct.RoleCash, d("100")), acct.Cr(acct.RoleSales, d("100"))}})
		return err
	})
	wantCode(t, err, "period_closed")

	// The manual journal and expense services (the HTTP endpoints call these).
	_, err = s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: closedDay, Kind: "manual",
		Lines: []acct.ManualLine{{AccountCode: "6200", Debit: d("50")}, {AccountCode: "1100", Credit: d("50")}}})
	wantCode(t, err, "period_closed")
	_, err = s.RecordExpense(f.Ctx, acct.ExpenseInput{CompanyID: f.CompanyID, Date: closedDay, Method: "cash",
		Lines: []acct.ExpenseLine{{AccountCode: "6200", Amount: d("50")}}})
	wantCode(t, err, "period_closed")

	// Around acct.Post: the journal line guard refuses the first line.
	err = tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		return rawJournal(ctx, tx, f, closedDay, [][3]string{{"1100", "100", "0"}, {"4100", "0", "100"}})
	})
	wantPg(t, err, "23514", "is closed")
	if got := journalCount(t, f); got != before {
		t.Fatalf("journals: %d, want %d (nothing posted into the closed period)", got, before)
	}

	// The first day after the closed period is open.
	var jid uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		jid, err = acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), SourceType: "test.open",
			SourceID: ids.New(), Lines: []acct.Line{acct.Dr(acct.RoleCash, d("100")), acct.Cr(acct.RoleSales, d("100"))}})
		return err
	})
	if jid == uuid.Nil {
		t.Fatal("posting in the open period returned no journal")
	}
	f.AssertInvariants()
}
