package reports

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// HR and payroll reports of doc 13 §3.9: attendance summary, late and absent days, overtime,
// leave balances, payroll register, salary sheet by department, statutory contributions and
// headcount with turnover. They need reports.hr.view. Pay amounts need payroll.salary.view as
// well: the payroll reports refuse without it and overtime leaves its amount null. National ID
// numbers need hr.employee.view_sensitive. Employees outside the caller's branches are left out.

// HRFilter selects employees and a date range (attendance days, or payslip periods that start in
// it). RunID, when set, replaces the range for payroll reports.
type HRFilter struct {
	CompanyID    uuid.UUID
	Range        Range
	EmployeeID   uuid.UUID
	DepartmentID uuid.UUID
	RunID        uuid.UUID
}

const (
	// PermSalaryView shows pay amounts (core.PermPayrollSalaryView).
	PermSalaryView = "payroll.salary.view"
	// PermEmployeeSensitive shows national ID numbers (hr.employee.view_sensitive).
	PermEmployeeSensitive = "hr.employee.view_sensitive"
)

// employeeWhere filters employees: $1 company, $4 employee, $5 department, $6 branches in scope.
const employeeWhere = `
	e.company_id = $1 AND e.deleted_at IS NULL
	  AND ($4::uuid IS NULL OR e.id = $4) AND ($5::uuid IS NULL OR e.department_id = $5)
	  AND ($6::uuid[] IS NULL OR e.branch_id = ANY($6))`

func (f *HRFilter) base(ctx context.Context) ([]any, error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return nil, err
	}
	f.CompanyID = co
	if f.Range, err = defaultRange(f.Range); err != nil {
		return nil, err
	}
	return []any{co, f.Range.From, f.Range.To, nullUUID(f.EmployeeID), nullUUID(f.DepartmentID), scopeBranches(ctx)}, nil
}

func hours(minutes int64) dec.Decimal { return dec.Div(dec.I(minutes), dec.I(60)).Round(2) }

func needSalary(ctx context.Context) error {
	if !can(ctx, PermSalaryView) {
		return apperr.Forbidden("forbidden", "You do not have permission %s.", PermSalaryView)
	}
	return nil
}

// ---------------------------------------------------------------------------------------------
// Attendance summary

// AttendanceSummaryRow counts one employee's days by status over the range.
type AttendanceSummaryRow struct {
	EmployeeID  uuid.UUID   `json:"employee_id"`
	EmployeeNo  string      `json:"employee_no"`
	Name        string      `json:"name"`
	Department  *string     `json:"department"`
	Present     int64       `json:"present"`
	HalfDay     int64       `json:"half_day"`
	Absent      int64       `json:"absent"`
	Leave       int64       `json:"leave"`
	UnpaidLeave int64       `json:"unpaid_leave"`
	Holiday     int64       `json:"holiday"`
	WeeklyOff   int64       `json:"weekly_off"`
	LateCount   int64       `json:"late_count"`
	LateMinutes int64       `json:"late_minutes"`
	WorkedHours dec.Decimal `json:"worked_hours"`
	OTHours     dec.Decimal `json:"ot_hours"`
}

// AttendanceSummaryTotals sum the employees.
type AttendanceSummaryTotals struct {
	Employees   int64       `json:"employees"`
	Present     int64       `json:"present"`
	Absent      int64       `json:"absent"`
	Leave       int64       `json:"leave"`
	LateCount   int64       `json:"late_count"`
	WorkedHours dec.Decimal `json:"worked_hours"`
}

const attSummaryFrom = `
	FROM hr.employees e
	JOIN core.parties p ON p.id = e.party_id
	LEFT JOIN hr.departments dp ON dp.id = e.department_id
	JOIN LATERAL (
		SELECT count(*) AS days,
		       count(*) FILTER (WHERE a.status = 'present') AS present, count(*) FILTER (WHERE a.status = 'half_day') AS half,
		       count(*) FILTER (WHERE a.status = 'absent') AS absent, count(*) FILTER (WHERE a.status = 'leave') AS leave,
		       count(*) FILTER (WHERE a.status = 'unpaid_leave') AS unpaid, count(*) FILTER (WHERE a.status = 'holiday') AS holiday,
		       count(*) FILTER (WHERE a.status = 'weekly_off') AS weekly_off, count(*) FILTER (WHERE a.late_minutes > 0) AS late,
		       coalesce(sum(a.late_minutes), 0)::bigint AS late_minutes, coalesce(sum(a.worked_minutes), 0)::bigint AS worked,
		       coalesce(sum(a.ot_minutes), 0)::bigint AS ot
		FROM hr.attendance_days a
		WHERE a.company_id = $1 AND a.employee_id = e.id AND a.work_date >= $2 AND a.work_date <= $3) a ON a.days > 0
	WHERE` + employeeWhere

