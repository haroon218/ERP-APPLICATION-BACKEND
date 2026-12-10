package reports

import (
	"strconv"
	"strings"
	"time"

	"github.com/erp/erp/internal/shared/apperr"
)

// cronSpec is a parsed five-field cron expression: minute hour day-of-month month day-of-week.
// Fields accept *, numbers, lists (1,15), ranges (1-5) and steps (*/15, 0-30/10). Day of week is
// 0–7 with 0 and 7 both Sunday. As in classic cron, when both day fields are restricted a day
// matches if either does. Macros: @hourly, @daily, @weekly, @monthly, @yearly.
type cronSpec struct {
	minute, hour, dom, month, dow [64]bool
	domAny, dowAny                bool
}

var cronMacros = map[string]string{
	"@hourly":   "0 * * * *",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@weekly":   "0 0 * * 0",
	"@monthly":  "0 0 1 * *",
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
}

func parseCron(expr string) (cronSpec, error) {
	var c cronSpec
	expr = strings.TrimSpace(expr)
	if m, ok := cronMacros[strings.ToLower(expr)]; ok {
		expr = m
	}
	f := strings.Fields(expr)
	if len(f) != 5 {
		return c, apperr.Validation("invalid_cron", "The schedule needs five fields: minute hour day month weekday (e.g. \"0 7 * * 1\").")
	}
	fields := []struct {
		s        string
		min, max int
		set      *[64]bool
	}{
		{f[0], 0, 59, &c.minute}, {f[1], 0, 23, &c.hour}, {f[2], 1, 31, &c.dom}, {f[3], 1, 12, &c.month}, {f[4], 0, 7, &c.dow},
	}
	for _, fd := range fields {
		if err := parseCronField(fd.s, fd.min, fd.max, fd.set); err != nil {
			return c, err
		}
	}
	if c.dow[7] {
		c.dow[0] = true
	}
	c.domAny, c.dowAny = f[2] == "*", f[4] == "*"
	return c, nil
}

func parseCronField(s string, min, max int, set *[64]bool) error {
	bad := apperr.Validation("invalid_cron", "%q is not a valid cron field (allowed %d-%d).", s, min, max)
	for _, part := range strings.Split(s, ",") {
		step := 1
		if i := strings.IndexByte(part, '/'); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return bad
			}
			step, part = n, part[:i]
		}
		lo, hi := min, max
		switch {
		case part == "*":
		case strings.Contains(part, "-"):
			a, b, _ := strings.Cut(part, "-")
			var err1, err2 error
			lo, err1 = strconv.Atoi(a)
			hi, err2 = strconv.Atoi(b)
			if err1 != nil || err2 != nil {
				return bad
			}
		default:
			n, err := strconv.Atoi(part)
			if err != nil {
				return bad
			}
			lo, hi = n, n
			if step > 1 {
				hi = max
			}
		}
		if lo < min || hi > max || lo > hi {
			return bad
		}
		for v := lo; v <= hi; v += step {
			set[v] = true
		}
	}
	return nil
}

func (c cronSpec) dayMatches(t time.Time) bool {
	d, w := c.dom[t.Day()], c.dow[int(t.Weekday())]
	switch {
	case c.domAny && c.dowAny:
		return true
	case c.domAny:
		return w
	case c.dowAny:
		return d
	}
	return d || w
}

// next returns the first time strictly after t (in loc) that matches, or the zero time if none
// within five years (e.g. "0 0 31 2 *").
func (c cronSpec) next(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !c.month[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.hour[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if !c.minute[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}
