package hr

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Keyset-paginated lists. Every list reads one company, returns at most limit rows in a stable
// order, and takes the position of the last row of the previous page (never an offset).

// Read permissions (codes from the core catalogue).
const (
	PermOrgView   = "hr.department.view" // departments, designations, grades
	PermShiftView = "hr.shift.view"
)

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}

// listTx runs a read in the caller's company. perm "" means any signed-in user of the company.
func (s *Service) listTx(ctx context.Context, companyID uuid.UUID, perm string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return s.tx(ctx, perm, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		if err := CheckCompany(ctx, companyID, "company"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// ---------- departments, designations, grades ----------

// OrgUnit is a department, designation or grade.
type OrgUnit struct {
	ID       uuid.UUID  `json:"id"`
	Code     string     `json:"code"`
	Name     string     `json:"name"`
	ParentID *uuid.UUID `json:"parent_id,omitempty"` // departments only
	Version  int        `json:"version"`
}

// ListOrgUnits lists departments, designations or grades by code. kind is "departments",
// "designations" or "grades"; after is the last code of the previous page.
func (s *Service) ListOrgUnits(ctx context.Context, companyID uuid.UUID, kind, after string, limit int) ([]OrgUnit, error) {
	var q string
	switch kind {
	case "departments":
		q = `SELECT id, code, name, parent_id, version FROM hr.departments WHERE company_id = $1 AND deleted_at IS NULL AND code > $2 ORDER BY code LIMIT $3`
	case "designations", "grades":
		q = `SELECT id, code, name, NULL::uuid, version FROM hr.` + kind + ` WHERE company_id = $1 AND deleted_at IS NULL AND code > $2 ORDER BY code LIMIT $3`
	default:
		return nil, apperr.Validation("bad_kind", "unknown organisation list %q", kind)
	}
	out := []OrgUnit{}
	err := s.listTx(ctx, companyID, PermOrgView, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, companyID, after, clampLimit(limit, 100, 500))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (OrgUnit, error) {
			var u OrgUnit
			err := row.Scan(&u.ID, &u.Code, &u.Name, &u.ParentID, &u.Version)
			return u, err
		})
		return err
	})
	return out, err
}

// ---------- shifts ----------

// ShiftRow is a stored shift. Times are "HH:MM" in the company's time zone.
type ShiftRow struct {
	ID             uuid.UUID       `json:"id"`
	Code           string          `json:"code"`
	Name           string          `json:"name"`
	Start          string          `json:"start_time"`
	End            string          `json:"end_time"`
	GraceMinutes   int             `json:"grace_minutes"`
	BreakMinutes   int             `json:"break_minutes"`
	HalfDayMinutes *int            `json:"half_day_minutes,omitempty"`
	IsNight        bool            `json:"is_night"`
	OT             json.RawMessage `json:"ot_rules"`
	Version        int             `json:"version"`
}

// ListShifts lists shifts by code; after is the last code of the previous page.
func (s *Service) ListShifts(ctx context.Context, companyID uuid.UUID, after string, limit int) ([]ShiftRow, error) {
	out := []ShiftRow{}
	err := s.listTx(ctx, companyID, PermShiftView, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, code, name, to_char(start_time, 'HH24:MI'), to_char(end_time, 'HH24:MI'), grace_minutes, break_minutes, half_day_minutes, is_night, ot_rules, version
			FROM hr.shifts WHERE company_id = $1 AND deleted_at IS NULL AND code > $2 ORDER BY code LIMIT $3`, companyID, after, clampLimit(limit, 100, 500))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ShiftRow, error) {
			var x ShiftRow
			err := row.Scan(&x.ID, &x.Code, &x.Name, &x.Start, &x.End, &x.GraceMinutes, &x.BreakMinutes, &x.HalfDayMinutes, &x.IsNight, &x.OT, &x.Version)
			return x, err
		})
		return err
	})
	return out, err
}

// ---------- holidays ----------

// Holiday is a stored holiday. BranchID is empty for a company-wide holiday.
type Holiday struct {
	ID            uuid.UUID       `json:"id"`
	BranchID      *uuid.UUID      `json:"branch_id,omitempty"`
	Date          time.Time       `json:"holiday_date"`
	Name          string          `json:"name"`
	PayMultiplier decimal.Decimal `json:"pay_multiplier"`
	Version       int             `json:"version"`
}

// HolidayQuery filters holidays by date (inclusive; zero = open) and pages on (date, id).
type HolidayQuery struct {
	CompanyID uuid.UUID
	From, To  time.Time
	AfterDate time.Time
	AfterID   uuid.UUID
	Limit     int
}

// ListHolidays lists holidays by date. Holidays are reference data: any signed-in user of the
// company may read them (staff need them to plan leave).
func (s *Service) ListHolidays(ctx context.Context, q HolidayQuery) ([]Holiday, error) {
	out := []Holiday{}
	err := s.listTx(ctx, q.CompanyID, "", func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, branch_id, holiday_date, name, pay_multiplier, version FROM hr.holidays
			WHERE company_id = $1 AND deleted_at IS NULL AND ($2::date IS NULL OR holiday_date >= $2) AND ($3::date IS NULL OR holiday_date <= $3)
			  AND ($4::date IS NULL OR (holiday_date, id) > ($4::date, $5::uuid))
			ORDER BY holiday_date, id LIMIT $6`,
			q.CompanyID, nullDate(q.From), nullDate(q.To), nullDate(q.AfterDate), q.AfterID, clampLimit(q.Limit, 100, 500))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Holiday, error) {
			var h Holiday
			err := row.Scan(&h.ID, &h.BranchID, &h.Date, &h.Name, &h.PayMultiplier, &h.Version)
			return h, err
		})
		return err
	})
	return out, err
}

