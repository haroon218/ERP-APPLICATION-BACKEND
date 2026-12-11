package testkit_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// ledgerCounts returns how many journals and journal lines the company has.
func ledgerCounts(t *testing.T, f *testkit.Fixture) (journals, lines int) {
	t.Helper()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM acct.journals WHERE company_id = $1),
			       (SELECT count(*) FROM acct.journal_lines WHERE company_id = $1)`, f.CompanyID).Scan(&journals, &lines)
	})
	return
}

// acct.Post refuses a journal whose debits and credits differ, and nothing of the transaction
// reaches the ledger.
func TestJournalUnbalancedRefusedByPost(t *testing.T) {
	f := testkit.StandardCompany(t)
	j0, l0 := ledgerCounts(t, f)
	cases := []struct {
		name  string
		lines []acct.Line
	}{
		{"debit above credit", []acct.Line{acct.Dr(acct.RoleCOGS, dec.I(100)), acct.Cr(acct.RoleCash, dec.I(99))}},
		{"credit above debit by a cent", []acct.Line{acct.Dr(acct.RoleCOGS, dec.I(100)), acct.Cr(acct.RoleCash, dec.S("100.01"))}},
		{"one-sided", []acct.Line{acct.Dr(acct.RoleCOGS, dec.I(100)), acct.Dr(acct.RoleCash, dec.I(100))}},
		{"single line", []acct.Line{acct.Dr(acct.RoleCOGS, dec.I(100))}},
		// A negative debit is a credit: two credits of 100 against no debit.
		{"negative debit", []acct.Line{acct.Dr(acct.RoleCOGS, dec.I(-100)), acct.Cr(acct.RoleCash, dec.I(100))}},
	}
	for _, c := range cases {
		err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(5), SourceType: "test", SourceID: ids.New(), Lines: c.lines})
			return err
		})
		if code := apperr.Code(err); code != "journal_unbalanced" {
			t.Errorf("%s: err = %v (code %q), want journal_unbalanced", c.name, err, code)
		}
	}
	if j, l := ledgerCounts(t, f); j != j0 || l != l0 {
		t.Errorf("refused journals left rows: journals %d → %d, lines %d → %d", j0, j, l0, l)
	}
	testkit.Eq(t, "COGS", f.AccountBalance("5100"), "0")
	testkit.Eq(t, "Cash", f.AccountBalance("1100"), "100000")

	// Control: the same posting balanced goes through.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(5), SourceType: "test", SourceID: ids.New(),
			Lines: []acct.Line{acct.Dr(acct.RoleCOGS, dec.I(100)), acct.Cr(acct.RoleCash, dec.I(100))}})
		return err
	})
	testkit.Eq(t, "COGS after the balanced journal", f.AccountBalance("5100"), "100")
	f.AssertInvariants()
}

// Rows inserted straight into acct.journals and acct.journal_lines, bypassing Go, are checked at
// commit by the deferred constraint trigger journals_balanced: an unbalanced journal, or one with
// fewer than two lines, fails the commit and leaves nothing behind.
func TestJournalUnbalancedRefusedByTrigger(t *testing.T) {
	f := testkit.StandardCompany(t)
	var cogs, cash uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if cogs, err = acct.AccountByCode(ctx, tx, f.CompanyID, "5100"); err != nil {
			return err
		}
		cash, err = acct.AccountByCode(ctx, tx, f.CompanyID, "1100")
		return err
	})
	j0, l0 := ledgerCounts(t, f)

	type line struct {
		account       uuid.UUID
		debit, credit string
	}
	// raw writes one journal with lines in a single transaction and returns the commit error.
	// With immediate set, the deferred trigger is fired before fn returns and the transaction is
	// then rolled back, so a balanced journal can be checked without leaving rows behind.
	errRolledBack := errors.New("rolled back on purpose")
	raw := func(lines []line, immediate bool) error {
		return tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
			jid := ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO acct.journals (id, tenant_id, company_id, doc_no, doc_date, kind, source_type, source_id)
				VALUES ($1, $2, $3, $4, $5, 'manual', 'test', $6)`,
				jid, f.TenantID, f.CompanyID, "RAW-"+jid.String(), testkit.Day(5), ids.New()); err != nil {
				return err
			}
			for i, l := range lines {
				if _, err := tx.Exec(ctx, `
					INSERT INTO acct.journal_lines (id, tenant_id, company_id, journal_id, doc_date, line_no, account_id, debit, credit)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
					ids.New(), f.TenantID, f.CompanyID, jid, testkit.Day(5), i+1, l.account, l.debit, l.credit); err != nil {
					return err
				}
			}
			if immediate {
				if _, err := tx.Exec(ctx, `SET CONSTRAINTS acct.journals_balanced IMMEDIATE`); err != nil {
					return err
				}
				return errRolledBack
			}
			return nil
		})
	}
	notBalanced := func(what string, err error) {
		t.Helper()
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "23514" || !strings.Contains(pe.Message, "is not balanced") {
			t.Errorf("%s: err = %v, want check_violation \"journal … is not balanced\"", what, err)
		}
	}

	notBalanced("debit above credit", raw([]line{{cogs, "100", "0"}, {cash, "0", "90"}}, false))
	notBalanced("one-sided", raw([]line{{cogs, "100", "0"}, {cash, "100", "0"}}, false))
	notBalanced("single line", raw([]line{{cogs, "100", "0"}}, false))
	notBalanced("single zero line (debit = credit, but under two lines)", raw([]line{{cogs, "0", "0"}}, false))
	notBalanced("no lines", raw(nil, false))
	notBalanced("balanced, then unbalanced by a third line in the same transaction",
		raw([]line{{cogs, "100", "0"}, {cash, "0", "100"}, {cogs, "0.0001", "0"}}, false))
	notBalanced("unbalanced, checked immediately", raw([]line{{cogs, "100", "0"}, {cash, "0", "90"}}, true))

	// Control: a balanced journal passes the same trigger (the lines are unbalanced between the two
	// inserts, which the deferral allows).
	if err := raw([]line{{cogs, "100", "0"}, {cash, "0", "100"}}, true); !errors.Is(err, errRolledBack) {
		t.Errorf("balanced raw journal: err = %v, want it to pass the trigger", err)
	}

	if j, l := ledgerCounts(t, f); j != j0 || l != l0 {
		t.Errorf("refused journals left rows: journals %d → %d, lines %d → %d", j0, j, l0, l)
	}
	f.AssertInvariants()
}
