// Package payroll computes pay: components and formulas, salary structures, pay groups, tax slabs,
// loans, and the run pipeline that ends in a balanced GL journal. It reads HR's tables and calls
// HR's functions; HR does not depend on payroll.
package payroll

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Permissions used by this module: codes from the core permission catalogue
// (internal/modules/core/permissions.go), so roles can grant them.
const (
	PermComponentCreate = "payroll.component.create"
	PermStructureCreate = "payroll.structure.create" // structures and pay groups
	PermSalaryCreate    = "payroll.salary.create"    // assign or revise an employee's salary
	PermTaxSlabEdit     = "payroll.tax_slab.edit"
	PermRunView         = "payroll.run.view"
	PermRunCreate       = "payroll.run.create" // open a run or a final settlement
	PermRunEdit         = "payroll.run.edit"   // piece work, one-off inputs, leave encashment
	PermRunCompute      = "payroll.run.compute"
	PermRunApprove      = "payroll.run.approve"
	PermRunPost         = "payroll.run.post"
	PermRunPay          = "payroll.run.pay"
	PermRunCancel       = "payroll.run.cancel" // reverse a posted run
	PermRunExport       = "payroll.run.export" // salary transfer file
	PermPayslipView     = "payroll.payslip.view"
	PermLoanView        = "payroll.loan.view"
	PermLoanCreate      = "payroll.loan.create"
	PermLoanEdit        = "payroll.loan.edit"
	PermComponentView   = "payroll.component.view"
	PermStructureView   = "payroll.structure.view" // structures and pay groups
	PermSalaryView      = "payroll.salary.view"    // salary history and revisions
	PermSalaryApprove   = "payroll.salary.approve" // approve a salary revision proposed by someone else
	// PermRunOverrideSoD lets one person compute and approve, or approve and post, the same run.
	// It is NOT in the standard catalogue: core must add it (and keep it out of "payroll.**" roles).
	PermRunOverrideSoD = "payroll.run.override_sod"
)

// Service exposes payroll use cases. Each method runs in one tenant transaction.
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

// ---------- components ----------

// ComponentInput creates a pay component.
type ComponentInput struct {
	CompanyID   uuid.UUID `json:"company_id"`
	Code        string    `json:"code"`
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`
	Calc        string    `json:"calc"`
	Formula     string    `json:"formula"`
	Taxable     bool      `json:"taxable"` // earning: taxed; deduction: taken before tax
	AccountRole string    `json:"account_role"`
	Sort        int       `json:"sort_order"`
}

// CreateComponent creates a component. The formula's syntax is checked here; its variables are
// checked when the component is put in a structure, because they may name other components.
func (s *Service) CreateComponent(ctx context.Context, in ComponentInput) (uuid.UUID, error) {
	newID := ids.New()
	err := s.tx(ctx, PermComponentCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		in.Code, in.Name = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name)
		if in.Name == "" {
			in.Name = in.Code
		}
		if in.AccountRole == "" {
			if in.Kind != KindEarning {
				return apperr.Validation("account_role_required", "a deduction or employer contribution needs an account role")
			}
			in.AccountRole = acct.RoleSalaryExpense
		}
		c := Component{Code: in.Code, Name: in.Name, Kind: in.Kind, Calc: in.Calc, Formula: in.Formula, Taxable: in.Taxable, AccountRole: in.AccountRole}
		if c.Calc == CalcFormula {
			f, err := ParseFormula(c.Formula)
			if err != nil {
				return apperr.Validation("bad_formula", "component %s: %v", c.Code, err)
			}
			for _, v := range f.Vars() {
				if v == c.Code {
					return apperr.Validation("formula_cycle", "components depend on each other in a cycle: %s → %s", v, v)
				}
			}
			c.Formula, c.Calc = "0", CalcFormula // variables are validated per structure
		}
		if _, err := BuildPlan([]Component{c}); err != nil {
			return err
		}
		if _, err := acct.AccountForRole(ctx, tx, in.CompanyID, in.AccountRole); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO payroll.components (id, tenant_id, company_id, code, name, kind, calc, formula, taxable, account_role, sort_order, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)`,
			newID, id.TenantID, in.CompanyID, in.Code, in.Name, in.Kind, in.Calc, nullStr(in.Formula), in.Taxable, in.AccountRole, in.Sort, nullUUID(id.UserID))
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_code", "component %s already exists", in.Code)
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, "payroll.component", newID, audit.ActionCreate, nil, in, "", nil)
	})
	return newID, err
}