const attSummarySQL = `
	SELECT e.id, e.employee_no, p.name, dp.name, a.present, a.half, a.absent, a.leave, a.unpaid, a.holiday, a.weekly_off, a.late,
	       a.late_minutes, a.worked, a.ot` + attSummaryFrom + `
	  AND (NOT $7 OR (e.employee_no, e.id) > ($8, $9))
	ORDER BY e.employee_no, e.id
	LIMIT $10`

// AttendanceSummary counts each employee's present, absent, leave and holiday days, late arrivals
// and hours worked.
func (s *Service) AttendanceSummary(ctx context.Context, f HRFilter, pg PageReq) (Page[AttendanceSummaryRow], error) {
	base, err := f.base(ctx)
	if err != nil {
		return Page[AttendanceSummaryRow]{}, err
	}
	var cur groupCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[AttendanceSummaryRow]{}, err
	}
	return listQuery(ctx, s, pg, attSummarySQL, append(append([]any{}, base...), after, cur.N, cur.ID),
		func(r pgx.CollectableRow) (AttendanceSummaryRow, error) {
			var x AttendanceSummaryRow
			var worked, ot int64
			err := r.Scan(&x.EmployeeID, &x.EmployeeNo, &x.Name, &x.Department, &x.Present, &x.HalfDay, &x.Absent, &x.Leave, &x.UnpaidLeave,
				&x.Holiday, &x.WeeklyOff, &x.LateCount, &x.LateMinutes, &worked, &ot)
			x.WorkedHours, x.OTHours = hours(worked), hours(ot)
			return x, err
		},
		func(x AttendanceSummaryRow) any { return groupCursor{N: x.EmployeeNo, ID: x.EmployeeID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t AttendanceSummaryTotals
			var worked int64
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(a.present), 0)::bigint, coalesce(sum(a.absent), 0)::bigint, coalesce(sum(a.leave), 0)::bigint,
				       coalesce(sum(a.late), 0)::bigint, coalesce(sum(a.worked), 0)::bigint`+attSummaryFrom, base...).
				Scan(&t.Employees, &t.Present, &t.Absent, &t.Leave, &t.LateCount, &worked)
			t.WorkedHours = hours(worked)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Late and absent days

// LateAbsentRow is one day an employee came late or was absent.
type LateAbsentRow struct {
	Date         string    `json:"date"`
	EmployeeID   uuid.UUID `json:"employee_id"`
	EmployeeNo   string    `json:"employee_no"`
	Name         string    `json:"name"`
	Shift        *string   `json:"shift"`
	FirstIn      *string   `json:"first_in"`
	LateMinutes  int       `json:"late_minutes"`
	EarlyMinutes int       `json:"early_minutes"`
	Status       string    `json:"status"`

	date time.Time
}

// LateAbsentTotals count the days.
type LateAbsentTotals struct {
	Days        int64 `json:"days"`
	Late        int64 `json:"late"`
	Absent      int64 `json:"absent"`
	LateMinutes int64 `json:"late_minutes"`
}

// lateAbsentFrom: $7 is "late", "absent" or "" for both.
const lateAbsentFrom = `
	FROM hr.attendance_days a
	JOIN hr.employees e ON e.id = a.employee_id
	JOIN core.parties p ON p.id = e.party_id
	LEFT JOIN hr.shifts sh ON sh.id = a.shift_id
	WHERE a.company_id = $1 AND a.work_date >= $2 AND a.work_date <= $3
	  AND (($7::text IN ('', 'late') AND a.late_minutes > 0) OR ($7 IN ('', 'absent') AND a.status = 'absent'))
	  AND` + employeeWhere

const lateAbsentSQL = `
	SELECT a.work_date, e.id, e.employee_no, p.name, sh.name, a.first_in, a.late_minutes, a.early_minutes, a.status` + lateAbsentFrom + `
	  AND (NOT $8 OR (a.work_date, e.id) > ($9, $10))
	ORDER BY a.work_date, e.id
	LIMIT $11`

// LateAbsent lists the days employees came late or were absent. Only is "late", "absent" or "".
func (s *Service) LateAbsent(ctx context.Context, f HRFilter, only string, pg PageReq) (Page[LateAbsentRow], error) {
	if only != "" && only != "late" && only != "absent" {
		return Page[LateAbsentRow]{}, apperr.Validation("invalid_query", "Parameter only must be late or absent.")
	}
	base, err := f.base(ctx)
	if err != nil {
		return Page[LateAbsentRow]{}, err
	}
	base = append(base, only)
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[LateAbsentRow]{}, err
	}
	return listQuery(ctx, s, pg, lateAbsentSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (LateAbsentRow, error) {
			var x LateAbsentRow
			var in *time.Time
			if err := r.Scan(&x.date, &x.EmployeeID, &x.EmployeeNo, &x.Name, &x.Shift, &in, &x.LateMinutes, &x.EarlyMinutes, &x.Status); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			if in != nil {
				v := ts(*in)
				x.FirstIn = &v
			}
			return x, nil
		},
		func(x LateAbsentRow) any { return dateCursor{D: x.date, ID: x.EmployeeID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t LateAbsentTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), count(*) FILTER (WHERE a.late_minutes > 0), count(*) FILTER (WHERE a.status = 'absent'),
				       coalesce(sum(a.late_minutes), 0)::bigint`+lateAbsentFrom, base...).Scan(&t.Days, &t.Late, &t.Absent, &t.LateMinutes)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Overtime

// OvertimeRow is one employee's overtime: hours on working days and on holidays or weekly offs,
// the hours paid (hours × the day's multiplier) and the overtime pay of payslips whose period
// overlaps the range (null without payroll.salary.view).
type OvertimeRow struct {
	EmployeeID   uuid.UUID    `json:"employee_id"`
	EmployeeNo   string       `json:"employee_no"`
	Name         string       `json:"name"`
	Department   *string      `json:"department"`
	OTHours      dec.Decimal  `json:"ot_hours"`
	HolidayHours dec.Decimal  `json:"ot_hours_holiday"`
	PayHours     dec.Decimal  `json:"ot_pay_hours"`
	Amount       *dec.Decimal `json:"amount"`
}

// OvertimeTotals sum the employees.
type OvertimeTotals struct {
	Employees    int64        `json:"employees"`
	OTHours      dec.Decimal  `json:"ot_hours"`
	HolidayHours dec.Decimal  `json:"ot_hours_holiday"`
	PayHours     dec.Decimal  `json:"ot_pay_hours"`
	Amount       *dec.Decimal `json:"amount"`
}

// otLine is an overtime pay line: a component coded OT… or one whose formula uses overtime hours.
const otLine = `(pl.code LIKE 'OT%' OR coalesce(pl.formula, '') ~ 'OT_(PAY_)?HOURS')`

const overtimeFrom = `
	FROM hr.employees e
	JOIN core.parties p ON p.id = e.party_id
	LEFT JOIN hr.departments dp ON dp.id = e.department_id
	CROSS JOIN LATERAL (
		SELECT coalesce(sum(a.ot_minutes) FILTER (WHERE a.status NOT IN ('weekly_off', 'holiday')), 0)::bigint AS ot,
		       coalesce(sum(a.ot_minutes) FILTER (WHERE a.status IN ('weekly_off', 'holiday')), 0)::bigint AS hol,
		       coalesce(sum(a.ot_minutes * a.ot_multiplier), 0) AS pay
		FROM hr.attendance_days a
		WHERE a.company_id = $1 AND a.employee_id = e.id AND a.work_date >= $2 AND a.work_date <= $3) a
	CROSS JOIN LATERAL (
		SELECT coalesce(sum(pl.amount), 0) AS amount
		FROM payroll.payslips ps
		JOIN payroll.runs r ON r.id = ps.run_id AND r.status NOT IN ('draft', 'reversed')
		JOIN payroll.payslip_lines pl ON pl.payslip_id = ps.id AND pl.kind = 'earning' AND ` + otLine + `
		WHERE ps.employee_id = e.id AND ps.period_start <= $3 AND ps.period_end >= $2) pay
	WHERE (a.ot > 0 OR a.hol > 0 OR pay.amount <> 0) AND` + employeeWhere

const overtimeSQL = `
	SELECT e.id, e.employee_no, p.name, dp.name, a.ot, a.hol, round(a.pay / 60, 2), pay.amount` + overtimeFrom + `
	  AND (NOT $7 OR (e.employee_no, e.id) > ($8, $9))
	ORDER BY e.employee_no, e.id
	LIMIT $10`

// Overtime lists employees with overtime in the range.
func (s *Service) Overtime(ctx context.Context, f HRFilter, pg PageReq) (Page[OvertimeRow], error) {
	base, err := f.base(ctx)
	if err != nil {
		return Page[OvertimeRow]{}, err
	}
	var cur groupCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[OvertimeRow]{}, err
	}
	return listQuery(ctx, s, pg, overtimeSQL, append(append([]any{}, base...), after, cur.N, cur.ID),
		func(r pgx.CollectableRow) (OvertimeRow, error) {
			var x OvertimeRow
			var ot, hol int64
			var amount dec.Decimal
			if err := r.Scan(&x.EmployeeID, &x.EmployeeNo, &x.Name, &x.Department, &ot, &hol, &x.PayHours, &amount); err != nil {
				return x, err
			}
			x.OTHours, x.HolidayHours, x.Amount = hours(ot), hours(hol), hide(ctx, PermSalaryView, amount)
			return x, nil
		},
		func(x OvertimeRow) any { return groupCursor{N: x.EmployeeNo, ID: x.EmployeeID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t OvertimeTotals
			var ot, hol int64
			var amount dec.Decimal
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(a.ot), 0)::bigint, coalesce(sum(a.hol), 0)::bigint, coalesce(round(sum(a.pay) / 60, 2), 0),
				       coalesce(sum(pay.amount), 0)`+overtimeFrom, base...).Scan(&t.Employees, &ot, &hol, &t.PayHours, &amount)
			t.OTHours, t.HolidayHours, t.Amount = hours(ot), hours(hol), hide(ctx, PermSalaryView, amount)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Leave balances

// LeaveBalanceRow is one employee's balance of one leave type for a year.
type LeaveBalanceRow struct {
	EmployeeID uuid.UUID   `json:"employee_id"`
	EmployeeNo string      `json:"employee_no"`
	Name       string      `json:"name"`
	LeaveType  string      `json:"leave_type"`
	TypeName   string      `json:"leave_type_name"`
	Year       int         `json:"year"`
	Opening    dec.Decimal `json:"opening"`
	Accrued    dec.Decimal `json:"accrued"`
	Taken      dec.Decimal `json:"taken"`
	Encashed   dec.Decimal `json:"encashed"`
	Lapsed     dec.Decimal `json:"lapsed"`
	Balance    dec.Decimal `json:"balance"`
}

// LeaveBalanceTotals sum the balances.
type LeaveBalanceTotals struct {
	Rows    int64       `json:"rows"`
	Accrued dec.Decimal `json:"accrued"`
	Taken   dec.Decimal `json:"taken"`
	Balance dec.Decimal `json:"balance"`
}

// leaveFrom: $2 year, $3 leave type (the date range is not used).
const leaveFrom = `
	FROM hr.leave_balances b
	JOIN hr.employees e ON e.id = b.employee_id
	JOIN core.parties p ON p.id = e.party_id
	JOIN hr.leave_types lt ON lt.id = b.leave_type_id
	WHERE b.company_id = $1 AND b.year = $2 AND ($3::uuid IS NULL OR b.leave_type_id = $3) AND` + employeeWhere

const leaveSQL = `
	SELECT e.id, e.employee_no, p.name, lt.code, lt.name, b.year, b.opening, b.accrued, b.taken, b.encashed, b.lapsed, b.balance` + leaveFrom + `
	  AND (NOT $7 OR (e.employee_no, e.id, lt.code) > ($8, $9, $10))
	ORDER BY e.employee_no, e.id, lt.code
	LIMIT $11`

// LeaveBalances lists leave balances for a year (default the current year).
func (s *Service) LeaveBalances(ctx context.Context, f HRFilter, year int, leaveTypeID uuid.UUID, pg PageReq) (Page[LeaveBalanceRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[LeaveBalanceRow]{}, err
	}
	if year == 0 {
		year = today().Year()
	}
	var cur groupCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[LeaveBalanceRow]{}, err
	}
	base := []any{co, year, nullUUID(leaveTypeID), nullUUID(f.EmployeeID), nullUUID(f.DepartmentID), scopeBranches(ctx)}
	return listQuery(ctx, s, pg, leaveSQL, append(append([]any{}, base...), after, cur.N, cur.ID, cur.K),
		func(r pgx.CollectableRow) (LeaveBalanceRow, error) {
			var x LeaveBalanceRow
			err := r.Scan(&x.EmployeeID, &x.EmployeeNo, &x.Name, &x.LeaveType, &x.TypeName, &x.Year, &x.Opening, &x.Accrued, &x.Taken,
				&x.Encashed, &x.Lapsed, &x.Balance)
			return x, err
		},
		func(x LeaveBalanceRow) any { return groupCursor{N: x.EmployeeNo, ID: x.EmployeeID, K: x.LeaveType} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t LeaveBalanceTotals
			err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(b.accrued), 0), coalesce(sum(b.taken), 0), coalesce(sum(b.balance), 0)`+leaveFrom, base...).
				Scan(&t.Rows, &t.Accrued, &t.Taken, &t.Balance)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Payroll register, salary sheet and statutory contributions

// payslipWhere selects payslips of computed or later runs: of run $7 when set, else whose period
// starts in [$2, $3].
const payslipWhere = `
	WHERE ps.company_id = $1 AND r.status NOT IN ('draft', 'reversed')
	  AND (($7::uuid IS NOT NULL AND ps.run_id = $7) OR ($7::uuid IS NULL AND ps.period_start >= $2 AND ps.period_start <= $3))
	  AND` + employeeWhere

func (f *HRFilter) payrollBase(ctx context.Context) ([]any, error) {
	if err := needSalary(ctx); err != nil {
		return nil, err
	}
	base, err := f.base(ctx)
	if err != nil {
		return nil, err
	}
	return append(base, nullUUID(f.RunID)), nil
}

// PayComponent is one line of a payslip.
type PayComponent struct {
	Code   string      `json:"code"`
	Name   string      `json:"name"`
	Kind   string      `json:"kind"` // earning, deduction, employer_contribution
	Amount dec.Decimal `json:"amount"`
}

// RegisterRow is one payslip with its components.
type PayrollRegisterRow struct {
	PayslipID             uuid.UUID      `json:"payslip_id"`
	RunID                 uuid.UUID      `json:"run_id"`
	RunNo                 string         `json:"run_no"`
	PeriodStart           string         `json:"period_start"`
	PeriodEnd             string         `json:"period_end"`
	EmployeeID            uuid.UUID      `json:"employee_id"`
	EmployeeNo            string         `json:"employee_no"`
	Name                  string         `json:"name"`
	Department            *string        `json:"department"`
	Gross                 dec.Decimal    `json:"gross"`
	Deductions            dec.Decimal    `json:"deductions"`
	EmployerContributions dec.Decimal    `json:"employer_contributions"`
	Net                   dec.Decimal    `json:"net"`
	Tax                   dec.Decimal    `json:"tax"`
	Components            []PayComponent `json:"components"`
	Error                 *string        `json:"error,omitempty"`

	start time.Time
}

// PayrollTotals sum payslips.
type PayrollTotals struct {
	Payslips              int64       `json:"payslips"`
	Employees             int64       `json:"employees"`
	Gross                 dec.Decimal `json:"gross"`
	Deductions            dec.Decimal `json:"deductions"`
	EmployerContributions dec.Decimal `json:"employer_contributions"`
	Net                   dec.Decimal `json:"net"`
}

// slipCursor is the keyset (period start, run, employee number, payslip) of the register.
type slipCursor struct {
	D  time.Time `json:"d"`
	R  uuid.UUID `json:"r"`
	N  string    `json:"n"`
	ID uuid.UUID `json:"i"`
	K  string    `json:"k,omitempty"`
}

const payslipFrom = `
	FROM payroll.payslips ps
	JOIN payroll.runs r ON r.id = ps.run_id
	JOIN hr.employees e ON e.id = ps.employee_id
	JOIN core.parties p ON p.id = e.party_id
	LEFT JOIN hr.departments dp ON dp.id = ps.department_id` + payslipWhere

const payrollRegisterSQL = `
	SELECT ps.id, r.id, r.doc_no, ps.period_start, ps.period_end, e.id, e.employee_no, p.name, dp.name, ps.gross, ps.deductions,
	       ps.employer_contributions, ps.net, ps.tax, ps.error,
	       coalesce((SELECT json_agg(json_build_object('code', pl.code, 'name', pl.name, 'kind', pl.kind, 'amount', pl.amount::text)
	                        ORDER BY pl.sort_order, pl.code)
	                 FROM payroll.payslip_lines pl WHERE pl.payslip_id = ps.id), '[]')` + payslipFrom + `
	  AND (NOT $8 OR (ps.period_start, r.id, e.employee_no, ps.id) > ($9, $10, $11, $12))
	ORDER BY ps.period_start, r.id, e.employee_no, ps.id
	LIMIT $13`

// PayrollRegister lists payslips with every pay component (payroll.salary.view).
func (s *Service) PayrollRegister(ctx context.Context, f HRFilter, pg PageReq) (Page[PayrollRegisterRow], error) {
	base, err := f.payrollBase(ctx)
	if err != nil {
		return Page[PayrollRegisterRow]{}, err
	}
	var cur slipCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PayrollRegisterRow]{}, err
	}
	return listQuery(ctx, s, pg, payrollRegisterSQL, append(append([]any{}, base...), after, cur.D, cur.R, cur.N, cur.ID),
		func(r pgx.CollectableRow) (PayrollRegisterRow, error) {
			var x PayrollRegisterRow
			var end time.Time
			var comps []byte
			if err := r.Scan(&x.PayslipID, &x.RunID, &x.RunNo, &x.start, &end, &x.EmployeeID, &x.EmployeeNo, &x.Name, &x.Department, &x.Gross,
				&x.Deductions, &x.EmployerContributions, &x.Net, &x.Tax, &x.Error, &comps); err != nil {
				return x, err
			}
			x.PeriodStart, x.PeriodEnd = ymd(x.start), ymd(end)
			x.Components = []PayComponent{}
			return x, json.Unmarshal(comps, &x.Components)
		},
		func(x PayrollRegisterRow) any {
			return slipCursor{D: x.start, R: x.RunID, N: x.EmployeeNo, ID: x.PayslipID}
		},
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t PayrollTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), count(DISTINCT ps.employee_id), coalesce(sum(ps.gross), 0), coalesce(sum(ps.deductions), 0),
				       coalesce(sum(ps.employer_contributions), 0), coalesce(sum(ps.net), 0)`+payslipFrom, base...).
				Scan(&t.Payslips, &t.Employees, &t.Gross, &t.Deductions, &t.EmployerContributions, &t.Net)
			return t, err
		})
}

// componentsCell writes the components as "CODE amount; …" for CSV and XLSX.
func componentsCell(cs []PayComponent) string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = c.Code + " " + c.Amount.String()
	}
	return strings.Join(parts, "; ")
}

// SalarySheetRow is one department's payroll: headcount and totals of its payslips.
type SalarySheetRow struct {
	DepartmentID          *uuid.UUID  `json:"department_id"`
	Code                  string      `json:"code"`
	Name                  string      `json:"name"`
	Headcount             int64       `json:"headcount"`
	Gross                 dec.Decimal `json:"gross"`
	Deductions            dec.Decimal `json:"deductions"`
	EmployerContributions dec.Decimal `json:"employer_contributions"`
	Net                   dec.Decimal `json:"net"`

	key uuid.UUID
}

const salarySheetSQL = `
	WITH g AS (
		SELECT coalesce(ps.department_id, '00000000-0000-0000-0000-000000000000'::uuid) AS k, count(DISTINCT ps.employee_id) AS heads,
		       sum(ps.gross) AS gross, sum(ps.deductions) AS deductions, sum(ps.employer_contributions) AS employer, sum(ps.net) AS net
		FROM payroll.payslips ps
		JOIN payroll.runs r ON r.id = ps.run_id
		JOIN hr.employees e ON e.id = ps.employee_id` + payslipWhere + `
		GROUP BY 1)
	SELECT g.k, coalesce(dp.code, ''), coalesce(dp.name, 'No department'), g.heads, g.gross, g.deductions, g.employer, g.net
	FROM g LEFT JOIN hr.departments dp ON dp.id = g.k
	WHERE NOT $8 OR (coalesce(dp.code, ''), g.k) > ($9, $10)
	ORDER BY coalesce(dp.code, ''), g.k
	LIMIT $11`

// SalarySheet totals payslips by department (payroll.salary.view).
func (s *Service) SalarySheet(ctx context.Context, f HRFilter, pg PageReq) (Page[SalarySheetRow], error) {
	base, err := f.payrollBase(ctx)
	if err != nil {
		return Page[SalarySheetRow]{}, err
	}
	var cur groupCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[SalarySheetRow]{}, err
	}
	return listQuery(ctx, s, pg, salarySheetSQL, append(append([]any{}, base...), after, cur.N, cur.ID),
		func(r pgx.CollectableRow) (SalarySheetRow, error) {
			var x SalarySheetRow
			if err := r.Scan(&x.key, &x.Code, &x.Name, &x.Headcount, &x.Gross, &x.Deductions, &x.EmployerContributions, &x.Net); err != nil {
				return x, err
			}
			if x.key != uuid.Nil {
				k := x.key
				x.DepartmentID = &k
			}
			return x, nil
		},
		func(x SalarySheetRow) any { return groupCursor{N: x.Code, ID: x.key} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t PayrollTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), count(DISTINCT ps.employee_id), coalesce(sum(ps.gross), 0), coalesce(sum(ps.deductions), 0),
				       coalesce(sum(ps.employer_contributions), 0), coalesce(sum(ps.net), 0)
				FROM payroll.payslips ps
				JOIN payroll.runs r ON r.id = ps.run_id
				JOIN hr.employees e ON e.id = ps.employee_id`+payslipWhere, base...).
				Scan(&t.Payslips, &t.Employees, &t.Gross, &t.Deductions, &t.EmployerContributions, &t.Net)
			return t, err
		})
}

