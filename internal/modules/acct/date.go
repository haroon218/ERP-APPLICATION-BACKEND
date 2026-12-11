package acct

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/apperr"
)

const dateLayout = "2006-01-02"

// Date is a calendar date in JSON: "2027-01-05". An RFC 3339 timestamp is accepted too and cut to
// its date. It marshals as "2006-01-02".
type Date struct{ time.Time }

// DateOf returns the date part of t as a Date.
func DateOf(t time.Time) Date {
	return Date{time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)}
}

// UnmarshalJSON reads "YYYY-MM-DD" or an RFC 3339 timestamp; null and "" leave the zero date.
// Anything else fails with a *DateError, which the API reports as 422 invalid_date.
func (d *Date) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return &DateError{Value: string(b)}
	}
	t, err := ParseDate(s)
	if err != nil {
		return &DateError{Value: s}
	}
	*d = t
	return nil
}

// DateError is a value that is not a date.
type DateError struct{ Value string }

func (e *DateError) Error() string { return "date " + e.Value + " must be YYYY-MM-DD" }

// MarshalJSON writes "YYYY-MM-DD", or null for the zero date.
func (d Date) MarshalJSON() ([]byte, error) {
	if d.IsZero() {
		return []byte("null"), nil
	}
	return []byte(`"` + d.Format(dateLayout) + `"`), nil
}

// ParseDate reads "YYYY-MM-DD" or an RFC 3339 timestamp. An empty string gives the zero date.
func ParseDate(s string) (Date, error) {
	if s == "" {
		return Date{}, nil
	}
	if t, err := time.Parse(dateLayout, s); err == nil {
		return Date{t}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return DateOf(t), nil
	}
	return Date{}, apperr.Validation("invalid_date", "date %q must be YYYY-MM-DD", s)
}

// invalidDate is the 422 for a bad date in a request: field is its JSON path ("doc_date",
// "lines[2].due_date") or query parameter.
func invalidDate(field, value string) error {
	e := apperr.Validation("invalid_date", "%s must be a date (YYYY-MM-DD); got %s.", field, value)
	e.Fields = map[string]string{field: "expected YYYY-MM-DD"}
	return e
}

// decodeBody decodes a JSON request body like httpx.Decode (same limits, unknown fields refused,
// same errors), except that a value that is not a date in a Date field gives 422 invalid_date
// naming the field, instead of a generic invalid_json.
func decodeBody(w http.ResponseWriter, r *http.Request, dst any) error {
	return decodeBodyOpt(w, r, dst, false)
}

// decodeBodyOpt is decodeBody; with optional set an empty body leaves dst as it is (for actions
// whose body has only optional fields).
func decodeBodyOpt(w http.ResponseWriter, r *http.Request, dst any, optional bool) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpx.MaxBodyBytes))
	if err != nil {
		return err
	}
	if optional && len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	err = httpx.Decode(w, r, dst)
	if err == nil || apperr.Code(err) != "invalid_json" {
		return err
	}
	var generic any
	if json.Unmarshal(body, &generic) != nil {
		return err // not JSON at all
	}
	if path, value, ok := findBadDate(reflect.TypeOf(dst), generic, ""); ok {
		return invalidDate(path, value)
	}
	return err
}

var dateType = reflect.TypeOf(Date{})

// findBadDate walks the decoded JSON alongside the Go type it was decoded into and returns the
// path and value of the first Date field whose value is not a date.
func findBadDate(t reflect.Type, v any, path string) (string, string, bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == dateType {
		switch x := v.(type) {
		case nil:
			return "", "", false
		case string:
			if _, err := ParseDate(x); err != nil {
				return path, strconv.Quote(x), true
			}
			return "", "", false
		default:
			b, _ := json.Marshal(x)
			return path, string(b), true
		}
	}
	switch t.Kind() {
	case reflect.Struct:
		obj, ok := v.(map[string]any)
		if !ok {
			return "", "", false
		}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name := f.Name
			if tag, _, _ := strings.Cut(f.Tag.Get("json"), ","); tag == "-" {
				continue
			} else if tag != "" {
				name = tag
			}
			if f.Anonymous && f.Tag.Get("json") == "" {
				if p, val, bad := findBadDate(f.Type, v, path); bad {
					return p, val, true
				}
				continue
			}
			fv, found := obj[name]
			if !found {
				for k, kv := range obj { // encoding/json matches field names case-insensitively
					if strings.EqualFold(k, name) {
						fv, found = kv, true
						break
					}
				}
			}
			if !found {
				continue
			}
			child := name
			if path != "" {
				child = path + "." + name
			}
			if p, val, bad := findBadDate(f.Type, fv, child); bad {
				return p, val, true
			}
		}
	case reflect.Slice, reflect.Array:
		arr, ok := v.([]any)
		if !ok {
			return "", "", false
		}
		for i, ev := range arr {
			if p, val, bad := findBadDate(t.Elem(), ev, fmt.Sprintf("%s[%d]", path, i)); bad {
				return p, val, true
			}
		}
	}
	return "", "", false
}

func monthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// orToday returns t, or today's date when t is zero.
func orToday(t time.Time) time.Time {
	if t.IsZero() {
		return DateOf(time.Now()).Time
	}
	return t
}
