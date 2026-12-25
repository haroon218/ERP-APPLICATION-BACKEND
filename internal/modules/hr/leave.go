package hr

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// LeavePolicy is hr.leave_types.policy.
type LeavePolicy struct {
	Accrual         string          `json:"accrual"` // none, yearly_upfront, monthly, per_days_worked
	DaysPerYear     decimal.Decimal `json:"days_per_year"`
	PerDaysWorked   int             `json:"per_days_worked"` // one day of leave per this many days worked
	CarryForwardMax decimal.Decimal `json:"carry_forward_max"`
	Encashable      bool            `json:"encashable"`
	MaxConsecutive  int             `json:"max_consecutive"`
}

// tracksBalance says whether requests are checked against a balance.
func (p LeavePolicy) tracksBalance() bool { return p.Accrual != "" && p.Accrual != "none" }

// LeaveTypeInput creates or changes a leave type.
type LeaveTypeInput struct {
	CompanyID uuid.UUID   `json:"company_id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	IsPaid    bool        `json:"is_paid"`
	Policy    LeavePolicy `json:"policy"`
	// IsActive switches the type on or off on update (left out: unchanged). Staff cannot ask for leave
	// of a type that is off, and it no longer accrues.
	IsActive *bool `json:"is_active,omitempty"`
	Version  int   `json:"version"` // required on update
}

// check validates a leave type and its policy.
func (in *LeaveTypeInput) check() error {
	in.Code, in.Name = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name)
	if in.Code == "" || in.Name == "" {
		return apperr.Validation("code_and_name_required", "code and name are required")
	}
	p := in.Policy
	switch p.Accrual {
	case "", "none":
	case "yearly_upfront", "monthly":
		if !p.DaysPerYear.IsPositive() {
			return apperr.Validation("days_per_year_required", "days per year must be more than zero")
		}
	case "per_days_worked":
		if p.PerDaysWorked <= 0 {
			return apperr.Validation("per_days_worked_required", "days worked per leave day must be more than zero")
		}
	default:
		return apperr.Validation("bad_accrual", "unknown accrual method %q", p.Accrual)
	}
	if p.CarryForwardMax.IsNegative() || p.MaxConsecutive < 0 {
		return apperr.Validation("bad_policy", "policy limits cannot be negative")
	}
	return nil
}

// CreateLeaveType creates a leave type with its policy.
func (s *Service) CreateLeaveType(ctx context.Context, in LeaveTypeInput) (uuid.UUID, error) {
	newID := ids.New()
	err := s.tx(ctx, PermLeaveTypeCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if err := in.check(); err != nil {
			return err
		}
		raw, _ := json.Marshal(in.Policy)
		_, err := tx.Exec(ctx, `INSERT INTO hr.leave_types (id, tenant_id, company_id, code, name, is_paid, policy) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			newID, id.TenantID, in.CompanyID, in.Code, in.Name, in.IsPaid, raw)
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_code", "leave type %s already exists", in.Code)
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, "hr.leave_type", newID, audit.ActionCreate, nil, in, "", nil)
	})
	return newID, err
}

type leaveType struct {
	id     uuid.UUID
	paid   bool
	policy LeavePolicy
}

