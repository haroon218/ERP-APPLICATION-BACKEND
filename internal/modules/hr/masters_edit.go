package hr

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Correcting and removing the HR set-up records: departments, designations, grades, shifts, leave
// types and holidays. A change needs the version the caller read. Removing is soft, so past
// attendance, leave and payslips keep the names, and is refused while the record is in use.

// Entity names of the organisation tables (audit rows and messages).
var orgKinds = map[string]struct{ entity, what, column string }{
	"departments":  {"hr.department", "department", "department_id"},
	"designations": {"hr.designation", "designation", "designation_id"},
	"grades":       {"hr.grade", "grade", "grade_id"},
}

func versionConflict(what string) error {
	return apperr.Conflict("version_conflict", "the %s was changed by someone else; reload and try again", what)
}

// lockOrgUnit loads a live row of the company for a change.
func lockOrgUnit(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, kind string, unitID uuid.UUID) (OrgUnit, error) {
	parent := "NULL::uuid"
	if kind == "departments" {
		parent = "parent_id"
	}
	var u OrgUnit
	err := tx.QueryRow(ctx, `SELECT id, code, name, `+parent+`, version FROM hr.`+kind+` WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL FOR UPDATE`, unitID, companyID).
		Scan(&u.ID, &u.Code, &u.Name, &u.ParentID, &u.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, apperr.NotFound(orgKinds[kind].what)
	}
	return u, err
}

// UpdateOrgUnit changes a department, designation or grade. kind is "departments", "designations" or
// "grades".
func (s *Service) UpdateOrgUnit(ctx context.Context, kind string, unitID uuid.UUID, in OrgUnitInput) (OrgUnit, error) {
	var out OrgUnit
	k, ok := orgKinds[kind]
	if !ok {
		return out, apperr.Validation("bad_kind", "unknown organisation list %q", kind)
	}
	err := s.tx(ctx, PermOrgEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		in.Code, in.Name = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name)
		if in.Code == "" || in.Name == "" {
			return apperr.Validation("code_and_name_required", "code and name are required")
		}
		before, err := lockOrgUnit(ctx, tx, in.CompanyID, kind, unitID)
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return versionConflict(k.what)
		}
		if kind == "departments" {
			if err := parentDepartment(ctx, tx, in.CompanyID, unitID, in.ParentID); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE hr.departments SET code = $2, name = $3, parent_id = $4, updated_at = now(), updated_by = $5, version = version + 1 WHERE id = $1`,
				unitID, in.Code, in.Name, nullUUID(in.ParentID), nullUUID(id.UserID))
		} else {
			_, err = tx.Exec(ctx, `UPDATE hr.`+kind+` SET code = $2, name = $3, updated_at = now(), updated_by = $4, version = version + 1 WHERE id = $1`,
				unitID, in.Code, in.Name, nullUUID(id.UserID))
		}
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_code", "code %s is already used", in.Code)
		}
		if err != nil {
			return err
		}
		if out, err = lockOrgUnit(ctx, tx, in.CompanyID, kind, unitID); err != nil {
			return err
		}
		return record(ctx, tx, k.entity, unitID, audit.ActionUpdate, before, out, "", nil)
	})
	return out, err
}

// DeleteOrgUnit removes a department, designation or grade that no current employee (and, for a
// department, no department below it) uses.
func (s *Service) DeleteOrgUnit(ctx context.Context, companyID uuid.UUID, kind string, unitID uuid.UUID) error {
	k, ok := orgKinds[kind]
	if !ok {
		return apperr.Validation("bad_kind", "unknown organisation list %q", kind)
	}
	return s.tx(ctx, PermOrgDelete, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		before, err := lockOrgUnit(ctx, tx, companyID, kind, unitID)
		if err != nil {
			return err
		}
		var staff, below int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM hr.employees WHERE `+k.column+` = $1 AND deleted_at IS NULL AND status <> 'exited'`, unitID).Scan(&staff); err != nil {
			return err
		}
		if staff > 0 {
			return apperr.Conflict(k.what+"_in_use", "%s %s still has employees (%d); move them first", k.what, before.Name, staff)
		}
		if kind == "departments" {
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM hr.departments WHERE parent_id = $1 AND deleted_at IS NULL`, unitID).Scan(&below); err != nil {
				return err
			}
			if below > 0 {
				return apperr.Conflict("department_in_use", "department %s has departments below it (%d); move or delete them first", before.Name, below)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE hr.`+kind+` SET deleted_at = now(), updated_at = now(), updated_by = $2, version = version + 1 WHERE id = $1`, unitID, nullUUID(id.UserID)); err != nil {
			return err
		}
		return record(ctx, tx, k.entity, unitID, audit.ActionDelete, before, nil, "", nil)
	})
}

// ---------- shifts ----------