// statutoryRoles are the payable accounts of statutory schemes: income tax withheld, social
// security and provident fund. A payslip line belongs to the scheme of its account role.
var statutoryRoles = []string{"payroll_tax_payable", "social_security_payable", "provident_fund_payable"}

// StatutoryRow is one employee's contribution to one scheme for one payslip. Base is the taxable
// gross for income tax and the gross for the other schemes.
type StatutoryRow struct {
	PayslipID     uuid.UUID   `json:"payslip_id"`
	PeriodStart   string      `json:"period_start"`
	Scheme        string      `json:"scheme"`
	EmployeeID    uuid.UUID   `json:"employee_id"`
	EmployeeNo    string      `json:"employee_no"`
	Name          string      `json:"name"`
	NationalID    *string     `json:"national_id"` // null without hr.employee.view_sensitive
	Base          dec.Decimal `json:"base"`
	EmployeeShare dec.Decimal `json:"employee_share"`
	EmployerShare dec.Decimal `json:"employer_share"`
	Total         dec.Decimal `json:"total"`

	start time.Time
	runID uuid.UUID
}

// StatutoryTotals sum the shares by scheme.
type StatutoryTotals struct {
	Rows          int64             `json:"rows"`
	EmployeeShare dec.Decimal       `json:"employee_share"`
	EmployerShare dec.Decimal       `json:"employer_share"`
	Total         dec.Decimal       `json:"total"`
	Schemes       []StatutoryScheme `json:"schemes"`
}

