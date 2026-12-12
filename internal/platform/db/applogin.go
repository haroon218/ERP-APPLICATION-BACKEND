package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// EnsureAppLogin makes the application login of appURL usable with the password appURL carries.
// Migration 0001 creates erp_app with the well-known development password "erp_app"; on a hosted
// database that answers on the internet that password must not stay (ADR-0031), and Neon refuses to
// create a role with it at all ("insecure password"). So when appURL cannot sign in, the owner
// creates the role with the URL's password (call this before the migrations: 0001 then skips the
// creation) or sets the existing role's password to it. A login that already works is left alone,
// so this costs one connection on every start.
//
// The owner URL logs in as a superuser or as a role with CREATEROLE that created erp_app (a hosted
// database's admin login with ERP_DB_OWNER_ROLE=none). With an owner role, the change is tried as
// the login first and then after SET ROLE role.
func EnsureAppLogin(ctx context.Context, ownerURL, appURL, role string) error {
	app, err := pgx.ParseConfig(appURL)
	if err != nil {
		return fmt.Errorf("db: app url: %w", err)
	}
	owner, err := pgx.ParseConfig(ownerURL)
	if err != nil {
		return fmt.Errorf("db: owner url: %w", err)
	}
	if app.User == "" || app.Password == "" || app.User == owner.User {
		return nil
	}
	if conn, err := pgx.ConnectConfig(ctx, app); err == nil {
		return conn.Close(ctx)
	} else if !wrongPassword(err) {
		return fmt.Errorf("db: connect as %s: %w", app.User, err)
	}

	conn, err := pgx.ConnectConfig(ctx, owner)
	if err != nil {
		return fmt.Errorf("db: connect as owner: %w", err)
	}
	defer conn.Close(ctx)
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, app.User).Scan(&exists); err != nil {
		return err
	}
	// Like migration 0001, without its development password; 0001's grants follow.
	tmpl := `CREATE ROLE %I LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD %L`
	if exists {
		tmpl = `ALTER ROLE %I PASSWORD %L`
	}
	var stmt string
	if err := conn.QueryRow(ctx, `SELECT format($1::text, $2::text, $3::text)`, tmpl, app.User, app.Password).Scan(&stmt); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, stmt)
	if err != nil && role != "" {
		if _, serr := conn.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize()); serr == nil {
			_, err = conn.Exec(ctx, stmt)
		}
	}
	if err != nil {
		return fmt.Errorf("db: create or set the password of the login %s (as an admin: CREATE ROLE %s LOGIN PASSWORD '...', "+
			"or ALTER ROLE %s PASSWORD '...'): %w", app.User, pgx.Identifier{app.User}.Sanitize(), pgx.Identifier{app.User}.Sanitize(), err)
	}
	return nil
}

// wrongPassword reports a failed password check: SQLSTATE 28P01, or 28000 that some poolers send.
func wrongPassword(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (pe.Code == "28P01" || pe.Code == "28000")
}

// EnsureAppLoginEnv is EnsureAppLogin with the owner role named by ERP_DB_OWNER_ROLE.
func EnsureAppLoginEnv(ctx context.Context, ownerURL, appURL string) error {
	return EnsureAppLogin(ctx, ownerURL, appURL, ownerRoleFromEnv())
}

// MigrateHosted prepares a database that is not the embedded one (ADR-0031): it creates the app
// login of appURL with its password before the migrations (Neon refuses 0001's development password),
// runs the migrations, then makes sure the login works. When the first step cannot create the role
// (a DBA-managed owner role that does not exist yet), migration 0001 creates it and the last step
// sets its password; the first failure is only logged.
func MigrateHosted(ctx context.Context, ownerURL, appURL string, log *slog.Logger) error {
	if err := EnsureAppLoginEnv(ctx, ownerURL, appURL); err != nil && log != nil {
		log.Warn("app login not prepared before the migrations; trying again after them", "error", err.Error())
	}
	if err := Migrate(ownerURL); err != nil {
		return err
	}
	return EnsureAppLoginEnv(ctx, ownerURL, appURL)
}
