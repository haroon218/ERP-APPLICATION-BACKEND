package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// EnsureAppLogin makes the application login of appURL usable with the password appURL carries.
// Migration 0001 creates erp_app with the well-known development password "erp_app"; on a hosted
// database that answers on the internet that password must not stay (ADR-0031). So when appURL
// cannot sign in because of its password, the owner sets the role's password to the one in appURL.
// A login that already works is left alone, so this costs one connection on every start.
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
	var stmt string
	if err := conn.QueryRow(ctx, `SELECT format('ALTER ROLE %I PASSWORD %L', $1::text, $2::text)`,
		app.User, app.Password).Scan(&stmt); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, stmt)
	if err != nil && role != "" {
		if _, serr := conn.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize()); serr == nil {
			_, err = conn.Exec(ctx, stmt)
		}
	}
	if err != nil {
		return fmt.Errorf("db: set the password of %s (run ALTER ROLE %s PASSWORD '...' as an admin): %w",
			app.User, pgx.Identifier{app.User}.Sanitize(), err)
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
