package hr

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

func TestMain(m *testing.M) { testdb.Main(m) }

var khi = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Karachi")
	if err != nil {
		panic(err)
	}
	return loc
}()

// at is a local time on a day of December 2026.
func at(day, hour, min int) time.Time { return time.Date(2026, 12, day, hour, min, 0, 0, khi) }

func punches(ts ...time.Time) []Punch {
	out := make([]Punch, len(ts))
	for i, t := range ts {
		out[i] = Punch{At: t}
	}
	return out
}

var dayShift = &Shift{Start: 9 * 60, End: 18 * 60, GraceMinutes: 10, BreakMinutes: 60, OT: OTRules{Allowed: true, MinMinutes: 30, RoundTo: 15}}

func TestComputeDay(t *testing.T) {
	night := &Shift{Start: 22 * 60, End: 6 * 60, GraceMinutes: 5, OT: OTRules{Allowed: true, MinMinutes: 30, RoundTo: 15}}
	split := &Shift{Segments: [][2]int{{9 * 60, 13 * 60}, {17 * 60, 21 * 60}}, OT: OTRules{Allowed: true, MinMinutes: 30, RoundTo: 15}}
	capped := &Shift{Start: 9 * 60, End: 18 * 60, BreakMinutes: 60, OT: OTRules{Allowed: true, MaxPerDay: 90, RateNormal: "1.25"}}
	cases := []struct {
		name                     string
		in                       DayInput
		status                   string
		worked, late, early, ot  int
		mult                     string
		flag                     string
		firstIn, lastOut, noPair bool
	}{
		{name: "on time, full day", in: DayInput{Shift: dayShift, Punches: punches(at(1, 9, 0), at(1, 18, 0))}, status: "present", worked: 480, mult: "1"},
		{name: "late beyond grace", in: DayInput{Shift: dayShift, Punches: punches(at(1, 9, 25), at(1, 18, 0))}, status: "present", worked: 455, late: 15, mult: "1"},
		{name: "late within grace", in: DayInput{Shift: dayShift, Punches: punches(at(1, 9, 10), at(1, 18, 0))}, status: "present", worked: 470, mult: "1"},
		{name: "early leave", in: DayInput{Shift: dayShift, Punches: punches(at(1, 9, 0), at(1, 17, 30))}, status: "present", worked: 450, early: 20, mult: "1"},
		{name: "overtime rounded down to 15 minutes at 1.5x", in: DayInput{Shift: dayShift, Punches: punches(at(1, 9, 0), at(1, 20, 10))}, status: "present", worked: 610, ot: 120, mult: "1.5"},
		{name: "overtime below the minimum is ignored", in: DayInput{Shift: dayShift, Punches: punches(at(1, 9, 0), at(1, 18, 20))}, status: "present", worked: 500, mult: "1"},
		{name: "overtime capped per day with its own rate", in: DayInput{Shift: capped, Punches: punches(at(1, 9, 0), at(1, 21, 0))}, status: "present", worked: 660, ot: 90, mult: "1.25"},
		{name: "night shift crossing midnight stays on its start date", in: DayInput{Shift: night, Punches: punches(at(1, 21, 55), at(2, 6, 20))}, status: "present", worked: 505, mult: "1"},
		{name: "night shift with overtime", in: DayInput{Shift: night, Punches: punches(at(1, 22, 0), at(2, 7, 0))}, status: "present", worked: 540, ot: 60, mult: "1.5"},
		{name: "night shift late", in: DayInput{Shift: night, Punches: punches(at(1, 22, 30), at(2, 6, 0))}, status: "present", worked: 450, late: 25, mult: "1"},
		{name: "missing punch", in: DayInput{Shift: dayShift, Punches: punches(at(1, 9, 0))}, status: "present", flag: "missing_punch", mult: "1", noPair: true},
		{name: "duplicate punches within 60 seconds are one", in: DayInput{Shift: dayShift, Punches: punches(at(1, 9, 0), at(1, 9, 0).Add(30*time.Second), at(1, 18, 0))}, status: "present", worked: 480, mult: "1"},
		{name: "half day", in: DayInput{Shift: dayShift, Punches: punches(at(1, 9, 0), at(1, 12, 0))}, status: "half_day", worked: 120, early: 350, mult: "1"},
		{name: "work on a holiday is all overtime at the holiday rate", in: DayInput{Shift: dayShift, Holiday: true, HolidayMult: decimal.RequireFromString("2.5"), Punches: punches(at(1, 9, 0), at(1, 14, 0))}, status: "holiday", worked: 240, ot: 240, mult: "2.5"},
		{name: "work on a weekly off is overtime at 2x", in: DayInput{Shift: dayShift, WeeklyOff: true, Punches: punches(at(1, 9, 0), at(1, 14, 0))}, status: "weekly_off", worked: 240, ot: 240, mult: "2"},
		{name: "holiday without punches", in: DayInput{Shift: dayShift, Holiday: true}, status: "holiday", mult: "1", noPair: true},
		{name: "weekly off without punches", in: DayInput{Shift: dayShift, WeeklyOff: true}, status: "weekly_off", mult: "1", noPair: true},
		{name: "paid leave", in: DayInput{Shift: dayShift, Leave: "paid"}, status: "leave", mult: "1", noPair: true},
		{name: "unpaid leave", in: DayInput{Shift: dayShift, Leave: "unpaid"}, status: "unpaid_leave", mult: "1", noPair: true},
		{name: "absent", in: DayInput{Shift: dayShift}, status: "absent", mult: "1", noPair: true},
		{name: "split shift pairs punches", in: DayInput{Shift: split, Punches: punches(at(1, 9, 0), at(1, 13, 0), at(1, 17, 0), at(1, 21, 30))}, status: "present", worked: 510, ot: 30, mult: "1.5"},
		{name: "split shift with an unpaired punch", in: DayInput{Shift: split, Punches: punches(at(1, 9, 0), at(1, 13, 0), at(1, 17, 0))}, status: "present", worked: 240, early: 240, flag: "missing_punch", mult: "1"},
		{name: "no shift: calendar day, eight hours standard", in: DayInput{Punches: punches(at(1, 8, 0), at(1, 17, 0))}, status: "present", worked: 540, mult: "1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.in.Date, c.in.Loc = at(1, 0, 0), khi
			got := ComputeDay(c.in)
			if got.Status != c.status || got.Worked != c.worked || got.Late != c.late || got.Early != c.early || got.OT != c.ot {
				t.Fatalf("got status=%s worked=%d late=%d early=%d ot=%d; want status=%s worked=%d late=%d early=%d ot=%d",
					got.Status, got.Worked, got.Late, got.Early, got.OT, c.status, c.worked, c.late, c.early, c.ot)
			}
			if !got.OTMultiplier.Equal(decimal.RequireFromString(c.mult)) {
				t.Fatalf("multiplier %s, want %s", got.OTMultiplier, c.mult)
			}
			if c.flag != "" && (len(got.Flags) != 1 || got.Flags[0] != c.flag) {
				t.Fatalf("flags %v, want [%s]", got.Flags, c.flag)
			}
			if c.flag == "" && len(got.Flags) != 0 {
				t.Fatalf("unexpected flags %v", got.Flags)
			}
			if !c.noPair && (got.FirstIn == nil || got.LastOut == nil) {
				t.Fatal("first in and last out should be set")
			}
		})
	}
}