func loadLeaveType(ctx context.Context, tx pgx.Tx, typeID uuid.UUID) (leaveType, error) {
	lt := leaveType{id: typeID}
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT is_paid, policy FROM hr.leave_types WHERE id = $1 AND is_active`, typeID).Scan(&lt.paid, &raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return lt, apperr.NotFound("leave type")
		}
		return lt, err
	}
	_ = json.Unmarshal(raw, &lt.policy)
	return lt, nil
}

// AccrueMonth accrues leave for every employee of a company up to the end of the given month.
// It is idempotent (each balance remembers the date it is accrued through) and catches up months
// that were skipped. It returns the number of balances changed.
func (s *Service) AccrueMonth(ctx context.Context, companyID uuid.UUID, month time.Time) (int, error) {
	n := 0
	err := s.tx(ctx, PermLeaveTypeEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		var err error
		if n, err = AccrueMonthTx(ctx, tx, companyID, month); err != nil {
			return err
		}
		return record(ctx, tx, "hr.leave_accrual", uuid.Nil, audit.ActionPost, nil,
			map[string]any{"company_id": companyID, "month": month.Format("2006-01"), "balances": n}, "", nil)
	})
	return n, err
}

// AccrueMonthTx is AccrueMonth inside the caller's transaction.
func AccrueMonthTx(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, month time.Time) (int, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return 0, tenancy.ErrNoIdentity
	}
	year, m := month.Year(), int(month.Month())
	monthStart := Date(year, month.Month(), 1)
	monthEnd := monthStart.AddDate(0, 1, -1)
	rows, err := tx.Query(ctx, `SELECT id, policy FROM hr.leave_types WHERE company_id = $1 AND is_active`, companyID)
	if err != nil {
		return 0, err
	}
	var types []leaveType
	for rows.Next() {
		var lt leaveType
		var raw []byte
		if err := rows.Scan(&lt.id, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		_ = json.Unmarshal(raw, &lt.policy)
		types = append(types, lt)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	total := 0
	for _, lt := range types {
		var tag interface{ RowsAffected() int64 }
		switch lt.policy.Accrual {
		case "monthly", "yearly_upfront":
			// The entitlement earned through month m is days_per_year × m / 12; a balance gets the difference
			// from what it was accrued through. Yearly upfront is the same with m = 12, so a mid-year joiner
			// is prorated from the joining month.
			upto, through := m, monthEnd
			if lt.policy.Accrual == "yearly_upfront" {
				upto, through = 12, Date(year, 12, 31)
			}
			tag, err = tx.Exec(ctx, `
				INSERT INTO hr.leave_balances (id, tenant_id, company_id, employee_id, leave_type_id, year, accrued, accrued_through)
				SELECT gen_random_uuid(), $1, $2, e.id, $3, $4,
				       round($5::numeric * $6 / 12.0, 2) - round($5::numeric * coalesce(extract(month FROM b.accrued_through)::int,
				           CASE WHEN extract(year FROM e.join_date)::int = $4 THEN extract(month FROM e.join_date)::int - 1 ELSE 0 END) / 12.0, 2),
				       $7::date
				FROM hr.employees e
				LEFT JOIN hr.leave_balances b ON b.employee_id = e.id AND b.leave_type_id = $3 AND b.year = $4
				WHERE e.company_id = $2 AND e.deleted_at IS NULL AND e.status <> 'exited' AND e.join_date <= $8 AND (e.exit_date IS NULL OR e.exit_date >= $9)
				  AND (b.accrued_through IS NULL OR b.accrued_through < $7::date)
				ON CONFLICT (tenant_id, employee_id, leave_type_id, year) DO UPDATE
				SET accrued = hr.leave_balances.accrued + EXCLUDED.accrued, accrued_through = EXCLUDED.accrued_through, updated_at = now()`,
				id.TenantID, companyID, lt.id, year, lt.policy.DaysPerYear, upto, through, monthEnd, monthStart)
		case "per_days_worked":
			tag, err = tx.Exec(ctx, `
				INSERT INTO hr.leave_balances (id, tenant_id, company_id, employee_id, leave_type_id, year, accrued, accrued_through)
				SELECT gen_random_uuid(), $1, $2, e.id, $3, $4,
				       floor((SELECT count(*) FROM hr.attendance_days d WHERE d.employee_id = e.id AND d.work_date BETWEEN $7 AND $6 AND d.status IN ('present','half_day')) / $5::numeric),
				       $6::date
				FROM hr.employees e
				LEFT JOIN hr.leave_balances b ON b.employee_id = e.id AND b.leave_type_id = $3 AND b.year = $4
				WHERE e.company_id = $2 AND e.deleted_at IS NULL AND e.status <> 'exited' AND e.join_date <= $6 AND (e.exit_date IS NULL OR e.exit_date >= $7)
				  AND (b.accrued_through IS NULL OR b.accrued_through < $6::date)
				ON CONFLICT (tenant_id, employee_id, leave_type_id, year) DO UPDATE
				SET accrued = hr.leave_balances.accrued + EXCLUDED.accrued, accrued_through = EXCLUDED.accrued_through, updated_at = now()`,
				id.TenantID, companyID, lt.id, year, lt.policy.PerDaysWorked, monthEnd, monthStart)
		default:
			continue
		}
		if err != nil {
			return 0, err
		}
		total += int(tag.RowsAffected())
	}
	return total, nil
}

// LeaveBalance is one employee's balance of one leave type in a year.
type LeaveBalance struct {
	LeaveTypeID uuid.UUID       `json:"leave_type_id"`
	Code        string          `json:"code"`
	Year        int             `json:"year"`
	Opening     decimal.Decimal `json:"opening"`
	Accrued     decimal.Decimal `json:"accrued"`
	Taken       decimal.Decimal `json:"taken"`
	Encashed    decimal.Decimal `json:"encashed"`
	Lapsed      decimal.Decimal `json:"lapsed"`
	Balance     decimal.Decimal `json:"balance"`
}

// Balances lists an employee's leave balances for a year.
func (s *Service) Balances(ctx context.Context, employeeID uuid.UUID, year int) ([]LeaveBalance, error) {
	var out []LeaveBalance
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		if err := SelfOrTx(ctx, tx, employeeID, PermLeaveView); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT b.leave_type_id, t.code, b.year, b.opening, b.accrued, b.taken, b.encashed, b.lapsed, b.balance
			FROM hr.leave_balances b JOIN hr.leave_types t ON t.id = b.leave_type_id
			WHERE b.employee_id = $1 AND b.year = $2 AND t.deleted_at IS NULL ORDER BY t.code`, employeeID, year)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b LeaveBalance
			if err := rows.Scan(&b.LeaveTypeID, &b.Code, &b.Year, &b.Opening, &b.Accrued, &b.Taken, &b.Encashed, &b.Lapsed, &b.Balance); err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// EncashableBalanceTx returns the days an employee could encash in a year (used by final settlement).
