// Package hr is the HR module: employee master, shifts and rosters, attendance and leave.
// Payroll reads its tables (attendance_days, employees) but HR does not depend on payroll.
package hr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // company time zones must load on hosts without a zoneinfo database (Windows)

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Permissions used by this module. They are codes from the core permission catalogue
// (internal/modules/core/permissions.go), so roles can grant them.
const (
	PermEmployeeView      = "hr.employee.view"
	PermEmployeeCreate    = "hr.employee.create"
	PermEmployeeEdit      = "hr.employee.edit"
	PermEmployeeDelete    = "hr.employee.delete"
	PermOrgCreate         = "hr.department.create" // departments, designations, grades
	PermOrgEdit           = "hr.department.edit"
	PermOrgDelete         = "hr.department.delete"
	PermShiftCreate       = "hr.shift.create"
	PermShiftEdit         = "hr.shift.edit"
	PermShiftDelete       = "hr.shift.delete"
	PermRosterEdit        = "hr.roster.edit"
	PermHolidayCreate     = "hr.holiday.create"
	PermHolidayEdit       = "hr.holiday.edit"
	PermHolidayDelete     = "hr.holiday.delete"
	PermAttendanceView    = "hr.attendance.view"
	PermAttendanceCreate  = "hr.attendance.create"      // punch for someone else, kiosk, biometric import
	PermAttendanceEdit    = "hr.attendance.edit"        // compute days, register devices
	PermAttendanceApprove = "hr.attendance.approve"     // review manual and outside-geofence punches
	PermAttendanceManual  = "hr.attendance.edit_manual" // correct a day by hand
	PermLeaveTypeCreate   = "hr.leave_type.create"
	PermLeaveTypeEdit     = "hr.leave_type.edit" // the type itself, accrual and year end
	PermLeaveTypeDelete   = "hr.leave_type.delete"
	PermLeaveView         = "hr.leave_request.view"
	PermLeaveCreate       = "hr.leave_request.create" // ask for leave for someone else
	PermLeaveApprove      = "hr.leave_request.approve"
	PermLeaveCancel       = "hr.leave_request.cancel"
)

// Service exposes HR use cases. Each method runs in one tenant transaction.
type Service struct {
	Pool *pgxpool.Pool
}

func (s *Service) tx(ctx context.Context, perm string, fn func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	if perm != "" {
		if err := auth.Check(ctx, perm); err != nil {
			return err
		}
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error { return fn(ctx, tx, id) })
}

// SelfOrTx allows an action on an employee when the caller holds perm or is that employee
// (hr.employees.user_id). Self-service punches, leave requests and payslips use it.
func SelfOrTx(ctx context.Context, tx pgx.Tx, employeeID uuid.UUID, perm string) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	if id.Can(perm) {
		return nil
	}
	if id.UserID != uuid.Nil {
		var self bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr.employees WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL)`, employeeID, id.UserID).Scan(&self); err != nil {
			return err
		}
		if self {
			return nil
		}
	}
	return auth.Check(ctx, perm)
}

// record writes the audit row and, when event is not empty, the outbox event of a change, inside
// the business transaction.
func record(ctx context.Context, tx pgx.Tx, entity string, entityID uuid.UUID, action string, before, after any, event string, payload any) error {
	if err := audit.Write(ctx, tx, entity, entityID, action, before, after); err != nil {
		return err
	}
	if event == "" {
		return nil
	}
	return events.Emit(ctx, tx, event, entity, entityID, payload)
}

// Date is a calendar date (no time zone) used across HR and payroll.
func Date(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// DateOf truncates a time to its calendar date in UTC representation.
func DateOf(t time.Time) time.Time { return Date(t.Year(), t.Month(), t.Day()) }

func uniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ---------- organisation masters ----------

// OrgUnitInput creates or changes a department, designation or grade.
type OrgUnitInput struct {
	CompanyID uuid.UUID `json:"company_id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	ParentID  uuid.UUID `json:"parent_id"` // departments only
	Version   int       `json:"version"`   // required on update
}