// ---------- structures ----------

// StructureLineInput puts a component in a structure.
type StructureLineInput struct {
	Component       string           `json:"component"` // component code
	DefaultValue    *decimal.Decimal `json:"default_value"`
	FormulaOverride string           `json:"formula_override"`
}

// StructureInput creates a salary structure.
type StructureInput struct {
	CompanyID uuid.UUID            `json:"company_id"`
	Code      string               `json:"code"`
	Name      string               `json:"name"`
	Lines     []StructureLineInput `json:"lines"`
}

// CreateStructure creates a salary structure. The whole structure is compiled before it is saved:
// a bad formula, an unknown variable or a dependency cycle is refused here, not at run time.
func (s *Service) CreateStructure(ctx context.Context, in StructureInput) (uuid.UUID, error) {
	newID := ids.New()
	err := s.tx(ctx, PermStructureCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if strings.TrimSpace(in.Code) == "" || len(in.Lines) == 0 {
			return apperr.Validation("structure_incomplete", "a structure needs a code and at least one component")
		}
		if in.Name == "" {
			in.Name = in.Code
		}
		codes := make([]string, len(in.Lines))
		for i, l := range in.Lines {
			codes[i] = l.Component
		}
		byCode := map[string]Component{}
		rows, err := tx.Query(ctx, `SELECT id, code, name, kind, calc, coalesce(formula, ''), taxable, account_role, sort_order FROM payroll.components WHERE company_id = $1 AND code = ANY($2) AND is_active`, in.CompanyID, codes)
		if err != nil {
			return err
		}
		for rows.Next() {
			var c Component
			if err := rows.Scan(&c.ID, &c.Code, &c.Name, &c.Kind, &c.Calc, &c.Formula, &c.Taxable, &c.AccountRole, &c.Sort); err != nil {
				rows.Close()
				return err
			}
			byCode[c.Code] = c
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		comps := make([]Component, 0, len(in.Lines))
		for i, l := range in.Lines {
			c, ok := byCode[l.Component]
			if !ok {
				return apperr.Validation("unknown_component", "component %s does not exist", l.Component)
			}
			if l.FormulaOverride != "" {
				c.Calc, c.Formula = CalcFormula, l.FormulaOverride
			}
			c.Default = l.DefaultValue
			c.Sort = c.Sort*1000 + i
			comps = append(comps, c)
		}
		if _, err := BuildPlan(comps); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payroll.structures (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, $4, $5)`,
			newID, id.TenantID, in.CompanyID, in.Code, in.Name); err != nil {
			if uniqueViolation(err) {
				return apperr.Conflict("duplicate_code", "structure %s already exists", in.Code)
			}
			return err
		}
		for i, l := range in.Lines {
			if _, err := tx.Exec(ctx, `INSERT INTO payroll.structure_lines (id, tenant_id, structure_id, component_id, default_value, formula_override, sort_order) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				ids.New(), id.TenantID, newID, byCode[l.Component].ID, l.DefaultValue, nullStr(l.FormulaOverride), comps[i].Sort); err != nil {
				if uniqueViolation(err) {
					return apperr.Validation("duplicate_component", "component %s appears twice", l.Component)
				}
				return err
			}
		}
		return record(ctx, tx, "payroll.structure", newID, audit.ActionCreate, nil, in, "", nil)
	})
	return newID, err
}

