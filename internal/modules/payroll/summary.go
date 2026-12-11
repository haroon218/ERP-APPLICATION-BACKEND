package payroll

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/tenancy"
)

// Totals are the money totals of a group of payslips.
type Totals struct {
	Gross                 decimal.Decimal `json:"gross"`
	Deductions            decimal.Decimal `json:"deductions"`
	EmployerContributions decimal.Decimal `json:"employer_contributions"`
	Net                   decimal.Decimal `json:"net"`
}

// ComponentTotal is the total of one pay component. Employees counts the payslips with a non-zero
// amount for it.
type ComponentTotal struct {
	Code        string          `json:"code"`
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	AccountRole string          `json:"account_role"`
	Employees   int             `json:"employees"`
	Amount      decimal.Decimal `json:"amount"`
	sort        int
}

// DepartmentTotals are the totals of one department; DepartmentID is empty for employees without
// a department.
type DepartmentTotals struct {
	DepartmentID *uuid.UUID `json:"department_id"`
	Code         string     `json:"code"`
	Name         string     `json:"name"`
	Headcount    int        `json:"headcount"`
	Errors       int        `json:"error_count"`
	Totals
	Components []ComponentTotal `json:"components"`
}

// RunSummary is what a reviewer reads before approving a run: totals by department and by
// component, with headcount. It is computed by the database from the stored payslips.
type RunSummary struct {
	Run         Run                `json:"run"`
	Headcount   int                `json:"headcount"`
	ErrorCount  int                `json:"error_count"`
	Totals      Totals             `json:"totals"`
	Departments []DepartmentTotals `json:"departments"`
	Components  []ComponentTotal   `json:"components"`
}

// RunSummary summarises a run (payroll.run.view). Department rows with one employee show that
// employee's pay, as a payslip would.
func (s *Service) RunSummary(ctx context.Context, runID uuid.UUID) (RunSummary, error) {
	var out RunSummary
	err := s.tx(ctx, PermRunView, func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		r, err := readRun(ctx, tx, runID, "")
		if err != nil {
			return err
		}
		out = RunSummary{Run: r, Headcount: r.EmployeeCount, ErrorCount: r.ErrorCount,
			Totals:      Totals{Gross: r.Gross, Deductions: r.Deductions, EmployerContributions: r.EmployerContributions, Net: r.Net},
			Departments: []DepartmentTotals{}, Components: []ComponentTotal{}}

		rows, err := tx.Query(ctx, `
			SELECT p.department_id, coalesce(d.code, ''), coalesce(d.name, ''), count(*)::int, (count(*) FILTER (WHERE p.error IS NOT NULL))::int,
			       sum(p.gross), sum(p.deductions), sum(p.employer_contributions), sum(p.net)
			FROM payroll.payslips p LEFT JOIN hr.departments d ON d.id = p.department_id
			WHERE p.run_id = $1
			GROUP BY p.department_id, d.code, d.name
			ORDER BY p.department_id IS NULL, d.name, p.department_id`, runID)
		if err != nil {
			return err
		}
		index := map[uuid.UUID]int{}
		for rows.Next() {
			var x DepartmentTotals
			if err := rows.Scan(&x.DepartmentID, &x.Code, &x.Name, &x.Headcount, &x.Errors, &x.Gross, &x.Deductions, &x.EmployerContributions, &x.Net); err != nil {
				rows.Close()
				return err
			}
			x.Components = []ComponentTotal{}
			key := uuid.Nil
			if x.DepartmentID != nil {
				key = *x.DepartmentID
			}
			index[key] = len(out.Departments)
			out.Departments = append(out.Departments, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// One pass gives both the company-wide component totals and the per-department ones.
		rows, err = tx.Query(ctx, `
			SELECT GROUPING(p.department_id)::int, p.department_id, l.code, min(l.name), l.kind, min(l.account_role), min(l.sort_order),
			       (count(DISTINCT l.payslip_id) FILTER (WHERE l.amount <> 0))::int, sum(l.amount)
			FROM payroll.payslip_lines l JOIN payroll.payslips p ON p.id = l.payslip_id
			WHERE p.run_id = $1
			GROUP BY GROUPING SETS ((l.code, l.kind), (p.department_id, l.code, l.kind))
			ORDER BY 1 DESC, 7, l.code`, runID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var all int
			var dept *uuid.UUID
			var c ComponentTotal
			if err := rows.Scan(&all, &dept, &c.Code, &c.Name, &c.Kind, &c.AccountRole, &c.sort, &c.Employees, &c.Amount); err != nil {
				return err
			}
			if all == 1 {
				out.Components = append(out.Components, c)
				continue
			}
			key := uuid.Nil
			if dept != nil {
				key = *dept
			}
			if i, ok := index[key]; ok {
				out.Departments[i].Components = append(out.Departments[i].Components, c)
			}
		}
		return rows.Err()
	})
	return out, err
}