func TestNightShiftPunchesDoNotLeakIntoNextDay(t *testing.T) {
	night := &Shift{Start: 22 * 60, End: 6 * 60}
	ps := punches(at(1, 22, 0), at(2, 6, 0))
	if got := ComputeDay(DayInput{Date: at(2, 0, 0), Loc: khi, Shift: night, Punches: ps}); got.Status != "absent" {
		t.Fatalf("2 December should be absent (its shift starts at 22:00), got %s with %d minutes", got.Status, got.Worked)
	}
	if got := ComputeDay(DayInput{Date: at(1, 0, 0), Loc: khi, Shift: night, Punches: ps}); got.Worked != 480 {
		t.Fatalf("1 December worked %d, want 480", got.Worked)
	}
}

// ---------- database tests ----------

type fixture struct {
	t       *testing.T
	ctx     context.Context
	hrCtx   context.Context // a second user with all permissions, for approvals
	svc     *Service
	db      *testdb.DB
	tenant  uuid.UUID
	company uuid.UUID
	branch  uuid.UUID
}

func setup(t *testing.T) *fixture {
	t.Helper()
	db := testdb.Get(t)
	f := &fixture{t: t, db: db, svc: &Service{Pool: db.App}, tenant: ids.New(), company: ids.New(), branch: ids.New()}
	slug := "hr-" + f.tenant.String()
	if _, err := db.Owner.Exec(context.Background(), `INSERT INTO platform.tenants (id, name, slug) VALUES ($1, $2, $2)`, f.tenant, slug); err != nil {
		t.Fatal(err)
	}
	f.ctx = tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: f.company, UserID: ids.New()})
	f.hrCtx = tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: f.company, UserID: ids.New()})
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.companies (id, tenant_id, code, name) VALUES ($1, $2, 'C1', 'Test Co')`, f.company, f.tenant); err != nil {
			return err
		}
		// Head office geofence: 200 m around a point in Karachi.
		_, err := tx.Exec(ctx, `INSERT INTO core.branches (id, tenant_id, company_id, code, name, settings) VALUES ($1, $2, $3, 'HO', 'Head Office', '{"geofence":{"lat":24.8607,"lng":67.0011,"radius_m":200}}')`,
			f.branch, f.tenant, f.company)
		return err
	})
	return f
}

func (f *fixture) tx(fn func(ctx context.Context, tx pgx.Tx) error) {
	f.t.Helper()
	if err := tenancy.WithTx(f.ctx, f.db.App, fn); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) ok(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) fails(err error, code string) {
	f.t.Helper()
	if err == nil {
		f.t.Fatalf("expected error %s, got none", code)
	}
	if got := apperr.Code(err); got != code {
		f.t.Fatalf("expected error %s, got %s (%v)", code, got, err)
	}
}

func (f *fixture) shift() uuid.UUID {
	f.t.Helper()
	id, err := f.svc.CreateShift(f.ctx, ShiftInput{CompanyID: f.company, Code: "DAY-" + ids.New().String()[24:], Name: "Day", Start: "09:00", End: "18:00",
		GraceMinutes: 10, BreakMinutes: 60, OT: OTRules{Allowed: true, MinMinutes: 30, RoundTo: 15}})
	f.ok(err)
	return id
}

func (f *fixture) employee(name string, join time.Time, shift uuid.UUID, deviceUser string) Employee {
	f.t.Helper()
	e, err := f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: name, JoinDate: join, BranchID: f.branch, DefaultShiftID: shift, DeviceUserID: deviceUser})
	f.ok(err)
	return e
}

func (f *fixture) day(emp uuid.UUID, date time.Time) AttendanceDay {
	f.t.Helper()
	days, err := f.svc.ListDays(f.ctx, DayQuery{CompanyID: f.company, From: date, To: date, EmployeeID: emp})
	f.ok(err)
	if len(days) != 1 {
		f.t.Fatalf("expected one attendance day on %s, got %d", date.Format("2006-01-02"), len(days))
	}
	return days[0]
}

func TestEmployeeCRUD(t *testing.T) {
	f := setup(t)
	dept, err := f.svc.CreateDepartment(f.ctx, OrgUnitInput{CompanyID: f.company, Code: "PRD", Name: "Production"})
	f.ok(err)
	e, err := f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: "Sara Ahmed", JoinDate: Date(2026, 1, 1), DepartmentID: dept, DeviceUserID: "101"})
	f.ok(err)
	if e.EmployeeNo != "EMP-000001" || e.PartyID == uuid.Nil || e.Status != "active" || len(e.WeeklyOff) != 1 || e.WeeklyOff[0] != 0 {
		t.Fatalf("unexpected employee %+v", e)
	}
	_, err = f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: "Other", JoinDate: Date(2026, 1, 1), DeviceUserID: "101"})
	f.fails(err, "duplicate_employee")
	_, err = f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, JoinDate: Date(2026, 1, 1)})
	f.fails(err, "name_required")

	upd, err := f.svc.UpdateEmployee(f.ctx, e.ID, EmployeeInput{Name: "Sara A. Khan", JoinDate: e.JoinDate, DepartmentID: dept, PayType: "daily", Version: e.Version})
	f.ok(err)
	if upd.Name != "Sara A. Khan" || upd.PayType != "daily" || upd.Version != e.Version+1 {
		t.Fatalf("unexpected update %+v", upd)
	}
	_, err = f.svc.UpdateEmployee(f.ctx, e.ID, EmployeeInput{Name: "Stale", JoinDate: e.JoinDate, Version: e.Version})
	f.fails(err, "version_conflict")

	list, err := f.svc.ListEmployees(f.ctx, f.company, "sara", "", 10)
	f.ok(err)
	if len(list) != 1 {
		t.Fatalf("search returned %d employees", len(list))
	}
	f.fails(f.svc.SetExit(f.ctx, e.ID, Date(2025, 1, 1)), "bad_exit_date")
	f.ok(f.svc.SetExit(f.ctx, e.ID, Date(2026, 12, 31)))
	got, err := f.svc.GetEmployee(f.ctx, e.ID)
	f.ok(err)
	if got.Status != "on_notice" || got.ExitDate == nil {
		t.Fatalf("exit not recorded: %+v", got)
	}
	f.ok(f.svc.DeleteEmployee(f.ctx, e.ID))
	_, err = f.svc.GetEmployee(f.ctx, e.ID)
	f.fails(err, "not_found")

	// A caller without the permission is refused.
	limited := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: f.company, Permissions: map[string]bool{PermEmployeeView: true}})
	_, err = f.svc.CreateEmployee(limited, EmployeeInput{CompanyID: f.company, Name: "X", JoinDate: Date(2026, 1, 1)})
	f.fails(err, "forbidden")

	// Every change is in the audit log, and creation is announced through the outbox.
	var audits, outbox int
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit.audit_log WHERE entity = 'hr.employee' AND entity_id = $1`, e.ID).Scan(&audits); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM core.outbox WHERE aggregate_id = $1 AND event_type = 'hr.employee.created'`, e.ID).Scan(&outbox)
	})
	if audits != 4 || outbox != 1 { // create, update, exit, delete
		t.Fatalf("audit rows %d (want 4), outbox events %d (want 1)", audits, outbox)
	}
}

// user creates a login and returns a context for it with the given permissions.
func (f *fixture) user(perms ...string) (uuid.UUID, context.Context) {
	f.t.Helper()
	uid := ids.New()
	if _, err := f.db.Owner.Exec(context.Background(), `INSERT INTO core.users (id, tenant_id, email, password_hash, full_name) VALUES ($1, $2, $3, 'x', 'Test User')`,
		uid, f.tenant, uid.String()+"@example.test"); err != nil {
		f.t.Fatal(err)
	}
	set := map[string]bool{}
	for _, p := range perms {
		set[p] = true
	}
	return uid, tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: f.company, UserID: uid, Permissions: set})
}

func TestSelfServiceAndSegregation(t *testing.T) {
	f := setup(t)
	shift := f.shift()
	staffUser, staff := f.user() // no HR permissions at all
	mgrUser, mgr := f.user(PermAttendanceApprove, PermLeaveApprove, PermEmployeeView)
	me, err := f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: "Staff", JoinDate: Date(2026, 1, 1), DefaultShiftID: shift, UserID: staffUser})
	f.ok(err)
	boss, err := f.svc.CreateEmployee(f.ctx, EmployeeInput{CompanyID: f.company, Name: "Manager", JoinDate: Date(2026, 1, 1), DefaultShiftID: shift, UserID: mgrUser})
	f.ok(err)
	other := f.employee("Someone else", Date(2026, 1, 1), shift, "")

	// Staff may punch for themselves; a back-dated web punch takes the server clock.
	res, err := f.svc.Punch(staff, PunchInput{CompanyID: f.company, EmployeeID: me.ID, Source: "web", At: at(1, 9, 0)})
	f.ok(err)
	var punched time.Time
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT punched_at FROM hr.attendance_logs WHERE id = $1`, res.ID).Scan(&punched)
	})
	if time.Since(punched) > time.Minute {
		t.Fatalf("a self-service web punch kept the client time %s", punched)
	}
	_, err = f.svc.Punch(staff, PunchInput{CompanyID: f.company, EmployeeID: other.ID, Source: "web"})
	f.fails(err, "forbidden")
	_, err = f.svc.Punch(staff, PunchInput{CompanyID: f.company, EmployeeID: me.ID, Source: "kiosk", DeviceID: "X"})
	f.fails(err, "forbidden")

	// A self-service manual punch keeps its time and waits; its author cannot approve it.
	manual, err := f.svc.Punch(staff, PunchInput{CompanyID: f.company, EmployeeID: me.ID, Source: "manual", At: at(1, 18, 0), Reason: "forgot"})
	f.ok(err)
	_, approver := f.user(PermAttendanceApprove)
	f.fails(f.svc.ReviewPunch(staff, manual.ID, true, ""), "forbidden")
	mine, err := f.svc.Punch(mgr, PunchInput{CompanyID: f.company, EmployeeID: boss.ID, Source: "manual", At: at(1, 18, 0), Reason: "forgot"})
	f.ok(err)
	f.fails(f.svc.ReviewPunch(mgr, mine.ID, true, ""), "self_approval")
	f.ok(f.svc.ReviewPunch(approver, mine.ID, true, ""))
	f.ok(f.svc.ReviewPunch(mgr, manual.ID, true, ""))

	// Own employee record and own attendance are visible; someone else's are not.
	_, err = f.svc.GetEmployee(staff, me.ID)
	f.ok(err)
	_, err = f.svc.GetEmployee(staff, other.ID)
	f.fails(err, "forbidden")
	_, err = f.svc.ListDays(staff, DayQuery{CompanyID: f.company, From: Date(2026, 12, 1), To: Date(2026, 12, 1), EmployeeID: me.ID})
	f.ok(err)
	_, err = f.svc.ListDays(staff, DayQuery{CompanyID: f.company, From: Date(2026, 12, 1), To: Date(2026, 12, 1)})
	f.fails(err, "forbidden")

	// Leave: staff ask for their own; nobody decides their own.
	lt, err := f.svc.CreateLeaveType(f.ctx, LeaveTypeInput{CompanyID: f.company, Code: "CL", Name: "Casual", IsPaid: true})
	f.ok(err)
	_, err = f.svc.RequestLeave(staff, LeaveRequestInput{CompanyID: f.company, EmployeeID: other.ID, LeaveTypeID: lt, From: Date(2026, 12, 8), To: Date(2026, 12, 8)})
	f.fails(err, "forbidden")
	own, err := f.svc.RequestLeave(mgr, LeaveRequestInput{CompanyID: f.company, EmployeeID: boss.ID, LeaveTypeID: lt, From: Date(2026, 12, 8), To: Date(2026, 12, 8)})
	f.ok(err)
	f.fails(f.svc.DecideLeave(mgr, own.ID, true), "self_approval")
	req, err := f.svc.RequestLeave(staff, LeaveRequestInput{CompanyID: f.company, EmployeeID: me.ID, LeaveTypeID: lt, From: Date(2026, 12, 9), To: Date(2026, 12, 9)})
	f.ok(err)
	f.fails(f.svc.DecideLeave(staff, req.ID, true), "forbidden")
	f.ok(f.svc.DecideLeave(mgr, req.ID, true))
	f.fails(f.svc.CancelLeave(staff, req.ID), "forbidden") // approved leave goes back only through an approver
	f.ok(f.svc.CancelLeave(mgr, req.ID))

	// Bank details need hr.employee.view_sensitive.
	if got, _ := f.svc.GetEmployee(mgr, me.ID); got.Bank != nil {
		t.Fatal("bank details shown without hr.employee.view_sensitive")
	}
}

