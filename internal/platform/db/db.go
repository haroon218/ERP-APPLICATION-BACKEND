// Package db starts (in dev and tests) and connects to PostgreSQL, and runs migrations.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	shopspring "github.com/jackc/pgx-shopspring-decimal"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/pressly/goose/v3"

	migrations "github.com/erp/erp/db/migrations"
)

// Embedded is a running embedded PostgreSQL server (ADR-0001).
type Embedded struct {
	pg   *embeddedpostgres.EmbeddedPostgres
	Port uint32
}

// OwnerURL is the connection string of the owner (migration) role.
func (e *Embedded) OwnerURL() string {
	return fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", e.Port)
}

// AppURL is the connection string of the application role, which is subject to RLS.
func (e *Embedded) AppURL() string {
	return fmt.Sprintf("postgres://erp_app:erp_app@127.0.0.1:%d/postgres?sslmode=disable", e.Port)
}

// Stop shuts the server down.
func (e *Embedded) Stop() error { return e.pg.Stop() }

// StartEmbedded starts PostgreSQL 16 with its data under dir. Port 0 picks a free port.
func StartEmbedded(dir string, port uint32, quiet bool) (*Embedded, error) {
	if port == 0 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		port = uint32(l.Addr().(*net.TCPAddr).Port)
		_ = l.Close()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	cfg := embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V16).
		Port(port).
		Username("postgres").Password("postgres").Database("postgres").
		RuntimePath(filepath.Join(dir, "rt")).
		DataPath(filepath.Join(dir, "data")).
		StartTimeout(90 * time.Second)
	if quiet {
		cfg = cfg.Logger(nil)
	}
	pg := embeddedpostgres.NewDatabase(cfg)
	if err := pg.Start(); err != nil {
		return nil, fmt.Errorf("start embedded postgres: %w", err)
	}
	return &Embedded{pg: pg, Port: port}, nil
}

// Migrate applies all embedded goose migrations using the owner connection.
func Migrate(ownerURL string) error {
	sqlDB, err := sql.Open("pgx", ownerURL)
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	goose.SetBaseFS(migrations.FS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}
	// Modules own separate number ranges, so a lower-numbered migration can
	// arrive after a higher one has already been applied.
	return goose.Up(sqlDB, ".", goose.WithAllowMissing())
}

// Connect opens a pool with decimal support registered.
func Connect(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 20
	cfg.AfterConnect = func(_ context.Context, c *pgx.Conn) error {
		shopspring.Register(c.TypeMap())
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}
