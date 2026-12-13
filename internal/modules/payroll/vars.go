package payroll

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/audit"
)

// The formula variables of a period (docs/12 §4.2), read for many employees at once with one
// set-based query per source. A payroll run and the structure preview ("try with this employee")
// read them the same way; only the run claims one-off inputs and records production piece work.

// varScope selects the employees and the period whose variables are read.
type varScope struct {
	companyID     uuid.UUID
	from, to      time.Time
	taxStartMonth int
	final         bool // a final settlement: the whole loan balance is due
	ids           []uuid.UUID
	byID          map[uuid.UUID]*runEmp
}

func eachRow(ctx context.Context, tx pgx.Tx, sql string, scan func(rows pgx.Rows) error, args ...any) error {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// loadRunEmployees reads the employees a query selects (columns id, party, department, join date,
// exit date, pay type) and counts the days of [from, to] each was employed.
func loadRunEmployees(ctx context.Context, tx pgx.Tx, sql string, args []any, from, to time.Time) ([]*runEmp, map[uuid.UUID]*runEmp, error) {
	var emps []*runEmp
	byID := map[uuid.UUID]*runEmp{}
	err := eachRow(ctx, tx, sql, func(rows pgx.Rows) error {
		e := &runEmp{vars: map[string]decimal.Decimal{}, inputs: map[string]decimal.Decimal{}}
		if err := rows.Scan(&e.id, &e.party, &e.dept, &e.join, &e.exit, &e.payType); err != nil {
			return err
		}
		start, end := from, to
		if j := hr.DateOf(e.join); j.After(start) {
			start = j
		}
		if e.exit != nil && hr.DateOf(*e.exit).Before(end) {
			end = hr.DateOf(*e.exit)
		}
		if !end.Before(start) {
			e.covered = daysBetween(start, end)
		}
		emps = append(emps, e)
		byID[e.id] = e
		return nil
	}, args...)
	return emps, byID, err
}

// salespersonOf matches a sales row's salesperson to an employee: sales documents name the
// salesperson by the employee's id, party or login (ADR-0025).
const salespersonOf = `salesperson_id IN (e.id, e.party_id, e.user_id)`

// loadVars reads every source of variables for the employees of the scope: attendance aggregates,
// the salary in force at the period end, piece work, sales commission, year-to-date tax and the
// loan installments due.
func loadVars(ctx context.Context, tx pgx.Tx, s varScope) error {
	hours := func(minutes decimal.Decimal) decimal.Decimal { return minutes.DivRound(decimal.NewFromInt(60), 4) }
	half := decimal.RequireFromString("0.5")
	if err := eachRow(ctx, tx, `
		SELECT employee_id, count(*),
		       count(*) FILTER (WHERE status NOT IN ('weekly_off','holiday')),
		       count(*) FILTER (WHERE status = 'present'),
		       count(*) FILTER (WHERE status = 'half_day'),
		       count(*) FILTER (WHERE status = 'leave'),
		       count(*) FILTER (WHERE status IN ('absent','unpaid_leave')),
		       count(*) FILTER (WHERE status = 'holiday'),
		       coalesce(sum(worked_minutes), 0)::numeric,
		       coalesce(sum(ot_minutes) FILTER (WHERE status NOT IN ('weekly_off','holiday')), 0)::numeric,
		       coalesce(sum(ot_minutes) FILTER (WHERE status IN ('weekly_off','holiday')), 0)::numeric,
		       coalesce(sum(ot_minutes * ot_multiplier), 0)::numeric,
		       coalesce(sum(late_minutes), 0)::numeric,
		       count(*) FILTER (WHERE late_minutes > 0)
		FROM hr.attendance_days WHERE company_id = $1 AND employee_id = ANY($2) AND work_date BETWEEN $3 AND $4 GROUP BY employee_id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var total, working, present, halfDays, leave, lop, hol, lateCount int
			var worked, ot, otHol, otPay, late decimal.Decimal
			if err := rows.Scan(&emp, &total, &working, &present, &halfDays, &leave, &lop, &hol, &worked, &ot, &otHol, &otPay, &late, &lateCount); err != nil {
				return err
			}
			e := s.byID[emp]
			e.attendance = total
			v := e.vars
			v["WORKING_DAYS"] = d(working)
			v["PRESENT_DAYS"] = d(present).Add(half.Mul(d(halfDays)))
			v["LEAVE_DAYS"] = d(leave)
			v["LOP_DAYS"] = d(lop).Add(half.Mul(d(halfDays)))
			v["HOLIDAYS"] = d(hol)
			v["WORKED_HOURS"], v["OT_HOURS"], v["OT_HOURS_HOLIDAY"], v["OT_PAY_HOURS"] = hours(worked), hours(ot), hours(otHol), hours(otPay)
			v["LATE_MINUTES"], v["LATE_COUNT"] = late, d(lateCount)
			return nil
		}, s.companyID, s.ids, s.from, s.to); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, `
		SELECT DISTINCT ON (employee_id) employee_id, structure_id, "values", rate FROM payroll.employee_salaries
		WHERE company_id = $1 AND employee_id = ANY($2) AND effective_from <= $3 ORDER BY employee_id, effective_from DESC`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var raw []byte
			var structure uuid.UUID
			var rate decimal.Decimal
			if err := rows.Scan(&emp, &structure, &raw, &rate); err != nil {
				return err
			}
			e := s.byID[emp]
			e.structure, e.rate, e.hasSalary = structure, rate, true
			e.values = map[string]decimal.Decimal{}
			return json.Unmarshal(raw, &e.values)
		}, s.companyID, s.ids, s.to); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, `SELECT employee_id, sum(qty), sum(amount) FROM payroll.piece_work WHERE company_id = $1 AND employee_id = ANY($2) AND work_date BETWEEN $3 AND $4 GROUP BY employee_id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var qty, amount decimal.Decimal
			if err := rows.Scan(&emp, &qty, &amount); err != nil {
				return err
			}
			s.byID[emp].vars["PIECES"], s.byID[emp].vars["PIECE_AMOUNT"] = qty, amount
			return nil
		}, s.companyID, s.ids, s.from, s.to); err != nil {
		return err
	}
	// Sales commission of the period (sales.commissions, net of returns and cancellations, which
	// write negative rows) and the salesperson's net sales (sales.daily_sales_summary).
	if err := eachRow(ctx, tx, `
		SELECT e.id, coalesce(sum(c.amount), 0)
		FROM hr.employees e JOIN sales.commissions c ON c.company_id = e.company_id AND c.`+salespersonOf+` AND c.doc_date BETWEEN $3 AND $4
		WHERE e.company_id = $1 AND e.id = ANY($2) GROUP BY e.id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var amount decimal.Decimal
			if err := rows.Scan(&emp, &amount); err != nil {
				return err
			}
			s.byID[emp].vars["COMMISSION_AMOUNT"] = amount
			return nil
		}, s.companyID, s.ids, s.from, s.to); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, `
		SELECT e.id, coalesce(sum(x.revenue), 0)
		FROM hr.employees e JOIN sales.daily_sales_summary x ON x.company_id = e.company_id AND x.`+salespersonOf+` AND x.sale_date BETWEEN $3 AND $4
		WHERE e.company_id = $1 AND e.id = ANY($2) GROUP BY e.id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var amount decimal.Decimal
			if err := rows.Scan(&emp, &amount); err != nil {
				return err
			}
			s.byID[emp].vars["SALES_AMOUNT"] = amount
			return nil
		}, s.companyID, s.ids, s.from, s.to); err != nil {
		return err
	}
	tyStart, _ := taxYear(s.to, s.taxStartMonth)
	if err := eachRow(ctx, tx, `
		SELECT p.employee_id, sum(p.taxable_gross), sum(p.tax) FROM payroll.payslips p JOIN payroll.runs r ON r.id = p.run_id
		WHERE r.company_id = $1 AND r.status IN ('posted','paid') AND p.employee_id = ANY($2) AND p.period_end >= $3 AND p.period_end < $4 GROUP BY p.employee_id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var taxable, tax decimal.Decimal
			if err := rows.Scan(&emp, &taxable, &tax); err != nil {
				return err
			}
			s.byID[emp].vars["YTD_TAXABLE"], s.byID[emp].vars["YTD_TAX"] = taxable, tax
			return nil
		}, s.companyID, s.ids, tyStart, s.from); err != nil {
		return err
	}
	return eachRow(ctx, tx, `
		SELECT i.employee_id, coalesce(sum(i.amount - i.paid_amount) FILTER (WHERE i.due_period <= $3), 0), sum(i.amount - i.paid_amount)
		FROM payroll.loan_installments i JOIN payroll.loans l ON l.id = i.loan_id
		WHERE l.company_id = $1 AND l.status = 'active' AND i.employee_id = ANY($2) AND i.status IN ('pending','partly_paid') GROUP BY i.employee_id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var due, outstanding decimal.Decimal
			if err := rows.Scan(&emp, &due, &outstanding); err != nil {
				return err
			}
			if s.final {
				due = outstanding // a leaver repays everything
			}
			s.byID[emp].vars["LOAN_DUE"], s.byID[emp].vars["LOAN_OUTSTANDING"] = due, outstanding
			return nil
		}, s.companyID, s.ids, s.to)
}

