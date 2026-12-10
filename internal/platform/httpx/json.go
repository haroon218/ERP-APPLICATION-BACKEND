package httpx

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/erp/erp/internal/shared/apperr"
)

// MaxBodyBytes is the largest JSON request body accepted (1 MiB).
const MaxBodyBytes = 1 << 20

// JSON writes v with the given status.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// Decode reads one JSON object into dst. It rejects unknown fields, trailing data and bodies over
// MaxBodyBytes, and returns *apperr.Error values the caller can pass straight to Error.
func Decode(w http.ResponseWriter, r *http.Request, dst any) error {
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		return &apperr.Error{Status: http.StatusUnsupportedMediaType, Code: "unsupported_media_type", Title: "Unsupported media type",
			Detail: "Send the request body as application/json."}
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var mbe *http.MaxBytesError
		var ute *json.UnmarshalTypeError
		var se *json.SyntaxError
		switch {
		case errors.As(err, &mbe):
			return err
		case errors.Is(err, io.EOF):
			return apperr.Validation("invalid_json", "The request body is empty.")
		case errors.As(err, &ute):
			e := apperr.Validation("invalid_json", "Field %q has the wrong type.", ute.Field)
			e.Fields = map[string]string{ute.Field: "wrong type, expected " + ute.Type.String()}
			return e
		case errors.As(err, &se):
			return apperr.Validation("invalid_json", "The request body is not valid JSON (position %d).", se.Offset)
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			f := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
			e := apperr.Validation("unknown_field", "Field %q is not recognised.", f)
			e.Fields = map[string]string{f: "unknown field"}
			return e
		default:
			return apperr.Validation("invalid_json", "The request body is not valid JSON.")
		}
	}
	if dec.More() {
		return apperr.Validation("invalid_json", "The request body must contain a single JSON object.")
	}
	return nil
}

// PathUUID parses a UUID path parameter.
func PathUUID(r *http.Request, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, name))
	if err != nil {
		return uuid.Nil, apperr.NotFound("The record")
	}
	return id, nil
}

// QueryUUID parses an optional UUID query parameter.
func QueryUUID(r *http.Request, name string) (uuid.UUID, error) {
	s := r.URL.Query().Get(name)
	if s == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, apperr.Validation("invalid_query", "Query parameter %q must be a UUID.", name)
	}
	return id, nil
}

// Limit reads ?limit= with a default and a maximum.
func Limit(r *http.Request, def, max int) (int, error) {
	s := r.URL.Query().Get("limit")
	if s == "" {
		return def, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, apperr.Validation("invalid_query", "Query parameter \"limit\" must be a positive number.")
	}
	if n > max {
		n = max
	}
	return n, nil
}

// Page is the envelope of every list response. NextCursor is empty on the last page.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// EncodeCursor turns a keyset position into an opaque string.
func EncodeCursor(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("httpx: cursor: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reads ?cursor= into dst. It returns false when no cursor was sent.
func DecodeCursor(r *http.Request, dst any) (bool, error) {
	s := r.URL.Query().Get("cursor")
	if s == "" {
		return false, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, dst)
	}
	if err != nil {
		return false, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
	}
	return true, nil
}