func EncashableBalanceTx(ctx context.Context, tx pgx.Tx, employeeID uuid.UUID, year int) (decimal.Decimal, error) {
	var d decimal.Decimal
	err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(greatest(b.balance, 0)), 0)
		FROM hr.leave_balances b JOIN hr.leave_types t ON t.id = b.leave_type_id
		WHERE b.employee_id = $1 AND b.year = $2 AND coalesce((t.policy->>'encashable')::boolean, false)`, employeeID, year).Scan(&d)
	return d, err
}

// workingDays counts the days in a range that the employee is due to work: not a weekly off (the
// roster wins over the employee's weekly off days) and not a holiday.
func workingDays(ctx context.Context, tx pgx.Tx, employeeID uuid.UUID, from, to time.Time) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM hr.employees e
		CROSS JOIN generate_series($2::date, $3::date, interval '1 day') AS g(d)
		LEFT JOIN hr.rosters r ON r.employee_id = e.id AND r.work_date = g.d::date
		WHERE e.id = $1
		  AND NOT coalesce(r.is_off, extract(dow FROM g.d)::int = ANY(e.weekly_off))
		  AND NOT EXISTS (SELECT 1 FROM hr.holidays h WHERE h.company_id = e.company_id AND h.holiday_date = g.d::date AND (h.branch_id IS NULL OR h.branch_id = e.branch_id)
		    AND h.deleted_at IS NULL)`,
		employeeID, from, to).Scan(&n)
	return n, err
}

// LeaveRequestInput asks for leave.
type LeaveRequestInput struct {
	CompanyID   uuid.UUID `json:"company_id"`
	EmployeeID  uuid.UUID `json:"employee_id"`
	LeaveTypeID uuid.UUID `json:"leave_type_id"`
	From        time.Time `json:"from_date"`
	To          time.Time `json:"to_date"`
	HalfDay     bool      `json:"half_day"`
	Reason      string    `json:"reason"`
}

// LeaveRequest is a stored leave request.
type LeaveRequest struct {
	ID          uuid.UUID       `json:"id"`
	EmployeeID  uuid.UUID       `json:"employee_id"`
	LeaveTypeID uuid.UUID       `json:"leave_type_id"`
	From        time.Time       `json:"from_date"`
	To          time.Time       `json:"to_date"`
	Days        decimal.Decimal `json:"days"`
	HalfDay     bool            `json:"half_day"`
	Status      string          `json:"status"`
}

