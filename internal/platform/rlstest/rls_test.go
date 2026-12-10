// Package rlstest proves tenant isolation at the database level.
package rlstest

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/ids"
)

func TestMain(m *testing.M) { testdb.Main(m) }

func newTenant(t *testing.T, d *testdb.DB, slug string) tenancy.Identity {
	t.Helper()
	id := tenancy.Identity{TenantID: ids.New(), UserID: ids.New()}
	if _, err := d.Owner.Exec(context.Background(),
		`INSERT INTO platform.tenants (id, name, slug) VALUES ($1, $2, $2)`, id.TenantID, slug+"-"+id.TenantID.String()[:8]); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTenantIsolation(t *testing.T) {
	d := testdb.Get(t)
	ctx := context.Background()
	a, b := newTenant(t, d, "a"), newTenant(t, d, "b")
	ctxA, ctxB := tenancy.WithIdentity(ctx, a), tenancy.WithIdentity(ctx, b)

	companyA := ids.New()
	if err := tenancy.WithTx(ctxA, d.App, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO core.companies (id, tenant_id, code, name) VALUES ($1, $2, 'A', 'Company A')`, companyA, a.TenantID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// B cannot read A's row.
	if err := tenancy.WithTx(ctxB, d.App, func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.companies`).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("tenant B sees %d companies, want 0", n)
		}
		// B cannot update or delete A's row.
		tag, err := tx.Exec(ctx, `UPDATE core.companies SET name = 'hacked' WHERE id = $1`, companyA)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 0 {
			t.Errorf("tenant B updated tenant A's company")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// B cannot insert a row that claims to belong to A.
	err := tenancy.WithTx(ctxB, d.App, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO core.companies (id, tenant_id, code, name) VALUES ($1, $2, 'X', 'Spoof')`, ids.New(), a.TenantID)
		return err
	})
	if err == nil {
		t.Error("tenant B inserted a row for tenant A")
	}

	// Without a tenant setting, nothing is visible (fail closed).
	var n int
	if err := d.App.QueryRow(ctx, `SELECT count(*) FROM core.companies`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("no-tenant session sees %d companies, want 0", n)
	}

	// A still sees its own row, unchanged.
	if err := tenancy.WithTx(ctxA, d.App, func(ctx context.Context, tx pgx.Tx) error {
		var name string
		if err := tx.QueryRow(ctx, `SELECT name FROM core.companies WHERE id = $1`, companyA).Scan(&name); err != nil {
			return err
		}
		if name != "Company A" {
			t.Errorf("name = %q", name)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Every table that has a tenant_id column must have RLS enabled and forced, with a policy.
func TestEveryTenantTableHasRLS(t *testing.T) {
	d := testdb.Get(t)
	rows, err := d.Owner.Query(context.Background(), `
		SELECT n.nspname || '.' || c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped
		WHERE c.relkind IN ('r','p') AND NOT c.relispartition
		  AND n.nspname IN ('core','inventory','wms','purchase','sales','pos','mfg','acct','hr','payroll','audit')
		  AND (NOT c.relrowsecurity OR NOT c.relforcerowsecurity
		       OR NOT EXISTS (SELECT 1 FROM pg_policy p WHERE p.polrelid = c.oid))`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		t.Errorf("table %s has tenant_id but RLS is not enabled+forced with a policy", name)
	}
}

// The application role must not be able to UPDATE, DELETE or TRUNCATE any ledger table or any of
// its partitions, even after later migrations call core.grant_app() again.
func TestLedgersHaveNoUpdateOrDeleteGrant(t *testing.T) {
	d := testdb.Get(t)
	rows, err := d.Owner.Query(context.Background(), `
		SELECT p.relid::regclass::text, priv
		FROM unnest(ARRAY['inventory.stock_moves','acct.journals','acct.journal_lines','acct.party_ledger',
		                  'audit.audit_log','audit.login_history']::regclass[]) AS t(rel)
		CROSS JOIN LATERAL pg_partition_tree(t.rel) p
		CROSS JOIN unnest(ARRAY['UPDATE','DELETE','TRUNCATE']) AS priv
		WHERE has_table_privilege('erp_app', p.relid, priv)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var rel, priv string
		if err := rows.Scan(&rel, &priv); err != nil {
			t.Fatal(err)
		}
		t.Errorf("erp_app has %s on ledger table %s", priv, rel)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestAuditLogIsAppendOnly(t *testing.T) {
	d := testdb.Get(t)
	ctx := context.Background()
	a := newTenant(t, d, "audit")
	id := ids.New()
	if _, err := d.Owner.Exec(ctx, `INSERT INTO audit.audit_log (id, tenant_id, entity, action) VALUES ($1, $2, 'test', 'create')`, id, a.TenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE audit.audit_log SET action = 'x' WHERE id = $1`, id); err == nil {
		t.Error("audit_log row was updated")
	}
	if _, err := d.Owner.Exec(ctx, `DELETE FROM audit.audit_log WHERE id = $1`, id); err == nil {
		t.Error("audit_log row was deleted")
	}
}