var builtinVar = func() map[string]bool {
	m := map[string]bool{}
	for _, v := range BuiltinVars {
		m[v] = true
	}
	return m
}()

// addInput adds a one-off amount to an employee: to a variable when its code is a built-in one
// (SALES_AMOUNT, LEAVE_ENCASH_DAYS…), else to the input component of that code.
func addInput(e *runEmp, code string, amount decimal.Decimal) {
	if builtinVar[code] {
		e.vars[code] = e.vars[code].Add(amount)
	} else {
		e.inputs[code] = e.inputs[code].Add(amount)
	}
}

// taxContext is what the tax projection needs: the slab function of the tax year, and the months
// and pay periods of the tax year left after the period.
type taxContext struct {
	slab        func(decimal.Decimal) (decimal.Decimal, error)
	monthsLeft  int
	periodsLeft int
}

func loadTaxContext(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, country string, taxStartMonth int, frequency string, periodEnd time.Time) (taxContext, error) {
	var tc taxContext
	_, tyEnd := taxYear(periodEnd, taxStartMonth)
	var slabs []SlabRow
	if err := eachRow(ctx, tx, `SELECT from_amount, to_amount, fixed, rate FROM payroll.tax_slabs WHERE company_id = $1 AND country = $2 AND tax_year = $3`,
		func(rows pgx.Rows) error {
			var s SlabRow
			var to decimal.NullDecimal
			if err := rows.Scan(&s.From, &to, &s.Fixed, &s.Rate); err != nil {
				return err
			}
			if to.Valid {
				s.To = &to.Decimal
			}
			slabs = append(slabs, s)
			return nil
		}, companyID, country, tyEnd.Year()); err != nil {
		return tc, err
	}
	tc.slab = SlabFunc(slabs)
	tc.monthsLeft = (tyEnd.Year()-periodEnd.Year())*12 + int(tyEnd.Month()) - int(periodEnd.Month())
	daysLeft := daysBetween(periodEnd, tyEnd) - 1
	tc.periodsLeft = tc.monthsLeft
	switch frequency {
	case "semi_monthly":
		tc.periodsLeft = tc.monthsLeft * 2
		if periodEnd.Day() <= 15 {
			tc.periodsLeft++
		}
	case "biweekly":
		tc.periodsLeft = daysLeft / 14
	case "weekly":
		tc.periodsLeft = daysLeft / 7
	case "daily":
		tc.periodsLeft = daysLeft
	}
	return tc, nil
}

