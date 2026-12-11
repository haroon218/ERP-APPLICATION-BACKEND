package acct_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func date(y int, m time.Month, dd int) time.Time { return time.Date(y, m, dd, 0, 0, 0, 0, time.UTC) }

// fiscalYear inserts a core.fiscal_years row and returns its id.
func fiscalYear(t *testing.T, f *testkit.Fixture, name string, start, end time.Time) uuid.UUID {
	t.Helper()
	id := ids.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO core.fiscal_years (id, tenant_id, company_id, name, start_date, end_date) VALUES ($1, $2, $3, $4, $5, $6)`,
			id, f.TenantID, f.CompanyID, name, start, end)
		return err
	})
	return id
}

// postOn posts a two-line journal by role on a date.
func postOn(f *testkit.Fixture, on time.Time, drRole, crRole, amount string) error {
	return tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: on, SourceType: "test.year", SourceID: ids.New(),
			Lines: []acct.Line{acct.Dr(drRole, d(amount)), acct.Cr(crRole, d(amount))}})
		return err
	})
}

// balanceAsOf is an account's debit − credit up to a date.
func balanceAsOf(t *testing.T, f *testkit.Fixture, code string, asOf time.Time) string {
	t.Helper()
	var s string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT coalesce(sum(l.debit - l.credit), 0)::numeric(20,4)::text FROM acct.journal_lines l JOIN acct.accounts a ON a.id = l.account_id
			WHERE a.company_id = $1 AND a.code = $2 AND l.doc_date <= $3`, f.CompanyID, code, asOf).Scan(&s)
	})
	return s
}

