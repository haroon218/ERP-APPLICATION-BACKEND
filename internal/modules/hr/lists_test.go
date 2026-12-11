package hr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

func codesOf[T any](list []T, code func(T) string) []string {
	out := make([]string, len(list))
	for i, x := range list {
		out[i] = code(x)
	}
	return out
}

func sameStrings(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestHRLists pages through departments, designations, grades, shifts, holidays, leave types,
// leave requests and punches awaiting review, and checks their filters, permissions and
// self-service.
func TestHRLists(t *testing.T) {
	f := setup(t)
	staffUser, staff := f.user() // self-service only
	_, viewer := f.user(PermOrgView, PermShiftView, PermLeaveView)
	_, approver := f.user(PermAttendanceApprove)
	unitCode := func(x OrgUnit) string { return x.Code }

	// Departments, designations, grades: by code.
	for _, code := range []string{"OPS", "ADM", "FIN"} {
		_, err := f.svc.CreateDepartment(f.ctx, OrgUnitInput{CompanyID: f.company, Code: code, Name: code + " department"})
		f.ok(err)
	}
	_, err := f.svc.CreateDesignation(f.ctx, OrgUnitInput{CompanyID: f.company, Code: "MGR", Name: "Manager"})
	f.ok(err)
	_, err = f.svc.CreateGrade(f.ctx, OrgUnitInput{CompanyID: f.company, Code: "G1", Name: "Grade 1"})
	f.ok(err)
	units, err := f.svc.ListOrgUnits(viewer, f.company, "departments", "", 2)
	f.ok(err)
	if got := codesOf(units, unitCode); !sameStrings(got, "ADM", "FIN") {
		t.Fatalf("departments page 1: %v", got)
	}
	units, err = f.svc.ListOrgUnits(viewer, f.company, "departments", "FIN", 2)
	f.ok(err)
	if got := codesOf(units, unitCode); !sameStrings(got, "OPS") {
		t.Fatalf("departments page 2: %v", got)
	}
	for kind, want := range map[string]string{"designations": "MGR", "grades": "G1"} {
		units, err = f.svc.ListOrgUnits(viewer, f.company, kind, "", 10)
		f.ok(err)
		if got := codesOf(units, unitCode); !sameStrings(got, want) {
			t.Fatalf("%s: %v", kind, got)
		}
	}
	_, err = f.svc.ListOrgUnits(viewer, f.company, "teams", "", 10)
	f.fails(err, "bad_kind")
	_, err = f.svc.ListOrgUnits(staff, f.company, "departments", "", 10)
	f.fails(err, "forbidden")

	// Shifts: times come back as HH:MM.
	shift := f.shift()
	shifts, err := f.svc.ListShifts(viewer, f.company, "", 10)
	f.ok(err)
	if len(shifts) != 1 || shifts[0].ID != shift || shifts[0].Start != "09:00" || shifts[0].End != "18:00" || shifts[0].GraceMinutes != 10 {
		t.Fatalf("shifts: %+v", shifts)
	}
	_, err = f.svc.ListShifts(staff, f.company, "", 10)
	f.fails(err, "forbidden")

	// Holidays: reference data for everyone, by date, with a date filter.
	for _, h := range []HolidayInput{{Date: Date(2026, 12, 25), Name: "Quaid Day"}, {Date: Date(2027, 1, 1), Name: "New Year"}, {Date: Date(2026, 8, 14), Name: "Independence Day"}} {
		h.CompanyID = f.company
		_, err := f.svc.AddHoliday(f.ctx, h)
		f.ok(err)
	}
	hols, err := f.svc.ListHolidays(staff, HolidayQuery{CompanyID: f.company, Limit: 2})
	f.ok(err)
	if len(hols) != 2 || hols[0].Name != "Independence Day" || hols[1].Name != "Quaid Day" {
		t.Fatalf("holidays page 1: %+v", hols)
	}
	hols, err = f.svc.ListHolidays(staff, HolidayQuery{CompanyID: f.company, AfterDate: hols[1].Date, AfterID: hols[1].ID, Limit: 2})
	f.ok(err)
	if len(hols) != 1 || hols[0].Name != "New Year" {
		t.Fatalf("holidays page 2: %+v", hols)
	}
	hols, err = f.svc.ListHolidays(staff, HolidayQuery{CompanyID: f.company, From: Date(2026, 12, 1), To: Date(2026, 12, 31)})
	f.ok(err)
	if len(hols) != 1 || hols[0].Name != "Quaid Day" || !hols[0].PayMultiplier.Equal(decimal.NewFromInt(2)) {
		t.Fatalf("December holidays: %+v", hols)
	}

	// Leave types: active ones by default.
	types := map[string]uuid.UUID{}
	for _, code := range []string{"SL", "AL", "CL"} {
		id, err := f.svc.CreateLeaveType(f.ctx, LeaveTypeInput{CompanyID: f.company, Code: code, Name: code, IsPaid: true})
		f.ok(err)
		types[code] = id
	}
	if _, err := f.db.Owner.Exec(context.Background(), `UPDATE hr.leave_types SET is_active = false WHERE id = $1`, types["SL"]); err != nil {
		t.Fatal(err)
	}
	ltCode := func(x LeaveType) string { return x.Code }
	lts, err := f.svc.ListLeaveTypes(staff, f.company, "", false, 10)
	f.ok(err)
	if got := codesOf(lts, ltCode); !sameStrings(got, "AL", "CL") {
		t.Fatalf("active leave types: %v", got)
	}
	lts, err = f.svc.ListLeaveTypes(staff, f.company, "", true, 10)
	f.ok(err)
	if got := codesOf(lts, ltCode); !sameStrings(got, "AL", "CL", "SL") || lts[2].IsActive {
		t.Fatalf("all leave types: %+v", lts)
	}

	// Leave requests: newest first; filters on status, employee and an overlapping date range.
	me, err := f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: "Staff", JoinDate: Date(2026, 1, 1), DefaultShiftID: shift, UserID: staffUser})
	f.ok(err)
	other := f.employee("Someone else", Date(2026, 1, 1), shift, "")
	ask := func(ctx context.Context, emp Employee, code string, from, to time.Time) LeaveRequest {
		t.Helper()
		r, err := f.svc.RequestLeave(ctx, LeaveRequestInput{CompanyID: f.company, EmployeeID: emp.ID, LeaveTypeID: types[code], From: from, To: to})
		f.ok(err)
		return r
	}
	early := ask(staff, me, "CL", Date(2026, 12, 9), Date(2026, 12, 9))
	f.ok(f.svc.DecideLeave(f.hrCtx, early.ID, true))
	mid := ask(f.ctx, other, "CL", Date(2026, 12, 15), Date(2026, 12, 15))
	late := ask(staff, me, "AL", Date(2026, 12, 20), Date(2026, 12, 21))
	ids := func(list []LeaveRequestRow) []string {
		return codesOf(list, func(x LeaveRequestRow) string { return x.ID.String() })
	}
	reqs, err := f.svc.ListLeaveRequests(viewer, LeaveQuery{CompanyID: f.company, Limit: 2})
	f.ok(err)
	if !sameStrings(ids(reqs), late.ID.String(), mid.ID.String()) || reqs[0].EmployeeName != "Staff" || reqs[0].LeaveTypeCode != "AL" {
		t.Fatalf("leave requests page 1: %+v", reqs)
	}
	reqs, err = f.svc.ListLeaveRequests(viewer, LeaveQuery{CompanyID: f.company, AfterFrom: reqs[1].From, AfterID: reqs[1].ID, Limit: 2})
	f.ok(err)
	if !sameStrings(ids(reqs), early.ID.String()) || reqs[0].Status != "approved" || reqs[0].ApprovedBy == nil {
		t.Fatalf("leave requests page 2: %+v", reqs)
	}
	for _, c := range []struct {
		q    LeaveQuery
		want []string
	}{
		{LeaveQuery{Status: "submitted"}, []string{late.ID.String(), mid.ID.String()}},
		{LeaveQuery{Status: "approved"}, []string{early.ID.String()}},
		{LeaveQuery{EmployeeID: me.ID}, []string{late.ID.String(), early.ID.String()}},
		{LeaveQuery{From: Date(2026, 12, 14), To: Date(2026, 12, 16)}, []string{mid.ID.String()}},
		{LeaveQuery{From: Date(2026, 12, 21)}, []string{late.ID.String()}}, // 20–21 overlaps the 21st
	} {
		c.q.CompanyID = f.company
		reqs, err = f.svc.ListLeaveRequests(viewer, c.q)
		f.ok(err)
		if !sameStrings(ids(reqs), c.want...) {
			t.Fatalf("leave requests %+v: %v, want %v", c.q, ids(reqs), c.want)
		}
	}
	_, err = f.svc.ListLeaveRequests(viewer, LeaveQuery{CompanyID: f.company, Status: "maybe"})
	f.fails(err, "bad_status")
	reqs, err = f.svc.ListLeaveRequests(staff, LeaveQuery{CompanyID: f.company, EmployeeID: me.ID})
	f.ok(err)
	if len(reqs) != 2 {
		t.Fatalf("own leave requests: %+v", reqs)
	}
	_, err = f.svc.ListLeaveRequests(staff, LeaveQuery{CompanyID: f.company})
	f.fails(err, "forbidden")
	_, err = f.svc.ListLeaveRequests(staff, LeaveQuery{CompanyID: f.company, EmployeeID: other.ID})
	f.fails(err, "forbidden")

	// Punches awaiting review: manual self-service punches, oldest first, gone once reviewed.
	p1, err := f.svc.Punch(staff, PunchInput{CompanyID: f.company, EmployeeID: me.ID, Source: "manual", At: at(2, 9, 0), Reason: "forgot"})
	f.ok(err)
	p2, err := f.svc.Punch(staff, PunchInput{CompanyID: f.company, EmployeeID: me.ID, Source: "manual", At: at(2, 18, 0), Reason: "forgot"})
	f.ok(err)
	pending, err := f.svc.ListPendingPunches(approver, f.company, time.Time{}, uuid.Nil, 1)
	f.ok(err)
	if len(pending) != 1 || pending[0].ID != p1.ID || pending[0].EmployeeName != "Staff" || pending[0].Reason != "forgot" || pending[0].Source != "manual" {
		t.Fatalf("pending punches page 1: %+v", pending)
	}
	pending, err = f.svc.ListPendingPunches(approver, f.company, pending[0].At, pending[0].ID, 1)
	f.ok(err)
	if len(pending) != 1 || pending[0].ID != p2.ID {
		t.Fatalf("pending punches page 2: %+v", pending)
	}
	f.ok(f.svc.ReviewPunch(approver, p1.ID, true, ""))
	pending, err = f.svc.ListPendingPunches(approver, f.company, time.Time{}, uuid.Nil, 10)
	f.ok(err)
	if len(pending) != 1 || pending[0].ID != p2.ID {
		t.Fatalf("pending punches after a review: %+v", pending)
	}
	_, err = f.svc.ListPendingPunches(staff, f.company, time.Time{}, uuid.Nil, 10)
	f.fails(err, "forbidden")

	// Over HTTP.
	h := f.svc.Routes()
	type page struct {
		Items      []json.RawMessage `json:"items"`
		NextCursor string            `json:"next_cursor"`
	}
	fetch := func(ctx context.Context, path string, want int) page {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		var p page
		if want == http.StatusOK {
			f.ok(json.Unmarshal(w.Body.Bytes(), &p))
		}
		return p
	}
	p := fetch(viewer, "/departments?limit=2", http.StatusOK)
	if len(p.Items) != 2 || p.NextCursor == "" {
		t.Fatalf("departments over HTTP: %+v", p)
	}
	p = fetch(viewer, "/departments?limit=2&cursor="+p.NextCursor, http.StatusOK)
	if len(p.Items) != 1 || p.NextCursor != "" {
		t.Fatalf("departments page 2 over HTTP: %+v", p)
	}
	fetch(staff, "/departments", http.StatusForbidden)
	fetch(viewer, "/designations", http.StatusOK)
	fetch(viewer, "/grades", http.StatusOK)
	fetch(staff, "/shifts", http.StatusForbidden)
	if p := fetch(viewer, "/shifts", http.StatusOK); len(p.Items) != 1 {
		t.Fatalf("shifts over HTTP: %+v", p)
	}
	if p := fetch(staff, "/holidays?from=2026-12-01&to=2026-12-31", http.StatusOK); len(p.Items) != 1 {
		t.Fatalf("holidays over HTTP: %+v", p)
	}
	p = fetch(staff, "/holidays?limit=2", http.StatusOK)
	if p = fetch(staff, "/holidays?limit=2&cursor="+p.NextCursor, http.StatusOK); len(p.Items) != 1 {
		t.Fatalf("holidays page 2 over HTTP: %+v", p)
	}
	fetch(staff, "/holidays?from=December", http.StatusUnprocessableEntity)
	if p := fetch(staff, "/leave/types", http.StatusOK); len(p.Items) != 2 {
		t.Fatalf("leave types over HTTP: %+v", p)
	}
	if p := fetch(staff, "/leave/types?include_inactive=true", http.StatusOK); len(p.Items) != 3 {
		t.Fatalf("all leave types over HTTP: %+v", p)
	}
	if p := fetch(staff, "/leave/requests?employee_id="+me.ID.String(), http.StatusOK); len(p.Items) != 2 {
		t.Fatalf("own leave requests over HTTP: %+v", p)
	}
	fetch(staff, "/leave/requests", http.StatusForbidden)
	p = fetch(viewer, "/leave/requests?status=submitted&limit=1", http.StatusOK)
	if len(p.Items) != 1 || p.NextCursor == "" {
		t.Fatalf("submitted leave over HTTP: %+v", p)
	}
	var row LeaveRequestRow
	p = fetch(viewer, "/leave/requests?status=submitted&limit=1&cursor="+p.NextCursor, http.StatusOK)
	f.ok(json.Unmarshal(p.Items[0], &row))
	if row.ID != mid.ID {
		t.Fatalf("submitted leave page 2 over HTTP: %+v", row)
	}
	if p := fetch(viewer, "/leave/requests?status=submitted&limit=1&cursor="+p.NextCursor, http.StatusOK); len(p.Items) != 0 {
		t.Fatalf("submitted leave page 3 over HTTP: %+v", p)
	}
	fetch(viewer, "/leave/requests?from=2026-13-01", http.StatusUnprocessableEntity)
	if p := fetch(approver, "/attendance/punches/pending", http.StatusOK); len(p.Items) != 1 {
		t.Fatalf("pending punches over HTTP: %+v", p)
	}
	fetch(staff, "/attendance/punches/pending", http.StatusForbidden)
}
