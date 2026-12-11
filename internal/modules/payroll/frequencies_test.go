package payroll

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// kit builds the payroll fixture on a testkit company (Cash and Bank 100,000 each), so the
// invariants can be checked after posting.
func kit(t *testing.T) (*testkit.Fixture, *fixture) {
	t.Helper()
	k := testkit.StandardCompany(t)
	f := &fixture{t: t, db: testdb.Get(t), ctx: k.Ctx, svc: &Service{Pool: k.Pool}, hr: &hr.Service{Pool: k.Pool}, tenant: k.TenantID, company: k.CompanyID}
	f.checkerID, f.posterID = ids.New(), ids.New()
	f.checker = tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: k.TenantID, CompanyID: k.CompanyID, UserID: f.checkerID})
	f.poster = tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: k.TenantID, CompanyID: k.CompanyID, UserID: f.posterID})
	return k, f
}

func (f *fixture) payGroup(code, frequency string, cal Calendar) uuid.UUID {
	f.t.Helper()
	id, err := f.svc.CreatePayGroup(f.ctx, PayGroupInput{CompanyID: f.company, Code: code, Frequency: frequency, Calendar: cal})
	f.ok(err)
	return id
}

func (f *fixture) employeeIn(group uuid.UUID, name, payType string) hr.Employee {
	f.t.Helper()
	e, err := f.hr.CreateEmployee(f.ctx, hr.EmployeeInput{CompanyID: f.company, Name: name, JoinDate: hr.Date(2025, 1, 1), PayGroupID: group, PayType: payType})
	f.ok(err)
	return e
}

func (f *fixture) runFor(group uuid.UUID, from, to time.Time) (Run, error) {
	return f.svc.CreateRun(f.ctx, RunInput{CompanyID: f.company, PayGroupID: group, PeriodStart: from, PeriodEnd: to})
}

func jan(day int) time.Time { return hr.Date(2027, 1, day) }

func samePeriod(t *testing.T, what string, p PayPeriod, start, end time.Time) {
	t.Helper()
	if !p.Start.Equal(start) || !p.End.Equal(end) {
		t.Fatalf("%s: %s – %s, want %s – %s", what, p.Start.Format("2006-01-02"), p.End.Format("2006-01-02"), start.Format("2006-01-02"), end.Format("2006-01-02"))
	}
}

// TestPayGroupCalendars generates the periods of every frequency (docs/12 §4.3): month boundaries
// with a start day, the semi-monthly split, biweekly and weekly periods from an anchor, cut-off
// and pay day.
func TestPayGroupCalendars(t *testing.T) {
	var none Calendar
	samePeriod(t, "monthly", none.PeriodOf("monthly", jan(15)), jan(1), jan(31))
	p := none.PeriodOf("monthly", hr.Date(2027, 2, 10))
	samePeriod(t, "monthly February", p, hr.Date(2027, 2, 1), hr.Date(2027, 2, 28))
	if p.Days != 28 || !p.Cutoff.Equal(p.End) || !p.PayDate.Equal(p.End) {
		t.Fatalf("default cut-off and pay day are the period end: %+v", p)
	}
	from26 := Calendar{StartDay: 26, CutoffDays: 5, PayDayOffset: 3}
	p = from26.PeriodOf("monthly", hr.Date(2027, 2, 10))
	samePeriod(t, "monthly from the 26th", p, jan(26), hr.Date(2027, 2, 25))
	if !p.Cutoff.Equal(hr.Date(2027, 2, 20)) || !p.PayDate.Equal(hr.Date(2027, 2, 28)) || p.Days != 31 {
		t.Fatalf("cut-off and pay day: %+v", p)
	}
	samePeriod(t, "monthly from the 26th, on the 26th", from26.PeriodOf("monthly", hr.Date(2027, 2, 26)), hr.Date(2027, 2, 26), hr.Date(2027, 3, 25))

	semi := none.Periods("semi_monthly", jan(1), 4)
	samePeriod(t, "semi-monthly 1", semi[0], jan(1), jan(15))
	samePeriod(t, "semi-monthly 2", semi[1], jan(16), jan(31))
	samePeriod(t, "semi-monthly 3", semi[2], hr.Date(2027, 2, 1), hr.Date(2027, 2, 15))
	samePeriod(t, "semi-monthly 4", semi[3], hr.Date(2027, 2, 16), hr.Date(2027, 2, 28))
	if semi[1].Days != 16 || semi[3].Days != 13 {
		t.Fatalf("semi-monthly lengths %d and %d", semi[1].Days, semi[3].Days)
	}
	samePeriod(t, "semi-monthly split on the 10th", Calendar{SplitDay: 10}.PeriodOf("semi_monthly", jan(11)), jan(11), jan(31))

	bi := Calendar{AnchorDate: "2027-01-04"}
	samePeriod(t, "biweekly before the anchor", bi.PeriodOf("biweekly", jan(1)), hr.Date(2026, 12, 21), jan(3))
	samePeriod(t, "biweekly", bi.PeriodOf("biweekly", jan(17)), jan(4), jan(17))
	samePeriod(t, "biweekly next", bi.PeriodOf("biweekly", jan(18)), jan(18), jan(31))
	// The default anchor is a Monday (2024-01-01): weekly periods run Monday to Sunday.
	week := none.Periods("weekly", jan(6), 3)
	samePeriod(t, "weekly", week[0], jan(4), jan(10))
	samePeriod(t, "weekly next", week[2], jan(18), jan(24))
	if week[0].Start.Weekday() != time.Monday {
		t.Fatalf("weekly periods start on %s", week[0].Start.Weekday())
	}
	samePeriod(t, "daily", none.PeriodOf("daily", jan(9)), jan(9), jan(9))

	for _, bad := range []Calendar{{StartDay: 29}, {SplitDay: 28}, {AnchorDate: "4 Jan"}, {CutoffDays: -1}, {PayDayOffset: 40}} {
		if err := bad.Validate(); apperr.Code(err) != "bad_calendar" {
			t.Fatalf("calendar %+v: got %v", bad, err)
		}
	}
}

