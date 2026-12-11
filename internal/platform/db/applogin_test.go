package db_test

import (
	"context"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/db"
	"github.com/erp/erp/internal/platform/testdb"
)

func TestMain(m *testing.M) { testdb.Main(m) }

// ADR-0031: the app login's password follows ERP_DB_URL, so the development password that migration
// 0001 gives erp_app never stays on a hosted database.
func TestEnsureAppLoginSetsThePasswordOfTheURL(t *testing.T) {
	ctx := context.Background()
	d := testdb.Get(t)
	ownerURL := d.Owner.Config().ConnString()
	const role = "erp_login_test"
	if _, err := d.Owner.Exec(ctx, `CREATE ROLE `+role+` LOGIN PASSWORD 'old-password-1'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Owner.Exec(context.Background(), `DROP ROLE IF EXISTS `+role) })

	withLogin := func(pw string) string {
		u, err := url.Parse(ownerURL)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword(role, pw)
		return u.String()
	}
	connects := func(u string) bool {
		c, err := pgx.Connect(ctx, u)
		if err != nil {
			return false
		}
		_ = c.Close(ctx)
		return true
	}
	if !connects(withLogin("old-password-1")) || connects(withLogin("new-password-1")) {
		t.Fatal("setup: only the old password should sign in")
	}

	if err := db.EnsureAppLogin(ctx, ownerURL, withLogin("new-password-1"), ""); err != nil {
		t.Fatal(err)
	}
	if !connects(withLogin("new-password-1")) || connects(withLogin("old-password-1")) {
		t.Fatal("after EnsureAppLogin only the new password should sign in")
	}
	// A login that works is left alone.
	if err := db.EnsureAppLogin(ctx, ownerURL, withLogin("new-password-1"), ""); err != nil {
		t.Fatal(err)
	}
	// The owner's own login and URLs without a password are not touched.
	if err := db.EnsureAppLogin(ctx, ownerURL, ownerURL, ""); err != nil {
		t.Fatal(err)
	}
}