// loadPlan compiles a stored structure.
func loadPlan(ctx context.Context, tx pgx.Tx, structureID uuid.UUID) (*Plan, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.id, c.code, c.name, c.kind, CASE WHEN l.formula_override IS NOT NULL THEN 'formula' ELSE c.calc END,
		       coalesce(l.formula_override, c.formula, ''), c.taxable, c.account_role, l.sort_order, l.default_value
		FROM payroll.structure_lines l JOIN payroll.components c ON c.id = l.component_id
		WHERE l.structure_id = $1`, structureID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var comps []Component
	for rows.Next() {
		var c Component
		var def decimal.NullDecimal
		if err := rows.Scan(&c.ID, &c.Code, &c.Name, &c.Kind, &c.Calc, &c.Formula, &c.Taxable, &c.AccountRole, &c.Sort, &def); err != nil {
			return nil, err
		}
		if def.Valid {
			d := def.Decimal
			c.Default = &d
		}
		comps = append(comps, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return BuildPlan(comps)
}

// ---------- pay groups ----------

// PayGroupInput creates or changes a pay group: employees paid together on one calendar.
type PayGroupInput struct {
	CompanyID         uuid.UUID       `json:"company_id"`
	Code              string          `json:"code"`
	Name              string          `json:"name"`
	Frequency         string          `json:"frequency"` // monthly, semi_monthly, biweekly, weekly, daily
	Country           string          `json:"country"`
	TaxYearStartMonth int             `json:"tax_year_start_month"`
	NetRounding       decimal.Decimal `json:"net_rounding"`
	Calendar          Calendar        `json:"calendar"` // optional: period boundaries, cut-off and pay day
	// PayWithoutAttendance: no attendance is kept; only days marked absent or unpaid leave (and days
	// outside employment) are unpaid. Off: a day without attendance is absent.
	PayWithoutAttendance bool `json:"pay_without_attendance"`
	// IsActive switches the group on or off on update (left out: unchanged).
	IsActive *bool `json:"is_active,omitempty"`
	Version  int   `json:"version"` // required on update
}

// check validates a pay group and fills in the defaults.
func (in *PayGroupInput) check() error {
	in.Code, in.Name = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name)
	if in.Code == "" {
		return apperr.Validation("code_required", "a pay group needs a code")
	}
	if in.Name == "" {
		in.Name = in.Code
	}
	switch in.Frequency {
	case "monthly", "semi_monthly", "biweekly", "weekly", "daily":
	default:
		return apperr.Validation("bad_frequency", "unknown pay frequency %q", in.Frequency)
	}
	if in.Country == "" {
		in.Country = "PK"
	}
	if in.TaxYearStartMonth == 0 {
		in.TaxYearStartMonth = 7
	}
	if in.TaxYearStartMonth < 1 || in.TaxYearStartMonth > 12 || in.NetRounding.IsNegative() {
		return apperr.Validation("bad_pay_group", "tax year start month must be 1 to 12 and rounding cannot be negative")
	}
	return in.Calendar.Validate()
}

// CreatePayGroup creates a pay group.
func (s *Service) CreatePayGroup(ctx context.Context, in PayGroupInput) (uuid.UUID, error) {
	newID := ids.New()
	err := s.tx(ctx, PermStructureCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if err := in.check(); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO payroll.pay_groups (id, tenant_id, company_id, code, name, frequency, country, tax_year_start_month, net_rounding, calendar, pay_without_attendance) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			newID, id.TenantID, in.CompanyID, in.Code, in.Name, in.Frequency, in.Country, in.TaxYearStartMonth, in.NetRounding, in.Calendar, in.PayWithoutAttendance)
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_code", "pay group %s already exists", in.Code)
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, "payroll.pay_group", newID, audit.ActionCreate, nil, in, "", nil)
	})
	return newID, err
}

// ---------- tax slabs ----------

// SetTaxSlabs replaces the income tax slabs of a country and tax year. The tax year is named by
// the calendar year in which it ends (July 2026 – June 2027 is tax year 2027).
func (s *Service) SetTaxSlabs(ctx context.Context, companyID uuid.UUID, country string, taxYear int, slabs []SlabRow) error {
	return s.tx(ctx, PermTaxSlabEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if len(country) != 2 || taxYear < 2000 {
			return apperr.Validation("bad_tax_year", "a two-letter country and a tax year are required")
		}
		if _, err := tx.Exec(ctx, `DELETE FROM payroll.tax_slabs WHERE company_id = $1 AND country = $2 AND tax_year = $3`, companyID, country, taxYear); err != nil {
			return err
		}
		for _, r := range slabs {
			if r.From.IsNegative() || r.Rate.IsNegative() || r.Fixed.IsNegative() || (r.To != nil && !r.To.GreaterThan(r.From)) {
				return apperr.Validation("bad_slab", "slab from %s is not valid", r.From)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO payroll.tax_slabs (id, tenant_id, company_id, country, tax_year, from_amount, to_amount, fixed, rate) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				ids.New(), id.TenantID, companyID, country, taxYear, r.From, r.To, r.Fixed, r.Rate); err != nil {
				if uniqueViolation(err) {
					return apperr.Validation("bad_slab", "two slabs start at %s", r.From)
				}
				return err
			}
		}
		return record(ctx, tx, "payroll.tax_slab", uuid.Nil, audit.ActionUpdate, nil,
			map[string]any{"company_id": companyID, "country": country, "tax_year": taxYear, "slabs": slabs}, "", nil)
	})
}

// TaxSlabs returns the income tax slabs of a country and tax year, lowest first.
func (s *Service) TaxSlabs(ctx context.Context, companyID uuid.UUID, country string, taxYear int) ([]SlabRow, error) {
	out := []SlabRow{}
	err := s.listTx(ctx, companyID, PermStructureView, func(ctx context.Context, tx pgx.Tx) error {
		return eachRow(ctx, tx, `SELECT from_amount, to_amount, fixed, rate FROM payroll.tax_slabs WHERE company_id = $1 AND country = $2 AND tax_year = $3 ORDER BY from_amount`,
			func(rows pgx.Rows) error {
				var r SlabRow
				var to decimal.NullDecimal
				if err := rows.Scan(&r.From, &to, &r.Fixed, &r.Rate); err != nil {
					return err
				}
				if to.Valid {
					r.To = &to.Decimal
				}
				out = append(out, r)
				return nil
			}, companyID, country, taxYear)
	})
	return out, err
}

// ---------- piece work and one-off inputs ----------

// PieceWorkInput records pieces made by a piece-rate worker.
type PieceWorkInput struct {
	CompanyID        uuid.UUID       `json:"company_id"`
	EmployeeID       uuid.UUID       `json:"employee_id"`
	Date             time.Time       `json:"work_date"`
	ItemID           uuid.UUID       `json:"item_id"`
	Qty              decimal.Decimal `json:"qty"`
	Rate             decimal.Decimal `json:"rate"`
	TransformationID uuid.UUID       `json:"transformation_id"`
	Note             string          `json:"note"`
}

// AddPieceWork records piece work.
func (s *Service) AddPieceWork(ctx context.Context, in PieceWorkInput) (uuid.UUID, error) {
	var newID uuid.UUID
	err := s.tx(ctx, PermRunEdit, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		var err error
		newID, err = AddPieceWorkTx(ctx, tx, in)
		return err
	})
	return newID, err
}

// AddPieceWorkTx records piece work inside the caller's transaction (manufacturing calls it when a
// transformation is posted). The amount is qty × rate rounded to 2 decimals.
func AddPieceWorkTx(ctx context.Context, tx pgx.Tx, in PieceWorkInput) (uuid.UUID, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return uuid.Nil, tenancy.ErrNoIdentity
	}
	if !in.Qty.IsPositive() || in.Rate.IsNegative() {
		return uuid.Nil, apperr.Validation("bad_piece_work", "quantity must be more than zero and the rate cannot be negative")
	}
	if err := checkOpen(ctx, tx, in.CompanyID, in.EmployeeID, in.Date); err != nil {
		return uuid.Nil, err
	}
	newID := ids.New()
	_, err := tx.Exec(ctx, `
		INSERT INTO payroll.piece_work (id, tenant_id, company_id, employee_id, work_date, item_id, qty, rate, amount, transformation_id, note, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		newID, id.TenantID, in.CompanyID, in.EmployeeID, hr.DateOf(in.Date), nullUUID(in.ItemID), in.Qty, in.Rate, in.Qty.Mul(in.Rate).Round(2),
		nullUUID(in.TransformationID), nullStr(in.Note), nullUUID(id.UserID))
	if uniqueViolation(err) {
		return uuid.Nil, apperr.Conflict("piece_work_recorded", "this production output is already recorded as piece work for the employee")
	}
	if err != nil {
		return uuid.Nil, err
	}
	return newID, record(ctx, tx, "payroll.piece_work", newID, audit.ActionCreate, nil, in, "", nil)
}

