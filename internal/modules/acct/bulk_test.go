package acct_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// glPeriod reads one account's period balance for the month of day.
func glPeriod(t *testing.T, f *testkit.Fixture, code string, on time.Time) (dr, cr dec.Decimal) {
	t.Helper()
	dr, cr = dec.Zero, dec.Zero
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT coalesce(sum(b.debit), 0), coalesce(sum(b.credit), 0)
			FROM acct.gl_period_balances b JOIN acct.accounts a ON a.id = b.account_id
			WHERE b.company_id = $1 AND a.code = $2 AND b.period_start = date_trunc('month', $3::date)::date`,
			f.CompanyID, code, on).Scan(&dr, &cr)
	})
	return dr, cr
}

// TestPostLargeJournal posts a payroll-shaped journal of 5,000 lines (2,500 employees, a salary
// expense by role and a salary payable by code each) and checks speed, order and totals.
func TestPostLargeJournal(t *testing.T) {
	f := testkit.StandardCompany(t)
	const employees = 2500
	on := day(25)
	beforeExpDr, _ := glPeriod(t, f, "6100", on)
	_, beforePayCr := glPeriod(t, f, "2210", on)

	lines := make([]acct.Line, 0, 2*employees)
	total := dec.Zero
	amount := func(i int) dec.Decimal { return d(fmt.Sprintf("%d.%02d", 30000+i, i%100)) }
	for i := 0; i < employees; i++ {
		a := amount(i)
		total = total.Add(a)
		memo := fmt.Sprintf("emp %04d", i)
		lines = append(lines,
			acct.Dr(acct.RoleSalaryExpense, a).WithMemo(memo),
			acct.Line{AccountCode: "2210", Credit: a, Memo: memo})
	}

	var journalID uuid.UUID
	var postTook time.Duration
	start := time.Now()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		p := time.Now()
		journalID, err = acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: on, SourceType: "payroll.run", SourceID: ids.New(), Lines: lines})
		postTook = time.Since(p)
		return err
	}) // includes the commit, where the deferred balance check sums all 5,000 lines
	elapsed := time.Since(start)
	t.Logf("5,000-line journal: Post %s, Post + commit %s", postTook, elapsed)
	if elapsed > 5*time.Second {
		t.Fatalf("posting 5,000 lines took %s, want under 5s", elapsed)
	}

	// Totals, count and line order.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var n, distinct, minNo, maxNo int
		var dr, cr dec.Decimal
		if err := tx.QueryRow(ctx, `
			SELECT count(*), count(DISTINCT line_no), min(line_no), max(line_no), sum(debit), sum(credit)
			FROM acct.journal_lines WHERE journal_id = $1`, journalID).Scan(&n, &distinct, &minNo, &maxNo, &dr, &cr); err != nil {
			return err
		}
		if n != 2*employees || distinct != n || minNo != 1 || maxNo != n {
			t.Fatalf("lines: count %d, distinct line_no %d, range %d..%d", n, distinct, minNo, maxNo)
		}
		eq(t, "journal debit", dr, total.String())
		eq(t, "journal credit", cr, total.String())
		check := func(no int, code, memo string, dr, cr dec.Decimal) {
			var gotCode, gotMemo string
			var gotDr, gotCr dec.Decimal
			if err := tx.QueryRow(ctx, `
				SELECT a.code, l.memo, l.debit, l.credit FROM acct.journal_lines l JOIN acct.accounts a ON a.id = l.account_id
				WHERE l.journal_id = $1 AND l.line_no = $2`, journalID, no).Scan(&gotCode, &gotMemo, &gotDr, &gotCr); err != nil {
				t.Fatalf("line %d: %v", no, err)
			}
			if gotCode != code || gotMemo != memo {
				t.Fatalf("line %d: account %s memo %q, want %s %q", no, gotCode, gotMemo, code, memo)
			}
			eq(t, fmt.Sprintf("line %d debit", no), gotDr, dr.String())
			eq(t, fmt.Sprintf("line %d credit", no), gotCr, cr.String())
		}
		check(1, "6100", "emp 0000", amount(0), dec.Zero)
		check(2, "2210", "emp 0000", dec.Zero, amount(0))
		check(2*employees-1, "6100", "emp 2499", amount(employees-1), dec.Zero)
		check(2*employees, "2210", "emp 2499", dec.Zero, amount(employees-1))
		return nil
	})

	// The period balances took the whole journal, and a second posting adds to them.
	expDr, _ := glPeriod(t, f, "6100", on)
	_, payCr := glPeriod(t, f, "2210", on)
	eq(t, "salary expense period debit", expDr.Sub(beforeExpDr), total.String())
	eq(t, "salary payable period credit", payCr.Sub(beforePayCr), total.String())
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: on, SourceType: "payroll.run", SourceID: ids.New(),
			Lines: []acct.Line{acct.Dr(acct.RoleSalaryExpense, d("10")), acct.Cr(acct.RoleSalaryPayable, d("10"))}})
		return err
	})
	expDr2, _ := glPeriod(t, f, "6100", on)
	eq(t, "salary expense after a second journal", expDr2.Sub(expDr), "10")

	// An unknown account anywhere fails the whole journal before anything is written.
	err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: on, SourceType: "payroll.run", SourceID: ids.New(),
			Lines: []acct.Line{acct.Dr(acct.RoleSalaryExpense, d("5")), {AccountCode: "9999", Credit: d("5")}}})
		return err
	})
	wantCode(t, err, "account_not_found")
	f.AssertInvariants()
}

// TestBulkSubledger writes 2,000 invoices for one customer with the bulk sub-ledger writers, then
// settles them all with one receipt (one bulk open-item update and one bulk allocation insert).
func TestBulkSubledger(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	cust := f.Customer("Bulk Customer", d("100000000"), 30)
	const n = 2000

	total := dec.Zero
	var itemIDs []uuid.UUID
	start := time.Now()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		lines := make([]acct.Line, 0, n+1)
		entries := make([]acct.PartyEntry, 0, n+1)
		items := make([]acct.OpenItem, 0, n)
		srcs := make([]uuid.UUID, n)
		for i := 0; i < n; i++ {
			a := d(fmt.Sprintf("%d", 100+i))
			total = total.Add(a)
			lines = append(lines, acct.Dr(acct.RoleAR, a).WithParty(cust))
			srcs[i] = ids.New()
		}
		lines = append(lines, acct.Cr(acct.RoleSales, total))
		j, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: day(3), SourceType: "sales.invoice", SourceID: ids.New(), Lines: lines})
		if err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			a := d(fmt.Sprintf("%d", 100+i))
			due := day(3 + i%40)
			docNo := fmt.Sprintf("INV-%04d", i)
			entries = append(entries, acct.PartyEntry{CompanyID: f.CompanyID, PartyID: cust, Side: acct.SideAR, Date: day(3), DueDate: &due,
				SourceType: "sales.invoice", SourceID: srcs[i], DocNo: docNo, Description: "bulk", Debit: a, JournalID: j})
			items = append(items, acct.OpenItem{CompanyID: f.CompanyID, PartyID: cust, Side: acct.SideAR, SourceType: "sales.invoice",
				SourceID: srcs[i], DocNo: docNo, Date: day(3), DueDate: due, Amount: a, InstallmentNo: 1 + i%3})
		}
		// A zero row is skipped, as AddPartyEntry skips it.
		entries = append(entries, acct.PartyEntry{CompanyID: f.CompanyID, PartyID: cust, Side: acct.SideAR, Date: day(3), SourceType: "sales.invoice",
			SourceID: ids.New(), DocNo: "ZERO", JournalID: j})
		if err := acct.AddPartyEntries(ctx, tx, entries); err != nil {
			return err
		}
		itemIDs, err = acct.AddOpenItems(ctx, tx, items)
		return err
	})
	t.Logf("2,001-line journal + 2,000 ledger rows + 2,000 open items in %s", time.Since(start))
	if len(itemIDs) != n {
		t.Fatalf("got %d open item ids, want %d", len(itemIDs), n)
	}
	f.AssertInvariants()

	// Ledger rows keep the given order (seq), and the zero row was skipped.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var rows int
		var first, last string
		if err := tx.QueryRow(ctx, `
			SELECT count(*), (array_agg(doc_no ORDER BY seq))[1], (array_agg(doc_no ORDER BY seq DESC))[1]
			FROM acct.party_ledger WHERE party_id = $1`, cust).Scan(&rows, &first, &last); err != nil {
			return err
		}
		if rows != n || first != "INV-0000" || last != fmt.Sprintf("INV-%04d", n-1) {
			t.Fatalf("party ledger: %d rows, first %s, last %s", rows, first, last)
		}
		var inst int
		if err := tx.QueryRow(ctx, `SELECT installment_no FROM acct.open_items WHERE id = $1`, itemIDs[2]).Scan(&inst); err != nil {
			return err
		}
		if inst != 3 {
			t.Fatalf("installment_no %d, want 3", inst)
		}
		return nil
	})

	start = time.Now()
	rcv := must(s.Receive(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: cust, DocDate: acct.DateOf(day(20)), Method: "bank",
		Amount: total, AutoAllocate: "oldest_first"}))
	t.Logf("receipt settling 2,000 open items in %s", time.Since(start))
	eq(t, "allocated", rcv.Allocated, total.String())
	eq(t, "unallocated", rcv.Unallocated, "0")
	eq(t, "balance after", rcv.BalanceAfter, "0")
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var allocs, stillOpen int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM acct.payment_allocations WHERE payment_id = $1`, rcv.ID).Scan(&allocs); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM acct.open_items WHERE party_id = $1 AND open_amount <> 0`, cust).Scan(&stillOpen); err != nil {
			return err
		}
		if allocs != n || stillOpen != 0 {
			t.Fatalf("allocations %d (want %d), still open %d", allocs, n, stillOpen)
		}
		return nil
	})
	f.AssertInvariants()
}

// TestReduceOpenItemsAllOrNothing: duplicate ids are summed, and one bad amount changes nothing.
func TestReduceOpenItemsAllOrNothing(t *testing.T) {
	f := testkit.StandardCompany(t)
	cust := f.Customer("Reduce C", d("100000"), 30)
	rollback := errors.New("rollback")
	err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		mk := func(amount string) acct.OpenItem {
			return acct.OpenItem{CompanyID: f.CompanyID, PartyID: cust, Side: acct.SideAR, SourceType: "sales.invoice", SourceID: ids.New(),
				DocNo: "INV", Date: day(1), DueDate: day(30), Amount: d(amount)}
		}
		got := must(acct.AddOpenItems(ctx, tx, []acct.OpenItem{mk("100"), mk("50"), mk("-30")}))
		a, b, credit := got[0], got[1], got[2]
		open := func(id uuid.UUID) dec.Decimal {
			var v dec.Decimal
			if err := tx.QueryRow(ctx, `SELECT open_amount FROM acct.open_items WHERE id = $1`, id).Scan(&v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		// 60 + 60 on a is more than its 100: nothing moves, not even b.
		wantCode(t, acct.ReduceOpenItems(ctx, tx, []acct.Allocation{{OpenItemID: a, Amount: d("60")}, {OpenItemID: b, Amount: d("10")}, {OpenItemID: a, Amount: d("60")}}), "over_allocation")
		eq(t, "a untouched", open(a), "100")
		eq(t, "b untouched", open(b), "50")
		wantCode(t, acct.ReduceOpenItems(ctx, tx, []acct.Allocation{{OpenItemID: b, Amount: d("10")}, {OpenItemID: ids.New(), Amount: d("1")}}), "over_allocation")
		eq(t, "b untouched by an unknown id", open(b), "50")
		// Valid: duplicates summed; a credit is reduced by a negative amount.
		if err := acct.ReduceOpenItems(ctx, tx, []acct.Allocation{{OpenItemID: a, Amount: d("60")}, {OpenItemID: b, Amount: d("50")}, {OpenItemID: a, Amount: d("40")}, {OpenItemID: credit, Amount: d("-20")}}); err != nil {
			return err
		}
		eq(t, "a settled", open(a), "0")
		eq(t, "b settled", open(b), "0")
		eq(t, "credit partly used", open(credit), "-10")
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
