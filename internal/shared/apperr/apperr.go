// Package apperr defines typed application errors that map to RFC 7807 problem responses.
package apperr

import (
	"errors"
	"fmt"
	"net/http"
)

// Error is a business or validation error with a stable code.
type Error struct {
	Status int               `json:"status"`
	Code   string            `json:"code"`
	Title  string            `json:"title"`
	Detail string            `json:"detail,omitempty"`
	Fields map[string]string `json:"fields,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Detail) }

func newErr(status int, code, title, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Title: title, Detail: fmt.Sprintf(format, args...)}
}

// Validation is a 422 for bad input.
func Validation(code, format string, args ...any) *Error {
	return newErr(http.StatusUnprocessableEntity, code, "Validation failed", format, args...)
}

// NotFound is a 404.
func NotFound(what string) *Error {
	return newErr(http.StatusNotFound, "not_found", "Not found", "%s was not found", what)
}

// Conflict is a 409 (optimistic lock, duplicate, wrong state).
func Conflict(code, format string, args ...any) *Error {
	return newErr(http.StatusConflict, code, "Conflict", format, args...)
}

// Forbidden is a 403.
func Forbidden(code, format string, args ...any) *Error {
	return newErr(http.StatusForbidden, code, "Not allowed", format, args...)
}

// Unauthorized is a 401.
func Unauthorized(format string, args ...any) *Error {
	return newErr(http.StatusUnauthorized, "unauthorized", "Sign in required", format, args...)
}

// Code returns the code of err when it is an *Error, else "".
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
