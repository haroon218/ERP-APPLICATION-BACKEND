package db_test

import (
	"context"
	"io/fs"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	migrations "github.com/erp/erp/db/migrations"
	"github.com/erp/erp/internal/platform/db"
	"github.com/erp/erp/internal/platform/testdb"
)

// ADR-0031: a hosted database's admin login (Neon's neondb_owner: no superuser, but CREATEROLE and
// BYPASSRLS) migrates as itself when the owner role does not exist; no ERP_DB_OWNER_ROLE=none needed.
// A login that cannot bypass Row-Level Security is refused before any migration runs.
func TestMigrateAsCapableHostedLogin(t *testing.T) {
	ctx := context.Background()
	d := testdb.Get(t)
	super := d.Owner.Config().ConnString()
	loginURL := func(user, pw, dbname string) string {
		u, err := url.Parse(super)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword(user, pw)
		u.Path = "/" + dbname
		return u.String()
	}
	setup := []string{
		`CREATE ROLE hosted_admin LOGIN CREATEROLE BYPASSRLS PASSWORD 'hosted-pass-1'`,
		`CREATE DATABASE hosted_db OWNER hosted_admin`,
		`CREATE ROLE plain_admin LOGIN CREATEROLE PASSWORD 'plain-pass-1'`,
		`CREATE DATABASE plain_db OWNER plain_admin`,
	}
	for _, s := range setup {
		if _, err := d.Owner.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, s := range []string{`DROP DATABASE IF EXISTS hosted_db WITH (FORCE)`, `DROP DATABASE IF EXISTS plain_db WITH (FORCE)`,
			`DROP ROLE IF EXISTS hosted_admin`, `DROP ROLE IF EXISTS plain_admin`} {
			_, _ = d.Owner.Exec(context.Background(), s)
		}
	})

	// "erp_owner_absent" does not exist, as erp_owner does not on a fresh hosted database.
	if err := db.MigrateAs(loginURL("hosted_admin", "hosted-pass-1", "hosted_db"), "erp_owner_absent"); err != nil {
		t.Fatalf("capable login: %v", err)
	}
	c, err := pgx.Connect(ctx, loginURL("hosted_admin", "hosted-pass-1", "hosted_db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	var owner string
	var applied int
	if err := c.QueryRow(ctx, `SELECT tableowner FROM pg_tables WHERE schemaname = 'core' AND tablename = 'companies'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if err := c.QueryRow(ctx, `SELECT count(*) FROM goose_db_version WHERE is_applied AND version_id > 0`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	files, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if owner != "hosted_admin" || applied != len(files) {
		t.Fatalf("core.companies owned by %q, %d of %d migrations applied", owner, applied, len(files))
	}

	err = db.MigrateAs(loginURL("plain_admin", "plain-pass-1", "plain_db"), "erp_owner_absent")
	if err == nil || !strings.Contains(err.Error(), "superuser or a member of role") {
		t.Fatalf("login without BYPASSRLS: %v", err)
	}
}