func TestAttendanceSourcesAndComputation(t *testing.T) {
	f := setup(t)
	shift := f.shift()
	e := f.employee("Bilal", Date(2026, 1, 1), shift, "42")
	punch := func(in PunchInput) (PunchResult, error) {
		in.CompanyID, in.EmployeeID = f.company, e.ID
		return f.svc.Punch(f.ctx, in)
	}
	lat, lng := 24.8610, 67.0012 // about 35 m from the office
	farLat, farLng := 24.9000, 67.1000

	// Tuesday 1 December: web punch in, manual punch out waiting for approval.
	r, err := punch(PunchInput{Source: "web", At: at(1, 9, 5)})
	f.ok(err)
	if r.NeedsApproval || r.Duplicate {
		t.Fatalf("web punch: %+v", r)
	}
	r, err = punch(PunchInput{Source: "web", At: at(1, 9, 5).Add(20 * time.Second)})
	f.ok(err)
	if !r.Duplicate {
		t.Fatal("a second punch within 60 seconds should be dropped as a duplicate")
	}
	_, err = punch(PunchInput{Source: "manual", At: at(1, 18, 30)})
	f.fails(err, "reason_required")
	manual, err := punch(PunchInput{Source: "manual", At: at(1, 18, 30), Reason: "forgot to punch out"})
	f.ok(err)
	if !manual.NeedsApproval {
		t.Fatal("a manual punch must need approval")
	}

	n, err := f.svc.ComputeRange(f.ctx, f.company, Date(2026, 12, 1), Date(2026, 12, 1), nil)
	f.ok(err)
	if n != 1 {
		t.Fatalf("computed %d days, want 1", n)
	}
	d := f.day(e.ID, Date(2026, 12, 1))
	if d.Status != "present" || d.Worked != 0 || len(d.Flags) != 1 || d.Flags[0] != "missing_punch" {
		t.Fatalf("before approval the manual punch must not count: %+v", d)
	}
	f.ok(f.svc.ReviewPunch(f.hrCtx, manual.ID, true, "ok"))
	f.fails(f.svc.ReviewPunch(f.hrCtx, manual.ID, true, "again"), "already_reviewed")
	_, err = f.svc.ComputeRange(f.ctx, f.company, Date(2026, 12, 1), Date(2026, 12, 1), []uuid.UUID{e.ID})
	f.ok(err)
	d = f.day(e.ID, Date(2026, 12, 1))
	// 09:05 → 18:30 = 565 minutes − 60 break = 505; 25 over the shift is below the 30-minute minimum.
	if d.Worked != 505 || d.Late != 0 || d.OT != 0 || len(d.Flags) != 0 {
		t.Fatalf("after approval: %+v", d)
	}

	// Wednesday 2 December: mobile in inside the geofence, mobile out outside it (rejected).
	_, err = punch(PunchInput{Source: "mobile", At: at(2, 9, 0)})
	f.fails(err, "location_required")
	r, err = punch(PunchInput{Source: "mobile", At: at(2, 9, 0), Lat: &lat, Lng: &lng})
	f.ok(err)
	if r.NeedsApproval {
		t.Fatal("a punch inside the geofence needs no approval")
	}
	far, err := punch(PunchInput{Source: "mobile", At: at(2, 20, 0), Lat: &farLat, Lng: &farLng})
	f.ok(err)
	if !far.NeedsApproval || len(far.Flags) != 1 || far.Flags[0] != "outside_geofence" {
		t.Fatalf("a punch outside the geofence must be flagged: %+v", far)
	}
	f.ok(f.svc.ReviewPunch(f.hrCtx, far.ID, false, "not at work"))

	// Kiosk: refused until the tablet is registered.
	_, err = punch(PunchInput{Source: "kiosk", At: at(2, 18, 45), DeviceID: "TAB-1"})
	f.fails(err, "device_not_registered")
	f.ok(f.svc.RegisterDevice(f.ctx, f.company, f.branch, "TAB-1", "kiosk", "Gate tablet"))
	_, err = punch(PunchInput{Source: "kiosk", At: at(2, 18, 45), DeviceID: "TAB-1"})
	f.ok(err)
	_, err = punch(PunchInput{Source: "telepathy", At: at(2, 19, 0)})
	f.fails(err, "bad_source")

	// Thursday 3 December: biometric import with a duplicate row and an unknown device user.
	rows := []BiometricRow{
		{DeviceUserID: "42", At: at(3, 9, 30)}, {DeviceUserID: "42", At: at(3, 9, 30).Add(10 * time.Second)},
		{DeviceUserID: "42", At: at(3, 17, 0)}, {DeviceUserID: "999", At: at(3, 9, 0)},
	}
	imp, err := f.svc.ImportBiometric(f.ctx, f.company, "ZK-1", rows)
	f.ok(err)
	if imp.Imported != 2 || imp.Duplicates != 1 || len(imp.UnknownUsers) != 1 || imp.UnknownUsers[0] != "999" {
		t.Fatalf("import result %+v", imp)
	}
	again, err := f.svc.ImportBiometric(f.ctx, f.company, "ZK-1", rows)
	f.ok(err)
	if again.Imported != 0 || again.Duplicates != 3 {
		t.Fatalf("importing the same file twice must add nothing: %+v", again)
	}

	// Friday 4 December is a holiday, Sunday 6 December the weekly off, Saturday 5 no punches.
	_, err = f.svc.AddHoliday(f.ctx, HolidayInput{CompanyID: f.company, Date: Date(2026, 12, 4), Name: "Founders day"})
	f.ok(err)
	n, err = f.svc.ComputeRange(f.ctx, f.company, Date(2026, 12, 1), Date(2026, 12, 6), nil)
	f.ok(err)
	if n != 6 {
		t.Fatalf("computed %d days, want 6", n)
	}
	d2 := f.day(e.ID, Date(2026, 12, 2))
	// 09:00 → 18:45 = 585 − 60 = 525 worked; 45 minutes overtime; the rejected 20:00 punch is ignored.
	if d2.Worked != 525 || d2.OT != 45 || d2.Status != "present" {
		t.Fatalf("2 December: %+v", d2)
	}
	d3 := f.day(e.ID, Date(2026, 12, 3))
	// 09:30 → 17:00: 20 minutes late after grace, 50 minutes early after grace, 390 worked.
	if d3.Late != 20 || d3.Early != 50 || d3.Worked != 390 {
		t.Fatalf("3 December: %+v", d3)
	}
	for day, want := range map[int]string{4: "holiday", 5: "absent", 6: "weekly_off"} {
		if got := f.day(e.ID, Date(2026, 12, day)).Status; got != want {
			t.Fatalf("%d December is %s, want %s", day, got, want)
		}
	}

	// A hand correction survives a recompute; a locked day refuses corrections.
	f.fails(f.svc.OverrideDay(f.ctx, DayOverride{CompanyID: f.company, EmployeeID: e.ID, Date: Date(2026, 12, 5), Status: "present", Worked: 480}), "reason_required")
	f.ok(f.svc.OverrideDay(f.ctx, DayOverride{CompanyID: f.company, EmployeeID: e.ID, Date: Date(2026, 12, 5), Status: "present", Worked: 480, Reason: "worked off-site"}))
	_, err = f.svc.ComputeRange(f.ctx, f.company, Date(2026, 12, 5), Date(2026, 12, 5), nil)
	f.ok(err)
	if d5 := f.day(e.ID, Date(2026, 12, 5)); d5.Status != "present" || d5.Worked != 480 {
		t.Fatalf("the correction was overwritten: %+v", d5)
	}
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		return SetLockedTx(ctx, tx, f.company, []uuid.UUID{e.ID}, Date(2026, 12, 1), Date(2026, 12, 6), true)
	})
	f.fails(f.svc.OverrideDay(f.ctx, DayOverride{CompanyID: f.company, EmployeeID: e.ID, Date: Date(2026, 12, 3), Status: "absent", Reason: "x"}), "attendance_locked")
	_, err = punch(PunchInput{Source: "web", At: at(3, 21, 0)})
	f.ok(err)
	_, err = f.svc.ComputeRange(f.ctx, f.company, Date(2026, 12, 3), Date(2026, 12, 3), nil)
	f.ok(err)
	if got := f.day(e.ID, Date(2026, 12, 3)); got.Worked != 390 || !got.Locked {
		t.Fatalf("a locked day must not change: %+v", got)
	}

	// Raw punches cannot be changed, even by the table owner.
	if _, err := f.db.Owner.Exec(context.Background(), `UPDATE hr.attendance_logs SET punched_at = now() WHERE employee_id = $1`, e.ID); err == nil {
		t.Fatal("attendance logs must be append-only")
	}
}

