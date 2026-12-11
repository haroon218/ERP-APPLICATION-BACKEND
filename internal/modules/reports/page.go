package reports

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/apperr"
)

// Page is one page of a list report. NextCursor is empty on the last page. Totals (grand totals of
// the whole result, not of the page) are sent with the first page only.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	Totals     any    `json:"totals,omitempty"`
	// Drill holds the drill target of each row of a catalog report run, by position: Drill[i]
	// belongs to Items[i] and is null when that row leads nowhere (doc 13 §1.6). Absent when no
	// row has one.
	Drill []*Drill `json:"drill,omitempty"`
	// Checks are the reconciliation checks of a catalog report run (doc 13 §4), first page only. A
	// failed check has ok=false and is never left out: the viewer shows it as a red banner.
	Checks []Check `json:"checks,omitempty"`
}

// PageReq asks for one page: Cursor is the NextCursor of the previous page ("" for the first).
type PageReq struct {
	Cursor string
	Limit  int
}

const (
	defaultLimit = 100
	maxLimit     = 500
)

func (p PageReq) limit() int {
	switch {
	case p.Limit <= 0:
		return defaultLimit
	case p.Limit > 5000:
		return 5000
	}
	return p.Limit
}

func (p PageReq) first() bool { return p.Cursor == "" }

// decode reads the cursor into dst; it reports false for the first page.
func (p PageReq) decode(dst any) (bool, error) {
	if p.Cursor == "" {
		return false, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(p.Cursor)
	if err == nil {
		err = json.Unmarshal(b, dst)
	}
	if err != nil {
		return false, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
	}
	return true, nil
}

// paginate trims the extra row fetched to detect a next page and builds the cursor from the last row.
func paginate[T any](rows []T, limit int, key func(T) any) ([]T, string) {
	if rows == nil {
		rows = []T{}
	}
	if len(rows) <= limit {
		return rows, ""
	}
	rows = rows[:limit]
	return rows, httpx.EncodeCursor(key(rows[len(rows)-1]))
}

// scopeWarehouses returns the warehouses the caller may see, or nil for all (doc 15 §4).
func scopeWarehouses(ctx context.Context) []uuid.UUID {
	sc := auth.ScopeFrom(ctx)
	if sc.AllWarehouses {
		return nil
	}
	if sc.WarehouseIDs == nil {
		return []uuid.UUID{}
	}
	return sc.WarehouseIDs
}

// scopeBranches returns the branches the caller may see, or nil for all.
func scopeBranches(ctx context.Context) []uuid.UUID {
	sc := auth.ScopeFrom(ctx)
	if sc.AllBranches {
		return nil
	}
	if sc.BranchIDs == nil {
		return []uuid.UUID{}
	}
	return sc.BranchIDs
}
