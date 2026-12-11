package notify

import (
	"encoding/base64"
	"encoding/json"
	"net/http"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/apperr"
)

// Page is one page of a keyset list. NextCursor is empty on the last page.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// PageReq asks for one page: Cursor is the NextCursor of the previous page ("" for the first).
type PageReq struct {
	Cursor string
	Limit  int
}

const (
	defaultLimit = 50
	maxLimit     = 200
)

func (p PageReq) limit() int {
	switch {
	case p.Limit <= 0:
		return defaultLimit
	case p.Limit > maxLimit:
		return maxLimit
	}
	return p.Limit
}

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

func pageReq(r *http.Request) (PageReq, error) {
	limit, err := httpx.Limit(r, defaultLimit, maxLimit)
	return PageReq{Cursor: r.URL.Query().Get("cursor"), Limit: limit}, err
}
