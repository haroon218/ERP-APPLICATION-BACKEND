package sales_test

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	migrations "github.com/erp/erp/db/migrations"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func ownerText(t *testing.T, f *testkit.Fixture, q string, args ...any) string {
	t.Helper()
	var s string
	if err := f.Owner.QueryRow(context.Background(), q, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return s
}

// TestInvoicePartitions: rows land in their month's partition, the key registry follows the
// invoice, doc_no stays unique per company, and invoices can be neither deleted nor moved in time.
func TestInvoicePartitions(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f)
	jan := sell(t, f, s, sales.SaleInput{Date: day(2027, 1, 20), Payments: cash("0"), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	feb := sell(t, f, s, sales.SaleInput{Date: day(2027, 2, 3), Payments: cash("0"), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("2")}}})

	if p := ownerText(t, f, `SELECT tableoid::regclass::text FROM sales.invoices WHERE id = $1`, jan.ID); p != "sales.invoices_y2027m01" {
		t.Errorf("january invoice in %s", p)
	}
	if p := ownerText(t, f, `SELECT tableoid::regclass::text FROM sales.invoices WHERE id = $1`, feb.ID); p != "sales.invoices_y2027m02" {
		t.Errorf("february invoice in %s", p)
	}
	if p := ownerText(t, f, `SELECT tableoid::regclass::text FROM sales.invoice_lines WHERE id = $1`, feb.Lines[0].ID); p != "sales.invoice_lines_y2027m02" {
		t.Errorf("february line in %s", p)
	}
	if k := ownerText(t, f, `SELECT doc_no || ' ' || doc_date FROM sales.invoice_keys WHERE id = $1`, feb.ID); k != feb.DocNo+" 2027-02-03" {
		t.Errorf("key %s", k)
	}
	if pk := ownerText(t, f, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'sales.invoices'::regclass AND contype = 'p'`); pk != "PRIMARY KEY (id, doc_date)" {
		t.Errorf("invoices pk %s", pk)
	}

	fails := func(what, q string, args ...any) {
		t.Helper()
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SAVEPOINT sp`); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, q, args...); err == nil {
				t.Errorf("%s: no error", what)
			}
			_, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp`)
			return err
		})
	}
	fails("duplicate doc_no", `INSERT INTO sales.invoice_keys (id, tenant_id, company_id, doc_date, doc_no) VALUES ($1, $2, $3, '2027-03-01', $4)`,
		uuid.New(), f.TenantID, f.CompanyID, jan.DocNo)
	fails("delete an invoice", `DELETE FROM sales.invoices WHERE id = $1`, jan.ID)
	fails("delete a line", `DELETE FROM sales.invoice_lines WHERE id = $1`, jan.Lines[0].ID)
	fails("move an invoice to another date", `UPDATE sales.invoices SET doc_date = '2027-02-01' WHERE id = $1`, jan.ID)
	fails("line date differs from its invoice", `UPDATE sales.invoice_lines SET doc_date = '2027-02-01' WHERE id = $1`, jan.Lines[0].ID)

	// A changed number follows into the registry.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE sales.invoices SET doc_no = doc_no || '-R' WHERE id = $1 AND doc_date = '2027-01-20'`, jan.ID)
		return err
	})
	if k := ownerText(t, f, `SELECT doc_no FROM sales.invoice_keys WHERE id = $1`, jan.ID); k != jan.DocNo+"-R" {
		t.Errorf("registry doc_no %s", k)
	}
	got := must(s.GetInvoice(f.Ctx, feb.ID))
	eq(t, "get by id", got.Total, "200")
	f.AssertInvariants()
}

// recorder keeps the SELECT statements a service call runs, with their arguments, so the test can
// EXPLAIN exactly those statements.
type recorder struct {
	mu sync.Mutex
	q  []recorded
}

type recorded struct {
	sql  string
	args []any
}

func (r *recorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	s := strings.TrimSpace(d.SQL)
	if strings.HasPrefix(s, "SELECT") && !strings.Contains(s, "set_config") {
		r.mu.Lock()
		r.q = append(r.q, recorded{d.SQL, d.Args})
		r.mu.Unlock()
	}
	return ctx
}

func (r *recorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *recorder) take() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := r.q
	r.q = nil
	return q
}