// TestPayFrequenciesAndPayTypes pays a semi-monthly, a biweekly and a weekly pay group, each on its
// own calendar, with salaried, commission-free contract and period-salaried employees, and checks
// periods, variables, amounts and journals. An employee whose pay type does not fit the group's
// calendar gets a payslip error.
func TestPayFrequenciesAndPayTypes(t *testing.T) {
	k, f := kit(t)
	basic := c("BASIC", KindEarning, CalcFixed, "", true, "", 1)
	lop := c("LOP", KindDeduct, CalcFormula, "round(BASIC * LOP_DAYS / PERIOD_DAYS, 2)", true, acct.RoleSalaryExpense, 2)
	fee := c("CONTRACT_FEE", KindEarning, CalcInput, "", true, "", 1)
	f.components(basic, lop, fee)
	periodic := f.structure("PERIODIC", basic, lop)
	contract := f.structure("CONTRACT", fee)

	semi := f.payGroup("SEMI", "semi_monthly", Calendar{CutoffDays: 2, PayDayOffset: 5})
	biweekly := f.payGroup("BIWEEK", "biweekly", Calendar{AnchorDate: "2027-01-04"})
	weekly := f.payGroup("WEEK", "weekly", Calendar{})
	clash := f.payGroup("CLASH", "weekly", Calendar{})
	if _, err := f.svc.CreatePayGroup(f.ctx, PayGroupInput{CompanyID: f.company, Code: "BAD", Frequency: "monthly", Calendar: Calendar{StartDay: 31}}); apperr.Code(err) != "bad_calendar" {
		t.Fatalf("a bad calendar: got %v", err)
	}
	groups, err := f.svc.ListPayGroups(f.ctx, f.company, "", 100)
	f.ok(err)
	for _, g := range groups {
		if g.Code == "SEMI" && (g.Calendar.CutoffDays != 2 || g.Calendar.PayDayOffset != 5) {
			t.Fatalf("stored calendar %+v", g.Calendar)
		}
	}

	hina := f.employeeIn(semi, "Hina Semi", "semi_monthly")
	bilal := f.employeeIn(biweekly, "Bilal Biweekly", "biweekly")
	waqar := f.employeeIn(weekly, "Waqar Weekly", "weekly")
	zara := f.employeeIn(weekly, "Zara Contract", "contract")
	misfit := f.employeeIn(clash, "Mona Monthly", "monthly")
	f.salary(hina.ID, periodic, hr.Date(2026, 12, 1), "0", map[string]string{"BASIC": "30000"})
	f.salary(bilal.ID, periodic, hr.Date(2026, 12, 1), "0", map[string]string{"BASIC": "20000"})
	f.salary(waqar.ID, periodic, hr.Date(2026, 12, 1), "0", map[string]string{"BASIC": "12000"})
	f.salary(zara.ID, contract, hr.Date(2026, 12, 1), "0", nil)
	f.salary(misfit.ID, periodic, hr.Date(2026, 12, 1), "0", map[string]string{"BASIC": "50000"})
	// January 2027: Sundays 3, 10, 17, 24, 31 are off. Hina and Bilal are absent on the 12th.
	f.attendance(hina.ID, 2027, 1, map[int]string{12: "absent"}, nil, nil)
	f.attendance(bilal.ID, 2027, 1, map[int]string{12: "absent"}, nil, nil)
	f.attendance(waqar.ID, 2027, 1, nil, nil, nil)
	f.attendance(misfit.ID, 2027, 1, nil, nil, nil)
	f.ok(f.svc.AddInput(f.ctx, InputEntry{CompanyID: f.company, EmployeeID: zara.ID, Code: "CONTRACT_FEE", Amount: dd("25000"), Date: jan(8), Note: "Week 1 deliverable"}))
	f.ok(f.svc.AddInput(f.ctx, InputEntry{CompanyID: f.company, EmployeeID: zara.ID, Code: "CONTRACT_FEE", Amount: dd("9000"), Date: jan(15), Note: "Week 2 deliverable"}))

	// Semi-monthly: the calendar has two periods a month; a run must be one of them.
	periods, err := f.svc.PayGroupPeriods(f.ctx, f.company, semi, jan(1), 4)
	f.ok(err)
	samePeriod(t, "SEMI period 1", periods[0], jan(1), jan(15))
	samePeriod(t, "SEMI period 4", periods[3], hr.Date(2027, 2, 16), hr.Date(2027, 2, 28))
	if !periods[0].Cutoff.Equal(jan(13)) || !periods[0].PayDate.Equal(jan(20)) || periods[0].RunID != nil {
		t.Fatalf("SEMI period 1: %+v", periods[0])
	}
	if _, err := f.runFor(semi, jan(1), jan(31)); apperr.Code(err) != "off_calendar" {
		t.Fatalf("a month in a semi-monthly calendar: got %v", err)
	}
	r1, err := f.runFor(semi, jan(1), time.Time{}) // the period comes from the calendar
	f.ok(err)
	samePeriod(t, "SEMI run 1", PayPeriod{Start: r1.PeriodStart, End: r1.PeriodEnd}, jan(1), jan(15))
	r1 = f.through(r1)
	p, l := f.slip(r1.ID, hina.ID)
	eq(t, "Hina first half basic", l["BASIC"], "30000")
	eq(t, "Hina first half unpaid day", l["LOP"], "2000") // 30,000 × 1 / 15
	eq(t, "Hina first half net", p.Net, "28000")
	if p.Vars["PERIOD_DAYS"] != "15" || p.Vars["PAID_DAYS"] != "14" || p.Vars["PERIODS_LEFT"] != "11" {
		t.Fatalf("Hina first half variables %v", p.Vars)
	}
	dr, _ := f.journalRole(r1.JournalID, acct.RoleSalaryExpense)
	eq(t, "SEMI run 1 salary expense", dr, "28000")
	_, cr := f.journalRole(r1.JournalID, acct.RoleSalaryPayable)
	eq(t, "SEMI run 1 salary payable", cr, "28000")
	r2, err := f.runFor(semi, jan(16), time.Time{})
	f.ok(err)
	samePeriod(t, "SEMI run 2", PayPeriod{Start: r2.PeriodStart, End: r2.PeriodEnd}, jan(16), jan(31))
	r2 = f.through(r2)
	p, _ = f.slip(r2.ID, hina.ID)
	eq(t, "Hina second half net", p.Net, "30000")
	if p.Vars["PERIOD_DAYS"] != "16" || p.Vars["PERIODS_LEFT"] != "10" {
		t.Fatalf("Hina second half variables %v", p.Vars)
	}
	periods, err = f.svc.PayGroupPeriods(f.ctx, f.company, semi, jan(1), 3)
	f.ok(err)
	if periods[0].RunNo != r1.DocNo || periods[1].RunNo != r2.DocNo || periods[1].RunStatus != StatusPosted || periods[2].RunID != nil {
		t.Fatalf("periods with their runs: %+v", periods)
	}

	// Biweekly: fourteen days from the anchor Monday, 4 January.
	rb, err := f.runFor(biweekly, jan(10), time.Time{})
	f.ok(err)
	samePeriod(t, "BIWEEK run", PayPeriod{Start: rb.PeriodStart, End: rb.PeriodEnd}, jan(4), jan(17))
	if _, err := f.runFor(biweekly, jan(4), jan(10)); apperr.Code(err) != "off_calendar" {
		t.Fatalf("a week in a biweekly calendar: got %v", err)
	}
	rb = f.through(rb)
	p, l = f.slip(rb.ID, bilal.ID)
	eq(t, "Bilal unpaid day", l["LOP"], "1428.57") // 20,000 / 14
	eq(t, "Bilal net", p.Net, "18571.43")
	if p.Vars["PERIOD_DAYS"] != "14" || p.Vars["PERIODS_LEFT"] != "11" { // 164 days left in the tax year / 14
		t.Fatalf("Bilal variables %v", p.Vars)
	}

	// Weekly, without an explicit calendar: Monday to Sunday. The contractor's fee is an input,
	// paid in the run whose period covers its date; next week's fee waits.
	rw, err := f.runFor(weekly, jan(6), time.Time{})
	f.ok(err)
	samePeriod(t, "WEEK run", PayPeriod{Start: rw.PeriodStart, End: rw.PeriodEnd}, jan(4), jan(10))
	rw = f.through(rw)
	p, _ = f.slip(rw.ID, waqar.ID)
	eq(t, "Waqar net", p.Net, "12000")
	if p.Vars["PERIOD_DAYS"] != "7" || p.Vars["PERIODS_LEFT"] != "24" { // 171 days left / 7
		t.Fatalf("Waqar variables %v", p.Vars)
	}
	p, l = f.slip(rw.ID, zara.ID)
	eq(t, "Zara contract fee", l["CONTRACT_FEE"], "25000")
	eq(t, "Zara net", p.Net, "25000")
	eq(t, "WEEK run net", rw.Net, "37000")
	dr, _ = f.journalRole(rw.JournalID, acct.RoleSalaryExpense)
	eq(t, "WEEK run salary expense", dr, "37000")
	eq(t, "Zara's next fee is still pending", f.scalar(`SELECT coalesce(sum(amount), 0) FROM payroll.inputs WHERE employee_id = $1 AND NOT consumed`, zara.ID), "9000")
	rw2, err := f.runFor(weekly, jan(11), time.Time{})
	f.ok(err)
	rw2 = f.through(rw2)
	p, _ = f.slip(rw2.ID, zara.ID)
	eq(t, "Zara week 2", p.Net, "9000")

	// A monthly-paid employee in a weekly group cannot be paid: the payslip says why.
	rc, err := f.runFor(clash, jan(4), time.Time{})
	f.ok(err)
	rc, err = f.svc.Compute(f.ctx, rc.ID)
	f.ok(err)
	if rc.ErrorCount != 1 {
		t.Fatalf("clash run errors %d", rc.ErrorCount)
	}
	slips, err := f.svc.ListPayslips(f.ctx, rc.ID, "", 10)
	f.ok(err)
	if len(slips) != 1 || !strings.Contains(slips[0].Error, "pay type monthly does not match the pay group's weekly calendar") {
		t.Fatalf("clash payslip %+v", slips)
	}
	if err := f.svc.Approve(f.checker, rc.ID); apperr.Code(err) != "run_has_errors" {
		t.Fatalf("approving a run with errors: got %v", err)
	}

	// The calendar over HTTP.
	h := f.svc.Routes()
	req := httptest.NewRequest(http.MethodGet, "/pay-groups/"+biweekly.String()+"/periods?from=2027-01-01&count=3", nil).WithContext(f.ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"start":"2026-12-21T00:00:00Z"`) || !strings.Contains(rec.Body.String(), `"run_no":"`+rb.DocNo+`"`) {
		t.Fatalf("GET periods: %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/pay-groups/"+biweekly.String()+"/periods?count=61", nil).WithContext(f.ctx)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity && rec.Code != http.StatusBadRequest {
		t.Fatalf("61 periods: %d %s", rec.Code, rec.Body.String())
	}
	k.AssertInvariants()
}
