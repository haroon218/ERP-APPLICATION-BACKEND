package payroll

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Run statuses. The only moves allowed are:
// draft → computed → approved → posted → paid, computed → draft (unlock) and posted → reversed.
const (
	StatusDraft    = "draft"
	StatusComputed = "computed"
	StatusApproved = "approved"
	StatusPosted   = "posted"
	StatusPaid     = "paid"
	StatusReversed = "reversed"
)

// Run is a payroll run: one pay group (or one leaving employee) for one period.
type Run struct {
	ID                    uuid.UUID       `json:"id"`
	CompanyID             uuid.UUID       `json:"company_id"`
	DocNo                 string          `json:"doc_no"`
	PayGroupID            uuid.UUID       `json:"pay_group_id"`
	Kind                  string          `json:"kind"`
	EmployeeID            uuid.UUID       `json:"employee_id"`
	PeriodStart           time.Time       `json:"period_start"`
	PeriodEnd             time.Time       `json:"period_end"`
	Status                string          `json:"status"`
	EmployeeCount         int             `json:"employee_count"`
	Gross                 decimal.Decimal `json:"gross"`
	Deductions            decimal.Decimal `json:"deductions"`
	EmployerContributions decimal.Decimal `json:"employer_contributions"`
	Net                   decimal.Decimal `json:"net"`
	ErrorCount            int             `json:"error_count"`
	JournalID             uuid.UUID       `json:"journal_id"`
	PaymentJournalID      uuid.UUID       `json:"payment_journal_id"`
	ReversalJournalID     uuid.UUID       `json:"reversal_journal_id"`
	ComputedBy            uuid.UUID       `json:"computed_by"`
	ApprovedBy            uuid.UUID       `json:"approved_by"`
	PostedBy              uuid.UUID       `json:"posted_by"`
	Version               int             `json:"version"`
}

const zeroUUID = `'00000000-0000-0000-0000-000000000000'::uuid`

const runSelect = `
	SELECT id, company_id, doc_no, pay_group_id, kind, coalesce(employee_id, ` + zeroUUID + `), period_start, period_end, status, employee_count,
	       gross, deductions, employer_contributions, net, error_count, coalesce(journal_id, ` + zeroUUID + `),
	       coalesce(payment_journal_id, ` + zeroUUID + `), coalesce(reversal_journal_id, ` + zeroUUID + `), version,
	       coalesce(computed_by, ` + zeroUUID + `), coalesce(approved_by, ` + zeroUUID + `), coalesce(posted_by, ` + zeroUUID + `)
	FROM payroll.runs`

func scanRun(row pgx.Row) (Run, error) {
	var r Run
	err := row.Scan(&r.ID, &r.CompanyID, &r.DocNo, &r.PayGroupID, &r.Kind, &r.EmployeeID, &r.PeriodStart, &r.PeriodEnd, &r.Status, &r.EmployeeCount,
		&r.Gross, &r.Deductions, &r.EmployerContributions, &r.Net, &r.ErrorCount, &r.JournalID, &r.PaymentJournalID, &r.ReversalJournalID, &r.Version,
		&r.ComputedBy, &r.ApprovedBy, &r.PostedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, apperr.NotFound("payroll run")
	}
	return r, err
}

// lockRun loads a run and locks it for the rest of the transaction, so two people cannot move the
// same run at once.
func lockRun(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (Run, error) {
	return readRun(ctx, tx, runID, " FOR UPDATE")
}

// readRun loads a run of the caller's company.
func readRun(ctx context.Context, tx pgx.Tx, runID uuid.UUID, lock string) (Run, error) {
	r, err := scanRun(tx.QueryRow(ctx, runSelect+` WHERE id = $1`+lock, runID))
	if err != nil {
		return Run{}, err
	}
	if err := hr.CheckCompany(ctx, r.CompanyID, "payroll run"); err != nil {
		return Run{}, err
	}
	return r, nil
}

// need is the state-machine guard.
func need(r Run, action string, allowed ...string) error {
	for _, s := range allowed {
		if r.Status == s {
			return nil
		}
	}
	return apperr.Conflict("bad_run_status", "run %s is %s; it must be %s to %s", r.DocNo, r.Status, strings.Join(allowed, " or "), action)
}

// separate is the maker-checker guard: whoever computed a run may not approve it, and whoever
// approved it may not post it, unless they hold payroll.run.override_sod. Each use of the override
// is written to the audit log. A step done by an unknown user (a system job) does not block.
func separate(ctx context.Context, tx pgx.Tx, r Run, previousBy uuid.UUID, rule string) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	if id.UserID == uuid.Nil || previousBy == uuid.Nil || previousBy != id.UserID {
		return nil
	}
	if !id.Can(PermRunOverrideSoD) {
		if rule == "compute_approve" {
			return apperr.Forbidden("segregation_of_duties", "you computed run %s, so another person must approve it", r.DocNo)
		}
		return apperr.Forbidden("segregation_of_duties", "you approved run %s, so another person must post it", r.DocNo)
	}
	return audit.Write(ctx, tx, "payroll.run", r.ID, audit.ActionOverride, nil,
		map[string]any{"rule": rule, "doc_no": r.DocNo, "permission": PermRunOverrideSoD})
}

// RunInput creates a regular run.
type RunInput struct {
	CompanyID   uuid.UUID `json:"company_id"`
	PayGroupID  uuid.UUID `json:"pay_group_id"`
	PeriodStart time.Time `json:"period_start"`
	PeriodEnd   time.Time `json:"period_end"`
}

