// Package testdb starts one embedded PostgreSQL per test binary and migrates it.
// Tests isolate themselves by creating their own tenant: RLS keeps them apart.
package testdb

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/db"
)

// DB holds the pools tests use.
type DB struct {
	// App connects as erp_app: Row-Level Security applies.
	App *pgxpool.Pool
	// Owner connects as the owner role and bypasses RLS. Use only to verify or set up.
	Owner *pgxpool.Pool
}

var shared *DB

// Get returns the database started by Main.
func Get(t testing.TB) *DB {
	t.Helper()
	if shared == nil {
		t.Fatal("testdb: call testdb.Main from TestMain")
	}
	return shared
}

// Main starts the server, migrates, runs the tests and stops the server.
// Use it as: func TestMain(m *testing.M) { testdb.Main(m) }
func Main(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()
	var ownerURL, appURL string
	if u := os.Getenv("ERP_TEST_DB_OWNER_URL"); u != "" { // CI with a postgres service container
		ownerURL, appURL = u, os.Getenv("ERP_TEST_DB_APP_URL")
	} else {
		dir, err := os.MkdirTemp("", "erp-testdb-*")
		if err != nil {
			fmt.Fprintln(os.Stderr, "testdb:", err)
			return 1
		}
		defer os.RemoveAll(dir)
		emb, err := db.StartEmbedded(dir, 0, true)
		if err != nil {
			fmt.Fprintln(os.Stderr, "testdb:", err)
			return 1
		}
		defer emb.Stop()
		ownerURL, appURL = emb.OwnerURL(), emb.AppURL()
	}
	if err := db.Migrate(ownerURL); err != nil {
		fmt.Fprintln(os.Stderr, "testdb: migrate:", err)
		return 1
	}
	owner, err := db.Connect(ctx, ownerURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testdb: owner connect:", err)
		return 1
	}
	defer owner.Close()
	app, err := db.Connect(ctx, appURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "testdb: app connect:", err)
		return 1
	}
	defer app.Close()
	shared = &DB{App: app, Owner: owner}
	return m.Run()
}