// parentDepartment checks that a department can be placed under parent: the parent is a department of
// the same company and not the department itself or one below it.
func parentDepartment(ctx context.Context, tx pgx.Tx, companyID, deptID, parentID uuid.UUID) error {
	if parentID == uuid.Nil {
		return nil
	}
	var found, below bool
	if err := tx.QueryRow(ctx, `
		WITH RECURSIVE up AS (
			SELECT id, parent_id FROM hr.departments WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL
			UNION SELECT d.id, d.parent_id FROM hr.departments d JOIN up ON d.id = up.parent_id)
		SELECT EXISTS (SELECT 1 FROM up), EXISTS (SELECT 1 FROM up WHERE id = $3)`, parentID, companyID, deptID).Scan(&found, &below); err != nil {
		return err
	}
	if !found {
		return apperr.NotFound("parent department")
	}
	if below {
		return apperr.Validation("department_loop", "a department cannot be placed under itself or a department below it")
	}
	return nil
}

func (s *Service) createOrgUnit(ctx context.Context, table string, in OrgUnitInput) (uuid.UUID, error) {
	newID := ids.New()
	err := s.tx(ctx, PermOrgCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		in.Code, in.Name = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name)
		if in.Code == "" || in.Name == "" {
			return apperr.Validation("code_and_name_required", "code and name are required")
		}
		var err error
		if table == "departments" {
			if err := parentDepartment(ctx, tx, in.CompanyID, newID, in.ParentID); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO hr.departments (id, tenant_id, company_id, code, name, parent_id, created_by, updated_by) VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`,
				newID, id.TenantID, in.CompanyID, in.Code, in.Name, nullUUID(in.ParentID), nullUUID(id.UserID))
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO hr.`+table+` (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, $4, $5)`,
				newID, id.TenantID, in.CompanyID, in.Code, in.Name)
		}
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_code", "code %s is already used", in.Code)
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, "hr."+strings.TrimSuffix(table, "s"), newID, audit.ActionCreate, nil, in, "", nil)
	})
	return newID, err
}

// CreateDepartment creates a department.
func (s *Service) CreateDepartment(ctx context.Context, in OrgUnitInput) (uuid.UUID, error) {
	return s.createOrgUnit(ctx, "departments", in)
}

// CreateDesignation creates a designation.
func (s *Service) CreateDesignation(ctx context.Context, in OrgUnitInput) (uuid.UUID, error) {
	return s.createOrgUnit(ctx, "designations", in)
}

// CreateGrade creates a grade.
func (s *Service) CreateGrade(ctx context.Context, in OrgUnitInput) (uuid.UUID, error) {
	return s.createOrgUnit(ctx, "grades", in)
}

// ---------- shifts, rosters, holidays ----------

// OTRules are the overtime rules of a shift (hr.shifts.ot_rules).
type OTRules struct {
	Allowed       bool        `json:"allowed"`
	MinMinutes    int         `json:"min_minutes"`
	RoundTo       int         `json:"round_to"`
	MaxPerDay     int         `json:"max_per_day_minutes"`
	RateNormal    string      `json:"rate_normal"`        // decimal string, default 1.5
	RateWeeklyOff string      `json:"rate_weekly_off"`    // default 2
	RateHoliday   string      `json:"rate_holiday"`       // default 2 (or the holiday's own multiplier)
	Segments      [][2]string `json:"segments,omitempty"` // split shift: [["09:00","13:00"],["17:00","21:00"]]
}

// ShiftInput creates or describes a shift. Times are "HH:MM" in the company's time zone.
type ShiftInput struct {
	CompanyID      uuid.UUID `json:"company_id"`
	Code           string    `json:"code"`
	Name           string    `json:"name"`
	Start          string    `json:"start_time"`
	End            string    `json:"end_time"`
	GraceMinutes   int       `json:"grace_minutes"`
	BreakMinutes   int       `json:"break_minutes"`
	HalfDayMinutes int       `json:"half_day_minutes"`
	OT             OTRules   `json:"ot_rules"`
	Version        int       `json:"version"` // required on update
}

// shiftValues are the checked column values of a shift.
type shiftValues struct {
	start, end string
	night      bool
	half       *int
	rules      []byte
}