func nullDate(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	d := DateOf(t)
	return &d
}

// ---------- leave types ----------

// LeaveType is a stored leave type with its policy.
type LeaveType struct {
	ID       uuid.UUID       `json:"id"`
	Code     string          `json:"code"`
	Name     string          `json:"name"`
	IsPaid   bool            `json:"is_paid"`
	IsActive bool            `json:"is_active"`
	Policy   json.RawMessage `json:"policy"`
	Version  int             `json:"version"`
}

// ListLeaveTypes lists leave types by code. Like holidays they are reference data that any
// signed-in user of the company may read: staff pick a type when they ask for leave.
func (s *Service) ListLeaveTypes(ctx context.Context, companyID uuid.UUID, after string, includeInactive bool, limit int) ([]LeaveType, error) {
	out := []LeaveType{}
	err := s.listTx(ctx, companyID, "", func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, code, name, is_paid, is_active, policy, version FROM hr.leave_types
			WHERE company_id = $1 AND deleted_at IS NULL AND code > $2 AND (is_active OR $3) ORDER BY code LIMIT $4`, companyID, after, includeInactive, clampLimit(limit, 100, 500))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (LeaveType, error) {
			var x LeaveType
			err := row.Scan(&x.ID, &x.Code, &x.Name, &x.IsPaid, &x.IsActive, &x.Policy, &x.Version)
			return x, err
		})
		return err
	})
	return out, err
}

// ---------- leave requests ----------

// LeaveRequestRow is a leave request with the names a list shows.
type LeaveRequestRow struct {
	LeaveRequest
	EmployeeNo    string     `json:"employee_no"`
	EmployeeName  string     `json:"employee_name"`
	LeaveTypeCode string     `json:"leave_type_code"`
	Reason        string     `json:"reason,omitempty"`
	ApprovedBy    *uuid.UUID `json:"approved_by,omitempty"`
	DecidedAt     *time.Time `json:"decided_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

// LeaveQuery filters leave requests. From/To select requests that overlap the range. The list is
// newest first by from_date; AfterFrom/AfterID are the last row of the previous page.
type LeaveQuery struct {
	CompanyID  uuid.UUID
	Status     string
	EmployeeID uuid.UUID
	From, To   time.Time
	AfterFrom  time.Time
	AfterID    uuid.UUID
	Limit      int
}

// ListLeaveRequests lists leave requests. Without hr.leave_request.view the caller must filter on
// their own employee record.
func (s *Service) ListLeaveRequests(ctx context.Context, q LeaveQuery) ([]LeaveRequestRow, error) {
	switch q.Status {
	case "", "draft", "submitted", "approved", "rejected", "cancelled":
	default:
		return nil, apperr.Validation("bad_status", "unknown leave status %q", q.Status)
	}
	out := []LeaveRequestRow{}
	err := s.listTx(ctx, q.CompanyID, "", func(ctx context.Context, tx pgx.Tx) error {
		if auth.Check(ctx, PermLeaveView) != nil {
			if q.EmployeeID == uuid.Nil {
				return auth.Check(ctx, PermLeaveView)
			}
			if err := SelfOrTx(ctx, tx, q.EmployeeID, PermLeaveView); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `
			SELECT r.id, r.employee_id, r.leave_type_id, r.from_date, r.to_date, r.days, r.half_day, r.status,
			       e.employee_no, p.name, t.code, coalesce(r.reason, ''), r.approved_by, r.decided_at, r.created_at
			FROM hr.leave_requests r
			JOIN hr.employees e ON e.id = r.employee_id
			JOIN core.parties p ON p.id = e.party_id
			JOIN hr.leave_types t ON t.id = r.leave_type_id
			WHERE r.company_id = $1 AND ($2 = '' OR r.status = $2) AND ($3::uuid IS NULL OR r.employee_id = $3)
			  AND ($4::date IS NULL OR r.to_date >= $4) AND ($5::date IS NULL OR r.from_date <= $5)
			  AND ($6::date IS NULL OR (r.from_date, r.id) < ($6::date, $7::uuid))
			ORDER BY r.from_date DESC, r.id DESC LIMIT $8`,
			q.CompanyID, q.Status, nullUUID(q.EmployeeID), nullDate(q.From), nullDate(q.To), nullDate(q.AfterFrom), q.AfterID, clampLimit(q.Limit, 50, 200))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (LeaveRequestRow, error) {
			var x LeaveRequestRow
			err := row.Scan(&x.ID, &x.EmployeeID, &x.LeaveTypeID, &x.From, &x.To, &x.Days, &x.HalfDay, &x.Status,
				&x.EmployeeNo, &x.EmployeeName, &x.LeaveTypeCode, &x.Reason, &x.ApprovedBy, &x.DecidedAt, &x.CreatedAt)
			return x, err
		})
		return err
	})
	return out, err
}

// ---------- punches awaiting review ----------

// PendingPunch is a punch that needs approval and has not been reviewed.
type PendingPunch struct {
	ID           uuid.UUID  `json:"id"`
	EmployeeID   uuid.UUID  `json:"employee_id"`
	EmployeeNo   string     `json:"employee_no"`
	EmployeeName string     `json:"employee_name"`
	At           time.Time  `json:"punched_at"`
	Direction    string     `json:"direction,omitempty"`
	Source       string     `json:"source"`
	Flags        []string   `json:"flags"`
	Reason       string     `json:"reason,omitempty"`
	CreatedBy    *uuid.UUID `json:"created_by,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
}

// ListPendingPunches lists punches waiting for review, oldest first; AfterAt/AfterID are the last
// row of the previous page.
func (s *Service) ListPendingPunches(ctx context.Context, companyID uuid.UUID, afterAt time.Time, afterID uuid.UUID, limit int) ([]PendingPunch, error) {
	out := []PendingPunch{}
	err := s.listTx(ctx, companyID, PermAttendanceApprove, func(ctx context.Context, tx pgx.Tx) error {
		var after *time.Time
		if !afterAt.IsZero() {
			after = &afterAt
		}
		rows, err := tx.Query(ctx, `
			SELECT l.id, l.employee_id, e.employee_no, p.name, l.punched_at, coalesce(l.direction, ''), l.source, l.flags, coalesce(l.reason, ''), l.created_by, l.created_at
			FROM hr.attendance_logs l
			JOIN hr.employees e ON e.id = l.employee_id
			JOIN core.parties p ON p.id = e.party_id
			WHERE l.company_id = $1 AND l.needs_approval
			  AND NOT EXISTS (SELECT 1 FROM hr.attendance_log_reviews v WHERE v.log_id = l.id)
			  AND ($2::timestamptz IS NULL OR (l.punched_at, l.id) > ($2::timestamptz, $3::uuid))
			ORDER BY l.punched_at, l.id LIMIT $4`, companyID, after, afterID, clampLimit(limit, 100, 500))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (PendingPunch, error) {
			var x PendingPunch
			err := row.Scan(&x.ID, &x.EmployeeID, &x.EmployeeNo, &x.EmployeeName, &x.At, &x.Direction, &x.Source, &x.Flags, &x.Reason, &x.CreatedBy, &x.CreatedAt)
			return x, err
		})
		return err
	})
	return out, err
}