// employeeOf checks that the employee exists in the company (and the company is the caller's).
func employeeOf(ctx context.Context, tx pgx.Tx, companyID, employeeID uuid.UUID) error {
	if err := hr.CheckCompany(ctx, companyID, "employee"); err != nil {
		return err
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hr.employees WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`, employeeID, companyID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return apperr.NotFound("employee")
	}
	return nil
}

// checkOpen checks the employee belongs to the company and refuses data for a date that an
// approved or later run already covers for the employee.
func checkOpen(ctx context.Context, tx pgx.Tx, companyID, employeeID uuid.UUID, date time.Time) error {
	if err := employeeOf(ctx, tx, companyID, employeeID); err != nil {
		return err
	}
	var closed bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM payroll.payslips p JOIN payroll.runs r ON r.id = p.run_id
		               WHERE p.employee_id = $1 AND r.status IN ('approved','posted','paid') AND $2 BETWEEN p.period_start AND p.period_end)`,
		employeeID, hr.DateOf(date)).Scan(&closed)
	if err != nil {
		return err
	}
	if closed {
		return apperr.Conflict("period_paid", "payroll for %s is already approved for this employee", date.Format("2006-01-02"))
	}
	return nil
}

// InputEntry is a one-off amount for an input component (BONUS, ARREARS, COMMISSION, a contract
// lump sum) or a value for a variable (SALES_AMOUNT, COMMISSION_AMOUNT, LEAVE_ENCASH_DAYS).
// It is paid in the employee's next run whose period ends on or after Date.
type InputEntry struct {
	CompanyID  uuid.UUID       `json:"company_id"`
	EmployeeID uuid.UUID       `json:"employee_id"`
	Code       string          `json:"code"`
	Amount     decimal.Decimal `json:"amount"`
	Date       time.Time       `json:"effective_date"`
	Note       string          `json:"note"`
}

