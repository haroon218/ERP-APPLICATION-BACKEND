package acct

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// errExplainDone rolls back the EXPLAIN transaction (the P1 insert really runs).
var errExplainDone = fmt.Errorf("explain done")

// TestExplainReports seeds two tenants with a ledger of realistic shape and records the plans of
// the report queries (docs/19-performance-and-query-optimization.md §8). It runs only with
// ERP_EXPLAIN=1; ERP_EXPLAIN_OUT names a file for the plans (default: test log only).
//
//	ERP_EXPLAIN=1 go test -run TestExplainReports -v ./internal/modules/acct/
func TestExplainReports(t *testing.T) {
	if os.Getenv("ERP_EXPLAIN") != "1" {
		t.Skip("set ERP_EXPLAIN=1 to record report query plans")
	}
	db := testdb.Get(t)
	bg := context.Background()
	const journalsA, journalsB, customers = 200000, 100000, 3000
	tenantA, companyA := seedLedger(t, bg, db.Owner, journalsA, customers)
	seedLedger(t, bg, db.Owner, journalsB, customers/2) // noise in another tenant: RLS must keep it out
	for _, tbl := range []string{"acct.journals", "acct.journal_lines", "acct.gl_period_balances", "acct.party_ledger", "acct.open_items", "core.parties", "acct.accounts"} {
		if _, err := db.Owner.Exec(bg, "ANALYZE "+tbl); err != nil {
			t.Fatal(err)
		}
	}

	ctx := tenancy.WithIdentity(bg, tenancy.Identity{TenantID: tenantA, CompanyID: companyA})
	var report strings.Builder
	fmt.Fprintf(&report, "Dataset: tenant A %d journals / %d lines over 2026-01-01..2027-12-31, %d customers; tenant B %d journals.\n",
		journalsA, journalsA*2, customers, journalsB)
	err := tenancy.WithTx(ctx, db.App, func(ctx context.Context, tx pgx.Tx) error {
		var salesID, arID, cashID, party uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM acct.accounts WHERE company_id = $1 AND code = '4100'`, companyA).Scan(&salesID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT id FROM acct.accounts WHERE company_id = $1 AND code = '1300'`, companyA).Scan(&arID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT id FROM acct.accounts WHERE company_id = $1 AND code = '1100'`, companyA).Scan(&cashID); err != nil {
			return err
		}
		// The busiest customer (vendors have more rows each, but Q14/Q16 read the AR side).
		if err := tx.QueryRow(ctx, `SELECT party_id FROM acct.party_ledger WHERE company_id = $1 AND side = 'ar' GROUP BY party_id ORDER BY count(*) DESC LIMIT 1`, companyA).Scan(&party); err != nil {
			return err
		}
		d := func(s string) time.Time { t, _ := time.Parse(dateLayout, s); return t }
		from, to := d("2027-01-10"), d("2027-06-15")
		fs, fe := rangeBounds(from, to)
		bsFS, bsFE := rangeBounds(beginning, d("2027-06-30"))
		cases := []struct {
			id, name, sql string
			args          []any
		}{
			{"Q11", "Trial balance / P&L period sums, 10 Jan – 15 Jun 2027 (summary months + partial edges)", fmt.Sprintf(rangeTotalsSQL, ""),
				[]any{companyA, fs, fe, from, to}},
			{"Q13", "Balance sheet sums, beginning – 30 Jun 2027", fmt.Sprintf(rangeTotalsSQL, ""),
				[]any{companyA, bsFS, bsFE, beginning, d("2027-06-30")}},
			{"Q12", "General ledger page (Sales, 200 rows, Jan–Jun 2027)", glPageSQL,
				[]any{companyA, salesID, d("2027-01-01"), d("2027-06-30"), d("2026-12-31"), uuid.Max, 200}},
			{"Q12b", "General ledger opening for one account", fmt.Sprintf(rangeTotalsSQL, "AND account_id = ANY($6)"),
				[]any{companyA, d("0001-01-01"), d("2027-01-01"), beginning, d("2026-12-31"), []uuid.UUID{cashID}}},
			{"Q14", "Customer khata page (100 rows)", ledgerPageSQL,
				[]any{companyA, party, []string{SideAR, SideLoan}, beginning, farFuture, beginning, int64(1 << 62), 100}},
			{"Q14b", "Customer khata opening at a cursor", ledgerOpeningSQL,
				[]any{companyA, party, []string{SideAR, SideLoan}, d("2027-06-30"), int64(1 << 62)}},
			{"Q15", "AR aging page (100 parties)", agingPageSQL,
				[]any{companyA, SideAR, d("2027-12-31"), dec.S("99999999999999999999"), uuid.Max, 100}},
			{"Q15b", "AR aging totals", agingTotalsSQL, []any{companyA, SideAR, d("2027-12-31")}},
			{"Q16", "Open bills of one customer (Receive Payment)", openItemsPageSQL,
				[]any{companyA, party, []string{SideAR}, beginning, uuid.Nil, 200}},
			{"Q29", "Journal list page (50, newest first)", journalListSQL,
				[]any{companyA, beginning, farFuture, "", "", farFuture, uuid.Max, 50}},
			{"Q29b", "Journal list filtered by source", journalListSQL,
				[]any{companyA, beginning, farFuture, "acct.payment", "", farFuture, uuid.Max, 50}},
		}
		for _, c := range cases {
			// Warm the cache, then record.
			if _, err := tx.Exec(ctx, "EXPLAIN (ANALYZE) "+c.sql, c.args...); err != nil {
				return fmt.Errorf("%s: %w", c.id, err)
			}
			rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, SUMMARY ON) "+c.sql, c.args...)
			if err != nil {
				return fmt.Errorf("%s: %w", c.id, err)
			}
			fmt.Fprintf(&report, "\n=== %s — %s\n", c.id, c.name)
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					rows.Close()
					return err
				}
				report.WriteString(line + "\n")
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}

		// P1: Post's bulk line insert for a 5,000-line (payroll-shaped) journal, with per-trigger
		// times, then the deferred balance check that runs at commit. Rolled back afterwards.
		jid, jdate := ids.New(), d("2027-06-15")
		if _, err := tx.Exec(ctx, `INSERT INTO acct.journals (id, tenant_id, company_id, doc_no, doc_date, kind, source_type, source_id)
			VALUES ($1, $2, $3, 'JV-PERF', $4, 'auto', 'payroll.run', $5)`, jid, tenantA, companyA, jdate, ids.New()); err != nil {
			return err
		}
		const n = 5000
		lineIDs, accs, drs, crs := make([]uuid.UUID, n), make([]uuid.UUID, n), make([]string, n), make([]string, n)
		parties, items, memos := make([]*uuid.UUID, n), make([]*uuid.UUID, n), make([]*string, n)
		for i := range n {
			lineIDs[i] = ids.New()
			if i%2 == 0 {
				accs[i], drs[i], crs[i] = cashID, "100", "0"
			} else {
				accs[i], drs[i], crs[i] = salesID, "0", "100"
			}
		}
		rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, SUMMARY ON) "+insertLinesSQL,
			tenantA, companyA, jid, jdate, lineIDs, accs, drs, crs, parties, items, memos)
		if err != nil {
			return fmt.Errorf("P1: %w", err)
		}
		fmt.Fprintf(&report, "\n=== P1 — Post: 5,000 journal lines in one INSERT … SELECT FROM unnest\n")
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				rows.Close()
				return err
			}
			report.WriteString(line + "\n")
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		start := time.Now()
		if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
			return fmt.Errorf("P1 balance check: %w", err)
		}
		fmt.Fprintf(&report, "Deferred balance check (journals_balanced) for the 5,000-line journal: %s\n", time.Since(start))
		return errExplainDone
	})
	if err != nil && err != errExplainDone {
		t.Fatal(err)
	}
	t.Log(report.String())
	if out := os.Getenv("ERP_EXPLAIN_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(report.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// seedLedger creates a tenant and company and writes n two-line journals spread over 2026–2027,
// with party ledger rows and open items for the credit sales and purchases, and the monthly
// summary. Triggers are off for the bulk load (owner role, session_replication_role = replica).
func seedLedger(t *testing.T, ctx context.Context, owner interface {
	Begin(context.Context) (pgx.Tx, error)
}, n, customers int) (uuid.UUID, uuid.UUID) {
	t.Helper()
	tenant, company := ids.New(), ids.New()
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	exec(`SET LOCAL session_replication_role = replica`)
	exec(`INSERT INTO platform.tenants (id, name, slug) VALUES ($1, 'Perf', $2)`, tenant, "perf-"+tenant.String())
	exec(`INSERT INTO core.companies (id, tenant_id, code, name) VALUES ($1, $2, 'PERF', 'Perf Co')`, company, tenant)
	if err := SeedCompany(ctx, tx, tenant, company); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO core.parties (id, tenant_id, company_id, code, name, is_customer, is_vendor, phone)
	      SELECT gen_random_uuid(), $1, $2, 'P' || g, 'Party ' || g, g % 10 <> 0, g % 10 = 0, '0300' || g
	      FROM generate_series(1, $3::int) g`, tenant, company, customers)
	exec(`CREATE TEMP TABLE seed_j ON COMMIT DROP AS
	      WITH c AS (SELECT array_agg(id ORDER BY id) a FROM core.parties WHERE company_id = $2 AND is_customer),
	           v AS (SELECT array_agg(id ORDER BY id) a FROM core.parties WHERE company_id = $2 AND is_vendor)
	      SELECT gen_random_uuid() AS id, g, date '2026-01-01' + (g % 730)::int AS doc_date, ((g % 500) + 1) * 10.0 AS amount,
	             CASE g % 5 WHEN 0 THEN 'sale_credit' WHEN 1 THEN 'sale_cash' WHEN 2 THEN 'cogs' WHEN 3 THEN 'purchase' ELSE 'receipt' END AS kind,
	             c.a[1 + ((g * 7919) % cardinality(c.a))::int] AS customer,
	             v.a[1 + ((g * 104729) % cardinality(v.a))::int] AS vendor
	      FROM generate_series(1, $1::bigint) g, c, v`, n, company)
	exec(`INSERT INTO acct.journals (id, tenant_id, company_id, doc_no, doc_date, kind, source_type, source_id, memo)
	      SELECT id, $1, $2, 'JV-' || g, doc_date, 'auto',
	             CASE kind WHEN 'receipt' THEN 'acct.payment' WHEN 'purchase' THEN 'purchase.vendor_bill' ELSE 'sales.invoice' END,
	             gen_random_uuid(), kind
	      FROM seed_j`, tenant, company)
	exec(`WITH acc AS (SELECT code, id FROM acct.accounts WHERE company_id = $2)
	      INSERT INTO acct.journal_lines (id, tenant_id, company_id, journal_id, doc_date, line_no, account_id, debit, credit, party_id)
	      SELECT gen_random_uuid(), $1, $2, j.id, j.doc_date, l.line_no, (SELECT id FROM acc WHERE code = l.code), l.debit, l.credit, l.party
	      FROM seed_j j
	      CROSS JOIN LATERAL (VALUES
	        (1, CASE j.kind WHEN 'sale_credit' THEN '1300' WHEN 'sale_cash' THEN '1100' WHEN 'cogs' THEN '5100' WHEN 'purchase' THEN '1400' ELSE '1100' END,
	            j.amount, 0::numeric, CASE WHEN j.kind = 'sale_credit' THEN j.customer END),
	        (2, CASE j.kind WHEN 'sale_credit' THEN '4100' WHEN 'sale_cash' THEN '4100' WHEN 'cogs' THEN '1400' WHEN 'purchase' THEN '2100' ELSE '1300' END,
	            0::numeric, j.amount, CASE WHEN j.kind = 'purchase' THEN j.vendor WHEN j.kind = 'receipt' THEN j.customer END)
	      ) AS l(line_no, code, debit, credit, party)`, tenant, company)
	exec(`INSERT INTO acct.gl_period_balances (tenant_id, company_id, account_id, period_start, debit, credit)
	      SELECT $1::uuid, $2::uuid, account_id, date_trunc('month', doc_date)::date, sum(debit), sum(credit)
	      FROM acct.journal_lines WHERE tenant_id = $1::uuid AND company_id = $2::uuid
	      GROUP BY account_id, date_trunc('month', doc_date)`, tenant, company)
	exec(`INSERT INTO acct.party_ledger (id, tenant_id, company_id, party_id, side, doc_date, due_date, source_type, source_id, doc_no, description, debit, credit, journal_id)
	      SELECT gen_random_uuid(), $1, $2, CASE WHEN kind = 'purchase' THEN vendor ELSE customer END,
	             CASE WHEN kind = 'purchase' THEN 'ap' ELSE 'ar' END, doc_date, doc_date + 30,
	             CASE kind WHEN 'receipt' THEN 'acct.payment' WHEN 'purchase' THEN 'purchase.vendor_bill' ELSE 'sales.invoice' END,
	             id, 'JV-' || g, kind,
	             CASE WHEN kind = 'sale_credit' THEN amount ELSE 0 END,
	             CASE WHEN kind IN ('receipt', 'purchase') THEN amount ELSE 0 END, id
	      FROM seed_j WHERE kind IN ('sale_credit', 'receipt', 'purchase')`, tenant, company)
	// Two thirds of the bills are settled (open_amount 0), the rest still open.
	exec(`INSERT INTO acct.open_items (id, tenant_id, company_id, party_id, side, source_type, source_id, doc_no, doc_date, due_date, amount, open_amount)
	      SELECT gen_random_uuid(), $1, $2, CASE WHEN kind = 'purchase' THEN vendor ELSE customer END,
	             CASE WHEN kind = 'purchase' THEN 'ap' ELSE 'ar' END,
	             CASE WHEN kind = 'purchase' THEN 'purchase.vendor_bill' ELSE 'sales.invoice' END,
	             id, 'JV-' || g, doc_date, doc_date + 30, amount, CASE WHEN g % 3 = 0 THEN amount ELSE 0 END
	      FROM seed_j WHERE kind IN ('sale_credit', 'purchase')`, tenant, company)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return tenant, company
}
