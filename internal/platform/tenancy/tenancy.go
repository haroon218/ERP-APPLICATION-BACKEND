// Package tenancy carries the caller identity and runs tenant-scoped transactions.
// Every query against a tenant table must run inside WithTx so that Row-Level Security applies.
package tenancy

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Identity is who is calling and in which tenant and company.
type Identity struct {
	TenantID  uuid.UUID
	CompanyID uuid.UUID
	UserID    uuid.UUID
	// Permissions is nil for trusted in-process callers (workers, tests): everything is allowed.
	Permissions map[string]bool
}

// Can reports whether the identity holds a permission.
func (i Identity) Can(perm string) bool {
	if i.Permissions == nil {
		return true
	}
	return i.Permissions[perm] || i.Permissions["*"]
}

type ctxKey struct{}

// WithIdentity returns a context carrying the identity.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// From returns the identity in ctx.
func From(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(ctxKey{}).(Identity)
	return id, ok
}

// ErrNoIdentity is returned when a tenant transaction is requested without an identity.
var ErrNoIdentity = errors.New("tenancy: no identity in context")

type txKey struct{}

// WithTx runs fn in one transaction with app.tenant_id, app.user_id and app.company_id set
// locally, so pooled connections cannot leak a tenant. A nested call reuses the outer transaction.
func WithTx(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if tx, ok := ctx.Value(txKey{}).(pgx.Tx); ok {
		return fn(ctx, tx)
	}
	id, ok := From(ctx)
	if !ok || id.TenantID == uuid.Nil {
		return ErrNoIdentity
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`SELECT set_config('app.tenant_id', $1, true), set_config('app.user_id', $2, true), set_config('app.company_id', $3, true)`,
		id.TenantID.String(), nilToEmpty(id.UserID), nilToEmpty(id.CompanyID)); err != nil {
		return err
	}
	if err := fn(context.WithValue(ctx, txKey{}, tx), tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func nilToEmpty(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}
