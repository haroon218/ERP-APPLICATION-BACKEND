package acct

import (
	"bytes"
	"encoding/json"
	"time"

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
func (d *Date) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	t, err := ParseDate(s)
	if err != nil {
		return err
	}
	*d = t
	return nil
}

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
	return Date{}, apperr.Validation("bad_date", "date %q must be YYYY-MM-DD", s)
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
