package payroll

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Correcting pay components and pay groups. Payslips keep the figures they were worked out with; a
// change counts from the next time a run is computed.

// Edit permissions (codes from the core catalogue).
const (
	PermComponentEdit = "payroll.component.edit"
	PermStructureEdit = "payroll.structure.edit" // pay groups
)

// ComponentUpdate changes a component. Its code, kind and calculation are fixed: formulas and past
// payslips refer to them.
type ComponentUpdate struct {
	CompanyID   uuid.UUID `json:"-"`
	Name        string    `json:"name"`
	Formula     string    `json:"formula"` // for a component worked out by a formula
	Taxable     bool      `json:"taxable"`
	AccountRole string    `json:"account_role"`
	Sort        int       `json:"sort_order"`
	// IsActive false keeps the component out of new structures; the ones that have it go on.
	IsActive bool `json:"is_active"`
	Version  int  `json:"version"`
}

func lockComponent(ctx context.Context, tx pgx.Tx, companyID, componentID uuid.UUID) (ComponentInfo, error) {
	var c ComponentInfo
	err := tx.QueryRow(ctx, `
		SELECT id, code, name, kind, calc, coalesce(formula, ''), taxable, account_role, sort_order, is_active, version
		FROM payroll.components WHERE id = $1 AND company_id = $2 FOR UPDATE`, componentID, companyID).
		Scan(&c.ID, &c.Code, &c.Name, &c.Kind, &c.Calc, &c.Formula, &c.Taxable, &c.AccountRole, &c.Sort, &c.IsActive, &c.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, apperr.NotFound("component")
	}
	return c, err
}

// UpdateComponent changes a component. Every salary structure that has it is compiled again: a formula
// that breaks one of them is refused.
func (s *Service) UpdateComponent(ctx context.Context, componentID uuid.UUID, in ComponentUpdate) (ComponentInfo, error) {
	var out ComponentInfo
	err := s.tx(ctx, PermComponentEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		before, err := lockComponent(ctx, tx, in.CompanyID, componentID)
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return apperr.Conflict("version_conflict", "the component was changed by someone else; reload and try again")
		}
		if in.Name = strings.TrimSpace(in.Name); in.Name == "" {
			in.Name = before.Code
		}
		if in.AccountRole == "" {
			in.AccountRole = before.AccountRole
		}
		if before.Calc != CalcFormula {
			in.Formula = before.Formula
		} else if _, err := ParseFormula(in.Formula); err != nil {
			return apperr.Validation("bad_formula", "component %s: %v", before.Code, err)
		}
		if _, err := acct.AccountForRole(ctx, tx, in.CompanyID, in.AccountRole); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE payroll.components SET name = $2, formula = $3, taxable = $4, account_role = $5, sort_order = $6, is_active = $7,
				updated_at = now(), updated_by = $8, version = version + 1 WHERE id = $1`,
			componentID, in.Name, nullStr(in.Formula), in.Taxable, in.AccountRole, in.Sort, in.IsActive, nullUUID(id.UserID)); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT s.id, s.name FROM payroll.structures s JOIN payroll.structure_lines l ON l.structure_id = s.id
			WHERE l.component_id = $1 AND s.company_id = $2 ORDER BY s.name, s.id`, componentID, in.CompanyID)
		if err != nil {
			return err
		}
		type structure struct {
			id   uuid.UUID
			name string
		}
		used, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (structure, error) {
			var x structure
			err := row.Scan(&x.id, &x.name)
			return x, err
		})
		if err != nil {
			return err
		}
		for _, x := range used {
			if _, err := loadPlan(ctx, tx, x.id); err != nil {
				var e *apperr.Error
				if errors.As(err, &e) {
					return apperr.Validation("breaks_structure", "structure %s no longer works with this change: %s", x.name, e.Detail)
				}
				return err
			}
		}
		if out, err = lockComponent(ctx, tx, in.CompanyID, componentID); err != nil {
			return err
		}
		return record(ctx, tx, "payroll.component", componentID, audit.ActionUpdate, before, out, "", nil)
	})
	return out, err
}

func lockPayGroup(ctx context.Context, tx pgx.Tx, companyID, groupID uuid.UUID) (PayGroup, error) {
	var g PayGroup
	err := tx.QueryRow(ctx, `
		SELECT id, code, name, frequency, country, tax_year_start_month, net_rounding, calendar, pay_without_attendance, is_active, version
		FROM payroll.pay_groups WHERE id = $1 AND company_id = $2 FOR UPDATE`, groupID, companyID).
		Scan(&g.ID, &g.Code, &g.Name, &g.Frequency, &g.Country, &g.TaxYearStartMonth, &g.NetRounding, &g.Calendar, &g.PayWithoutAttendance, &g.IsActive, &g.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, apperr.NotFound("pay group")
	}
	return g, err
}

// UpdatePayGroup changes a pay group. How often it is paid is fixed once it has payroll runs (the periods
// already paid would no longer fit), and it can only be switched off when nobody is in it.
func (s *Service) UpdatePayGroup(ctx context.Context, groupID uuid.UUID, in PayGroupInput) (PayGroup, error) {
	var out PayGroup
	err := s.tx(ctx, PermStructureEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if err := in.check(); err != nil {
			return err
		}
		before, err := lockPayGroup(ctx, tx, in.CompanyID, groupID)
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return apperr.Conflict("version_conflict", "the pay group was changed by someone else; reload and try again")
		}
		active := before.IsActive
		if in.IsActive != nil {
			active = *in.IsActive
		}
		var runs, staff int
		if err := tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM payroll.runs WHERE pay_group_id = $1 AND status <> 'reversed'),
			       (SELECT count(*) FROM hr.employees WHERE pay_group_id = $1 AND deleted_at IS NULL AND status <> 'exited')`, groupID).Scan(&runs, &staff); err != nil {
			return err
		}
		if in.Frequency != before.Frequency && runs > 0 {
			return apperr.Conflict("pay_group_in_use", "pay group %s has payroll runs (%d); how often it is paid can no longer change", before.Name, runs)
		}
		if before.IsActive && !active && staff > 0 {
			return apperr.Conflict("pay_group_in_use", "pay group %s still has employees (%d); move them first", before.Name, staff)
		}
		_, err = tx.Exec(ctx, `
			UPDATE payroll.pay_groups SET code = $2, name = $3, frequency = $4, country = $5, tax_year_start_month = $6, net_rounding = $7, calendar = $8,
				pay_without_attendance = $9, is_active = $10, updated_at = now(), version = version + 1 WHERE id = $1`,
			groupID, in.Code, in.Name, in.Frequency, in.Country, in.TaxYearStartMonth, in.NetRounding, in.Calendar, in.PayWithoutAttendance, active)
		if uniqueViolation(err) {
			return apperr.Conflict("duplicate_code", "pay group %s already exists", in.Code)
		}
		if err != nil {
			return err
		}
		if out, err = lockPayGroup(ctx, tx, in.CompanyID, groupID); err != nil {
			return err
		}
		return record(ctx, tx, "payroll.pay_group", groupID, audit.ActionUpdate, before, out, "", nil)
	})
	return out, err
}