// StatutoryScheme is the total of one scheme.
type StatutoryScheme struct {
	Scheme        string      `json:"scheme"`
	EmployeeShare dec.Decimal `json:"employee_share"`
	EmployerShare dec.Decimal `json:"employer_share"`
}

const statutoryFrom = `
	FROM payroll.payslips ps
	JOIN payroll.runs r ON r.id = ps.run_id
	JOIN hr.employees e ON e.id = ps.employee_id
	JOIN core.parties p ON p.id = e.party_id
	JOIN LATERAL (
		SELECT pl.account_role AS scheme,
		       sum(pl.amount) FILTER (WHERE pl.kind = 'deduction') AS emp,
		       sum(pl.amount) FILTER (WHERE pl.kind = 'employer_contribution') AS er
		FROM payroll.payslip_lines pl
		WHERE pl.payslip_id = ps.id AND pl.account_role = ANY($8) AND pl.kind IN ('deduction', 'employer_contribution')
		GROUP BY pl.account_role) l ON true` + payslipWhere

const statutorySQL = `
	SELECT ps.id, r.id, ps.period_start, l.scheme, e.id, e.employee_no, p.name, p.tax_id,
	       CASE WHEN l.scheme = 'payroll_tax_payable' THEN ps.taxable_gross ELSE ps.gross END,
	       coalesce(l.emp, 0), coalesce(l.er, 0)` + statutoryFrom + `
	  AND (NOT $9 OR (ps.period_start, l.scheme, e.employee_no, ps.id) > ($10, $11, $12, $13))
	ORDER BY ps.period_start, l.scheme, e.employee_no, ps.id
	LIMIT $14`