func TestRosterAndNightShiftInDatabase(t *testing.T) {
	f := setup(t)
	night, err := f.svc.CreateShift(f.ctx, ShiftInput{CompanyID: f.company, Code: "N", Name: "Night", Start: "22:00", End: "06:00", OT: OTRules{Allowed: true, MinMinutes: 30}})
	f.ok(err)
	e := f.employee("Guard", Date(2026, 1, 1), f.shift(), "")
	// Rotation: night shift Tuesday and Wednesday, Thursday off.
	n, err := f.svc.GenerateRotation(f.ctx, RotationInput{CompanyID: f.company, EmployeeIDs: []uuid.UUID{e.ID}, From: Date(2026, 12, 1), To: Date(2026, 12, 3), Pattern: []uuid.UUID{night, night, uuid.Nil}})
	f.ok(err)
	if n != 3 {
		t.Fatalf("rotation wrote %d rows", n)
	}
	for _, p := range []time.Time{at(1, 22, 0), at(2, 7, 0), at(2, 22, 10), at(3, 6, 0)} {
		_, err := f.svc.Punch(f.ctx, PunchInput{CompanyID: f.company, EmployeeID: e.ID, Source: "web", At: p})
		f.ok(err)
	}
	_, err = f.svc.ComputeRange(f.ctx, f.company, Date(2026, 12, 1), Date(2026, 12, 3), nil)
	f.ok(err)
	d1, d2, d3 := f.day(e.ID, Date(2026, 12, 1)), f.day(e.ID, Date(2026, 12, 2)), f.day(e.ID, Date(2026, 12, 3))
	if d1.Worked != 540 || d1.OT != 60 || d1.Status != "present" {
		t.Fatalf("night 1: %+v", d1)
	}
	if d2.Worked != 470 || d2.Late != 10 || d2.OT != 0 {
		t.Fatalf("night 2: %+v", d2)
	}
	if d3.Status != "weekly_off" || d3.Worked != 0 {
		t.Fatalf("rostered day off: %+v", d3)
	}
}