// check validates a shift and returns its column values. A shift whose end is not after its start is a
// night shift.
func (in *ShiftInput) check() (shiftValues, error) {
	var v shiftValues
	start, err := parseHM(in.Start)
	if err != nil {
		return v, err
	}
	end, err := parseHM(in.End)
	if err != nil {
		return v, err
	}
	in.Code, in.Name = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name)
	if in.Code == "" || in.Name == "" {
		return v, apperr.Validation("code_and_name_required", "code and name are required")
	}
	if in.GraceMinutes < 0 || in.BreakMinutes < 0 {
		return v, apperr.Validation("bad_minutes", "grace and break minutes cannot be negative")
	}
	for _, seg := range in.OT.Segments {
		if _, err := parseHM(seg[0]); err != nil {
			return v, err
		}
		if _, err := parseHM(seg[1]); err != nil {
			return v, err
		}
	}
	v.rules, _ = json.Marshal(in.OT)
	if in.HalfDayMinutes > 0 {
		v.half = &in.HalfDayMinutes
	}
	v.start, v.end, v.night = fmtHM(start), fmtHM(end), end <= start
	return v, nil
}

func parseHM(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		if t, err = time.Parse("15:04:05", strings.TrimSpace(s)); err != nil {
			return 0, apperr.Validation("bad_time", "time %q must be HH:MM", s)
		}
	}
	return t.Hour()*60 + t.Minute(), nil
}

func fmtHM(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }

// CreateShift creates a shift.
func (s *Service) CreateShift(ctx context.Context, in ShiftInput) (uuid.UUID, error) {
	newID := ids.New()
	err := s.tx(ctx, PermShiftCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		v, err := in.check()
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO hr.shifts (id, tenant_id, company_id, code, name, start_time, end_time, grace_minutes, break_minutes, half_day_minutes, is_night, ot_rules, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6::time, $7::time, $8, $9, $10, $11, $12, $13, $13)`,
			newID, id.TenantID, in.CompanyID, in.Code, in.Name, v.start, v.end, in.GraceMinutes, in.BreakMinutes, v.half, v.night, v.rules, nullUUID(id.UserID))
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_code", "shift code %s is already used", in.Code)
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, "hr.shift", newID, audit.ActionCreate, nil, in, "", nil)
	})
	return newID, err
}

// RosterEntry assigns a shift (or a day off) to an employee on a date.
type RosterEntry struct {
	EmployeeID uuid.UUID `json:"employee_id"`
	Date       time.Time `json:"work_date"`
	ShiftID    uuid.UUID `json:"shift_id"`
	IsOff      bool      `json:"is_off"`
}

// SetRoster upserts roster rows.
func (s *Service) SetRoster(ctx context.Context, companyID uuid.UUID, entries []RosterEntry) error {
	return s.tx(ctx, PermRosterEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if len(entries) > 20000 {
			return apperr.Validation("too_many_rows", "send at most 20,000 roster rows at a time")
		}
		var shifts []uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(id), '{}') FROM hr.shifts WHERE company_id = $1 AND deleted_at IS NULL`, companyID).Scan(&shifts); err != nil {
			return err
		}
		for _, e := range entries {
			if !e.IsOff && e.ShiftID == uuid.Nil {
				return apperr.Validation("shift_required", "a roster row needs a shift or must be a day off")
			}
			if e.ShiftID != uuid.Nil && !slices.Contains(shifts, e.ShiftID) {
				return apperr.NotFound("shift")
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO hr.rosters (id, tenant_id, company_id, employee_id, work_date, shift_id, is_off)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (tenant_id, employee_id, work_date) DO UPDATE SET shift_id = EXCLUDED.shift_id, is_off = EXCLUDED.is_off`,
				ids.New(), id.TenantID, companyID, e.EmployeeID, DateOf(e.Date), nullUUID(e.ShiftID), e.IsOff); err != nil {
				return err
			}
		}
		return record(ctx, tx, "hr.roster", uuid.Nil, audit.ActionUpdate, nil, map[string]any{"company_id": companyID, "rows": len(entries)}, "", nil)
	})
}

// RotationInput generates a rotating roster: the pattern repeats from From to To.
// A zero UUID in Pattern is a day off. Example: six days shift A, one off, six days shift B, one off.
type RotationInput struct {
	CompanyID   uuid.UUID   `json:"company_id"`
	EmployeeIDs []uuid.UUID `json:"employee_ids"`
	From        time.Time   `json:"from"`
	To          time.Time   `json:"to"`
	Pattern     []uuid.UUID `json:"pattern"`
}

// GenerateRotation writes roster rows from a rotation pattern and returns how many were written.
func (s *Service) GenerateRotation(ctx context.Context, in RotationInput) (int, error) {
	if len(in.Pattern) == 0 || len(in.EmployeeIDs) == 0 {
		return 0, apperr.Validation("pattern_required", "a rotation needs a pattern and at least one employee")
	}
	from, to := DateOf(in.From), DateOf(in.To)
	if to.Before(from) || to.Sub(from) > 400*24*time.Hour {
		return 0, apperr.Validation("bad_range", "the roster range must be between 1 and 400 days")
	}
	var entries []RosterEntry
	for _, emp := range in.EmployeeIDs {
		i := 0
		for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
			shift := in.Pattern[i%len(in.Pattern)]
			entries = append(entries, RosterEntry{EmployeeID: emp, Date: d, ShiftID: shift, IsOff: shift == uuid.Nil})
			i++
		}
	}
	return len(entries), s.SetRoster(ctx, in.CompanyID, entries)
}

// HolidayInput is a public or company holiday, optionally for one branch.
type HolidayInput struct {
	CompanyID     uuid.UUID `json:"company_id"`
	BranchID      uuid.UUID `json:"branch_id"`
	Date          time.Time `json:"holiday_date"`
	Name          string    `json:"name"`
	PayMultiplier string    `json:"pay_multiplier"` // decimal string, default 2
	Version       int       `json:"version"`        // required on update
}

// check validates a holiday; the branch must be one of the company's.
func (in *HolidayInput) check(ctx context.Context, tx pgx.Tx) error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return apperr.Validation("name_required", "holiday name is required")
	}
	if in.PayMultiplier == "" {
		in.PayMultiplier = "2"
	}
	if m, err := decimal.NewFromString(in.PayMultiplier); err != nil || m.IsNegative() {
		return apperr.Validation("bad_pay_multiplier", "the pay multiplier must be a number, zero or more")
	}
	if in.BranchID != uuid.Nil {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.branches WHERE id = $1 AND company_id = $2)`, in.BranchID, in.CompanyID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.NotFound("branch")
		}
	}
	return nil
}