func lockShift(ctx context.Context, tx pgx.Tx, companyID, shiftID uuid.UUID) (ShiftRow, error) {
	var x ShiftRow
	err := tx.QueryRow(ctx, `
		SELECT id, code, name, to_char(start_time, 'HH24:MI'), to_char(end_time, 'HH24:MI'), grace_minutes, break_minutes, half_day_minutes, is_night, ot_rules, version
		FROM hr.shifts WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL FOR UPDATE`, shiftID, companyID).
		Scan(&x.ID, &x.Code, &x.Name, &x.Start, &x.End, &x.GraceMinutes, &x.BreakMinutes, &x.HalfDayMinutes, &x.IsNight, &x.OT, &x.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, apperr.NotFound("shift")
	}
	return x, err
}

// UpdateShift changes a shift. Attendance that is already worked out keeps its figures until its days
// are computed again; locked days never change.
func (s *Service) UpdateShift(ctx context.Context, shiftID uuid.UUID, in ShiftInput) (ShiftRow, error) {
	var out ShiftRow
	err := s.tx(ctx, PermShiftEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		v, err := in.check()
		if err != nil {
			return err
		}
		before, err := lockShift(ctx, tx, in.CompanyID, shiftID)
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return versionConflict("shift")
		}
		_, err = tx.Exec(ctx, `
			UPDATE hr.shifts SET code = $2, name = $3, start_time = $4::time, end_time = $5::time, grace_minutes = $6, break_minutes = $7, half_day_minutes = $8,
				is_night = $9, ot_rules = $10, updated_at = now(), updated_by = $11, version = version + 1 WHERE id = $1`,
			shiftID, in.Code, in.Name, v.start, v.end, in.GraceMinutes, in.BreakMinutes, v.half, v.night, v.rules, nullUUID(id.UserID))
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_code", "shift code %s is already used", in.Code)
		}
		if err != nil {
			return err
		}
		if out, err = lockShift(ctx, tx, in.CompanyID, shiftID); err != nil {
			return err
		}
		return record(ctx, tx, "hr.shift", shiftID, audit.ActionUpdate, before, out, "", nil)
	})
	return out, err
}

// DeleteShift removes a shift that is no employee's usual shift and is not on the roster from today on.
func (s *Service) DeleteShift(ctx context.Context, companyID, shiftID uuid.UUID) error {
	return s.tx(ctx, PermShiftDelete, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		before, err := lockShift(ctx, tx, companyID, shiftID)
		if err != nil {
			return err
		}
		var staff, days int
		if err := tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM hr.employees WHERE default_shift_id = $1 AND deleted_at IS NULL AND status <> 'exited'),
			       (SELECT count(*) FROM hr.rosters WHERE shift_id = $1 AND NOT is_off AND work_date >= CURRENT_DATE)`, shiftID).Scan(&staff, &days); err != nil {
			return err
		}
		if staff > 0 {
			return apperr.Conflict("shift_in_use", "shift %s is the usual shift of employees (%d); give them another shift first", before.Name, staff)
		}
		if days > 0 {
			return apperr.Conflict("shift_in_use", "shift %s is on the roster for coming days (%d); change the roster first", before.Name, days)
		}
		if _, err := tx.Exec(ctx, `UPDATE hr.shifts SET deleted_at = now(), updated_at = now(), updated_by = $2, version = version + 1 WHERE id = $1`, shiftID, nullUUID(id.UserID)); err != nil {
			return err
		}
		return record(ctx, tx, "hr.shift", shiftID, audit.ActionDelete, before, nil, "", nil)
	})
}

// ---------- leave types ----------

func lockLeaveType(ctx context.Context, tx pgx.Tx, companyID, typeID uuid.UUID) (LeaveType, error) {
	var x LeaveType
	err := tx.QueryRow(ctx, `SELECT id, code, name, is_paid, is_active, policy, version FROM hr.leave_types WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		typeID, companyID).Scan(&x.ID, &x.Code, &x.Name, &x.IsPaid, &x.IsActive, &x.Policy, &x.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, apperr.NotFound("leave type")
	}
	return x, err
}

// UpdateLeaveType changes a leave type and its policy. Days already accrued stay; the new policy counts
// from the next accrual.
func (s *Service) UpdateLeaveType(ctx context.Context, typeID uuid.UUID, in LeaveTypeInput) (LeaveType, error) {
	var out LeaveType
	err := s.tx(ctx, PermLeaveTypeEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if err := in.check(); err != nil {
			return err
		}
		before, err := lockLeaveType(ctx, tx, in.CompanyID, typeID)
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return versionConflict("leave type")
		}
		active := before.IsActive
		if in.IsActive != nil {
			active = *in.IsActive
		}
		raw, _ := json.Marshal(in.Policy)
		_, err = tx.Exec(ctx, `UPDATE hr.leave_types SET code = $2, name = $3, is_paid = $4, policy = $5, is_active = $6, updated_at = now(), version = version + 1 WHERE id = $1`,
			typeID, in.Code, in.Name, in.IsPaid, raw, active)
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_code", "leave type %s already exists", in.Code)
		}
		if err != nil {
			return err
		}
		if out, err = lockLeaveType(ctx, tx, in.CompanyID, typeID); err != nil {
			return err
		}
		return record(ctx, tx, "hr.leave_type", typeID, audit.ActionUpdate, before, out, "", nil)
	})
	return out, err
}

