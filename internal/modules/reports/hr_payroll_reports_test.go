package reports

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/modules/payroll"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// hrRepDay overrides one attendance day.
type hrRepDay struct {
	status     string
	worked, ot int
	mult       string
	late       int
}

// hrRepAttendance writes a month of computed attendance: Sundays off, other days present for
// 480 minutes, except the days given.
func hrRepAttendance(f *testkit.Fixture, emp uuid.UUID, year int, month time.Month, days map[int]hrRepDay) {
	f.T.Helper()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		last := hr.Date(year, month, 1).AddDate(0, 1, -1).Day()
		for day := 1; day <= last; day++ {
			date := hr.Date(year, month, day)
			x := hrRepDay{status: "present", worked: 480, mult: "1"}
			if date.Weekday() == time.Sunday {
				x = hrRepDay{status: "weekly_off", mult: "1"}
			}
			if o, ok := days[day]; ok {
				x = o
				if x.mult == "" {
					x.mult = "1"
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO hr.attendance_days (tenant_id, company_id, employee_id, work_date, worked_minutes, ot_minutes, ot_multiplier, late_minutes, status)
				VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8, $9)`, f.TenantID, f.CompanyID, emp, date, x.worked, x.ot, x.mult, x.late, x.status); err != nil {
				return err
			}
		}
		return nil
	})
}

func hrRepRun[T any](t *testing.T, s *Service, ctx context.Context, id string, p Params) Page[T] {
	t.Helper()
	res, err := s.RunPage(ctx, id, p, PageReq{Limit: 100})
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	page, ok := res.(Page[T])
	if !ok {
		t.Fatalf("%s returned %T", id, res)
	}
	return page
}

// hrRepOK returns v or panics (a (value, error) call cannot sit next to t in an argument list);
// the panic fails the test with the error.
func hrRepOK[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func hrRepAs(f *testkit.Fixture) context.Context {
	return tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: ids.New()})
}

// hrRepPayroll is a small company: two departments, four employees (one joins and one leaves in
// January 2027), December and January attendance, leave balances, and December and January
// payroll runs posted.
type hrRepPayroll struct {
	f                       *testkit.Fixture
	sara, daud, jamil, erum hr.Employee
	adm, prd, annual        uuid.UUID
	dec, jan                payroll.Run
}

func hrRepSeed(t *testing.T) *hrRepPayroll {
	f := testkit.StandardCompany(t)
	hs, ps := &hr.Service{Pool: f.Pool}, &payroll.Service{Pool: f.Pool}
	x := &hrRepPayroll{f: f}
	x.adm = hrRepOK(hs.CreateDepartment(f.Ctx, hr.OrgUnitInput{CompanyID: f.CompanyID, Code: "ADM", Name: "Admin"}))
	x.prd = hrRepOK(hs.CreateDepartment(f.Ctx, hr.OrgUnitInput{CompanyID: f.CompanyID, Code: "PRD", Name: "Production"}))
	group := hrRepOK(ps.CreatePayGroup(f.Ctx, payroll.PayGroupInput{CompanyID: f.CompanyID, Code: "MONTHLY", Frequency: "monthly"}))
	emp := func(name string, dept, grp uuid.UUID, join time.Time, payType string) hr.Employee {
		return hrRepOK(hs.CreateEmployee(f.Ctx, hr.EmployeeInput{CompanyID: f.CompanyID, Name: name, DepartmentID: dept, PayGroupID: grp, JoinDate: join, PayType: payType}))
	}
	x.sara = emp("Sara Ahmed", x.adm, group, hr.Date(2024, 1, 1), "monthly")
	x.daud = emp("Daud Daily", x.prd, group, hr.Date(2025, 6, 1), "daily")
	x.jamil = emp("Jamil Joiner", x.prd, uuid.Nil, hr.Date(2027, 1, 10), "monthly")
	x.erum = emp("Erum Leaver", x.adm, uuid.Nil, hr.Date(2024, 3, 1), "monthly")
	if err := hs.SetExit(f.Ctx, x.erum.ID, hr.Date(2027, 1, 20)); err != nil {
		t.Fatal(err)
	}

	// Leave: annual leave, 14 days a year; Daud brought 2 days forward and took 1.
	x.annual = hrRepOK(hs.CreateLeaveType(f.Ctx, hr.LeaveTypeInput{CompanyID: f.CompanyID, Code: "AL", Name: "Annual leave", IsPaid: true,
		Policy: hr.LeavePolicy{Accrual: "yearly_upfront", DaysPerYear: d("14")}}))
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		for _, b := range []struct {
			emp                    uuid.UUID
			opening, accrued, take string
		}{{x.sara.ID, "0", "14", "0"}, {x.daud.ID, "2", "14", "1"}} {
			if _, err := tx.Exec(ctx, `INSERT INTO hr.leave_balances (id, tenant_id, company_id, employee_id, leave_type_id, year, opening, accrued, taken)
				VALUES ($1, $2, $3, $4, $5, 2027, $6::numeric, $7::numeric, $8::numeric)`, ids.New(), f.TenantID, f.CompanyID, b.emp, x.annual, b.opening, b.accrued, b.take); err != nil {
				return err
			}
		}
		return nil
	})

	// Attendance. December: everyone present. January: Sara late on the 4th (30 min) and 5th (15),
	// an hour of overtime (×1.5) Monday to Friday of the first week and two hours (×2) on Sunday
	// the 10th; Daud absent on the 21st and 22nd, on leave on the 25th and half a day on the 26th.
	hrRepAttendance(f, x.sara.ID, 2026, 12, nil)
	hrRepAttendance(f, x.daud.ID, 2026, 12, nil)
	sara := map[int]hrRepDay{10: {status: "weekly_off", worked: 120, ot: 120, mult: "2"}}
	for day := 4; day <= 8; day++ {
		sara[day] = hrRepDay{status: "present", worked: 480, ot: 60, mult: "1.5"}
	}
	sara[4] = hrRepDay{status: "present", worked: 480, ot: 60, mult: "1.5", late: 30}
	sara[5] = hrRepDay{status: "present", worked: 480, ot: 60, mult: "1.5", late: 15}
	hrRepAttendance(f, x.sara.ID, 2027, 1, sara)
	hrRepAttendance(f, x.daud.ID, 2027, 1, map[int]hrRepDay{21: {status: "absent"}, 22: {status: "absent"}, 25: {status: "leave"},
		26: {status: "half_day", worked: 240}})

	// Pay: Sara is salaried with overtime and 5 % tax; Daud is paid 1,500 a day present. Both pay
	// EOBI 370 and the employer adds 1,850.
	comp := func(in payroll.ComponentInput) {
		in.CompanyID, in.Name = f.CompanyID, in.Code
		hrRepOK(ps.CreateComponent(f.Ctx, in))
	}
	comp(payroll.ComponentInput{Code: "BASIC", Kind: payroll.KindEarning, Calc: payroll.CalcFixed, Taxable: true, Sort: 1})
	comp(payroll.ComponentInput{Code: "OT", Kind: payroll.KindEarning, Calc: payroll.CalcFormula, Formula: "round(BASIC / 240 * OT_PAY_HOURS, 2)", Taxable: true, Sort: 2})
	comp(payroll.ComponentInput{Code: "WAGE_DAILY", Kind: payroll.KindEarning, Calc: payroll.CalcFormula, Formula: "RATE * PRESENT_DAYS", Taxable: true, Sort: 1})
	comp(payroll.ComponentInput{Code: "EOBI", Kind: payroll.KindDeduct, Calc: payroll.CalcFixed, AccountRole: "social_security_payable", Sort: 5})
	comp(payroll.ComponentInput{Code: "TAX", Kind: payroll.KindDeduct, Calc: payroll.CalcFormula, Formula: "round(TAXABLE_GROSS * 0.05, 0)", AccountRole: "payroll_tax_payable", Sort: 6})
	comp(payroll.ComponentInput{Code: "EOBI_ER", Kind: payroll.KindEmployer, Calc: payroll.CalcFixed, AccountRole: "social_security_payable", Sort: 7})
	eobi, eobiER := d("370"), d("1850")
	staff := hrRepOK(ps.CreateStructure(f.Ctx, payroll.StructureInput{CompanyID: f.CompanyID, Code: "STAFF", Lines: []payroll.StructureLineInput{
		{Component: "BASIC"}, {Component: "OT"}, {Component: "EOBI", DefaultValue: &eobi}, {Component: "TAX"}, {Component: "EOBI_ER", DefaultValue: &eobiER}}}))
	daily := hrRepOK(ps.CreateStructure(f.Ctx, payroll.StructureInput{CompanyID: f.CompanyID, Code: "DAILY", Lines: []payroll.StructureLineInput{
		{Component: "WAGE_DAILY"}, {Component: "EOBI", DefaultValue: &eobi}, {Component: "EOBI_ER", DefaultValue: &eobiER}}}))
	hrRepOK(ps.SetSalary(f.Ctx, payroll.SalaryInput{CompanyID: f.CompanyID, EmployeeID: x.sara.ID, StructureID: staff, EffectiveFrom: hr.Date(2026, 7, 1),
		Values: map[string]decimal.Decimal{"BASIC": d("48000")}}))
	hrRepOK(ps.SetSalary(f.Ctx, payroll.SalaryInput{CompanyID: f.CompanyID, EmployeeID: x.daud.ID, StructureID: daily, EffectiveFrom: hr.Date(2026, 7, 1), Rate: d("1500")}))

	run := func(from, to time.Time) payroll.Run {
		r := hrRepOK(ps.CreateRun(f.Ctx, payroll.RunInput{CompanyID: f.CompanyID, PayGroupID: group, PeriodStart: from, PeriodEnd: to}))
		if c := hrRepOK(ps.Compute(f.Ctx, r.ID)); c.ErrorCount != 0 {
			t.Fatalf("run %s has %d payslip errors", c.DocNo, c.ErrorCount)
		}
		if err := ps.Approve(hrRepAs(f), r.ID); err != nil {
			t.Fatal(err)
		}
		return hrRepOK(ps.Post(hrRepAs(f), r.ID))
	}
	x.dec = run(hr.Date(2026, 12, 1), hr.Date(2026, 12, 31))
	x.jan = run(hr.Date(2027, 1, 1), hr.Date(2027, 1, 31))
	f.AssertInvariants()
	return x
}

// TestHRPayrollReports runs the nine HR and payroll reports of doc 13 §3.9 through the catalog and
// checks their values: attendance summary, late and absent, overtime, leave balances, payroll
// register, salary sheet, statutory contributions, headcount and turnover, and the payslip.
func TestHRPayrollReports(t *testing.T) {
	x := hrRepSeed(t)
	f := x.f
	s := &Service{Pool: f.Pool}
	ctx := f.Ctx
	january := Params{"from": "2027-01-01", "to": "2027-01-31"}

	// 1. Attendance summary.
	att := hrRepRun[AttendanceSummaryRow](t, s, ctx, "hr.attendance_summary", january)
	if len(att.Items) != 2 {
		t.Fatalf("attendance summary rows %+v", att.Items)
	}
	for _, r := range att.Items {
		switch r.EmployeeID {
		case x.sara.ID:
			if r.Present != 26 || r.WeeklyOff != 5 || r.Absent != 0 || r.LateCount != 2 || r.LateMinutes != 45 || *r.Department != "Admin" {
				t.Errorf("Sara's attendance %+v", r)
			}
			eq(t, "Sara worked hours", r.WorkedHours, "210") // 26 × 8 + 2
			eq(t, "Sara overtime hours", r.OTHours, "7")
		case x.daud.ID:
			if r.Present != 22 || r.HalfDay != 1 || r.Absent != 2 || r.Leave != 1 || r.WeeklyOff != 5 || r.LateCount != 0 {
				t.Errorf("Daud's attendance %+v", r)
			}
			eq(t, "Daud worked hours", r.WorkedHours, "180") // 22 × 8 + 4
		default:
			t.Errorf("unexpected employee %s", r.Name)
		}
	}
	at := att.Totals.(AttendanceSummaryTotals)
	if at.Employees != 2 || at.Present != 48 || at.Absent != 2 || at.Leave != 1 || at.LateCount != 2 {
		t.Errorf("attendance totals %+v", at)
	}
	eq(t, "attendance worked hours", at.WorkedHours, "390")

	// 2. Late and absent days, in date order; only=absent keeps the absences.
	la := hrRepRun[LateAbsentRow](t, s, ctx, "hr.late_absent", january)
	var got []string
	for _, r := range la.Items {
		got = append(got, r.Date+" "+r.Name+" "+r.Status)
	}
	if strings.Join(got, "; ") != "2027-01-04 Sara Ahmed present; 2027-01-05 Sara Ahmed present; 2027-01-21 Daud Daily absent; 2027-01-22 Daud Daily absent" {
		t.Errorf("late and absent: %v", got)
	}
	if la.Items[0].LateMinutes != 30 || la.Items[1].LateMinutes != 15 {
		t.Errorf("late minutes %+v", la.Items[:2])
	}
	if lt := la.Totals.(LateAbsentTotals); lt.Days != 4 || lt.Late != 2 || lt.Absent != 2 || lt.LateMinutes != 45 {
		t.Errorf("late and absent totals %+v", lt)
	}
	only := hrRepRun[LateAbsentRow](t, s, ctx, "hr.late_absent", Params{"from": "2027-01-01", "to": "2027-01-31", "only": "absent"})
	if len(only.Items) != 2 || only.Items[0].Status != "absent" {
		t.Errorf("only absent: %+v", only.Items)
	}

	// 3. Overtime: Sara only; the pay comes from her January payslip.
	ot := hrRepRun[OvertimeRow](t, s, ctx, "hr.overtime", january)
	if len(ot.Items) != 1 || ot.Items[0].EmployeeID != x.sara.ID || ot.Items[0].Amount == nil {
		t.Fatalf("overtime rows %+v", ot.Items)
	}
	eq(t, "overtime hours", ot.Items[0].OTHours, "5")
	eq(t, "holiday overtime hours", ot.Items[0].HolidayHours, "2")
	eq(t, "paid overtime hours", ot.Items[0].PayHours, "11.5") // 5 × 1.5 + 2 × 2
	eq(t, "overtime pay", *ot.Items[0].Amount, "2300")         // 48,000 / 240 × 11.5
	if hidden := hrRepRun[OvertimeRow](t, s, as(f, PermHR), "hr.overtime", january); hidden.Items[0].Amount != nil {
		t.Errorf("overtime pay without payroll.salary.view: %v", *hidden.Items[0].Amount)
	}

	// 4. Leave balances for 2027, and for one leave type.
	lb := hrRepRun[LeaveBalanceRow](t, s, ctx, "hr.leave_balances", Params{"year": "2027"})
	if len(lb.Items) != 2 {
		t.Fatalf("leave balances %+v", lb.Items)
	}
	for _, r := range lb.Items {
		want := map[uuid.UUID]string{x.sara.ID: "14", x.daud.ID: "15"}[r.EmployeeID]
		if r.LeaveType != "AL" || r.Year != 2027 {
			t.Errorf("leave row %+v", r)
		}
		eq(t, r.Name+" leave balance", r.Balance, want)
	}
	lt := lb.Totals.(LeaveBalanceTotals)
	eq(t, "leave accrued", lt.Accrued, "28")
	eq(t, "leave taken", lt.Taken, "1")
	eq(t, "leave balance", lt.Balance, "29")
	if one := hrRepRun[LeaveBalanceRow](t, s, ctx, "hr.leave_balances", Params{"year": "2027", "leave_type_id": x.annual.String(), "employee_id": x.daud.ID.String()}); len(one.Items) != 1 {
		t.Errorf("Daud's annual leave: %+v", one.Items)
	}

	// 5. Payroll register: the January run.
	reg := hrRepRun[PayrollRegisterRow](t, s, ctx, "payroll.register", Params{"run_id": x.jan.ID.String()})
	if len(reg.Items) != 2 {
		t.Fatalf("register rows %+v", reg.Items)
	}
	for _, r := range reg.Items {
		if r.RunNo != x.jan.DocNo || r.PeriodStart != "2027-01-01" {
			t.Errorf("register row %+v", r)
		}
		switch r.EmployeeID {
		case x.sara.ID:
			eq(t, "register Sara gross", r.Gross, "50300")
			eq(t, "register Sara deductions", r.Deductions, "2885") // EOBI 370 + tax 2,515
			eq(t, "register Sara net", r.Net, "47415")
			eq(t, "register Sara tax", r.Tax, "2515")
			if len(r.Components) != 5 || r.Components[1].Code != "OT" {
				t.Errorf("Sara's components %+v", r.Components)
			}
		case x.daud.ID:
			eq(t, "register Daud gross", r.Gross, "33750") // 22.5 days × 1,500
			eq(t, "register Daud net", r.Net, "33380")
		}
	}
	rt := reg.Totals.(PayrollTotals)
	if rt.Payslips != 2 || rt.Employees != 2 {
		t.Errorf("register totals %+v", rt)
	}
	eq(t, "register gross", rt.Gross, "84050")
	eq(t, "register employer contributions", rt.EmployerContributions, "3700")
	eq(t, "register net", rt.Net, "80795")
	both := hrRepRun[PayrollRegisterRow](t, s, ctx, "payroll.register", Params{"from": "2026-12-01", "to": "2027-01-31"})
	eq(t, "register gross over two months", both.Totals.(PayrollTotals).Gross, "172550") // + 48,000 + 27 × 1,500

	// 6. Salary sheet by department, January.
	sheet := hrRepRun[SalarySheetRow](t, s, ctx, "payroll.salary_sheet", january)
	if len(sheet.Items) != 2 || sheet.Items[0].Code != "ADM" || sheet.Items[1].Code != "PRD" {
		t.Fatalf("salary sheet %+v", sheet.Items)
	}
	if sheet.Items[0].Headcount != 1 || sheet.Items[1].Headcount != 1 {
		t.Errorf("headcounts %+v", sheet.Items)
	}
	eq(t, "ADM net", sheet.Items[0].Net, "47415")
	eq(t, "ADM employer", sheet.Items[0].EmployerContributions, "1850")
	eq(t, "PRD gross", sheet.Items[1].Gross, "33750")
	eq(t, "PRD deductions", sheet.Items[1].Deductions, "370")

	// 7. Statutory contributions, January: Sara's tax and EOBI, Daud's EOBI.
	st := hrRepRun[StatutoryRow](t, s, ctx, "payroll.statutory", Params{"run_id": x.jan.ID.String()})
	if len(st.Items) != 3 {
		t.Fatalf("statutory rows %+v", st.Items)
	}
	for _, r := range st.Items {
		switch {
		case r.Scheme == "payroll_tax_payable" && r.EmployeeID == x.sara.ID:
			eq(t, "tax base", r.Base, "50300")
			eq(t, "tax withheld", r.EmployeeShare, "2515")
		case r.Scheme == "social_security_payable" && r.EmployeeID == x.sara.ID:
			eq(t, "Sara EOBI total", r.Total, "2220")
		case r.Scheme == "social_security_payable" && r.EmployeeID == x.daud.ID:
			eq(t, "Daud EOBI base", r.Base, "33750")
			eq(t, "Daud EOBI employer", r.EmployerShare, "1850")
		default:
			t.Errorf("statutory row %+v", r)
		}
	}
	stt := st.Totals.(StatutoryTotals)
	eq(t, "statutory employee share", stt.EmployeeShare, "3255")
	eq(t, "statutory employer share", stt.EmployerShare, "3700")
	if len(stt.Schemes) != 2 || stt.Schemes[0].Scheme != "payroll_tax_payable" {
		t.Errorf("schemes %+v", stt.Schemes)
	}
	eq(t, "EOBI employee share", stt.Schemes[1].EmployeeShare, "740")

	// 8. Headcount and turnover, January: 3 at the start, Jamil joins, Erum leaves.
	hc := hrRepRun[HeadcountRow](t, s, ctx, "hr.headcount_turnover", january)
	if len(hc.Items) != 1 {
		t.Fatalf("headcount rows %+v", hc.Items)
	}
	if r := hc.Items[0]; r.Month != "2027-01" || r.Opening != 3 || r.Joined != 1 || r.Left != 1 || r.Closing != 3 || r.TurnoverPct == nil {
		t.Fatalf("headcount %+v", r)
	}
	eq(t, "turnover", *hc.Items[0].TurnoverPct, "33.33")

	// 9. The payslip: Sara's January lines with year to date (December and January, tax year from July).
	slip := hrRepRun[PayslipLineRow](t, s, ctx, "payroll.payslip", Params{"run_id": x.jan.ID.String(), "employee_id": x.sara.ID.String()})
	var lines []string
	for _, l := range slip.Items {
		lines = append(lines, l.Code+" "+l.Kind+" "+l.Amount.String()+" "+l.YTD.String())
	}
	if strings.Join(lines, "; ") != "BASIC earning 48000 96000; OT earning 2300 2300; EOBI deduction 370 740; TAX deduction 2515 4915; EOBI_ER employer_contribution 1850 3700" {
		t.Errorf("payslip lines: %v", lines)
	}
	pt := slip.Totals.(PayslipTotals)
	if pt.RunNo != x.jan.DocNo || pt.RunStatus != "posted" || pt.PeriodStart != "2027-01-01" || pt.PeriodEnd != "2027-01-31" || pt.TaxYearStart != "2026-07-01" ||
		pt.Name != "Sara Ahmed" || pt.Department == nil || *pt.Department != "Admin" || pt.YTDPayslips != 2 {
		t.Errorf("payslip header %+v", pt)
	}
	eq(t, "payslip gross", pt.Gross, "50300")
	eq(t, "payslip net", pt.Net, "47415")
	eq(t, "payslip YTD gross", pt.YTDGross, "98300")
	eq(t, "payslip YTD deductions", pt.YTDDeductions, "5655")
	eq(t, "payslip YTD net", pt.YTDNet, "92645")
	eq(t, "payslip YTD tax", pt.YTDTax, "4915")
	decSlip := hrRepRun[PayslipLineRow](t, s, ctx, "payroll.payslip", Params{"run_id": x.dec.ID.String(), "employee_id": x.sara.ID.String()})
	if dt := decSlip.Totals.(PayslipTotals); dt.YTDPayslips != 1 {
		t.Errorf("December payslip YTD covers %d payslips", dt.YTDPayslips)
	} else {
		eq(t, "December YTD gross", dt.YTDGross, "48000")
	}
	// Refusals: without payroll.salary.view, without the employee, an unknown run.
	if _, err := s.RunPage(as(f, PermHR), "payroll.payslip", Params{"run_id": x.jan.ID.String(), "employee_id": x.sara.ID.String()}, PageReq{}); apperr.Code(err) != "forbidden" {
		t.Errorf("payslip without payroll.salary.view: %v", err)
	}
	if _, err := s.RunPage(ctx, "payroll.payslip", Params{"run_id": x.jan.ID.String()}, PageReq{}); apperr.Code(err) != "invalid_query" {
		t.Errorf("payslip without an employee: %v", err)
	}
	if _, err := s.RunPage(ctx, "payroll.payslip", Params{"run_id": uuid.NewString(), "employee_id": x.sara.ID.String()}, PageReq{}); apperr.Code(err) != "not_found" {
		t.Errorf("payslip of an unknown run: %v", err)
	}
	// It is in the catalog and exports to CSV.
	found := false
	for _, r := range Catalog(ctx) {
		found = found || r.ID == "payroll.payslip"
	}
	if !found {
		t.Error("payroll.payslip is not in the catalog")
	}
	rec := call(t, s.Routes(), as(f, PermHR, PermExport, PermSalaryView), "/run/payroll.payslip?run_id="+x.jan.ID.String()+"&employee_id="+x.sara.ID.String()+"&format=csv")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Code,Component,Kind,Amount,Year to date") || !strings.Contains(rec.Body.String(), "TAX,TAX,deduction,2515,4915") {
		t.Errorf("payslip CSV: %d %s", rec.Code, rec.Body.String())
	}
}