// AddInput records a one-off amount.
func (s *Service) AddInput(ctx context.Context, in InputEntry) error {
	return s.tx(ctx, PermRunEdit, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		return AddInputTx(ctx, tx, in)
	})
}

// AddInputTx records a one-off amount inside the caller's transaction.
func AddInputTx(ctx context.Context, tx pgx.Tx, in InputEntry) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	if in.Code == "" || in.Code != strings.ToUpper(in.Code) || in.Amount.IsZero() || in.Date.IsZero() {
		return apperr.Validation("bad_input", "an input needs an upper-case code, an amount and a date")
	}
	if err := checkOpen(ctx, tx, in.CompanyID, in.EmployeeID, in.Date); err != nil {
		return err
	}
	newID := ids.New()
	if _, err := tx.Exec(ctx, `INSERT INTO payroll.inputs (id, tenant_id, company_id, employee_id, code, amount, effective_date, note, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		newID, id.TenantID, in.CompanyID, in.EmployeeID, in.Code, in.Amount, hr.DateOf(in.Date), nullStr(in.Note), nullUUID(id.UserID)); err != nil {
		return err
	}
	return record(ctx, tx, "payroll.input", newID, audit.ActionCreate, nil, in, "", nil)
}

// EncashLeave takes days out of a leave balance and queues them as LEAVE_ENCASH_DAYS for the run
// covering payDate. The structure prices them, for example LEAVE_ENCASH = LEAVE_ENCASH_DAYS * BASIC / 30.
func (s *Service) EncashLeave(ctx context.Context, companyID, employeeID, leaveTypeID uuid.UUID, year int, days decimal.Decimal, payDate time.Time) error {
	return s.tx(ctx, PermRunEdit, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		if err := hr.EncashTx(ctx, tx, employeeID, leaveTypeID, year, days); err != nil {
			return err
		}
		return AddInputTx(ctx, tx, InputEntry{CompanyID: companyID, EmployeeID: employeeID, Code: "LEAVE_ENCASH_DAYS", Amount: days, Date: payDate, Note: "Leave encashment"})
	})
}