func TestLeaveAccrualAndBalance(t *testing.T) {
	f := setup(t)
	shift := f.shift()
	e := f.employee("Hina", Date(2026, 1, 1), shift, "")
	joiner := f.employee("New Joiner", Date(2027, 3, 10), shift, "")
	annual, err := f.svc.CreateLeaveType(f.ctx, LeaveTypeInput{CompanyID: f.company, Code: "ANNUAL", Name: "Annual leave", IsPaid: true,
		Policy: LeavePolicy{Accrual: "monthly", DaysPerYear: decimal.NewFromInt(12), CarryForwardMax: decimal.NewFromInt(5), Encashable: true, MaxConsecutive: 10}})
	f.ok(err)
	sick, err := f.svc.CreateLeaveType(f.ctx, LeaveTypeInput{CompanyID: f.company, Code: "SICK", Name: "Sick leave", IsPaid: true,
		Policy: LeavePolicy{Accrual: "yearly_upfront", DaysPerYear: decimal.NewFromInt(10)}})
	f.ok(err)
	unpaid, err := f.svc.CreateLeaveType(f.ctx, LeaveTypeInput{CompanyID: f.company, Code: "LWP", Name: "Leave without pay"})
	f.ok(err)
	_, err = f.svc.CreateLeaveType(f.ctx, LeaveTypeInput{CompanyID: f.company, Code: "BAD", Name: "Bad", Policy: LeavePolicy{Accrual: "monthly"}})
	f.fails(err, "days_per_year_required")

	bal := func(emp, typ uuid.UUID, year int) LeaveBalance {
		t.Helper()
		list, err := f.svc.Balances(f.ctx, emp, year)
		f.ok(err)
		for _, b := range list {
			if b.LeaveTypeID == typ {
				return b
			}
		}
		return LeaveBalance{}
	}
	eq := func(what string, got decimal.Decimal, want string) {
		t.Helper()
		if !got.Equal(decimal.RequireFromString(want)) {
			t.Fatalf("%s = %s, want %s", what, got, want)
		}
	}

	// January: one day of annual leave, all ten sick days upfront.
	_, err = f.svc.AccrueMonth(f.ctx, f.company, Date(2027, 1, 1))
	f.ok(err)
	eq("annual after January", bal(e.ID, annual, 2027).Balance, "1")
	eq("sick upfront", bal(e.ID, sick, 2027).Balance, "10")
	// Running the same month again changes nothing.
	n, err := f.svc.AccrueMonth(f.ctx, f.company, Date(2027, 1, 1))
	f.ok(err)
	if n != 0 {
		t.Fatalf("second accrual of the same month changed %d balances", n)
	}
	eq("annual after January twice", bal(e.ID, annual, 2027).Balance, "1")
	// February was skipped; March catches up. The March joiner gets March only, and sick leave prorated.
	_, err = f.svc.AccrueMonth(f.ctx, f.company, Date(2027, 3, 1))
	f.ok(err)
	eq("annual after March", bal(e.ID, annual, 2027).Balance, "3")
	eq("joiner annual", bal(joiner.ID, annual, 2027).Balance, "1")
	eq("joiner sick, prorated from March", bal(joiner.ID, sick, 2027).Balance, "8.33")

	// Wednesday 10 March is a holiday: Monday–Friday is 4 working days, more than the balance of 3.
	_, err = f.svc.AddHoliday(f.ctx, HolidayInput{CompanyID: f.company, Date: Date(2027, 3, 10), Name: "Holiday"})
	f.ok(err)
	req := func(typ uuid.UUID, from, to time.Time, half bool) (LeaveRequest, error) {
		return f.svc.RequestLeave(f.ctx, LeaveRequestInput{CompanyID: f.company, EmployeeID: e.ID, LeaveTypeID: typ, From: from, To: to, HalfDay: half})
	}
	_, err = req(annual, Date(2027, 3, 8), Date(2027, 3, 12), false)
	f.fails(err, "insufficient_leave_balance")
	_, err = req(annual, Date(2027, 3, 7), Date(2027, 3, 7), false) // a Sunday
	f.fails(err, "no_working_days")
	_, err = req(annual, Date(2027, 12, 30), Date(2028, 1, 2), false)
	f.fails(err, "crosses_year")
	r1, err := req(annual, Date(2027, 3, 8), Date(2027, 3, 9), false)
	f.ok(err)
	eq("days requested", r1.Days, "2")
	_, err = req(sick, Date(2027, 3, 9), Date(2027, 3, 11), false)
	f.fails(err, "leave_overlap")
	// Two days are already requested, so only one more can be asked for.
	_, err = req(annual, Date(2027, 3, 15), Date(2027, 3, 16), false)
	f.fails(err, "insufficient_leave_balance")

	f.ok(f.svc.DecideLeave(f.ctx, r1.ID, true))
	f.fails(f.svc.DecideLeave(f.ctx, r1.ID, true), "bad_status")
	b := bal(e.ID, annual, 2027)
	eq("taken", b.Taken, "2")
	eq("balance after approval", b.Balance, "1")
	if got := f.day(e.ID, Date(2027, 3, 8)).Status; got != "leave" {
		t.Fatalf("8 March is %s, want leave", got)
	}

	// Half-day leave and unpaid leave.
	h, err := req(annual, Date(2027, 3, 15), Date(2027, 3, 15), true)
	f.ok(err)
	eq("half day", h.Days, "0.5")
	f.ok(f.svc.DecideLeave(f.ctx, h.ID, true))
	eq("balance after half day", bal(e.ID, annual, 2027).Balance, "0.5")
	u, err := req(unpaid, Date(2027, 3, 22), Date(2027, 3, 23), false)
	f.ok(err)
	f.ok(f.svc.DecideLeave(f.ctx, u.ID, true))
	if got := f.day(e.ID, Date(2027, 3, 22)).Status; got != "unpaid_leave" {
		t.Fatalf("22 March is %s, want unpaid_leave", got)
	}
	rej, err := req(sick, Date(2027, 3, 29), Date(2027, 3, 29), false)
	f.ok(err)
	f.ok(f.svc.DecideLeave(f.ctx, rej.ID, false))
	eq("sick untouched by a rejected request", bal(e.ID, sick, 2027).Balance, "10")

	// Cancelling approved leave gives the days back and the day becomes absent again.
	f.ok(f.svc.CancelLeave(f.ctx, r1.ID))
	eq("balance after cancel", bal(e.ID, annual, 2027).Balance, "2.5")
	if got := f.day(e.ID, Date(2027, 3, 8)).Status; got != "absent" {
		t.Fatalf("8 March is %s after cancel, want absent", got)
	}
	f.fails(f.svc.CancelLeave(f.ctx, r1.ID), "bad_status")

	// Leave on days locked by payroll cannot be approved.
	lk, err := req(annual, Date(2027, 3, 24), Date(2027, 3, 24), false)
	f.ok(err)
	_, err = f.svc.ComputeRange(f.ctx, f.company, Date(2027, 3, 24), Date(2027, 3, 24), nil)
	f.ok(err)
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		return SetLockedTx(ctx, tx, f.company, []uuid.UUID{e.ID}, Date(2027, 3, 24), Date(2027, 3, 24), true)
	})
	f.fails(f.svc.DecideLeave(f.ctx, lk.ID, true), "attendance_locked")
	f.ok(f.svc.CancelLeave(f.ctx, lk.ID))

	// Encashment: only encashable types, only up to the balance.
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := EncashTx(ctx, tx, e.ID, sick, 2027, decimal.NewFromInt(1)); apperr.Code(err) != "not_encashable" {
			t.Fatalf("sick leave must not be encashable: %v", err)
		}
		if err := EncashTx(ctx, tx, e.ID, annual, 2027, decimal.NewFromInt(5)); apperr.Code(err) != "insufficient_leave_balance" {
			t.Fatalf("encashing more than the balance must fail: %v", err)
		}
		return EncashTx(ctx, tx, e.ID, annual, 2027, decimal.NewFromInt(1))
	})
	b = bal(e.ID, annual, 2027)
	eq("encashed", b.Encashed, "1")
	eq("balance after encashment", b.Balance, "1.5")

	// Year end: 12 accrued − 0.5 taken − 1 encashed = 10.5; 5 carry forward, 5.5 lapse.
	_, err = f.svc.AccrueMonth(f.ctx, f.company, Date(2027, 12, 1))
	f.ok(err)
	b = bal(e.ID, annual, 2027)
	eq("accrued for the year", b.Accrued, "12")
	eq("balance before year end", b.Balance, "10.5")
	f.ok(f.svc.YearEnd(f.ctx, f.company, 2027))
	f.ok(f.svc.YearEnd(f.ctx, f.company, 2027)) // safe to repeat
	b = bal(e.ID, annual, 2027)
	eq("lapsed", b.Lapsed, "5.5")
	eq("closing balance", b.Balance, "5")
	eq("next year opening", bal(e.ID, annual, 2028).Opening, "5")
	eq("sick leave does not carry forward", bal(e.ID, sick, 2028).Opening, "0")
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		days, err := EncashableBalanceTx(ctx, tx, e.ID, 2028)
		eq("encashable days next year", days, "5")
		return err
	})
}