// AddHoliday records a holiday.
func (s *Service) AddHoliday(ctx context.Context, in HolidayInput) (uuid.UUID, error) {
	newID := ids.New()
	err := s.tx(ctx, PermHolidayCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if err := in.check(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO hr.holidays (id, tenant_id, company_id, branch_id, holiday_date, name, pay_multiplier) VALUES ($1, $2, $3, $4, $5, $6, $7::numeric)`,
			newID, id.TenantID, in.CompanyID, nullUUID(in.BranchID), DateOf(in.Date), in.Name, in.PayMultiplier)
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_holiday", "a holiday already exists on that date")
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, "hr.holiday", newID, audit.ActionCreate, nil, in, "", nil)
	})
	return newID, err
}

// RegisterDevice registers a kiosk or biometric device so its punches are accepted.
func (s *Service) RegisterDevice(ctx context.Context, companyID, branchID uuid.UUID, deviceID, kind, name string) error {
	return s.tx(ctx, PermAttendanceEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if deviceID == "" || (kind != "kiosk" && kind != "biometric") {
			return apperr.Validation("bad_device", "device id and kind (kiosk or biometric) are required")
		}
		var rowID uuid.UUID
		if err := tx.QueryRow(ctx, `
			INSERT INTO hr.devices (id, tenant_id, company_id, branch_id, device_id, kind, name) VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (tenant_id, company_id, device_id) DO UPDATE SET is_active = true, kind = EXCLUDED.kind, name = EXCLUDED.name
			RETURNING id`,
			ids.New(), id.TenantID, companyID, nullUUID(branchID), deviceID, kind, nullStr(name)).Scan(&rowID); err != nil {
			return err
		}
		return record(ctx, tx, "hr.device", rowID, audit.ActionCreate, nil, map[string]any{"device_id": deviceID, "kind": kind, "branch_id": branchID}, "", nil)
	})
}

// ---------- employees ----------

// Employee is the employee master joined with its party.
type Employee struct {
	ID             uuid.UUID       `json:"id"`
	CompanyID      uuid.UUID       `json:"company_id"`
	PartyID        uuid.UUID       `json:"party_id"`
	EmployeeNo     string          `json:"employee_no"`
	Name           string          `json:"name"`
	Phone          string          `json:"phone"`
	Email          string          `json:"email"`
	NationalID     *string         `json:"national_id"` // null without hr.employee.view_sensitive
	DepartmentID   uuid.UUID       `json:"department_id"`
	DesignationID  uuid.UUID       `json:"designation_id"`
	GradeID        uuid.UUID       `json:"grade_id"`
	BranchID       uuid.UUID       `json:"branch_id"`
	ManagerID      uuid.UUID       `json:"manager_id"`
	JoinDate       time.Time       `json:"join_date"`
	ExitDate       *time.Time      `json:"exit_date"`
	ContractType   string          `json:"contract_type"`
	PayType        string          `json:"pay_type"`
	PayGroupID     uuid.UUID       `json:"pay_group_id"`
	DefaultShiftID uuid.UUID       `json:"default_shift_id"`
	WeeklyOff      []int32         `json:"weekly_off"`
	DeviceUserID   string          `json:"device_user_id"`
	UserID         uuid.UUID       `json:"user_id"`        // the employee's login, for self-service
	Bank           json.RawMessage `json:"bank,omitempty"` // shown only with hr.employee.view_sensitive
	Status         string          `json:"status"`
	Version        int             `json:"version"`
}

// PermEmployeeSensitive shows, and allows changing, the national id and the bank details.
const PermEmployeeSensitive = "hr.employee.view_sensitive"

func maskSensitive(ctx context.Context, e *Employee) {
	if id, _ := tenancy.From(ctx); !id.Can(PermEmployeeSensitive) {
		e.Bank = nil
		e.NationalID = nil
	}
}

// EmployeeInput creates or updates an employee.
type EmployeeInput struct {
	CompanyID      uuid.UUID       `json:"company_id"`
	EmployeeNo     string          `json:"employee_no"` // generated when empty
	Name           string          `json:"name"`
	Phone          string          `json:"phone"`
	Email          string          `json:"email"`
	NationalID     string          `json:"national_id"`
	DepartmentID   uuid.UUID       `json:"department_id"`
	DesignationID  uuid.UUID       `json:"designation_id"`
	GradeID        uuid.UUID       `json:"grade_id"`
	BranchID       uuid.UUID       `json:"branch_id"`
	ManagerID      uuid.UUID       `json:"manager_id"`
	JoinDate       time.Time       `json:"join_date"`
	ContractType   string          `json:"contract_type"`
	PayType        string          `json:"pay_type"`
	PayGroupID     uuid.UUID       `json:"pay_group_id"`
	DefaultShiftID uuid.UUID       `json:"default_shift_id"`
	WeeklyOff      []int32         `json:"weekly_off"` // 0 = Sunday … 6 = Saturday; default Sunday
	DeviceUserID   string          `json:"device_user_id"`
	UserID         uuid.UUID       `json:"user_id"`
	Bank           json.RawMessage `json:"bank"`
	Version        int             `json:"version"` // required on update
}

func (in *EmployeeInput) normalise() error {
	in.Name = strings.TrimSpace(in.Name)
	in.Email, in.NationalID = strings.TrimSpace(in.Email), strings.TrimSpace(in.NationalID)
	if in.Name == "" {
		return apperr.Validation("name_required", "employee name is required")
	}
	if in.JoinDate.IsZero() {
		return apperr.Validation("join_date_required", "joining date is required")
	}
	if in.ContractType == "" {
		in.ContractType = "permanent"
	}
	if in.PayType == "" {
		in.PayType = "monthly"
	}
	if in.WeeklyOff == nil {
		in.WeeklyOff = []int32{0}
	}
	for _, d := range in.WeeklyOff {
		if d < 0 || d > 6 {
			return apperr.Validation("bad_weekly_off", "weekly off days must be 0 (Sunday) to 6 (Saturday)")
		}
	}
	if len(in.Bank) == 0 {
		in.Bank = json.RawMessage(`{}`)
	}
	return nil
}

// CreateEmployee creates the party (is_employee) and the employee row.
func (s *Service) CreateEmployee(ctx context.Context, in EmployeeInput) (Employee, error) {
	var out Employee
	err := s.tx(ctx, PermEmployeeCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		var err error
		out, err = CreateEmployeeTx(ctx, tx, in)
		return err
	})
	maskSensitive(ctx, &out)
	return out, err
}

// CreateEmployeeTx creates an employee inside the caller's transaction.
func CreateEmployeeTx(ctx context.Context, tx pgx.Tx, in EmployeeInput) (Employee, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return Employee{}, tenancy.ErrNoIdentity
	}
	if err := in.normalise(); err != nil {
		return Employee{}, err
	}
	var err error
	if in.EmployeeNo == "" {
		if in.EmployeeNo, err = numbering.Next(ctx, tx, in.CompanyID, "hr.employee", "EMP"); err != nil {
			return Employee{}, err
		}
	}
	partyID, empID := ids.New(), ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO core.parties (id, tenant_id, company_id, code, name, kind, is_employee, phone, email, tax_id, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, 'person', true, $6, $7, $8, $9, $9)`,
		partyID, id.TenantID, in.CompanyID, "EMP-"+in.EmployeeNo, in.Name, nullStr(in.Phone), nullStr(in.Email), nullStr(in.NationalID), nullUUID(id.UserID)); err != nil {
		if uniqueViolation(err) {
			return Employee{}, apperr.Conflict("duplicate_employee_no", "employee number %s is already used", in.EmployeeNo)
		}
		return Employee{}, fmt.Errorf("hr: insert party: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO hr.employees (id, tenant_id, company_id, party_id, employee_no, department_id, designation_id, grade_id, branch_id, manager_id,
			join_date, contract_type, pay_type, pay_group_id, default_shift_id, weekly_off, device_user_id, user_id, bank, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $20)`,
		empID, id.TenantID, in.CompanyID, partyID, in.EmployeeNo, nullUUID(in.DepartmentID), nullUUID(in.DesignationID), nullUUID(in.GradeID),
		nullUUID(in.BranchID), nullUUID(in.ManagerID), DateOf(in.JoinDate), in.ContractType, in.PayType, nullUUID(in.PayGroupID),
		nullUUID(in.DefaultShiftID), in.WeeklyOff, nullStr(in.DeviceUserID), nullUUID(in.UserID), []byte(in.Bank), nullUUID(id.UserID)); err != nil {
		if uniqueViolation(err) {
			return Employee{}, apperr.Conflict("duplicate_employee", "employee number, device user id or login is already used by another employee")
		}
		return Employee{}, fmt.Errorf("hr: insert employee: %w", err)
	}
	e, err := GetEmployeeTx(ctx, tx, empID)
	if err != nil {
		return e, err
	}
	return e, record(ctx, tx, "hr.employee", empID, audit.ActionCreate, nil, e, "hr.employee.created",
		map[string]any{"employee_no": e.EmployeeNo, "party_id": e.PartyID, "company_id": e.CompanyID})
}

const employeeSelect = `
	SELECT e.id, e.company_id, e.party_id, e.employee_no, p.name, coalesce(p.phone, ''),
		coalesce(e.department_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(e.designation_id, '00000000-0000-0000-0000-000000000000'::uuid),
		coalesce(e.grade_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(e.branch_id, '00000000-0000-0000-0000-000000000000'::uuid),
		coalesce(e.manager_id, '00000000-0000-0000-0000-000000000000'::uuid), e.join_date, e.exit_date, e.contract_type, e.pay_type,
		coalesce(e.pay_group_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(e.default_shift_id, '00000000-0000-0000-0000-000000000000'::uuid),
		e.weekly_off, coalesce(e.device_user_id, ''), coalesce(e.user_id, '00000000-0000-0000-0000-000000000000'::uuid), e.bank, e.status, e.version,
		coalesce(p.email, ''), coalesce(p.tax_id, '')
	FROM hr.employees e JOIN core.parties p ON p.id = e.party_id`

func scanEmployee(row pgx.Row) (Employee, error) {
	var e Employee
	var bank []byte
	var nationalID string
	err := row.Scan(&e.ID, &e.CompanyID, &e.PartyID, &e.EmployeeNo, &e.Name, &e.Phone, &e.DepartmentID, &e.DesignationID, &e.GradeID,
		&e.BranchID, &e.ManagerID, &e.JoinDate, &e.ExitDate, &e.ContractType, &e.PayType, &e.PayGroupID, &e.DefaultShiftID,
		&e.WeeklyOff, &e.DeviceUserID, &e.UserID, &bank, &e.Status, &e.Version, &e.Email, &nationalID)
	e.Bank, e.NationalID = bank, &nationalID
	return e, err
}

// GetEmployeeTx loads one employee.
func GetEmployeeTx(ctx context.Context, tx pgx.Tx, employeeID uuid.UUID) (Employee, error) {
	e, err := scanEmployee(tx.QueryRow(ctx, employeeSelect+` WHERE e.id = $1 AND e.deleted_at IS NULL`, employeeID))
	if errors.Is(err, pgx.ErrNoRows) {
		return e, apperr.NotFound("employee")
	}
	if err != nil {
		return e, err
	}
	if err := CheckCompany(ctx, e.CompanyID, "employee"); err != nil {
		return Employee{}, err
	}
	return e, nil
}

// CheckCompany refuses a record of another company than the caller's active one. Roles are granted
// per company, so a role in company A must not reach a record of company B by its id. The answer is
// "not found", as for a record that does not exist. A caller with no active company (a background
// job working for the whole tenant) is not limited.
func CheckCompany(ctx context.Context, companyID uuid.UUID, what string) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	if id.CompanyID != uuid.Nil && companyID != id.CompanyID {
		return apperr.NotFound(what)
	}
	return nil
}

// GetEmployee loads one employee.
func (s *Service) GetEmployee(ctx context.Context, employeeID uuid.UUID) (Employee, error) {
	var out Employee
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		if err := SelfOrTx(ctx, tx, employeeID, PermEmployeeView); err != nil {
			return err
		}
		var err error
		out, err = GetEmployeeTx(ctx, tx, employeeID)
		return err
	})
	maskSensitive(ctx, &out)
	return out, err
}

// ListEmployees returns employees of a company ordered by employee number, with keyset pagination:
// pass the last employee number of the previous page as after.
func (s *Service) ListEmployees(ctx context.Context, companyID uuid.UUID, search, after string, limit int) ([]Employee, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []Employee
	err := s.tx(ctx, PermEmployeeView, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		rows, err := tx.Query(ctx, employeeSelect+`
			WHERE e.company_id = $1 AND e.deleted_at IS NULL AND e.employee_no > $2
			  AND ($3 = '' OR p.name ILIKE '%' || $3 || '%' OR e.employee_no ILIKE $3 || '%')
			ORDER BY e.employee_no LIMIT $4`, companyID, after, search, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanEmployee(rows)
			if err != nil {
				return err
			}
			maskSensitive(ctx, &e)
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// UpdateEmployee changes an employee with optimistic locking on version.
func (s *Service) UpdateEmployee(ctx context.Context, employeeID uuid.UUID, in EmployeeInput) (Employee, error) {
	var out Employee
	err := s.tx(ctx, PermEmployeeEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if err := in.normalise(); err != nil {
			return err
		}
		cur, err := GetEmployeeTx(ctx, tx, employeeID)
		if err != nil {
			return err
		}
		bank, nationalID := in.Bank, in.NationalID
		if !id.Can(PermEmployeeSensitive) { // a caller who cannot see the national id and bank details cannot change them either
			bank, nationalID = cur.Bank, *cur.NationalID
		}
		tag, err := tx.Exec(ctx, `
			UPDATE hr.employees SET department_id = $3, designation_id = $4, grade_id = $5, branch_id = $6, manager_id = $7, join_date = $8,
				contract_type = $9, pay_type = $10, pay_group_id = $11, default_shift_id = $12, weekly_off = $13, device_user_id = $14, bank = $15,
				user_id = $17, updated_at = now(), updated_by = $16, version = version + 1
			WHERE id = $1 AND version = $2`,
			employeeID, in.Version, nullUUID(in.DepartmentID), nullUUID(in.DesignationID), nullUUID(in.GradeID), nullUUID(in.BranchID),
			nullUUID(in.ManagerID), DateOf(in.JoinDate), in.ContractType, in.PayType, nullUUID(in.PayGroupID), nullUUID(in.DefaultShiftID),
			in.WeeklyOff, nullStr(in.DeviceUserID), []byte(bank), nullUUID(id.UserID), nullUUID(in.UserID))
		if err != nil {
			if uniqueViolation(err) {
				return apperr.Conflict("duplicate_employee", "the device user id or login is already used by another employee")
			}
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("version_conflict", "the employee was changed by someone else; reload and try again")
		}
		if _, err := tx.Exec(ctx, `UPDATE core.parties SET name = $2, phone = $3, email = $4, tax_id = $5, updated_at = now(), updated_by = $6, version = version + 1 WHERE id = $1`,
			cur.PartyID, in.Name, nullStr(in.Phone), nullStr(in.Email), nullStr(nationalID), nullUUID(id.UserID)); err != nil {
			return err
		}
		if out, err = GetEmployeeTx(ctx, tx, employeeID); err != nil {
			return err
		}
		return record(ctx, tx, "hr.employee", employeeID, audit.ActionUpdate, cur, out, "hr.employee.updated", map[string]any{"employee_no": out.EmployeeNo})
	})
	maskSensitive(ctx, &out)
	return out, err
}

// SetExit records an exit date and puts the employee on notice. Payroll's final settlement sets "exited".
func (s *Service) SetExit(ctx context.Context, employeeID uuid.UUID, exitDate time.Time) error {
	return s.tx(ctx, PermEmployeeEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if _, err := GetEmployeeTx(ctx, tx, employeeID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE hr.employees SET exit_date = $2, status = CASE WHEN status = 'exited' THEN status ELSE 'on_notice' END,
				updated_at = now(), updated_by = $3, version = version + 1
			WHERE id = $1 AND deleted_at IS NULL AND join_date <= $2`, employeeID, DateOf(exitDate), nullUUID(id.UserID))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Validation("bad_exit_date", "employee not found, or the exit date is before the joining date")
		}
		return record(ctx, tx, "hr.employee", employeeID, audit.ActionUpdate, nil, map[string]any{"exit_date": DateOf(exitDate), "status": "on_notice"},
			"hr.employee.exit_set", map[string]any{"exit_date": DateOf(exitDate)})
	})
}

// DeleteEmployee soft-deletes an employee who has no attendance yet.
func (s *Service) DeleteEmployee(ctx context.Context, employeeID uuid.UUID) error {
	return s.tx(ctx, PermEmployeeDelete, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if _, err := GetEmployeeTx(ctx, tx, employeeID); err != nil {
			return err
		}
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr.attendance_days WHERE employee_id = $1)`, employeeID).Scan(&used); err != nil {
			return err
		}
		if used {
			return apperr.Conflict("employee_in_use", "this employee has attendance records; set an exit date instead of deleting")
		}
		tag, err := tx.Exec(ctx, `UPDATE hr.employees SET deleted_at = now(), updated_by = $2 WHERE id = $1 AND deleted_at IS NULL`, employeeID, nullUUID(id.UserID))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("employee")
		}
		return record(ctx, tx, "hr.employee", employeeID, audit.ActionDelete, nil, nil, "hr.employee.deleted", nil)
	})
}

// MarkExitedTx marks an employee as exited on a date. Payroll calls it when a final settlement is posted.
func MarkExitedTx(ctx context.Context, tx pgx.Tx, employeeID uuid.UUID, exitDate time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE hr.employees SET status = 'exited', exit_date = coalesce(exit_date, $2), updated_at = now(), version = version + 1 WHERE id = $1`,
		employeeID, DateOf(exitDate)); err != nil {
		return err
	}
	return record(ctx, tx, "hr.employee", employeeID, audit.ActionUpdate, nil, map[string]any{"status": "exited", "exit_date": DateOf(exitDate)},
		"hr.employee.exited", map[string]any{"exit_date": DateOf(exitDate)})
}

// ReopenExitTx puts an exited employee back on notice. Payroll calls it when a final settlement is reversed.
func ReopenExitTx(ctx context.Context, tx pgx.Tx, employeeID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE hr.employees SET status = 'on_notice', updated_at = now(), version = version + 1 WHERE id = $1 AND status = 'exited'`, employeeID); err != nil {
		return err
	}
	return record(ctx, tx, "hr.employee", employeeID, audit.ActionUpdate, map[string]any{"status": "exited"}, map[string]any{"status": "on_notice"}, "hr.employee.exit_reversed", nil)
}