// Statutory lists employee and employer shares of statutory schemes (payroll.salary.view).
func (s *Service) Statutory(ctx context.Context, f HRFilter, pg PageReq) (Page[StatutoryRow], error) {
	base, err := f.payrollBase(ctx)
	if err != nil {
		return Page[StatutoryRow]{}, err
	}
	base = append(base, statutoryRoles)
	var cur slipCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[StatutoryRow]{}, err
	}
	sensitive := can(ctx, PermEmployeeSensitive)
	return listQuery(ctx, s, pg, statutorySQL, append(append([]any{}, base...), after, cur.D, cur.K, cur.N, cur.ID),
		func(r pgx.CollectableRow) (StatutoryRow, error) {
			var x StatutoryRow
			if err := r.Scan(&x.PayslipID, &x.runID, &x.start, &x.Scheme, &x.EmployeeID, &x.EmployeeNo, &x.Name, &x.NationalID, &x.Base,
				&x.EmployeeShare, &x.EmployerShare); err != nil {
				return x, err
			}
			if !sensitive {
				x.NationalID = nil
			}
			x.PeriodStart, x.Total = ymd(x.start), x.EmployeeShare.Add(x.EmployerShare)
			return x, nil
		},
		func(x StatutoryRow) any { return slipCursor{D: x.start, K: x.Scheme, N: x.EmployeeNo, ID: x.PayslipID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			t := StatutoryTotals{Schemes: []StatutoryScheme{}}
			rows, err := tx.Query(ctx, `SELECT l.scheme, count(*), coalesce(sum(l.emp), 0), coalesce(sum(l.er), 0)`+statutoryFrom+`
				GROUP BY l.scheme ORDER BY l.scheme`, base...)
			if err != nil {
				return t, err
			}
			defer rows.Close()
			for rows.Next() {
				var sc StatutoryScheme
				var n int64
				if err := rows.Scan(&sc.Scheme, &n, &sc.EmployeeShare, &sc.EmployerShare); err != nil {
					return t, err
				}
				t.Rows += n
				t.EmployeeShare, t.EmployerShare = t.EmployeeShare.Add(sc.EmployeeShare), t.EmployerShare.Add(sc.EmployerShare)
				t.Schemes = append(t.Schemes, sc)
			}
			t.Total = t.EmployeeShare.Add(t.EmployerShare)
			return t, rows.Err()
		})
}

