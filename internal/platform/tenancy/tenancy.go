// Package tenancy carries the caller identity and runs tenant-scoped transactions.
// Every query against a tenant table must run inside WithTx so that Row-Level Security applies.
package tenancy

import (
	"context"
	"errors"
	"time"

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
	// "*" (the owner) allows every permission that has no entry; a false entry denies a permission
	// even to "*" (a module the platform switched off for the company, or a platform-only permission).
	Permissions map[string]bool
	// Granted is what the caller's roles grant before the company's module switches take anything
	// away. Handing out a role is checked against it (CanGrant): roles are tenant-wide, so an owner
	// working in a company without POS can still give a user the cashier role for another company.
	// Nil means the same as Permissions.
	Granted map[string]bool
	// Operator marks the platform super admin working inside the account ("Manage account",
	// ADR-0032). It may change what the built-in roles grant; nobody else can.
	Operator bool
}

// Can reports whether the identity holds a permission.
func (i Identity) Can(perm string) bool {
	if i.Permissions == nil {
		return true
	}
	return Allows(i.Permissions, perm)
}

// CanGrant reports whether the identity may hand out a permission (in a role, a role assignment or
// an API key): it holds the permission through its roles, whatever the active company switched off.
func (i Identity) CanGrant(perm string) bool {
	if i.Granted == nil {
		return i.Can(perm)
	}
	return Allows(i.Granted, perm)
}

// Allows reports whether a permission set allows perm: an explicit entry decides (false denies even
// to the owner wildcard), otherwise "*" allows everything.
func Allows(perms map[string]bool, perm string) bool {
	if v, ok := perms[perm]; ok {
		return v
	}
	return perms["*"]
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
func WithTx(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx) error) (err error) {
	if tx, ok := ctx.Value(txKey{}).(pgx.Tx); ok {
		return fn(ctx, tx)
	}
	id, ok := From(ctx)
	if !ok || id.TenantID == uuid.Nil {
		return ErrNoIdentity
	}
	if obs, ok := ctx.Value(observerKey{}).(PostingObserver); ok {
		mark := &postingMark{}
		ctx = context.WithValue(ctx, markKey{}, mark)
		start := time.Now()
		defer func() {
			if mark.docType != "" {
				obs.ObservePosting(mark.docType, time.Since(start), err)
			}
		}()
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

// ---- posting metrics (ADR-0018 hand-written metrics) ----

// PostingObserver receives the duration of each transaction that posted a document: from BEGIN to
// COMMIT (or the failure), labelled with the type of the first document it posted.
type PostingObserver interface {
	ObservePosting(docType string, d time.Duration, err error)
}

type observerKey struct{}

type markKey struct{}

type postingMark struct{ docType string }

// WithPostingObserver returns a context whose transactions report their posting time to obs. The
// HTTP server and the job scheduler set it when metrics are on.
func WithPostingObserver(ctx context.Context, obs PostingObserver) context.Context {
	if obs == nil {
		return ctx
	}
	return context.WithValue(ctx, observerKey{}, obs)
}

// MarkPosting records that the current transaction posts a document of docType (the shared posting
// paths call it: the stock ledger and the general ledger). The first mark of a transaction wins.
func MarkPosting(ctx context.Context, docType string) {
	if m, ok := ctx.Value(markKey{}).(*postingMark); ok && m.docType == "" && docType != "" {
		m.docType = docType
	}
}