// finishVars sets the variables that depend on the period as a whole: its length, the unpaid days
// (days outside the employment and days without attendance count as loss of pay; with noAttendance
// only days outside the employment do, besides days marked absent or unpaid), the rate, the tax year
// left and the years of service.
func finishVars(e *runEmp, periodDays int, tc taxContext, periodEnd time.Time, noAttendance bool) {
	v := e.vars
	v["PERIOD_DAYS"] = d(periodDays)
	missing := periodDays - e.attendance
	if noAttendance {
		missing = periodDays - e.covered
	}
	if missing < 0 {
		missing = 0
	}
	v["LOP_DAYS"] = v["LOP_DAYS"].Add(d(missing))
	v["PAID_DAYS"] = d(periodDays).Sub(v["LOP_DAYS"])
	v["RATE"] = e.rate
	v["MONTHS_LEFT"], v["PERIODS_LEFT"] = d(tc.monthsLeft), d(tc.periodsLeft)
	v["YEARS_OF_SERVICE"] = decimal.NewFromInt(int64(daysBetween(hr.DateOf(e.join), periodEnd))).DivRound(decimal.RequireFromString("365.25"), 4)
}

// payTypeClash explains why an employee's pay type does not fit the pay group: an employee paid
// by the period (monthly, semi-monthly, biweekly, weekly) must be in a group of that frequency.
// Daily, hourly, piece-rate, commission and contract pay fits any calendar.
func payTypeClash(payType, frequency string) string {
	switch payType {
	case "monthly", "semi_monthly", "biweekly", "weekly":
		if payType != frequency {
			return "pay type " + payType + " does not match the pay group's " + frequency + " calendar"
		}
	}
	return ""
}

// ---------- piece work from production output ----------

// productionPiece is a work-order completion not yet paid as piece work to a worker of one of its
// operations.
type productionPiece struct {
	PieceWorkInput
	workOrderNo, docNo string
}