// ---------------------------------------------------------------------------------------------
// Headcount and turnover

// HeadcountRow is one month: employees at the start, joiners, leavers, employees at the end, and
// turnover = leavers ÷ average headcount × 100. An employee counts until their exit date.
type HeadcountRow struct {
	Month       string       `json:"month"`
	Opening     int64        `json:"opening"`
	Joined      int64        `json:"joined"`
	Left        int64        `json:"left"`
	Closing     int64        `json:"closing"`
	TurnoverPct *dec.Decimal `json:"turnover_pct"`

	start time.Time
}

// HeadcountTotals cover the whole range.
type HeadcountTotals struct {
	Opening     int64        `json:"opening"`
	Joined      int64        `json:"joined"`
	Left        int64        `json:"left"`
	Closing     int64        `json:"closing"`
	TurnoverPct *dec.Decimal `json:"turnover_pct"`
}

// headcountSQL: one row per month of [$2, $3] (whole months), with $4–$6 the employee filters.
const headcountSQL = `
	WITH m AS (
		SELECT ms::date AS ms, least((ms + interval '1 month' - interval '1 day')::date, $3::date) AS me
		FROM generate_series(date_trunc('month', $2::date), $3::date, interval '1 month') AS ms),
	e AS (SELECT e.join_date, e.exit_date FROM hr.employees e WHERE` + employeeWhere + `)
	SELECT m.ms,
	       (SELECT count(*) FROM e WHERE e.join_date < m.ms AND (e.exit_date IS NULL OR e.exit_date >= m.ms)),
	       (SELECT count(*) FROM e WHERE e.join_date BETWEEN m.ms AND m.me),
	       (SELECT count(*) FROM e WHERE e.exit_date BETWEEN m.ms AND m.me),
	       (SELECT count(*) FROM e WHERE e.join_date <= m.me AND (e.exit_date IS NULL OR e.exit_date > m.me))
	FROM m
	WHERE NOT $7 OR m.ms > $8
	ORDER BY m.ms
	LIMIT $9`

