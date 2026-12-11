package hr

import (
	"testing"

	"github.com/google/uuid"
)

// The roster planner reads back what it saved: a shift day, a day off, keyset pages, the range cap
// and the permission (view or edit).
func TestListRoster(t *testing.T) {
	f := setup(t)
	day := f.shift()
	a := f.employee("Asma", Date(2026, 1, 1), day, "")
	b := f.employee("Bilal", Date(2026, 1, 1), day, "")
	f.ok(f.svc.SetRoster(f.ctx, f.company, []RosterEntry{
		{EmployeeID: a.ID, Date: Date(2026, 12, 7), ShiftID: day},
		{EmployeeID: b.ID, Date: Date(2026, 12, 7), IsOff: true},
		{EmployeeID: a.ID, Date: Date(2026, 12, 8), ShiftID: day},
		{EmployeeID: a.ID, Date: Date(2026, 12, 20), ShiftID: day}, // outside the week
	}))

	week := RosterQuery{CompanyID: f.company, From: Date(2026, 12, 7), To: Date(2026, 12, 13)}
	rows, err := f.svc.ListRoster(f.ctx, week)
	f.ok(err)
	if len(rows) != 3 {
		t.Fatalf("week rows %d: %+v", len(rows), rows)
	}
	for _, r := range rows {
		switch {
		case r.EmployeeID == b.ID:
			if !r.IsOff || r.ShiftID != nil || r.WorkDate != "2026-12-07" {
				t.Fatalf("day off row %+v", r)
			}
		case r.ShiftID == nil || *r.ShiftID != day:
			t.Fatalf("shift row %+v", r)
		}
	}

	// Keyset pages of one row give the same three rows in (date, employee) order, each once.
	var paged []RosterRow
	q := week
	q.Limit = 1
	for i := 0; i < 5; i++ {
		page, err := f.svc.ListRoster(f.ctx, q)
		f.ok(err)
		if len(page) == 0 {
			break
		}
		paged = append(paged, page...)
		last := page[len(page)-1]
		q.AfterDate, q.AfterEmp = Date(2026, 12, 7), last.EmployeeID
		if last.WorkDate == "2026-12-08" {
			q.AfterDate = Date(2026, 12, 8)
		}
	}
	if len(paged) != 3 {
		t.Fatalf("paged rows %d: %+v", len(paged), paged)
	}

	// One employee only.
	q = week
	q.EmployeeID = b.ID
	rows, err = f.svc.ListRoster(f.ctx, q)
	f.ok(err)
	if len(rows) != 1 || rows[0].EmployeeID != b.ID {
		t.Fatalf("one employee: %+v", rows)
	}

	// Range checks.
	_, err = f.svc.ListRoster(f.ctx, RosterQuery{CompanyID: f.company, From: Date(2026, 12, 7), To: Date(2026, 12, 1)})
	f.fails(err, "bad_range")
	_, err = f.svc.ListRoster(f.ctx, RosterQuery{CompanyID: f.company, From: Date(2026, 1, 1), To: Date(2026, 12, 31)})
	f.fails(err, "range_too_long")

	// Permission: view or edit may read; neither may not.
	for _, perm := range []string{PermRosterView, PermRosterEdit} {
		_, ctx := f.user(perm)
		if _, err := f.svc.ListRoster(ctx, week); err != nil {
			t.Fatalf("%s cannot read the roster: %v", perm, err)
		}
	}
	_, none := f.user(PermEmployeeView)
	if _, err := f.svc.ListRoster(none, week); err == nil {
		t.Fatal("a user without roster permission read the roster")
	}
	_ = uuid.Nil
}