// DeleteLeaveType removes a leave type nobody has asked for or holds days of. One that was used is
// switched off instead (UpdateLeaveType with is_active false).
func (s *Service) DeleteLeaveType(ctx context.Context, companyID, typeID uuid.UUID) error {
	return s.tx(ctx, PermLeaveTypeDelete, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		before, err := lockLeaveType(ctx, tx, companyID, typeID)
		if err != nil {
			return err
		}
		var requests, balances int
		if err := tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM hr.leave_requests WHERE leave_type_id = $1 AND status NOT IN ('rejected','cancelled')),
			       (SELECT count(*) FROM hr.leave_balances WHERE leave_type_id = $1 AND (balance <> 0 OR taken <> 0 OR encashed <> 0))`, typeID).Scan(&requests, &balances); err != nil {
			return err
		}
		if requests > 0 || balances > 0 {
			return apperr.Conflict("leave_type_in_use", "leave type %s is in use (%d requests, %d balances); switch it off instead", before.Name, requests, balances)
		}
		if _, err := tx.Exec(ctx, `UPDATE hr.leave_types SET deleted_at = now(), is_active = false, updated_at = now(), version = version + 1 WHERE id = $1`, typeID); err != nil {
			return err
		}
		return record(ctx, tx, "hr.leave_type", typeID, audit.ActionDelete, before, nil, "", nil)
	})
}

// ---------- holidays ----------

func lockHoliday(ctx context.Context, tx pgx.Tx, companyID, holidayID uuid.UUID) (Holiday, error) {
	var h Holiday
	err := tx.QueryRow(ctx, `SELECT id, branch_id, holiday_date, name, pay_multiplier, version FROM hr.holidays WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL FOR UPDATE`,
		holidayID, companyID).Scan(&h.ID, &h.BranchID, &h.Date, &h.Name, &h.PayMultiplier, &h.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return h, apperr.NotFound("holiday")
	}
	return h, err
}

// dayPaid refuses to change what a date was once its attendance is locked: a payroll run was made with
// it.
func dayPaid(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, h Holiday) error {
	var paid bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM hr.attendance_days a JOIN hr.employees e ON e.id = a.employee_id
		               WHERE a.company_id = $1 AND a.work_date = $2 AND a.locked AND ($3::uuid IS NULL OR e.branch_id = $3))`, companyID, h.Date, h.BranchID).Scan(&paid); err != nil {
		return err
	}
	if paid {
		return apperr.Conflict("holiday_in_use", "%s (%s) is in a payroll that is already worked out and can no longer be changed", h.Name, h.Date.Format("2006-01-02"))
	}
	return nil
}

// UpdateHoliday changes a holiday. Once payroll was worked out over its date only the name can change.
func (s *Service) UpdateHoliday(ctx context.Context, holidayID uuid.UUID, in HolidayInput) (Holiday, error) {
	var out Holiday
	err := s.tx(ctx, PermHolidayEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if err := in.check(ctx, tx); err != nil {
			return err
		}
		before, err := lockHoliday(ctx, tx, in.CompanyID, holidayID)
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return versionConflict("holiday")
		}
		var branch uuid.UUID
		if before.BranchID != nil {
			branch = *before.BranchID
		}
		if in.Date.IsZero() {
			return apperr.Validation("date_required", "the date of the holiday is required")
		}
		if !DateOf(in.Date).Equal(DateOf(before.Date)) || in.BranchID != branch || !decimal.RequireFromString(in.PayMultiplier).Equal(before.PayMultiplier) {
			if err := dayPaid(ctx, tx, in.CompanyID, before); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE hr.holidays SET branch_id = $2, holiday_date = $3, name = $4, pay_multiplier = $5::numeric, updated_at = now(), updated_by = $6, version = version + 1 WHERE id = $1`,
			holidayID, nullUUID(in.BranchID), DateOf(in.Date), in.Name, in.PayMultiplier, nullUUID(id.UserID))
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_holiday", "a holiday already exists on that date")
		}
		if err != nil {
			return err
		}
		if out, err = lockHoliday(ctx, tx, in.CompanyID, holidayID); err != nil {
			return err
		}
		return record(ctx, tx, "hr.holiday", holidayID, audit.ActionUpdate, before, out, "", nil)
	})
	return out, err
}

// DeleteHoliday removes a holiday whose date no payroll has been worked out over.
func (s *Service) DeleteHoliday(ctx context.Context, companyID, holidayID uuid.UUID) error {
	return s.tx(ctx, PermHolidayDelete, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		before, err := lockHoliday(ctx, tx, companyID, holidayID)
		if err != nil {
			return err
		}
		if err := dayPaid(ctx, tx, companyID, before); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE hr.holidays SET deleted_at = now(), updated_at = now(), updated_by = $2, version = version + 1 WHERE id = $1`, holidayID, nullUUID(id.UserID)); err != nil {
			return err
		}
		return record(ctx, tx, "hr.holiday", holidayID, audit.ActionDelete, before, nil, "", nil)
	})
}
