package inventory

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Page is a keyset-paginated list. NextCursor is empty on the last page.
// It has the same JSON shape as httpx.Page.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

func encodeCursor(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string, v any) error {
	if s == "" {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		return apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
	}
	return nil
}

func clampLimit(n int) int {
	if n <= 0 {
		return 50
	}
	if n > 200 {
		return 200
	}
	return n
}

// mapDBError turns unique, foreign-key and check violations into application errors that name
// the record, instead of the generic problem the HTTP layer would give.
func mapDBError(err error, what string) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return apperr.Conflict("duplicate", "%s already exists", what)
		case "23503":
			return apperr.Conflict("in_use", "%s refers to a record that does not exist or is still in use", what)
		case "23514":
			return apperr.Validation("check_failed", "%s breaks a data rule (%s)", what, pg.ConstraintName)
		}
	}
	return err
}

func queryInt(r *http.Request, key string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(key))
	return n
}

func queryDec(r *http.Request, key string) (dec.Decimal, error) {
	s := r.URL.Query().Get(key)
	if s == "" {
		return dec.Zero, nil
	}
	d, err := parseDec(s)
	if err != nil {
		return dec.Zero, apperr.Validation("bad_number", "%s is not a number", key)
	}
	return d, nil
}