// CreateRun opens a draft run for a pay group and period. Periods of one group may not overlap.
func (s *Service) CreateRun(ctx context.Context, in RunInput) (Run, error) {
	var out Run
	err := s.tx(ctx, PermRunCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		from, to := hr.DateOf(in.PeriodStart), hr.DateOf(in.PeriodEnd)
		if in.PeriodStart.IsZero() || to.Before(from) || to.Sub(from) > 92*24*time.Hour {
			return apperr.Validation("bad_period", "the period must be between 1 and 92 days")
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payroll.pay_groups WHERE id = $1 AND company_id = $2)`, in.PayGroupID, in.CompanyID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return apperr.NotFound("pay group")
		}
		var clash string
		err := tx.QueryRow(ctx, `SELECT doc_no FROM payroll.runs WHERE pay_group_id = $1 AND kind = 'regular' AND status <> 'reversed' AND period_start <= $3 AND period_end >= $2 LIMIT 1`,
			in.PayGroupID, from, to).Scan(&clash)
		if err == nil {
			return apperr.Conflict("period_overlap", "run %s already covers part of this period", clash)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "payroll.run", "PR")
		if err != nil {
			return err
		}
		newID := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO payroll.runs (id, tenant_id, company_id, doc_no, pay_group_id, period_start, period_end, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			newID, id.TenantID, in.CompanyID, docNo, in.PayGroupID, from, to, nullUUID(id.UserID)); err != nil {
			if uniqueViolation(err) {
				return apperr.Conflict("period_overlap", "a run for this pay group and period already exists")
			}
			return err
		}
		if out, err = lockRun(ctx, tx, newID); err != nil {
			return err
		}
		return recordRun(ctx, tx, nil, out, audit.ActionCreate, "payroll.run.created")
	})
	return out, err
}

// FinalInput starts a final settlement.
type FinalInput struct {
	CompanyID  uuid.UUID `json:"company_id"`
	EmployeeID uuid.UUID `json:"employee_id"`
	LastDay    time.Time `json:"last_day"`
}

// CreateFinalRun opens a final-settlement run for one leaving employee: pay from the day after the
// last posted payslip to the last working day, with YEARS_OF_SERVICE, LEAVE_ENCASH_DAYS and the
// whole loan balance (LOAN_DUE) available to the structure's formulas. It goes through the same
// compute → approve → post → pay steps; posting marks the employee as exited.
func (s *Service) CreateFinalRun(ctx context.Context, in FinalInput) (Run, error) {
	var out Run
	err := s.tx(ctx, PermRunCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		emp, err := hr.GetEmployeeTx(ctx, tx, in.EmployeeID)
		if err != nil {
			return err
		}
		last := hr.DateOf(in.LastDay)
		if emp.CompanyID != in.CompanyID {
			return apperr.NotFound("employee")
		}
		if emp.Status == "exited" {
			return apperr.Conflict("employee_exited", "this employee is already settled")
		}
		if emp.PayGroupID == uuid.Nil {
			return apperr.Validation("no_pay_group", "the employee has no pay group")
		}
		if in.LastDay.IsZero() || last.Before(hr.DateOf(emp.JoinDate)) {
			return apperr.Validation("bad_last_day", "the last working day is missing or before the joining date")
		}
		var open string
		err = tx.QueryRow(ctx, `
			SELECT r.doc_no FROM payroll.runs r
			WHERE r.status NOT IN ('reversed') AND ((r.kind = 'final' AND r.employee_id = $1)
			   OR (r.kind = 'regular' AND r.status IN ('computed','approved') AND EXISTS (SELECT 1 FROM payroll.payslips p WHERE p.run_id = r.id AND p.employee_id = $1)))
			LIMIT 1`, in.EmployeeID).Scan(&open)
		if err == nil {
			return apperr.Conflict("run_in_progress", "run %s already includes this employee; post or unlock it first", open)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		start := hr.Date(last.Year(), last.Month(), 1)
		var paidTo *time.Time
		if err := tx.QueryRow(ctx, `SELECT max(p.period_end) FROM payroll.payslips p JOIN payroll.runs r ON r.id = p.run_id WHERE p.employee_id = $1 AND r.status IN ('posted','paid')`, in.EmployeeID).Scan(&paidTo); err != nil {
			return err
		}
		if paidTo != nil && !hr.DateOf(*paidTo).Before(start) {
			start = hr.DateOf(*paidTo).AddDate(0, 0, 1)
		}
		if j := hr.DateOf(emp.JoinDate); j.After(start) {
			start = j
		}
		if start.After(last) {
			return apperr.Conflict("already_paid", "this employee is already paid through %s", last.Format("2006-01-02"))
		}
		if _, err := tx.Exec(ctx, `UPDATE hr.employees SET exit_date = $2, status = 'on_notice', updated_at = now(), version = version + 1 WHERE id = $1`, in.EmployeeID, last); err != nil {
			return err
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "payroll.final", "FS")
		if err != nil {
			return err
		}
		newID := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO payroll.runs (id, tenant_id, company_id, doc_no, pay_group_id, kind, employee_id, period_start, period_end, created_by) VALUES ($1, $2, $3, $4, $5, 'final', $6, $7, $8, $9)`,
			newID, id.TenantID, in.CompanyID, docNo, emp.PayGroupID, in.EmployeeID, start, last, nullUUID(id.UserID)); err != nil {
			return err
		}
		if out, err = lockRun(ctx, tx, newID); err != nil {
			return err
		}
		return recordRun(ctx, tx, nil, out, audit.ActionCreate, "payroll.final_settlement.created")
	})
	return out, err
}

// recordRun writes the audit row and the outbox event of a run's change, inside the business
// transaction. The payload carries run totals only, never an employee's pay.
func recordRun(ctx context.Context, tx pgx.Tx, before *Run, after Run, action, event string) error {
	var b any
	if before != nil {
		b = runSummary(*before)
	}
	sum := runSummary(after)
	return record(ctx, tx, "payroll.run", after.ID, action, b, sum, event, sum)
}

func runSummary(r Run) map[string]any {
	m := map[string]any{
		"doc_no": r.DocNo, "kind": r.Kind, "status": r.Status, "company_id": r.CompanyID, "pay_group_id": r.PayGroupID,
		"period_start": r.PeriodStart.Format("2006-01-02"), "period_end": r.PeriodEnd.Format("2006-01-02"),
		"employee_count": r.EmployeeCount, "error_count": r.ErrorCount,
		"gross": r.Gross, "deductions": r.Deductions, "employer_contributions": r.EmployerContributions, "net": r.Net,
	}
	if r.EmployeeID != uuid.Nil {
		m["employee_id"] = r.EmployeeID
	}
	for k, v := range map[string]uuid.UUID{"journal_id": r.JournalID, "payment_journal_id": r.PaymentJournalID, "reversal_journal_id": r.ReversalJournalID} {
		if v != uuid.Nil {
			m[k] = v
		}
	}
	return m
}

// ---------- compute ----------

type runEmp struct {
	id, party  uuid.UUID
	dept       *uuid.UUID
	join       time.Time
	exit       *time.Time
	structure  uuid.UUID
	values     map[string]decimal.Decimal
	rate       decimal.Decimal
	hasSalary  bool
	vars       map[string]decimal.Decimal
	inputs     map[string]decimal.Decimal
	attendance int // attendance days found in the period
	covered    int // days of the period the employee was employed
}

func d(n int) decimal.Decimal { return decimal.NewFromInt(int64(n)) }

func daysBetween(from, to time.Time) int { return int(to.Sub(from).Hours()/24) + 1 }

// taxYear returns the start and end of the tax year containing day, for a tax year starting in startMonth.
func taxYear(day time.Time, startMonth int) (time.Time, time.Time) {
	start := hr.Date(day.Year(), time.Month(startMonth), 1)
	if day.Before(start) {
		start = start.AddDate(-1, 0, 0)
	}
	return start, start.AddDate(1, 0, -1)
}

// Compute calculates every payslip of a run. It can be repeated while the run is draft or computed;
// each time it locks the period's attendance, throws away the old payslips and writes new ones.
// A payslip that cannot be computed is stored with its error and blocks approval.
func (s *Service) Compute(ctx context.Context, runID uuid.UUID) (Run, error) {
	var out Run
	err := s.tx(ctx, PermRunCompute, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		r, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := need(r, "be computed", StatusDraft, StatusComputed); err != nil {
			return err
		}
		if err := computeTx(ctx, tx, id, r); err != nil {
			return err
		}
		if out, err = lockRun(ctx, tx, runID); err != nil {
			return err
		}
		return recordRun(ctx, tx, &r, out, audit.ActionUpdate, "payroll.run.computed")
	})
	return out, err
}