// productionPieces finds posted work-order completions (mfg.transformations of kind work_order) in
// [from, to] whose operations name a piece-rate employee as the worker (by employee id or login)
// and that are not yet in payroll.piece_work for that employee. Each completion counts once per
// worker: its good output of the work order's item, at the worker's piece rate in force on the
// completion date (ADR-0025). all = every piece-rate employee of the company.
func productionPieces(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, empIDs []uuid.UUID, all bool, from, to time.Time) ([]productionPiece, error) {
	var out []productionPiece
	err := eachRow(ctx, tx, `
		SELECT DISTINCT ON (t.id, e.id) e.id, t.id, t.doc_date, wo.item_id, o.qty, sal.rate, wo.doc_no, t.doc_no
		FROM mfg.transformations t
		JOIN mfg.work_orders wo ON wo.id = t.work_order_id
		JOIN mfg.work_order_operations op ON op.work_order_id = wo.id AND op.worker_id IS NOT NULL
		JOIN hr.employees e ON e.company_id = t.company_id AND e.deleted_at IS NULL AND e.pay_type = 'piece_rate'
		                   AND (op.worker_id = e.id OR op.worker_id = e.user_id)
		CROSS JOIN LATERAL (SELECT sum(x.qty) AS qty FROM mfg.transformation_outputs x
		                    WHERE x.transformation_id = t.id AND x.item_id = wo.item_id AND NOT x.is_waste) o
		CROSS JOIN LATERAL (SELECT s.rate FROM payroll.employee_salaries s
		                    WHERE s.employee_id = e.id AND s.effective_from <= t.doc_date ORDER BY s.effective_from DESC LIMIT 1) sal
		WHERE t.company_id = $1 AND t.kind = 'work_order' AND t.status = 'posted' AND t.doc_date BETWEEN $2 AND $3
		  AND ($4 OR e.id = ANY($5)) AND o.qty > 0
		  AND NOT EXISTS (SELECT 1 FROM payroll.piece_work pw WHERE pw.transformation_id = t.id AND pw.employee_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM payroll.payslips p JOIN payroll.runs r ON r.id = p.run_id
		                  WHERE p.employee_id = e.id AND r.status IN ('approved','posted','paid') AND t.doc_date BETWEEN p.period_start AND p.period_end)
		ORDER BY t.id, e.id`,
		func(rows pgx.Rows) error {
			var p productionPiece
			if err := rows.Scan(&p.EmployeeID, &p.TransformationID, &p.Date, &p.ItemID, &p.Qty, &p.Rate, &p.workOrderNo, &p.docNo); err != nil {
				return err
			}
			p.CompanyID = companyID
			p.Note = "Work order " + p.workOrderNo + ", output " + p.docNo
			out = append(out, p)
			return nil
		}, companyID, hr.DateOf(from), hr.DateOf(to), all, empIDs)
	return out, err
}

// syncProductionPieceWork records the piece work that production output earned in [from, to]
// and removes piece work of completions cancelled since (unless an approved run already paid it).
// It returns the number of rows added.
func syncProductionPieceWork(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, empIDs []uuid.UUID, all bool, from, to time.Time) (int, error) {
	if !all && len(empIDs) == 0 {
		return 0, nil
	}
	var dropped []uuid.UUID
	if err := eachRow(ctx, tx, `
		DELETE FROM payroll.piece_work pw USING mfg.transformations t
		WHERE pw.transformation_id = t.id AND t.status = 'cancelled' AND pw.company_id = $1 AND ($2 OR pw.employee_id = ANY($3))
		  AND pw.work_date BETWEEN $4 AND $5
		  AND NOT EXISTS (SELECT 1 FROM payroll.payslips p JOIN payroll.runs r ON r.id = p.run_id
		                  WHERE p.employee_id = pw.employee_id AND r.status IN ('approved','posted','paid') AND pw.work_date BETWEEN p.period_start AND p.period_end)
		RETURNING pw.id`,
		func(rows pgx.Rows) error {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			dropped = append(dropped, id)
			return nil
		}, companyID, all, empIDs, hr.DateOf(from), hr.DateOf(to)); err != nil {
		return 0, err
	}
	for _, id := range dropped {
		if err := audit.Write(ctx, tx, "payroll.piece_work", id, audit.ActionDelete, nil, map[string]any{"reason": "production output cancelled"}); err != nil {
			return 0, err
		}
	}
	pieces, err := productionPieces(ctx, tx, companyID, empIDs, all, from, to)
	if err != nil {
		return 0, err
	}
	for _, p := range pieces {
		if _, err := AddPieceWorkTx(ctx, tx, p.PieceWorkInput); err != nil {
			return 0, err
		}
	}
	return len(pieces), nil
}