// TestYearCloseAndReopen: closing FY 2025 moves its profit to Retained Earnings with a closing
// journal; the P&L of the year still shows the profit, the balance sheet balances, the year refuses
// postings, closing again is a no-op, and reopening reverses the closing journal.
func TestYearCloseAndReopen(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	fy := fiscalYear(t, f, "FY 2025", date(2025, 1, 1), date(2025, 12, 31))
	// FY 2026 too, so the balance sheets below use calendar years throughout.
	fiscalYear(t, f, "FY 2026", date(2026, 1, 1), date(2026, 12, 31))
	end := date(2025, 12, 31)

	// FY 2025: sales 1,000, rent 300 → profit 700.
	if err := postOn(f, date(2025, 3, 10), acct.RoleCash, acct.RoleSales, "1000"); err != nil {
		t.Fatal(err)
	}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: date(2025, 6, 1), SourceType: "test.year", SourceID: ids.New(),
			Lines: []acct.Line{{AccountCode: "6200", Debit: d("300")}, acct.Cr(acct.RoleCash, d("300"))}})
		return err
	})

	// A year that has not ended cannot be closed.
	fiscalYear(t, f, "FY 2099", date(2099, 1, 1), date(2099, 12, 31))
	_, _, err := s.CloseYear(f.Ctx, acct.CloseYearInput{CompanyID: f.CompanyID, Date: acct.DateOf(date(2099, 5, 1))})
	wantCode(t, err, "year_not_ended")

	closing, created, err := s.CloseYear(f.Ctx, acct.CloseYearInput{CompanyID: f.CompanyID, Date: acct.DateOf(date(2025, 6, 15)), Memo: "FY 2025 close"})
	if err != nil {
		t.Fatal(err)
	}
	if !created || closing.Status != "closed" || closing.ClosingJournalID == nil || closing.FiscalYearID == nil || *closing.FiscalYearID != fy {
		t.Fatalf("closing: created %v, %+v", created, closing)
	}
	eq(t, "net profit closed", closing.NetProfit, "700")
	if !closing.StartDate.Equal(date(2025, 1, 1)) || !closing.EndDate.Equal(end) {
		t.Fatalf("closing dates: %s – %s", closing.StartDate.Format("2006-01-02"), closing.EndDate.Format("2006-01-02"))
	}

	// After the close: income and expense are zero at year end, Retained Earnings holds the profit.
	for code, want := range map[string]string{"4100": "0.0000", "6200": "0.0000", "3300": "-700.0000"} {
		if got := balanceAsOf(t, f, code, end); got != want {
			t.Fatalf("account %s at year end: %s, want %s", code, got, want)
		}
	}
	// The closing journal is kind closing, dated the last day, and balanced.
	j := must(s.GetJournal(f.Ctx, f.CompanyID, *closing.ClosingJournalID))
	if j.Kind != "closing" || !j.Date.Equal(end) || j.SourceType != acct.SourceYearClose {
		t.Fatalf("closing journal: %+v", j)
	}
	// The P&L of the year still shows the profit (the closing journal is not income or expense).
	pl := must(s.ProfitLoss(f.Ctx, f.CompanyID, date(2025, 1, 1), end))
	eq(t, "P&L 2025 after close", pl.NetProfit, "700")
	eq(t, "P&L 2025 revenue after close", pl.Revenue, "1000")
	// The balance sheet balances, the profit now sits in equity as Retained Earnings.
	bs := must(s.BalanceSheet(f.Ctx, f.CompanyID, end))
	if !bs.Balanced {
		t.Fatalf("balance sheet at year end does not balance: %s", bs.Difference)
	}
	eq(t, "profit for the year after close", bs.ProfitForYear, "0")
	bs2026 := must(s.BalanceSheet(f.Ctx, f.CompanyID, date(2026, 6, 30)))
	if !bs2026.Balanced {
		t.Fatalf("balance sheet 2026 does not balance: %s", bs2026.Difference)
	}
	eq(t, "unclosed prior profit after close", bs2026.UnclosedPriorProfit, "0")
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var st string
		if err := tx.QueryRow(ctx, `SELECT status FROM core.fiscal_years WHERE id = $1`, fy).Scan(&st); err != nil {
			return err
		}
		if st != "closed" {
			t.Fatalf("fiscal year status: %s", st)
		}
		return nil
	})

	// Idempotent: closing again returns the same closing.
	again, created, err := s.CloseYear(f.Ctx, acct.CloseYearInput{CompanyID: f.CompanyID, FiscalYearID: &fy})
	if err != nil || created || again.ID != closing.ID || !again.AlreadyClosed {
		t.Fatalf("close again: created %v, %v, %+v", created, err, again)
	}

	// The closed year takes no postings, by any path; the next year does.
	wantCode(t, postOn(f, date(2025, 7, 1), acct.RoleCash, acct.RoleSales, "50"), "year_closed")
	_, err = s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: date(2025, 12, 31), Kind: "manual",
		Lines: []acct.ManualLine{{AccountCode: "6200", Debit: d("5")}, {AccountCode: "1100", Credit: d("5")}}})
	wantCode(t, err, "year_closed")
	if err := postOn(f, date(2026, 1, 1), acct.RoleCash, acct.RoleSales, "50"); err != nil {
		t.Fatalf("first day of the next year: %v", err)
	}

	// An earlier year cannot be closed once a later one is.
	fiscalYear(t, f, "FY 2024", date(2024, 1, 1), date(2024, 12, 31))
	_, _, err = s.CloseYear(f.Ctx, acct.CloseYearInput{CompanyID: f.CompanyID, Date: acct.DateOf(date(2024, 3, 1))})
	wantCode(t, err, "later_year_closed")

	// Reopen: needs a reason, reverses the closing journal, the year takes postings again.
	_, err = s.ReopenYear(f.Ctx, acct.ReopenYearInput{CompanyID: f.CompanyID, ID: closing.ID})
	wantCode(t, err, "reason_required")
	reopened := must(s.ReopenYear(f.Ctx, acct.ReopenYearInput{CompanyID: f.CompanyID, ID: closing.ID, Reason: "audit adjustment"}))
	if reopened.Status != "reopened" || reopened.ReopenJournalID == nil || reopened.ReopenReason != "audit adjustment" {
		t.Fatalf("reopened: %+v", reopened)
	}
	rev := must(s.GetJournal(f.Ctx, f.CompanyID, *reopened.ReopenJournalID))
	if rev.Kind != "reversal" || rev.Reverses == nil || *rev.Reverses != *closing.ClosingJournalID || !rev.Date.Equal(end) {
		t.Fatalf("reopen journal: %+v", rev)
	}
	for code, want := range map[string]string{"4100": "-1000.0000", "6200": "300.0000", "3300": "0.0000"} {
		if got := balanceAsOf(t, f, code, end); got != want {
			t.Fatalf("account %s after reopen: %s, want %s", code, got, want)
		}
	}
	_, err = s.ReopenYear(f.Ctx, acct.ReopenYearInput{CompanyID: f.CompanyID, ID: closing.ID, Reason: "again"})
	wantCode(t, err, "not_closed")
	pl = must(s.ProfitLoss(f.Ctx, f.CompanyID, date(2025, 1, 1), end))
	eq(t, "P&L 2025 after reopen", pl.NetProfit, "700")

	// An adjustment in the reopened year, then close again: a new closing with the new profit.
	if err := postOn(f, date(2025, 12, 20), acct.RoleCash, acct.RoleSales, "100"); err != nil {
		t.Fatalf("posting in the reopened year: %v", err)
	}
	second, created, err := s.CloseYear(f.Ctx, acct.CloseYearInput{CompanyID: f.CompanyID, FiscalYearID: &fy})
	if err != nil || !created || second.ID == closing.ID {
		t.Fatalf("second close: created %v, %v, %+v", created, err, second)
	}
	eq(t, "net profit second close", second.NetProfit, "800")
	if got := balanceAsOf(t, f, "3300", end); got != "-800.0000" {
		t.Fatalf("retained earnings after the second close: %s", got)
	}
	list := must(s.ListYearClosings(f.Ctx, f.CompanyID))
	if len(list) != 2 {
		t.Fatalf("closings: %d, want 2 (one reopened, one closed)", len(list))
	}
	tb := must(s.TrialBalance(f.Ctx, f.CompanyID, time.Time{}, end))
	if !tb.Balanced {
		t.Fatal("trial balance at year end does not balance")
	}
	f.AssertInvariants()

	// HTTP: closing a closed year is 200 with already_closed, reopening needs acct.year.close.
	c := client{t: t, h: s.Routes(), ctx: f.Ctx}
	out := c.ok("POST", "/year-closings", map[string]any{"fiscal_year_id": fy}, 200)
	if out["already_closed"] != true || out["id"] != second.ID.String() {
		t.Fatalf("close again over HTTP: %v", out)
	}
	if items := c.ok("GET", "/year-closings", nil, 200)["items"].([]any); len(items) != 2 {
		t.Fatalf("year closings over HTTP: %v", items)
	}
	rec, body := c.do("POST", "/year-closings", map[string]any{"date": "31-12-2025"})
	if rec.Code != 422 || body["code"] != "invalid_date" {
		t.Fatalf("bad date: %d %v", rec.Code, body)
	}
	viewer := client{t: t, h: c.h, ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{
		TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID, Permissions: map[string]bool{acct.PermJournalView: true},
	})}
	viewer.ok("GET", "/year-closings/"+second.ID.String(), nil, 200)
	if rec, body := viewer.do("POST", "/year-closings/"+second.ID.String()+"/reopen", map[string]any{"reason": "x"}); rec.Code != 403 {
		t.Fatalf("reopen without acct.year.close: %d %v", rec.Code, body)
	}
}
