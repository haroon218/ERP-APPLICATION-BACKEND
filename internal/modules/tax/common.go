package tax

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Permissions of the tax API (the acct.tax resource of the permission catalog).
const (
	PermView   = "acct.tax.view"
	PermCreate = "acct.tax.create"
	PermEdit   = "acct.tax.edit"
	PermDelete = "acct.tax.delete"
)

// Audited entities.
const (
	EntityCode       = "acct.tax_code"
	EntityGroup      = "acct.tax_group"
	EntitySettings   = "acct.tax_settings"
	EntityAssignment = "acct.tax_assignment"
)

// Service exposes the tax masters. Each method runs in its own transaction; the …Tx functions run
// inside the caller's.
type Service struct {
	Pool *pgxpool.Pool
}

// always is the start date of a rate that has always applied.
var always = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)

// scope returns the caller identity and the company a command runs in: the one given, or the
// caller's own.
func scope(ctx context.Context, companyID uuid.UUID) (tenancy.Identity, uuid.UUID, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return id, uuid.Nil, tenancy.ErrNoIdentity
	}
	if companyID == uuid.Nil {
		companyID = id.CompanyID
	}
	if companyID == uuid.Nil {
		return id, uuid.Nil, apperr.Validation("company_required", "a company is required")
	}
	return id, companyID, nil
}

func (s *Service) tx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return tenancy.WithTx(ctx, s.Pool, fn)
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func userID(ctx context.Context) *uuid.UUID {
	id, _ := tenancy.From(ctx)
	return nullUUID(id.UserID)
}

func record(ctx context.Context, tx pgx.Tx, entity string, entityID uuid.UUID, action string, before, after any) error {
	return audit.Write(ctx, tx, entity, entityID, action, before, after)
}

// Cursor is a keyset position in a list: Key is the code of code and group lists; Date is set in
// the register (newest first).
type Cursor struct {
	Key  string     `json:"k,omitempty"`
	Date *time.Time `json:"d,omitempty"`
	ID   uuid.UUID  `json:"id"`
}

// List is a page of a list. Next is nil on the last page.
type List[T any] struct {
	Items []T     `json:"items"`
	Next  *Cursor `json:"-"`
}

func limitOf(n int) int {
	switch {
	case n <= 0:
		return 50
	case n > 200:
		return 200
	}
	return n
}

// page trims a result fetched with limit+1 rows and sets the cursor of the next page.
func page[T any](items []T, limit int, cursor func(T) Cursor) List[T] {
	out := List[T]{Items: items}
	if out.Items == nil {
		out.Items = []T{}
	}
	if len(items) > limit {
		out.Items = items[:limit]
		c := cursor(items[limit-1])
		out.Next = &c
	}
	return out
}

func collect[T any](rows pgx.Rows, scan func(pgx.Rows) (T, error)) ([]T, error) {
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