// HeadcountTurnover counts employees month by month over the range.
func (s *Service) HeadcountTurnover(ctx context.Context, f HRFilter, pg PageReq) (Page[HeadcountRow], error) {
	base, err := f.base(ctx)
	if err != nil {
		return Page[HeadcountRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[HeadcountRow]{}, err
	}
	turnover := func(left, opening, closing int64) *dec.Decimal {
		avg := dec.Div(dec.I(opening+closing), dec.I(2))
		return pctOf(dec.I(left), avg)
	}
	return listQuery(ctx, s, pg, headcountSQL, append(append([]any{}, base...), after, cur.D),
		func(r pgx.CollectableRow) (HeadcountRow, error) {
			var x HeadcountRow
			if err := r.Scan(&x.start, &x.Opening, &x.Joined, &x.Left, &x.Closing); err != nil {
				return x, err
			}
			x.Month, x.TurnoverPct = x.start.Format("2006-01"), turnover(x.Left, x.Opening, x.Closing)
			return x, nil
		},
		func(x HeadcountRow) any { return dateCursor{D: x.start} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t HeadcountTotals
			start := monthStart(f.Range.From)
			err := tx.QueryRow(ctx, `
				WITH e AS (SELECT e.join_date, e.exit_date FROM hr.employees e WHERE`+employeeWhere+`)
				SELECT (SELECT count(*) FROM e WHERE e.join_date < $7 AND (e.exit_date IS NULL OR e.exit_date >= $7)),
				       (SELECT count(*) FROM e WHERE e.join_date BETWEEN $7 AND $3),
				       (SELECT count(*) FROM e WHERE e.exit_date BETWEEN $7 AND $3),
				       (SELECT count(*) FROM e WHERE e.join_date <= $3 AND (e.exit_date IS NULL OR e.exit_date > $3)),
				       $2::date`, append(append([]any{}, base...), start)...).Scan(&t.Opening, &t.Joined, &t.Left, &t.Closing, new(time.Time))
			t.TurnoverPct = turnover(t.Left, t.Opening, t.Closing)
			return t, err
		})
}