func balanceTx(ctx context.Context, tx pgx.Tx, employeeID, typeID uuid.UUID, year int) (decimal.Decimal, error) {
	var b decimal.Decimal
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT balance FROM hr.leave_balances WHERE employee_id = $1 AND leave_type_id = $2 AND year = $3), 0)`, employeeID, typeID, year).Scan(&b)
	return b, err
}

// RequestLeave submits a leave request. Days are the employee's working days in the range; a request
// may not cross a calendar year, overlap another open request, exceed the policy's consecutive limit
// or exceed the balance of a leave type that tracks one.
func (s *Service) RequestLeave(ctx context.Context, in LeaveRequestInput) (LeaveRequest, error) {
	var out LeaveRequest
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if err := SelfOrTx(ctx, tx, in.EmployeeID, PermLeaveCreate); err != nil {
			return err
		}
		from, to := DateOf(in.From), DateOf(in.To)
		if to.Before(from) {
			return apperr.Validation("bad_range", "the leave end date is before its start date")
		}
		if from.Year() != to.Year() {
			return apperr.Validation("crosses_year", "leave cannot cross a calendar year; make one request per year")
		}
		if in.HalfDay && !from.Equal(to) {
			return apperr.Validation("half_day_single", "a half-day leave must be for one date")
		}
		lt, err := loadLeaveType(ctx, tx, in.LeaveTypeID)
		if err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr.employees WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL AND status <> 'exited')`, in.EmployeeID, in.CompanyID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return apperr.NotFound("employee")
		}
		n, err := workingDays(ctx, tx, in.EmployeeID, from, to)
		if err != nil {
			return err
		}
		if n == 0 {
			return apperr.Validation("no_working_days", "there are no working days in that range")
		}
		days := decimal.NewFromInt(int64(n))
		if in.HalfDay {
			days = decimal.RequireFromString("0.5")
		}
		if lt.policy.MaxConsecutive > 0 && n > lt.policy.MaxConsecutive {
			return apperr.Validation("too_many_days", "this leave type allows at most %d days in a row", lt.policy.MaxConsecutive)
		}
		var overlap bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr.leave_requests WHERE employee_id = $1 AND status IN ('submitted','approved') AND from_date <= $3 AND to_date >= $2)`,
			in.EmployeeID, from, to).Scan(&overlap); err != nil {
			return err
		}
		if overlap {
			return apperr.Conflict("leave_overlap", "another leave request already covers part of that range")
		}
		if lt.policy.tracksBalance() {
			bal, err := balanceTx(ctx, tx, in.EmployeeID, in.LeaveTypeID, from.Year())
			if err != nil {
				return err
			}
			var pending decimal.Decimal
			if err := tx.QueryRow(ctx, `SELECT coalesce(sum(days), 0) FROM hr.leave_requests WHERE employee_id = $1 AND leave_type_id = $2 AND status = 'submitted' AND extract(year FROM from_date)::int = $3`,
				in.EmployeeID, in.LeaveTypeID, from.Year()).Scan(&pending); err != nil {
				return err
			}
			if bal.Sub(pending).LessThan(days) {
				return apperr.Validation("insufficient_leave_balance", "the balance is %s days (%s already requested); %s were asked for", bal.StringFixed(2), pending.StringFixed(2), days.StringFixed(2))
			}
		}
		out = LeaveRequest{ID: ids.New(), EmployeeID: in.EmployeeID, LeaveTypeID: in.LeaveTypeID, From: from, To: to, Days: days, HalfDay: in.HalfDay, Status: "submitted"}
		_, err = tx.Exec(ctx, `
			INSERT INTO hr.leave_requests (id, tenant_id, company_id, employee_id, leave_type_id, from_date, to_date, days, half_day, reason, status, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'submitted', $11)`,
			out.ID, id.TenantID, in.CompanyID, in.EmployeeID, in.LeaveTypeID, from, to, days, in.HalfDay, nullStr(in.Reason), nullUUID(id.UserID))
		if err != nil {
			return err
		}
		return record(ctx, tx, "hr.leave_request", out.ID, audit.ActionCreate, nil, out, "hr.leave.requested",
			map[string]any{"employee_id": out.EmployeeID, "from": from, "to": to, "days": days})
	})
	return out, err
}

type leaveReqRow struct {
	companyID, employeeID, typeID uuid.UUID
	from, to                      time.Time
	days                          decimal.Decimal
	status                        string
}

func lockRequest(ctx context.Context, tx pgx.Tx, requestID uuid.UUID) (leaveReqRow, error) {
	var r leaveReqRow
	err := tx.QueryRow(ctx, `SELECT company_id, employee_id, leave_type_id, from_date, to_date, days, status FROM hr.leave_requests WHERE id = $1 FOR UPDATE`, requestID).
		Scan(&r.companyID, &r.employeeID, &r.typeID, &r.from, &r.to, &r.days, &r.status)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, apperr.NotFound("leave request")
	}
	if err != nil {
		return r, err
	}
	return r, CheckCompany(ctx, r.companyID, "leave request")
}

// applyLeave moves days into or out of "taken" and recomputes the attendance of the range.
// It refuses when payroll has locked any of the days.
func applyLeave(ctx context.Context, tx pgx.Tx, id tenancy.Identity, r leaveReqRow, sign int64) error {
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr.attendance_days WHERE employee_id = $1 AND work_date BETWEEN $2 AND $3 AND locked)`, r.employeeID, r.from, r.to).Scan(&locked); err != nil {
		return err
	}
	if locked {
		return apperr.Conflict("attendance_locked", "attendance for these dates is locked by a payroll run")
	}
	lt, err := loadLeaveType(ctx, tx, r.typeID)
	if err != nil {
		return err
	}
	if lt.policy.tracksBalance() {
		if sign > 0 {
			bal, err := balanceTx(ctx, tx, r.employeeID, r.typeID, r.from.Year())
			if err != nil {
				return err
			}
			if bal.LessThan(r.days) {
				return apperr.Validation("insufficient_leave_balance", "the balance is %s days; %s are needed", bal.StringFixed(2), r.days.StringFixed(2))
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO hr.leave_balances (id, tenant_id, company_id, employee_id, leave_type_id, year, taken) VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (tenant_id, employee_id, leave_type_id, year) DO UPDATE SET taken = hr.leave_balances.taken + EXCLUDED.taken, updated_at = now()`,
			ids.New(), id.TenantID, r.companyID, r.employeeID, r.typeID, r.from.Year(), r.days.Mul(decimal.NewFromInt(sign))); err != nil {
			return err
		}
	}
	return nil
}

// DecideLeave approves or rejects a submitted request. Approval debits the balance and recomputes
// the attendance days of the range.
func (s *Service) DecideLeave(ctx context.Context, requestID uuid.UUID, approve bool) error {
	return s.tx(ctx, PermLeaveApprove, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		r, err := lockRequest(ctx, tx, requestID)
		if err != nil {
			return err
		}
		if r.status != "submitted" {
			return apperr.Conflict("bad_status", "only a submitted request can be decided; this one is %s", r.status)
		}
		if id.UserID != uuid.Nil {
			var own bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr.employees WHERE id = $1 AND user_id = $2)`, r.employeeID, id.UserID).Scan(&own); err != nil {
				return err
			}
			if own {
				return apperr.Forbidden("self_approval", "you cannot decide your own leave request")
			}
		}
		status, action := "rejected", audit.ActionCancel
		if approve {
			status, action = "approved", audit.ActionApprove
			if err := applyLeave(ctx, tx, id, r, 1); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE hr.leave_requests SET status = $2, approved_by = $3, decided_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`,
			requestID, status, nullUUID(id.UserID)); err != nil {
			return err
		}
		if approve {
			if _, err = ComputeRangeTx(ctx, tx, r.companyID, r.from, r.to, []uuid.UUID{r.employeeID}); err != nil {
				return err
			}
		}
		return record(ctx, tx, "hr.leave_request", requestID, action, map[string]any{"status": "submitted"}, map[string]any{"status": status}, "hr.leave."+status,
			map[string]any{"employee_id": r.employeeID, "from": r.from, "to": r.to, "days": r.days})
	})
}

// CancelLeave cancels a submitted or approved request. Cancelling approved leave gives the days back.
func (s *Service) CancelLeave(ctx context.Context, requestID uuid.UUID) error {
	return s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		r, err := lockRequest(ctx, tx, requestID)
		if err != nil {
			return err
		}
		switch r.status {
		case "submitted": // the employee may withdraw their own request
			if err := SelfOrTx(ctx, tx, r.employeeID, PermLeaveCancel); err != nil {
				return err
			}
		case "approved": // giving approved days back is an approver's decision
			if err := auth.Check(ctx, PermLeaveApprove); err != nil {
				return err
			}
			if err := applyLeave(ctx, tx, id, r, -1); err != nil {
				return err
			}
		default:
			return apperr.Conflict("bad_status", "a %s request cannot be cancelled", r.status)
		}
		if _, err := tx.Exec(ctx, `UPDATE hr.leave_requests SET status = 'cancelled', decided_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`, requestID); err != nil {
			return err
		}
		if r.status == "approved" {
			if _, err = ComputeRangeTx(ctx, tx, r.companyID, r.from, r.to, []uuid.UUID{r.employeeID}); err != nil {
				return err
			}
		}
		return record(ctx, tx, "hr.leave_request", requestID, audit.ActionCancel, map[string]any{"status": r.status}, map[string]any{"status": "cancelled"}, "hr.leave.cancelled",
			map[string]any{"employee_id": r.employeeID, "from": r.from, "to": r.to, "days": r.days, "was": r.status})
	})
}

// YearEnd closes a leave year: for each leave type the balance above the carry-forward limit lapses
// and the rest becomes next year's opening balance. Safe to run twice.
func (s *Service) YearEnd(ctx context.Context, companyID uuid.UUID, year int) error {
	return s.tx(ctx, PermLeaveTypeEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		tag, err := tx.Exec(ctx, `
			WITH closed AS (
				UPDATE hr.leave_balances b
				SET lapsed = b.lapsed + greatest(b.balance - coalesce((t.policy->>'carry_forward_max')::numeric, 0), 0), updated_at = now()
				FROM hr.leave_types t
				WHERE t.id = b.leave_type_id AND t.deleted_at IS NULL AND b.company_id = $2 AND b.year = $3
				RETURNING b.employee_id, b.leave_type_id,
				          greatest(least(b.opening + b.accrued - b.taken - b.encashed - b.lapsed, b.opening + b.accrued - b.taken - b.encashed), 0) AS carry
			)
			INSERT INTO hr.leave_balances (id, tenant_id, company_id, employee_id, leave_type_id, year, opening)
			SELECT gen_random_uuid(), $1, $2, employee_id, leave_type_id, $3 + 1, carry FROM closed
			ON CONFLICT (tenant_id, employee_id, leave_type_id, year) DO UPDATE SET opening = EXCLUDED.opening, updated_at = now()`,
			id.TenantID, companyID, year)
		if err != nil {
			return err
		}
		return record(ctx, tx, "hr.leave_year_end", uuid.Nil, audit.ActionPost, nil,
			map[string]any{"company_id": companyID, "year": year, "balances": tag.RowsAffected()}, "hr.leave.year_closed", map[string]any{"year": year})
	})
}

// EncashTx moves days from an employee's balance to "encashed". Payroll pays them.
func EncashTx(ctx context.Context, tx pgx.Tx, employeeID, typeID uuid.UUID, year int, days decimal.Decimal) error {
	if !days.IsPositive() {
		return apperr.Validation("bad_days", "days to encash must be more than zero")
	}
	lt, err := loadLeaveType(ctx, tx, typeID)
	if err != nil {
		return err
	}
	if !lt.policy.Encashable {
		return apperr.Validation("not_encashable", "this leave type cannot be encashed")
	}
	tag, err := tx.Exec(ctx, `UPDATE hr.leave_balances SET encashed = encashed + $4, updated_at = now() WHERE employee_id = $1 AND leave_type_id = $2 AND year = $3 AND balance >= $4`,
		employeeID, typeID, year, days)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Validation("insufficient_leave_balance", "the leave balance is less than %s days", days.StringFixed(2))
	}
	return record(ctx, tx, "hr.leave_balance", employeeID, audit.ActionUpdate, nil,
		map[string]any{"leave_type_id": typeID, "year": year, "encashed_days": days}, "", nil)
}
