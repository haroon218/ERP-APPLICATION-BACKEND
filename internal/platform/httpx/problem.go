// Package httpx is the HTTP edge: RFC 7807 errors, JSON helpers, middleware, idempotency and pagination.
package httpx

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Problem is an RFC 7807 problem document with our extensions (code, fields, request_id).
type Problem struct {
	Type      string            `json:"type"`
	Title     string            `json:"title"`
	Status    int               `json:"status"`
	Detail    string            `json:"detail,omitempty"`
	Code      string            `json:"code"`
	Instance  string            `json:"instance,omitempty"`
	RequestID string            `json:"request_id,omitempty"`
	Fields    map[string]string `json:"fields,omitempty"`
}

const problemBase = "https://erp.local/problems/"

// ProblemFor maps an error to a problem document. Unknown errors become a 500 without internal detail.
func ProblemFor(err error) Problem {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return Problem{Type: problemBase + ae.Code, Title: ae.Title, Status: ae.Status, Detail: ae.Detail, Code: ae.Code, Fields: ae.Fields}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Problem{Type: problemBase + "not_found", Title: "Not found", Status: http.StatusNotFound, Code: "not_found", Detail: "The record was not found."}
	}
	if errors.Is(err, tenancy.ErrNoIdentity) {
		return Problem{Type: problemBase + "unauthorized", Title: "Sign in required", Status: http.StatusUnauthorized, Code: "unauthorized"}
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return Problem{Type: problemBase + "body_too_large", Title: "Request too large", Status: http.StatusRequestEntityTooLarge, Code: "body_too_large"}
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505": // unique_violation
			return Problem{Type: problemBase + "duplicate", Title: "Conflict", Status: http.StatusConflict, Code: "duplicate",
				Detail: "A record with the same unique value already exists.", Fields: constraintField(pe)}
		case "23503": // foreign_key_violation
			return Problem{Type: problemBase + "reference", Title: "Conflict", Status: http.StatusConflict, Code: "reference",
				Detail: "The record refers to something that does not exist, or is still referenced by other records.", Fields: constraintField(pe)}
		case "23001": // restrict_violation (append-only ledgers)
			return Problem{Type: problemBase + "immutable", Title: "Conflict", Status: http.StatusConflict, Code: "immutable",
				Detail: "Posted ledger rows cannot be changed. Post a reversal instead."}
		case "23514", "23502", "22001", "22003", "22P02": // check, not-null, too long, out of range, bad text
			return Problem{Type: problemBase + "invalid_value", Title: "Validation failed", Status: http.StatusUnprocessableEntity, Code: "invalid_value",
				Detail: "A value is not allowed by a data rule.", Fields: constraintField(pe)}
		case "40001", "40P01": // serialization failure, deadlock
			return Problem{Type: problemBase + "retry", Title: "Conflict", Status: http.StatusConflict, Code: "retry",
				Detail: "The request collided with another change. Please try again."}
		case "42501": // insufficient_privilege (includes RLS WITH CHECK failures)
			return Problem{Type: problemBase + "forbidden", Title: "Not allowed", Status: http.StatusForbidden, Code: "forbidden"}
		}
	}
	return Problem{Type: problemBase + "internal", Title: "Something went wrong", Status: http.StatusInternalServerError, Code: "internal",
		Detail: "The server could not complete the request. Try again; if it keeps failing, contact support with the request id."}
}

func constraintField(pe *pgconn.PgError) map[string]string {
	if pe.ConstraintName == "" {
		return nil
	}
	return map[string]string{"constraint": pe.ConstraintName}
}

// Error writes err as application/problem+json. 5xx errors are logged with their cause.
func Error(w http.ResponseWriter, r *http.Request, err error) {
	p := ProblemFor(err)
	p.Instance = r.URL.Path
	p.RequestID = RequestID(r.Context())
	if p.Status >= 500 {
		slog.ErrorContext(r.Context(), "request failed", "error", err, "request_id", p.RequestID, "path", r.URL.Path)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}
