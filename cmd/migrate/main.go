// Command migrate applies or reports database migrations.
//
//	migrate up       apply all pending migrations
//	migrate status   print the applied version and whether migrations are pending
//
// It uses ERP_DB_OWNER_URL (or Neon's DATABASE_URL_UNPOOLED / DATABASE_URL), or the embedded
// PostgreSQL when no database URL is set. A hosted database also gets its erp_app login (ADR-0031).
package main

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"

	migrations "github.com/erp/erp/db/migrations"
	"github.com/erp/erp/internal/platform/config"
	"github.com/erp/erp/internal/platform/db"
)

func main() {
	cmd := "up"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	if err := run(cmd); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run(cmd string) error {
	if cmd != "up" && cmd != "status" {
		return fmt.Errorf("unknown command %q (use: up, status)", cmd)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ownerURL := cfg.DBOwnerURL
	if cfg.Embedded() {
		emb, err := db.StartEmbedded(cfg.EmbeddedDir, cfg.EmbeddedPort, true)
		if err != nil {
			return err
		}
		defer emb.Stop()
		ownerURL = emb.OwnerURL()
	}
	if cmd == "up" {
		var err error
		if cfg.Embedded() {
			err = db.Migrate(ownerURL)
		} else {
			err = db.MigrateHosted(context.Background(), ownerURL, cfg.DBAppURL, slog.New(slog.NewTextHandler(os.Stderr, nil)))
		}
		if err != nil {
			return err
		}
	}
	return status(ownerURL)
}

// status prints each migration file and whether it is applied.
func status(ownerURL string) error {
	ctx := context.Background()
	pool, err := db.Connect(ctx, ownerURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	applied := map[int64]bool{}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.goose_db_version') IS NOT NULL`).Scan(&exists); err != nil {
		return err
	}
	if exists {
		rows, err := pool.Query(ctx, `
			SELECT version_id FROM (
			  SELECT DISTINCT ON (version_id) version_id, is_applied FROM goose_db_version ORDER BY version_id, id DESC
			) v WHERE is_applied`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var v int64
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return err
			}
			applied[v] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	pending := 0
	for _, n := range names {
		v, err := strconv.ParseInt(strings.SplitN(n, "_", 2)[0], 10, 64)
		if err != nil {
			continue
		}
		state := "applied"
		if !applied[v] {
			state = "pending"
			pending++
		}
		fmt.Printf("%-8s %s\n", state, n)
	}
	fmt.Printf("%d migration(s), %d pending\n", len(names), pending)
	return nil
}