func computeTx(ctx context.Context, tx pgx.Tx, id tenancy.Identity, r Run) error {
	var frequency, country string
	var taxStartMonth int
	var netRounding decimal.Decimal
	if err := tx.QueryRow(ctx, `SELECT frequency, country, tax_year_start_month, net_rounding FROM payroll.pay_groups WHERE id = $1`, r.PayGroupID).
		Scan(&frequency, &country, &taxStartMonth, &netRounding); err != nil {
		return err
	}
	final := r.Kind == "final"

	// 1. Who is paid.
	q := `SELECT e.id, e.party_id, e.department_id, e.join_date, e.exit_date FROM hr.employees e WHERE e.company_id = $1 AND e.deleted_at IS NULL AND `
	args := []any{r.CompanyID}
	if final {
		q += `e.id = $2`
		args = append(args, r.EmployeeID)
	} else {
		q += `e.pay_group_id = $2 AND e.status <> 'exited' AND e.join_date <= $4 AND (e.exit_date IS NULL OR e.exit_date >= $3)
		      AND NOT EXISTS (SELECT 1 FROM payroll.runs f WHERE f.kind = 'final' AND f.employee_id = e.id AND f.status <> 'reversed')`
		args = append(args, r.PayGroupID, r.PeriodStart, r.PeriodEnd)
	}
	rows, err := tx.Query(ctx, q+` ORDER BY e.id`, args...)
	if err != nil {
		return err
	}
	var emps []*runEmp
	byID := map[uuid.UUID]*runEmp{}
	for rows.Next() {
		e := &runEmp{vars: map[string]decimal.Decimal{}, inputs: map[string]decimal.Decimal{}}
		if err := rows.Scan(&e.id, &e.party, &e.dept, &e.join, &e.exit); err != nil {
			rows.Close()
			return err
		}
		from, to := r.PeriodStart, r.PeriodEnd
		if j := hr.DateOf(e.join); j.After(from) {
			from = j
		}
		if e.exit != nil && hr.DateOf(*e.exit).Before(to) {
			to = hr.DateOf(*e.exit)
		}
		if !to.Before(from) {
			e.covered = daysBetween(from, to)
		}
		emps = append(emps, e)
		byID[e.id] = e
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	empIDs := make([]uuid.UUID, len(emps))
	for i, e := range emps {
		empIDs[i] = e.id
	}
	each := func(sql string, scan func(rows pgx.Rows) error, args ...any) error {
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

	// 2. Attendance: compute the days HR has not computed yet, then lock the period.
	if err := each(`SELECT employee_id, count(*) FROM hr.attendance_days WHERE company_id = $1 AND employee_id = ANY($2) AND work_date BETWEEN $3 AND $4 GROUP BY employee_id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var n int
			if err := rows.Scan(&emp, &n); err != nil {
				return err
			}
			byID[emp].attendance = n
			return nil
		}, r.CompanyID, empIDs, r.PeriodStart, r.PeriodEnd); err != nil {
		return err
	}
	var gaps []uuid.UUID
	for _, e := range emps {
		if e.attendance < e.covered {
			gaps = append(gaps, e.id)
		}
	}
	if len(gaps) > 0 {
		if _, err := hr.ComputeRangeTx(ctx, tx, r.CompanyID, r.PeriodStart, r.PeriodEnd, gaps); err != nil {
			return err
		}
	}
	if err := hr.SetLockedTx(ctx, tx, r.CompanyID, empIDs, r.PeriodStart, r.PeriodEnd, true); err != nil {
		return err
	}

	// 3. Variables, loaded for the whole run with one query each.
	periodDays := daysBetween(r.PeriodStart, r.PeriodEnd)
	if final && frequency == "monthly" { // a leaver's month is prorated over the whole calendar month
		periodDays = hr.Date(r.PeriodEnd.Year(), r.PeriodEnd.Month(), 1).AddDate(0, 1, -1).Day()
	}
	hours := func(minutes decimal.Decimal) decimal.Decimal { return minutes.DivRound(decimal.NewFromInt(60), 4) }
	half := decimal.RequireFromString("0.5")
	if err := each(`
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
			e := byID[emp]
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
		}, r.CompanyID, empIDs, r.PeriodStart, r.PeriodEnd); err != nil {
		return err
	}
	if err := each(`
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
			e := byID[emp]
			e.structure, e.rate, e.hasSalary = structure, rate, true
			e.values = map[string]decimal.Decimal{}
			return json.Unmarshal(raw, &e.values)
		}, r.CompanyID, empIDs, r.PeriodEnd); err != nil {
		return err
	}
	if err := each(`SELECT employee_id, sum(qty), sum(amount) FROM payroll.piece_work WHERE company_id = $1 AND employee_id = ANY($2) AND work_date BETWEEN $3 AND $4 GROUP BY employee_id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var qty, amount decimal.Decimal
			if err := rows.Scan(&emp, &qty, &amount); err != nil {
				return err
			}
			byID[emp].vars["PIECES"], byID[emp].vars["PIECE_AMOUNT"] = qty, amount
			return nil
		}, r.CompanyID, empIDs, r.PeriodStart, r.PeriodEnd); err != nil {
		return err
	}
	tyStart, tyEnd := taxYear(r.PeriodEnd, taxStartMonth)
	if err := each(`
		SELECT p.employee_id, sum(p.taxable_gross), sum(p.tax) FROM payroll.payslips p JOIN payroll.runs r ON r.id = p.run_id
		WHERE r.company_id = $1 AND r.status IN ('posted','paid') AND p.employee_id = ANY($2) AND p.period_end >= $3 AND p.period_end < $4 GROUP BY p.employee_id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var taxable, tax decimal.Decimal
			if err := rows.Scan(&emp, &taxable, &tax); err != nil {
				return err
			}
			byID[emp].vars["YTD_TAXABLE"], byID[emp].vars["YTD_TAX"] = taxable, tax
			return nil
		}, r.CompanyID, empIDs, tyStart, r.PeriodStart); err != nil {
		return err
	}
	if err := each(`
		SELECT i.employee_id, coalesce(sum(i.amount - i.paid_amount) FILTER (WHERE i.due_period <= $3), 0), sum(i.amount - i.paid_amount)
		FROM payroll.loan_installments i JOIN payroll.loans l ON l.id = i.loan_id
		WHERE l.company_id = $1 AND l.status = 'active' AND i.employee_id = ANY($2) AND i.status IN ('pending','partly_paid') GROUP BY i.employee_id`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var due, outstanding decimal.Decimal
			if err := rows.Scan(&emp, &due, &outstanding); err != nil {
				return err
			}
			if final {
				due = outstanding // a leaver repays everything
			}
			byID[emp].vars["LOAN_DUE"], byID[emp].vars["LOAN_OUTSTANDING"] = due, outstanding
			return nil
		}, r.CompanyID, empIDs, r.PeriodEnd); err != nil {
		return err
	}
	// One-off inputs: release the ones this run held, then take everything pending up to the period end.
	if _, err := tx.Exec(ctx, `UPDATE payroll.inputs SET run_id = NULL WHERE run_id = $1 AND NOT consumed`, r.ID); err != nil {
		return err
	}
	builtin := map[string]bool{}
	for _, v := range BuiltinVars {
		builtin[v] = true
	}
	if err := each(`
		UPDATE payroll.inputs SET run_id = $1
		WHERE company_id = $2 AND employee_id = ANY($3) AND NOT consumed AND run_id IS NULL AND effective_date <= $4
		RETURNING employee_id, code, amount`,
		func(rows pgx.Rows) error {
			var emp uuid.UUID
			var code string
			var amount decimal.Decimal
			if err := rows.Scan(&emp, &code, &amount); err != nil {
				return err
			}
			e := byID[emp]
			if builtin[code] {
				e.vars[code] = e.vars[code].Add(amount)
			} else {
				e.inputs[code] = e.inputs[code].Add(amount)
			}
			return nil
		}, r.ID, r.CompanyID, empIDs, r.PeriodEnd); err != nil {
		return err
	}
	var slabs []SlabRow
	if err := each(`SELECT from_amount, to_amount, fixed, rate FROM payroll.tax_slabs WHERE company_id = $1 AND country = $2 AND tax_year = $3`,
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
		}, r.CompanyID, country, tyEnd.Year()); err != nil {
		return err
	}
	slab := SlabFunc(slabs)

	monthsLeft := (tyEnd.Year()-r.PeriodEnd.Year())*12 + int(tyEnd.Month()) - int(r.PeriodEnd.Month())
	daysLeft := daysBetween(r.PeriodEnd, tyEnd) - 1
	periodsLeft := monthsLeft
	switch frequency {
	case "semi_monthly":
		periodsLeft = monthsLeft * 2
		if r.PeriodEnd.Day() <= 15 {
			periodsLeft++
		}
	case "biweekly":
		periodsLeft = daysLeft / 14
	case "weekly":
		periodsLeft = daysLeft / 7
	case "daily":
		periodsLeft = daysLeft
	}

	// 4. Compute each payslip. Structures are compiled once.
	plans := map[uuid.UUID]*Plan{}
	planErr := map[uuid.UUID]error{}
	type lineRow struct {
		slip uuid.UUID
		l    SlipLine
	}
	var (
		slipIDs                                       = make([]uuid.UUID, 0, len(emps))
		parties                                       = make([]uuid.UUID, 0, len(emps))
		depts, gross, ded, er, net, tg, tax, vs, errs []string
		lines                                         []lineRow
		tGross, tDed, tER, tNet                       decimal.Decimal
		errorCount                                    int
	)
	var leaveDays decimal.Decimal
	if final {
		ld, err := hr.EncashableBalanceTx(ctx, tx, r.EmployeeID, r.PeriodEnd.Year())
		if err != nil {
			return err
		}
		leaveDays = ld
	}
	for _, e := range emps {
		v := e.vars
		v["PERIOD_DAYS"] = d(periodDays)
		// Days of the period outside the employment, and days with no attendance at all, are unpaid.
		missing := periodDays - e.attendance
		if missing < 0 {
			missing = 0
		}
		v["LOP_DAYS"] = v["LOP_DAYS"].Add(d(missing))
		v["PAID_DAYS"] = d(periodDays).Sub(v["LOP_DAYS"])
		v["RATE"] = e.rate
		v["MONTHS_LEFT"], v["PERIODS_LEFT"] = d(monthsLeft), d(periodsLeft)
		v["YEARS_OF_SERVICE"] = decimal.NewFromInt(int64(daysBetween(hr.DateOf(e.join), r.PeriodEnd))).DivRound(decimal.RequireFromString("365.25"), 4)
		if final {
			v["FINAL"] = decimal.NewFromInt(1)
			v["LEAVE_ENCASH_DAYS"] = v["LEAVE_ENCASH_DAYS"].Add(leaveDays)
		}
		var slip Slip
		var cerr error
		switch {
		case !e.hasSalary:
			cerr = errors.New("no salary structure is assigned")
		default:
			plan, ok := plans[e.structure]
			if !ok && planErr[e.structure] == nil {
				plan, planErr[e.structure] = loadPlan(ctx, tx, e.structure)
				plans[e.structure] = plan
			}
			if err := planErr[e.structure]; err != nil {
				cerr = err
				break
			}
			known := map[string]bool{}
			for _, c := range plan.comps {
				known[c.Code] = c.Calc == CalcInput
			}
			for code := range e.inputs {
				if !known[code] {
					cerr = errors.New("input " + code + " has no input component in the salary structure")
				}
			}
			if cerr == nil {
				slip, cerr = plan.Compute(SlipInput{Vars: v, Values: e.values, Inputs: e.inputs, Slab: slab, NetRounding: netRounding})
			}
		}
		slipID := ids.New()
		msg := ""
		if cerr != nil {
			msg = cerr.Error()
			if ae := (*apperr.Error)(nil); errors.As(cerr, &ae) {
				msg = ae.Detail
			}
			slip = Slip{}
			errorCount++
		}
		strVars := make(map[string]string, len(v))
		for k, x := range v {
			if !x.IsZero() {
				strVars[k] = x.String()
			}
		}
		rawVars, _ := json.Marshal(strVars)
		dept := ""
		if e.dept != nil {
			dept = e.dept.String()
		}
		slipIDs, parties, depts = append(slipIDs, slipID), append(parties, e.party), append(depts, dept)
		gross, ded, er, net = append(gross, slip.Gross.String()), append(ded, slip.Deductions.String()), append(er, slip.EmployerContributions.String()), append(net, slip.Net.String())
		tg, tax, vs, errs = append(tg, slip.TaxableGross.String()), append(tax, slip.Tax.String()), append(vs, string(rawVars)), append(errs, msg)
		for _, l := range slip.Lines {
			if l.Amount.IsZero() {
				continue
			}
			lines = append(lines, lineRow{slipID, l})
		}
		tGross, tDed, tER, tNet = tGross.Add(slip.Gross), tDed.Add(slip.Deductions), tER.Add(slip.EmployerContributions), tNet.Add(slip.Net)
	}

	// 5. Replace the run's payslips: two set-based inserts, whatever the number of employees.
	if _, err := tx.Exec(ctx, `DELETE FROM payroll.payslips WHERE run_id = $1`, r.ID); err != nil {
		return err
	}
	if len(emps) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO payroll.payslips (id, tenant_id, company_id, run_id, employee_id, party_id, department_id, period_start, period_end,
				gross, deductions, employer_contributions, net, taxable_gross, tax, vars, error)
			SELECT u.id, $1, $2, $3, u.emp, u.party, nullif(u.dept, '')::uuid, $4, $5,
			       u.gross::numeric, u.ded::numeric, u.er::numeric, u.net::numeric, u.tg::numeric, u.tax::numeric, u.vars::jsonb, nullif(u.err, '')
			FROM unnest($6::uuid[], $7::uuid[], $8::uuid[], $9::text[], $10::text[], $11::text[], $12::text[], $13::text[], $14::text[], $15::text[], $16::text[], $17::text[])
			     AS u(id, emp, party, dept, gross, ded, er, net, tg, tax, vars, err)`,
			id.TenantID, r.CompanyID, r.ID, r.PeriodStart, r.PeriodEnd, slipIDs, empIDs, parties, depts, gross, ded, er, net, tg, tax, vs, errs); err != nil {
			return err
		}
	}
	const chunk = 20000
	for from := 0; from < len(lines); from += chunk {
		to := from + chunk
		if to > len(lines) {
			to = len(lines)
		}
		n := to - from
		lIDs, lSlips := make([]uuid.UUID, n), make([]uuid.UUID, n)
		comp, code, name, kind, amount, role, formula, inputs := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		taxable, sortNo := make([]bool, n), make([]int32, n)
		for i, lr := range lines[from:to] {
			l := lr.l
			lIDs[i], lSlips[i] = ids.New(), lr.slip
			if l.ID != uuid.Nil {
				comp[i] = l.ID.String()
			}
			raw, _ := json.Marshal(l.Inputs)
			if l.Inputs == nil {
				raw = []byte(`{}`)
			}
			code[i], name[i], kind[i], amount[i], role[i], formula[i], inputs[i] = l.Code, l.Name, l.Kind, l.Amount.String(), l.AccountRole, l.Formula, string(raw)
			taxable[i], sortNo[i] = l.Taxable, int32(l.Sort)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO payroll.payslip_lines (id, tenant_id, payslip_id, component_id, code, name, kind, amount, account_role, taxable, formula, inputs, sort_order)
			SELECT u.id, $1, u.slip, nullif(u.comp, '')::uuid, u.code, u.name, u.kind, u.amount::numeric, u.role, u.taxable, nullif(u.formula, ''), u.inputs::jsonb, u.sort
			FROM unnest($2::uuid[], $3::uuid[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::bool[], $11::text[], $12::text[], $13::int4[])
			     AS u(id, slip, comp, code, name, kind, amount, role, taxable, formula, inputs, sort)`,
			id.TenantID, lIDs, lSlips, comp, code, name, kind, amount, role, taxable, formula, inputs, sortNo); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `
		UPDATE payroll.runs SET status = 'computed', employee_count = $2, gross = $3, deductions = $4, employer_contributions = $5, net = $6, error_count = $7,
			computed_at = now(), computed_by = $8, updated_at = now(), version = version + 1 WHERE id = $1`,
		r.ID, len(emps), tGross, tDed, tER, tNet, errorCount, nullUUID(id.UserID))
	return err
}

// ---------- unlock, approve ----------

func runEmployees(ctx context.Context, tx pgx.Tx, runID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT employee_id FROM payroll.payslips WHERE run_id = $1`, runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// release undoes what computing holds: the attendance lock and the one-off inputs.
func release(ctx context.Context, tx pgx.Tx, r Run) error {
	emps, err := runEmployees(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if err := hr.SetLockedTx(ctx, tx, r.CompanyID, emps, r.PeriodStart, r.PeriodEnd, false); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE payroll.inputs SET run_id = NULL, consumed = false WHERE run_id = $1`, r.ID)
	return err
}

// Unlock takes a computed run back to draft: attendance is unlocked for corrections and the
// payslips are discarded. An approved run cannot be unlocked.
func (s *Service) Unlock(ctx context.Context, runID uuid.UUID) error {
	return s.tx(ctx, PermRunCompute, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		r, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := need(r, "be unlocked", StatusComputed); err != nil {
			return err
		}
		if err := release(ctx, tx, r); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM payroll.payslips WHERE run_id = $1`, runID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll.runs SET status = 'draft', employee_count = 0, gross = 0, deductions = 0, employer_contributions = 0, net = 0, error_count = 0,
			computed_at = NULL, computed_by = NULL, updated_at = now(), version = version + 1 WHERE id = $1`, runID); err != nil {
			return err
		}
		after, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		return recordRun(ctx, tx, &r, after, audit.ActionUpdate, "payroll.run.unlocked")
	})
}

// Approve freezes a computed run. It is refused while any payslip has an error or the run is empty.
// After approval the run can no longer be computed again.
func (s *Service) Approve(ctx context.Context, runID uuid.UUID) error {
	return s.tx(ctx, PermRunApprove, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		r, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := need(r, "be approved", StatusComputed); err != nil {
			return err
		}
		if r.ErrorCount > 0 {
			return apperr.Conflict("run_has_errors", "%d payslips have errors; fix them and compute again", r.ErrorCount)
		}
		if r.EmployeeCount == 0 {
			return apperr.Conflict("run_empty", "the run has no employees")
		}
		if err := separate(ctx, tx, r, r.ComputedBy, "compute_approve"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll.runs SET status = 'approved', approved_by = $2, approved_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`, runID, nullUUID(id.UserID)); err != nil {
			return err
		}
		after, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		return recordRun(ctx, tx, &r, after, audit.ActionApprove, "payroll.run.approved")
	})
}

// ---------- post, pay, reverse ----------

// journalLines builds the payroll journal of a run from its payslip lines:
//
//	earning                → Dr its role (salary expense), by department
//	deduction on an expense role (loss of pay) → reduces that debit
//	employer contribution  → Dr employer contribution expense, Cr its payable role
//	other deduction        → Cr its role (tax, provident fund, social security payable)
//	loan deduction         → Cr staff advances for the employee
//	net pay                → Cr salary payable for the employee
func journalLines(ctx context.Context, tx pgx.Tx, runID uuid.UUID) ([]acct.Line, error) {
	type key struct{ role, dept string }
	debit := map[key]decimal.Decimal{}
	credit := map[string]decimal.Decimal{}
	expenseRoles := map[string]bool{acct.RoleSalaryExpense: true, acct.RoleEmployerContribExp: true}
	type agg struct {
		kind, role, dept string
		amount           decimal.Decimal
	}
	rows, err := tx.Query(ctx, `
		SELECT l.kind, l.account_role, coalesce(d.name, ''), sum(l.amount)
		FROM payroll.payslip_lines l JOIN payroll.payslips p ON p.id = l.payslip_id LEFT JOIN hr.departments d ON d.id = p.department_id
		WHERE p.run_id = $1 AND NOT (l.kind = 'deduction' AND l.account_role = $2)
		GROUP BY l.kind, l.account_role, coalesce(d.name, '')`, runID, acct.RoleStaffAdvances)
	if err != nil {
		return nil, err
	}
	var aggs []agg
	for rows.Next() {
		var a agg
		if err := rows.Scan(&a.kind, &a.role, &a.dept, &a.amount); err != nil {
			rows.Close()
			return nil, err
		}
		aggs = append(aggs, a)
		if a.kind == KindEarning {
			expenseRoles[a.role] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, a := range aggs {
		switch {
		case a.kind == KindEarning:
			debit[key{a.role, a.dept}] = debit[key{a.role, a.dept}].Add(a.amount)
		case a.kind == KindEmployer:
			k := key{acct.RoleEmployerContribExp, a.dept}
			debit[k] = debit[k].Add(a.amount)
			credit[a.role] = credit[a.role].Add(a.amount)
		case expenseRoles[a.role]:
			debit[key{a.role, a.dept}] = debit[key{a.role, a.dept}].Sub(a.amount)
		default:
			credit[a.role] = credit[a.role].Add(a.amount)
		}
	}
	var lines []acct.Line
	keys := make([]key, 0, len(debit))
	for k := range debit {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		if keys[a].role != keys[b].role {
			return keys[a].role > keys[b].role // salary expense first
		}
		return keys[a].dept < keys[b].dept
	})
	for _, k := range keys {
		l := acct.Dr(k.role, debit[k])
		if k.dept != "" {
			l = l.WithMemo("Department: " + k.dept)
		}
		lines = append(lines, l)
	}
	roles := make([]string, 0, len(credit))
	for role := range credit {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		lines = append(lines, acct.Cr(role, credit[role]))
	}
	prows, err := tx.Query(ctx, `
		SELECT p.party_id, p.net, coalesce((SELECT sum(l.amount) FROM payroll.payslip_lines l WHERE l.payslip_id = p.id AND l.kind = 'deduction' AND l.account_role = $2), 0)
		FROM payroll.payslips p WHERE p.run_id = $1 ORDER BY p.employee_id`, runID, acct.RoleStaffAdvances)
	if err != nil {
		return nil, err
	}
	defer prows.Close()
	var payable []acct.Line
	for prows.Next() {
		var party uuid.UUID
		var net, loan decimal.Decimal
		if err := prows.Scan(&party, &net, &loan); err != nil {
			return nil, err
		}
		if !loan.IsZero() {
			lines = append(lines, acct.Cr(acct.RoleStaffAdvances, loan).WithParty(party))
		}
		payable = append(payable, acct.Cr(acct.RoleSalaryPayable, net).WithParty(party))
	}
	return append(lines, payable...), prows.Err()
}

// Post writes the run to the ledger in one transaction: the journal, the loan recoveries, the
// one-off inputs marked as paid and the run status all succeed together or not at all.
// The journal is dated the last day of the period.
func (s *Service) Post(ctx context.Context, runID uuid.UUID) (Run, error) {
	var out Run
	err := s.tx(ctx, PermRunPost, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		r, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := need(r, "be posted", StatusApproved); err != nil {
			return err
		}
		if err := separate(ctx, tx, r, r.ApprovedBy, "approve_post"); err != nil {
			return err
		}
		lines, err := journalLines(ctx, tx, runID)
		if err != nil {
			return err
		}
		journalID, err := acct.Post(ctx, tx, acct.Journal{
			CompanyID: r.CompanyID, Date: r.PeriodEnd, SourceType: "payroll.run", SourceID: r.ID,
			Memo:  "Payroll " + r.DocNo + " " + r.PeriodStart.Format("2006-01-02") + " to " + r.PeriodEnd.Format("2006-01-02"),
			Lines: lines,
		})
		if err != nil {
			return err
		}
		// Loan recoveries.
		type rec struct {
			slip, emp uuid.UUID
			amount    decimal.Decimal
		}
		rows, err := tx.Query(ctx, `
			SELECT p.id, p.employee_id, sum(l.amount) FROM payroll.payslip_lines l JOIN payroll.payslips p ON p.id = l.payslip_id
			WHERE p.run_id = $1 AND l.kind = 'deduction' AND l.account_role = $2 GROUP BY p.id, p.employee_id HAVING sum(l.amount) > 0`, runID, acct.RoleStaffAdvances)
		if err != nil {
			return err
		}
		var recs []rec
		for rows.Next() {
			var x rec
			if err := rows.Scan(&x.slip, &x.emp, &x.amount); err != nil {
				rows.Close()
				return err
			}
			recs = append(recs, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, x := range recs {
			if err := recoverLoans(ctx, tx, r.CompanyID, x.emp, x.slip, x.amount, r.PeriodEnd, r.Kind == "final"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll.inputs SET consumed = true WHERE run_id = $1`, runID); err != nil {
			return err
		}
		if r.Kind == "final" {
			if err := hr.MarkExitedTx(ctx, tx, r.EmployeeID, r.PeriodEnd); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll.runs SET status = 'posted', journal_id = $2, posted_at = now(), posted_by = $3, updated_at = now(), version = version + 1 WHERE id = $1`, runID, nullUUID(journalID), nullUUID(id.UserID)); err != nil {
			return err
		}
		if out, err = lockRun(ctx, tx, runID); err != nil {
			return err
		}
		return recordRun(ctx, tx, &r, out, audit.ActionPost, "payroll.run.posted")
	})
	return out, err
}

// Pay records the payment of a posted run: Dr salary payable for each employee, Cr bank or cash.
func (s *Service) Pay(ctx context.Context, runID uuid.UUID, method string, date time.Time) (Run, error) {
	var out Run
	err := s.tx(ctx, PermRunPay, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		r, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := need(r, "be paid", StatusPosted); err != nil {
			return err
		}
		role, err := acct.MethodRole(method)
		if err != nil {
			return err
		}
		if role != acct.RoleCash && role != acct.RoleBank {
			return apperr.Validation("bad_payment_method", "salaries are paid by bank or cash")
		}
		if date.IsZero() {
			date = r.PeriodEnd
		}
		if hr.DateOf(date).Before(r.PeriodEnd) {
			return apperr.Validation("bad_payment_date", "the payment date cannot be before the end of the period")
		}
		rows, err := tx.Query(ctx, `SELECT party_id, net FROM payroll.payslips WHERE run_id = $1 AND net > 0 ORDER BY employee_id`, runID)
		if err != nil {
			return err
		}
		var lines []acct.Line
		total := decimal.Zero
		for rows.Next() {
			var party uuid.UUID
			var net decimal.Decimal
			if err := rows.Scan(&party, &net); err != nil {
				rows.Close()
				return err
			}
			lines = append(lines, acct.Dr(acct.RoleSalaryPayable, net).WithParty(party))
			total = total.Add(net)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		lines = append(lines, acct.Cr(role, total))
		journalID, err := acct.Post(ctx, tx, acct.Journal{CompanyID: r.CompanyID, Date: hr.DateOf(date), SourceType: "payroll.payment", SourceID: r.ID,
			Memo: "Salary payment " + r.DocNo, Lines: lines})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll.runs SET status = 'paid', payment_journal_id = $2, paid_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`, runID, nullUUID(journalID)); err != nil {
			return err
		}
		if out, err = lockRun(ctx, tx, runID); err != nil {
			return err
		}
		return recordRun(ctx, tx, &r, out, audit.ActionPost, "payroll.run.paid")
	})
	return out, err
}

// Reverse undoes a posted run that is not paid yet: a reversal journal, loan recoveries given back,
// inputs released, attendance unlocked. Only the latest run of a pay group can be reversed.
func (s *Service) Reverse(ctx context.Context, runID uuid.UUID, date time.Time) (Run, error) {
	var out Run
	err := s.tx(ctx, PermRunCancel, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		r, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := need(r, "be reversed", StatusPosted); err != nil {
			return err
		}
		var later string
		err = tx.QueryRow(ctx, `
			SELECT x.doc_no FROM payroll.runs x
			WHERE x.pay_group_id = $1 AND x.id <> $2 AND x.status IN ('computed','approved','posted','paid') AND x.period_start > $3
			  AND EXISTS (SELECT 1 FROM payroll.payslips a JOIN payroll.payslips b ON b.employee_id = a.employee_id WHERE a.run_id = x.id AND b.run_id = $2)
			LIMIT 1`, r.PayGroupID, runID, r.PeriodStart).Scan(&later)
		if err == nil {
			return apperr.Conflict("later_run_exists", "run %s for a later period depends on this one; reverse or unlock it first", later)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if date.IsZero() {
			date = r.PeriodEnd
		}
		var reversalID uuid.UUID
		if r.JournalID != uuid.Nil {
			rows, err := tx.Query(ctx, `SELECT account_id, debit, credit, coalesce(party_id, `+zeroUUID+`), coalesce(memo, '') FROM acct.journal_lines WHERE journal_id = $1 ORDER BY line_no`, r.JournalID)
			if err != nil {
				return err
			}
			var lines []acct.Line
			for rows.Next() {
				var l acct.Line
				if err := rows.Scan(&l.AccountID, &l.Credit, &l.Debit, &l.PartyID, &l.Memo); err != nil { // debit and credit swapped
					rows.Close()
					return err
				}
				lines = append(lines, l)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if reversalID, err = acct.Post(ctx, tx, acct.Journal{CompanyID: r.CompanyID, Date: hr.DateOf(date), Kind: "reversal", SourceType: "payroll.run", SourceID: r.ID,
				Memo: "Reversal of payroll " + r.DocNo, Reverses: r.JournalID, Lines: lines}); err != nil {
				return err
			}
		}
		// Give loan recoveries back, newest installment first.
		if _, err := tx.Exec(ctx, `
			WITH slips AS (
				SELECT p.employee_id, sum(l.amount) AS amount FROM payroll.payslip_lines l JOIN payroll.payslips p ON p.id = l.payslip_id
				WHERE p.run_id = $1 AND l.kind = 'deduction' AND l.account_role = $2 GROUP BY p.employee_id),
			ranked AS (
				SELECT i.id, i.loan_id, i.paid_amount, s.amount,
				       coalesce(sum(i.paid_amount) OVER (PARTITION BY i.employee_id ORDER BY i.due_period DESC, i.id DESC ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0) AS before
				FROM payroll.loan_installments i JOIN slips s ON s.employee_id = i.employee_id WHERE i.paid_amount > 0),
			undo AS (
				UPDATE payroll.loan_installments i
				SET paid_amount = i.paid_amount - least(i.paid_amount, r.amount - r.before),
				    status = CASE WHEN i.paid_amount - least(i.paid_amount, r.amount - r.before) = 0 THEN 'pending' ELSE 'partly_paid' END,
				    payslip_id = NULL
				FROM ranked r WHERE r.id = i.id AND r.amount > r.before
				RETURNING i.loan_id, least(r.paid_amount, r.amount - r.before) AS back)
			UPDATE payroll.loans l SET outstanding = l.outstanding + u.back, status = 'active', updated_at = now(), version = version + 1
			FROM (SELECT loan_id, sum(back) AS back FROM undo GROUP BY loan_id) u WHERE u.loan_id = l.id`, runID, acct.RoleStaffAdvances); err != nil {
			return err
		}
		if err := release(ctx, tx, r); err != nil {
			return err
		}
		if r.Kind == "final" {
			if err := hr.ReopenExitTx(ctx, tx, r.EmployeeID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll.runs SET status = 'reversed', reversal_journal_id = $2, updated_at = now(), version = version + 1 WHERE id = $1`, runID, nullUUID(reversalID)); err != nil {
			return err
		}
		if out, err = lockRun(ctx, tx, runID); err != nil {
			return err
		}
		return recordRun(ctx, tx, &r, out, audit.ActionCancel, "payroll.run.reversed")
	})
	return out, err
}

// ---------- reading ----------

// GetRun loads a run.
func (s *Service) GetRun(ctx context.Context, runID uuid.UUID) (Run, error) {
	var out Run
	err := s.tx(ctx, PermRunView, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		var err error
		out, err = readRun(ctx, tx, runID, "")
		return err
	})
	return out, err
}

// ListRuns lists a company's runs, newest period first. Pass the last run of a page as the cursor.
func (s *Service) ListRuns(ctx context.Context, companyID uuid.UUID, beforeStart time.Time, beforeID uuid.UUID, limit int) ([]Run, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []Run
	err := s.tx(ctx, PermRunView, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		rows, err := tx.Query(ctx, runSelect+`
			WHERE company_id = $1 AND ($2::date IS NULL OR (period_start, id) < ($2::date, $3))
			ORDER BY period_start DESC, id DESC LIMIT $4`, companyID, nullTime(beforeStart), beforeID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRun(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// PayslipLine is one line of a stored payslip. Formula and Inputs explain how the amount was reached.
type PayslipLine struct {
	Code        string            `json:"code"`
	Name        string            `json:"name"`
	Kind        string            `json:"kind"`
	Amount      decimal.Decimal   `json:"amount"`
	AccountRole string            `json:"account_role"`
	Formula     string            `json:"formula,omitempty"`
	Inputs      map[string]string `json:"inputs,omitempty"`
}

// Payslip is a stored payslip.
type Payslip struct {
	ID                    uuid.UUID         `json:"id"`
	CompanyID             uuid.UUID         `json:"company_id"`
	RunID                 uuid.UUID         `json:"run_id"`
	EmployeeID            uuid.UUID         `json:"employee_id"`
	EmployeeNo            string            `json:"employee_no"`
	Name                  string            `json:"name"`
	PeriodStart           time.Time         `json:"period_start"`
	PeriodEnd             time.Time         `json:"period_end"`
	Gross                 decimal.Decimal   `json:"gross"`
	Deductions            decimal.Decimal   `json:"deductions"`
	EmployerContributions decimal.Decimal   `json:"employer_contributions"`
	Net                   decimal.Decimal   `json:"net"`
	TaxableGross          decimal.Decimal   `json:"taxable_gross"`
	Tax                   decimal.Decimal   `json:"tax"`
	Vars                  map[string]string `json:"vars,omitempty"`
	Error                 string            `json:"error,omitempty"`
	Lines                 []PayslipLine     `json:"lines,omitempty"`
}

const payslipSelect = `
	SELECT p.id, p.company_id, p.run_id, p.employee_id, e.employee_no, pa.name, p.period_start, p.period_end, p.gross, p.deductions, p.employer_contributions,
	       p.net, p.taxable_gross, p.tax, p.vars, coalesce(p.error, '')
	FROM payroll.payslips p JOIN hr.employees e ON e.id = p.employee_id JOIN core.parties pa ON pa.id = p.party_id`

func scanPayslip(row pgx.Row) (Payslip, error) {
	var p Payslip
	var raw []byte
	err := row.Scan(&p.ID, &p.CompanyID, &p.RunID, &p.EmployeeID, &p.EmployeeNo, &p.Name, &p.PeriodStart, &p.PeriodEnd, &p.Gross, &p.Deductions, &p.EmployerContributions,
		&p.Net, &p.TaxableGross, &p.Tax, &raw, &p.Error)
	if err == nil {
		_ = json.Unmarshal(raw, &p.Vars)
	}
	return p, err
}

// ListPayslips lists a run's payslips by employee number, without lines. Pass the last employee
// number of a page as after.
func (s *Service) ListPayslips(ctx context.Context, runID uuid.UUID, after string, limit int) ([]Payslip, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []Payslip
	err := s.tx(ctx, PermPayslipView, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		if _, err := readRun(ctx, tx, runID, ""); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, payslipSelect+` WHERE p.run_id = $1 AND e.employee_no > $2 ORDER BY e.employee_no LIMIT $3`, runID, after, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			p, err := scanPayslip(rows)
			if err != nil {
				return err
			}
			p.Vars = nil
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// GetPayslip loads one payslip with its lines: each shows its formula and the values that went in.
// Payroll staff need payroll.payslip.view; an employee linked to a user may read their own payslip
// once the run is approved (a draft or computed payslip is still being worked on).
func (s *Service) GetPayslip(ctx context.Context, payslipID uuid.UUID) (Payslip, error) {
	var out Payslip
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		var err error
		out, err = getPayslipTx(ctx, tx, `p.id = $1`, payslipID)
		return err
	})
	if err != nil {
		return Payslip{}, err
	}
	return out, nil
}

// EmployeePayslip loads an employee's payslip in a run, with the same rules as GetPayslip.
func (s *Service) EmployeePayslip(ctx context.Context, runID, employeeID uuid.UUID) (Payslip, error) {
	var out Payslip
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		var err error
		out, err = getPayslipTx(ctx, tx, `p.run_id = $1 AND p.employee_id = $2`, runID, employeeID)
		return err
	})
	if err != nil {
		return Payslip{}, err
	}
	return out, nil
}

// getPayslipTx loads a payslip and checks the caller may see it before reading its lines. A caller
// without payroll.payslip.view gets "forbidden" both for someone else's payslip and for one that
// does not exist, so payslip ids cannot be probed.
func getPayslipTx(ctx context.Context, tx pgx.Tx, where string, args ...any) (Payslip, error) {
	p, err := scanPayslip(tx.QueryRow(ctx, payslipSelect+` WHERE `+where, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		if aerr := auth.Check(ctx, PermPayslipView); aerr != nil {
			return Payslip{}, aerr
		}
		return p, apperr.NotFound("payslip")
	}
	if err != nil {
		return p, err
	}
	if err := hr.CheckCompany(ctx, p.CompanyID, "payslip"); err != nil {
		return Payslip{}, err
	}
	if auth.Check(ctx, PermPayslipView) != nil {
		if err := hr.SelfOrTx(ctx, tx, p.EmployeeID, PermPayslipView); err != nil {
			return Payslip{}, err
		}
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM payroll.runs WHERE id = $1`, p.RunID).Scan(&status); err != nil {
			return Payslip{}, err
		}
		if status != StatusApproved && status != StatusPosted && status != StatusPaid {
			return Payslip{}, apperr.NotFound("payslip")
		}
	}
	rows, err := tx.Query(ctx, `SELECT code, name, kind, amount, account_role, coalesce(formula, ''), inputs FROM payroll.payslip_lines WHERE payslip_id = $1 ORDER BY sort_order, code`, p.ID)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var l PayslipLine
		var raw []byte
		if err := rows.Scan(&l.Code, &l.Name, &l.Kind, &l.Amount, &l.AccountRole, &l.Formula, &raw); err != nil {
			return p, err
		}
		_ = json.Unmarshal(raw, &l.Inputs)
		p.Lines = append(p.Lines, l)
	}
	return p, rows.Err()
}

// BankFile returns the salary transfer file of a posted or paid run as CSV:
// employee number, name, bank, account, IBAN, amount.
func (s *Service) BankFile(ctx context.Context, runID uuid.UUID) ([]byte, error) {
	var buf bytes.Buffer
	err := s.tx(ctx, PermRunExport, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		r, err := readRun(ctx, tx, runID, "")
		if err != nil {
			return err
		}
		if err := need(r, "have a bank file", StatusPosted, StatusPaid); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT e.employee_no, pa.name, coalesce(e.bank->>'bank_name', ''), coalesce(e.bank->>'account_no', ''), coalesce(e.bank->>'iban', ''), p.net
			FROM payroll.payslips p JOIN hr.employees e ON e.id = p.employee_id JOIN core.parties pa ON pa.id = p.party_id
			WHERE p.run_id = $1 AND p.net > 0 ORDER BY e.employee_no`, runID)
		if err != nil {
			return err
		}
		w := csv.NewWriter(&buf)
		_ = w.Write([]string{"employee_no", "name", "bank_name", "account_no", "iban", "amount"})
		count := 0
		for rows.Next() {
			var no, name, bank, account, iban string
			var net decimal.Decimal
			if err := rows.Scan(&no, &name, &bank, &account, &iban, &net); err != nil {
				rows.Close()
				return err
			}
			_ = w.Write([]string{csvSafe(no), csvSafe(name), csvSafe(bank), csvSafe(account), csvSafe(iban), net.StringFixed(2)})
			count++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		w.Flush()
		if err := w.Error(); err != nil {
			return err
		}
		// The file holds every employee's bank account: who took it and when is audited.
		return audit.Write(ctx, tx, "payroll.run", r.ID, audit.ActionExport, nil,
			map[string]any{"doc_no": r.DocNo, "file": "bank_transfer", "rows": count, "net": r.Net})
	})
	return buf.Bytes(), err
}

// csvSafe stops a spreadsheet from running a cell as a formula.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