// TestPartitionPruning runs the invoice list and the profit reports for January 2027 and checks
// with EXPLAIN that only the January partitions are read: at plan time with the parameter values
// (custom plan), and at executor start-up with a generic plan ("Subplans Removed").
// ERP_EXPLAIN_OUT names a file to write the plans to (they are quoted in ADR-0010).
func TestPartitionPruning(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	c := f.Customer("Pat", d("100000"), 30)
	s := svc(f)
	for _, dt := range []time.Time{day(2027, 1, 2), day(2027, 1, 10), day(2027, 1, 20), day(2027, 2, 5), day(2027, 3, 1)} {
		sell(t, f, s, sales.SaleInput{CustomerID: c, Date: dt, Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	}

	rec := &recorder{}
	cfg := f.Pool.Config()
	cfg.ConnConfig.Tracer = rec
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	traced := &sales.Service{Pool: pool}
	from, to := day(2027, 1, 1), day(2027, 1, 31)

	type run struct {
		name string
		call func() error
	}
	runs := []run{
		{"invoice list, January", func() error {
			rows, _, err := traced.ListInvoices(f.Ctx, sales.InvoiceFilter{CompanyID: f.CompanyID, From: from, To: to})
			if err == nil && len(rows) != 3 {
				err = fmt.Errorf("%d rows, want 3", len(rows))
			}
			return err
		}},
		{"invoice list, next page after 2027-01-10", func() error {
			rows, _, err := traced.ListInvoices(f.Ctx, sales.InvoiceFilter{CompanyID: f.CompanyID, From: from, To: to,
				After: &sales.InvoiceCursor{Date: day(2027, 1, 10), ID: uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")}})
			if err == nil && len(rows) != 2 {
				err = fmt.Errorf("%d rows, want 2", len(rows))
			}
			return err
		}},
		{"profit by product, January", func() error {
			rows, err := traced.ProfitByProduct(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID, From: from, To: to})
			if err == nil && (len(rows) != 1 || !rows[0].Qty.Equal(d("3"))) {
				err = fmt.Errorf("rows %+v", rows)
			}
			return err
		}},
		{"profit by invoice, January", func() error {
			rows, err := traced.ProfitByInvoice(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID, From: from, To: to})
			if err == nil && len(rows) != 3 {
				err = fmt.Errorf("%d rows", len(rows))
			}
			return err
		}},
	}
	var report strings.Builder
	others := []string{"y2026m12", "y2027m02", "y2027m03", "_default"}
	for _, r := range runs {
		if err := r.call(); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		qs := rec.take()
		var q *recorded
		for i := range qs {
			if strings.Contains(qs[i].sql, "sales.invoices") {
				q = &qs[i]
			}
		}
		if q == nil {
			t.Fatalf("%s: no invoice query recorded", r.name)
		}
		// The statement is prepared as the application prepares it and explained with its values:
		// a custom plan prunes while planning, a generic plan when the executor starts.
		args := make([]string, len(q.args))
		for i, a := range q.args {
			args[i] = literal(a)
		}
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			var lines []string
			f.Tx(func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SET LOCAL plan_cache_mode = `+mode); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `PREPARE sales_pruning_q AS `+q.sql); err != nil {
					return err
				}
				rows, err := tx.Query(ctx, "EXPLAIN (COSTS OFF) EXECUTE sales_pruning_q("+strings.Join(args, ", ")+")")
				if err != nil {
					return err
				}
				for rows.Next() {
					var l string
					if err := rows.Scan(&l); err != nil {
						rows.Close()
						return err
					}
					lines = append(lines, l)
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `DEALLOCATE sales_pruning_q`)
				return err
			})
			plan := strings.Join(lines, "\n")
			fmt.Fprintf(&report, "### %s (%s)\n\n```\n%s\n```\n\n", r.name, mode, plan)
			if !strings.Contains(plan, "invoices_y2027m01") {
				t.Errorf("%s (%s): the January invoice partition is not in the plan:\n%s", r.name, mode, plan)
			}
			for _, o := range others {
				if strings.Contains(plan, "invoices"+o) || strings.Contains(plan, "invoice_lines"+o) {
					t.Errorf("%s (%s): partition %s is read:\n%s", r.name, mode, o, plan)
				}
			}
			if mode == "force_generic_plan" && !strings.Contains(plan, "Subplans Removed") {
				t.Errorf("%s: the generic plan does not prune at start-up:\n%s", r.name, plan)
			}
		}
	}
	if out := os.Getenv("ERP_EXPLAIN_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(report.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Log("\n" + report.String())
}

// literal renders a recorded query argument as an SQL literal for EXECUTE.
func literal(v any) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	switch x := v.(type) {
	case nil:
		return "NULL"
	case *time.Time:
		if x == nil {
			return "NULL"
		}
		return quote(x.Format("2006-01-02"))
	case time.Time:
		return quote(x.Format("2006-01-02"))
	case *uuid.UUID:
		if x == nil {
			return "NULL"
		}
		return quote(x.String())
	case uuid.UUID:
		return quote(x.String())
	case *string:
		if x == nil {
			return "NULL"
		}
		return quote(*x)
	case string:
		return quote(x)
	default:
		return fmt.Sprint(x)
	}
}

// migrationSections returns the Up and Down SQL of one migration file.
func migrationSections(t *testing.T, name string) (up, down string) {
	t.Helper()
	b, err := migrations.FS.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, "-- +goose Down")
	if i < 0 {
		t.Fatalf("%s has no Down section", name)
	}
	return s[:i], s[i:]
}

// runScript runs a migration section in one transaction, as goose does.
func runScript(t *testing.T, f *testkit.Fixture, sql string) {
	t.Helper()
	ctx := context.Background()
	tx, err := f.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Conn().PgConn().Exec(ctx, sql).ReadAll(); err != nil {
		t.Fatalf("migration: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestMigration0070MovesExistingRows takes a database that holds invoices back to the plain tables
// (Down) and partitions it again (Up), checking every row, the registry, the references (POS ones
// included) and that the data still works afterwards.
func TestMigration0070MovesExistingRows(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f)
	tea := f.Item(inventory.ItemInput{Name: "Tea", SalePrice: d("10")})
	f.Stock(tea.ID, uuid.Nil, d("50"), dec.Zero, d("250"))
	c := f.Customer("Mo", d("100000"), 30)
	ali := uuid.New()
	must(s.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{SalespersonID: ali, Rate: d("4")}))
	jan := sell(t, f, s, sales.SaleInput{CustomerID: c, SalespersonID: ali, Date: day(2027, 1, 5), Lines: []sales.SaleLine{
		{ItemID: w.ID, Qty: d("4")}, {ItemID: tea.ID, Qty: d("10")}}})
	feb := sell(t, f, s, sales.SaleInput{CustomerID: c, SalespersonID: ali, Date: day(2027, 2, 7), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("3")}}})
	must(s.CreateReturn(f.Ctx, sales.ReturnInput{InvoiceID: jan.ID, Date: day(2027, 2, 8), Lines: []sales.ReturnLine{{InvoiceLineID: jan.Lines[0].ID, Qty: d("1")}}}))
	f.AssertInvariants()

	snapshot := func() string {
		return ownerText(t, f, `
			SELECT concat_ws(' | ',
				(SELECT count(*) || ' invoices ' || sum(total) || ' total ' || sum(credit_amount) || ' credit' FROM sales.invoices WHERE company_id = $1),
				(SELECT count(*) || ' lines ' || sum(line_total) || ' ' || sum(returned_qty) || ' returned' FROM sales.invoice_lines WHERE company_id = $1),
				(SELECT string_agg(id::text || doc_no || doc_date, ',' ORDER BY id) FROM sales.invoices WHERE company_id = $1),
				(SELECT count(*) || ' return lines' FROM sales.sales_return_lines WHERE company_id = $1),
				(SELECT count(*) || ' commissions ' || sum(amount) FROM sales.commissions WHERE company_id = $1))`, f.CompanyID)
	}
	refs := func() string {
		return ownerText(t, f, `
			SELECT string_agg(conrelid::regclass::text || '.' || conname, ',' ORDER BY conrelid::regclass::text, conname)
			FROM pg_constraint WHERE contype = 'f' AND conparentid = 0
			  AND confrelid IN (SELECT oid FROM pg_class WHERE relnamespace = 'sales'::regnamespace AND relname IN ('invoices','invoice_lines','invoice_keys'))
			  AND conrelid::regclass::text NOT IN ('sales.invoices','sales.invoice_lines')`)
	}
	target := func(con string) string {
		return ownerText(t, f, `SELECT confrelid::regclass::text FROM pg_constraint WHERE conname = $1 AND conparentid = 0 AND contype = 'f'`, con)
	}
	before, beforeRefs := snapshot(), refs()
	for _, want := range []string{"pos.receipts.receipts_invoice_id_fkey", "pos.voids.voids_invoice_id_fkey", "pos.shift_returns.shift_returns_invoice_id_fkey",
		"pos.sync_items.sync_items_invoice_id_fkey", "sales.sales_return_lines.sales_return_lines_invoice_line_id_fkey", "sales.commissions.commissions_invoice_line_id_fkey"} {
		if !strings.Contains(beforeRefs, want) {
			t.Errorf("reference %s missing: %s", want, beforeRefs)
		}
	}
	up, down := migrationSections(t, "0070_sales_invoice_partitioning.sql")

	runScript(t, f, down)
	if k := ownerText(t, f, `SELECT relkind::text FROM pg_class WHERE oid = 'sales.invoices'::regclass`); k != "r" {
		t.Errorf("after down: relkind %s", k)
	}
	if got := snapshot(); got != before {
		t.Errorf("after down:\n got %s\nwant %s", got, before)
	}
	if got := refs(); got != beforeRefs {
		t.Errorf("after down, references:\n got %s\nwant %s", got, beforeRefs)
	}
	if tg := target("receipts_invoice_id_fkey"); tg != "sales.invoices" {
		t.Errorf("after down: pos receipts reference %s", tg)
	}
	if n := count(t, f, `SELECT count(*) FROM pg_attribute WHERE attrelid = 'sales.sales_return_lines'::regclass AND attname = 'invoice_doc_date' AND NOT attisdropped`); n != 0 {
		t.Error("after down: sales_return_lines.invoice_doc_date is still there")
	}
	if n := count(t, f, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'sales' AND indexname = 'invoices_client_uuid_uq'`); n != 1 {
		t.Error("after down: unique client_uuid index missing")
	}

	runScript(t, f, up)
	if k := ownerText(t, f, `SELECT relkind::text FROM pg_class WHERE oid = 'sales.invoices'::regclass`); k != "p" {
		t.Errorf("after up: relkind %s", k)
	}
	if got := snapshot(); got != before {
		t.Errorf("after up:\n got %s\nwant %s", got, before)
	}
	if got := refs(); got != beforeRefs {
		t.Errorf("after up, references:\n got %s\nwant %s", got, beforeRefs)
	}
	for con, want := range map[string]string{
		"receipts_invoice_id_fkey": "sales.invoice_keys", "voids_invoice_id_fkey": "sales.invoice_keys",
		"shift_returns_invoice_id_fkey": "sales.invoice_keys", "sync_items_invoice_id_fkey": "sales.invoice_keys",
		"invoice_payments_invoice_id_fkey": "sales.invoice_keys", "sales_return_lines_invoice_line_id_fkey": "sales.invoice_lines",
		"commissions_invoice_line_id_fkey": "sales.invoice_lines",
	} {
		if tg := target(con); tg != want {
			t.Errorf("after up: %s references %s, want %s", con, tg, want)
		}
	}
	if p := ownerText(t, f, `SELECT tableoid::regclass::text FROM sales.invoices WHERE id = $1`, feb.ID); p != "sales.invoices_y2027m02" {
		t.Errorf("after up: february invoice in %s", p)
	}
	if k := ownerText(t, f, `SELECT count(*)::text FROM sales.invoice_keys WHERE id IN ($1, $2)`, jan.ID, feb.ID); k != "2" {
		t.Errorf("after up: %s keys", k)
	}
	f.AssertInvariants()

	// The moved data still works: a return against the old February invoice, a new sale, a cancel.
	r := must(s.CreateReturn(f.Ctx, sales.ReturnInput{InvoiceID: feb.ID, Date: day(2027, 2, 9), Lines: []sales.ReturnLine{{InvoiceLineID: feb.Lines[0].ID, Qty: d("3")}}}))
	eq(t, "return total", r.Total, "300")
	n := sell(t, f, s, sales.SaleInput{CustomerID: c, SalespersonID: ali, Date: day(2027, 2, 10), Lines: []sales.SaleLine{{ItemID: tea.ID, Qty: d("1")}}})
	if err := s.CancelInvoice(f.Ctx, sales.CancelInput{InvoiceID: n.ID, Date: day(2027, 2, 10)}); err != nil {
		t.Fatal(err)
	}
	// Commission: 4 % of 400 + 100 (jan) − 4 % of 100 (return) + 4 % of 300 (feb) − 4 % of 300 (return).
	eq(t, "commission", f.AccountBalance("6120"), "16")
	f.AssertInvariants()
	// Sorted output of the partition list, for the record.
	parts := strings.Split(ownerText(t, f, `SELECT string_agg(c.relname, ',') FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid WHERE i.inhparent = 'sales.invoices'::regclass`), ",")
	sort.Strings(parts)
	if len(parts) < 37 || parts[0] != "invoices_default" {
		t.Errorf("partitions: %v", parts)
	}
}
