package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// payroll.payslip (doc 13 §3.9): one employee's payslip of one run, line by line, with each
// component's year-to-date amount. Year to date covers the employee's payslips of posted or paid
// runs whose period ends in the pay group's tax year up to this payslip, and this payslip itself.
// It needs reports.hr.view and payroll.salary.view; employees outside the caller's branches are
// not found.

func init() {
	register(listReport{ID: "payroll.payslip", Title: "Payslip", Permission: PermHR,
		Header: []string{"Code", "Component", "Kind", "Amount", "Year to date"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PayslipLineRow], error) {
			f, err := hrFilterFrom(p)
			if err != nil {
				return Page[PayslipLineRow]{}, err
			}
			return s.Payslip(ctx, f, pg)
		},
		func(x PayslipLineRow) []string {
			return []string{x.Code, x.Name, x.Kind, ds(x.Amount), ds(x.YTD)}
		})
}

// PayslipLineRow is one line of the payslip.
type PayslipLineRow struct {
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Kind      string      `json:"kind"` // earning, deduction, employer_contribution
	SortOrder int         `json:"sort_order"`
	Amount    dec.Decimal `json:"amount"`
	YTD       dec.Decimal `json:"ytd"`
}

// PayslipTotals is the payslip's header: the employee, the run and the totals, this period and
// year to date.
type PayslipTotals struct {
	PayslipID             uuid.UUID   `json:"payslip_id"`
	RunID                 uuid.UUID   `json:"run_id"`
	RunNo                 string      `json:"run_no"`
	RunStatus             string      `json:"run_status"`
	PeriodStart           string      `json:"period_start"`
	PeriodEnd             string      `json:"period_end"`
	TaxYearStart          string      `json:"tax_year_start"`
	EmployeeID            uuid.UUID   `json:"employee_id"`
	EmployeeNo            string      `json:"employee_no"`
	Name                  string      `json:"name"`
	Department            *string     `json:"department"`
	Gross                 dec.Decimal `json:"gross"`
	Deductions            dec.Decimal `json:"deductions"`
	EmployerContributions dec.Decimal `json:"employer_contributions"`
	Net                   dec.Decimal `json:"net"`
	TaxableGross          dec.Decimal `json:"taxable_gross"`
	Tax                   dec.Decimal `json:"tax"`
	YTDGross              dec.Decimal `json:"ytd_gross"`
	YTDDeductions         dec.Decimal `json:"ytd_deductions"`
	YTDNet                dec.Decimal `json:"ytd_net"`
	YTDTaxableGross       dec.Decimal `json:"ytd_taxable_gross"`
	YTDTax                dec.Decimal `json:"ytd_tax"`
	YTDPayslips           int64       `json:"ytd_payslips"`
	Error                 *string     `json:"error,omitempty"`
}

// payslipCTE finds the payslip ($1 company, $2 run, $3 employee, $4 branches in scope) and the
// payslips that make its year to date.
const payslipCTE = `
	WITH s AS (
		SELECT ps.id, ps.employee_id, ps.period_end,
		       make_date(extract(year FROM ps.period_end)::int - CASE WHEN extract(month FROM ps.period_end)::int < g.tax_year_start_month THEN 1 ELSE 0 END,
		                 g.tax_year_start_month, 1) AS ty
		FROM payroll.payslips ps
		JOIN payroll.runs r ON r.id = ps.run_id
		JOIN payroll.pay_groups g ON g.id = r.pay_group_id
		JOIN hr.employees e ON e.id = ps.employee_id
		WHERE ps.company_id = $1 AND ps.run_id = $2 AND ps.employee_id = $3 AND r.status NOT IN ('draft', 'reversed')
		  AND e.deleted_at IS NULL AND ($4::uuid[] IS NULL OR e.branch_id = ANY($4))),
	y AS (
		SELECT y.id, y.gross, y.deductions, y.net, y.taxable_gross, y.tax
		FROM s
		JOIN payroll.payslips y ON y.employee_id = s.employee_id AND y.period_end >= s.ty AND y.period_end <= s.period_end
		JOIN payroll.runs yr ON yr.id = y.run_id
		WHERE y.id = s.id OR yr.status IN ('posted', 'paid'))`

const payslipLinesSQL = payslipCTE + `
	SELECT pl.code, pl.name, pl.kind, pl.sort_order, pl.amount,
	       (SELECT coalesce(sum(l2.amount), 0) FROM payroll.payslip_lines l2 JOIN y ON y.id = l2.payslip_id
	        WHERE l2.code = pl.code AND l2.kind = pl.kind)
	FROM s JOIN payroll.payslip_lines pl ON pl.payslip_id = s.id
	WHERE NOT $5 OR (pl.sort_order, pl.code) > ($6, $7)
	ORDER BY pl.sort_order, pl.code
	LIMIT $8`

type payslipLineCursor struct {
	S int    `json:"s"`
	C string `json:"c"`
}

// Payslip shows one employee's payslip of one run (run_id and employee_id are required).
func (s *Service) Payslip(ctx context.Context, f HRFilter, pg PageReq) (Page[PayslipLineRow], error) {
	if err := needSalary(ctx); err != nil {
		return Page[PayslipLineRow]{}, err
	}
	if f.RunID == uuid.Nil || f.EmployeeID == uuid.Nil {
		return Page[PayslipLineRow]{}, apperr.Validation("invalid_query", "Parameters run_id and employee_id are required.")
	}
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[PayslipLineRow]{}, err
	}
	base := []any{co, f.RunID, f.EmployeeID, scopeBranches(ctx)}
	var cur payslipLineCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PayslipLineRow]{}, err
	}
	return listQuery(ctx, s, pg, payslipLinesSQL, append(append([]any{}, base...), after, cur.S, cur.C),
		func(r pgx.CollectableRow) (PayslipLineRow, error) {
			var x PayslipLineRow
			err := r.Scan(&x.Code, &x.Name, &x.Kind, &x.SortOrder, &x.Amount, &x.YTD)
			return x, err
		},
		func(x PayslipLineRow) any { return payslipLineCursor{S: x.SortOrder, C: x.Code} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t PayslipTotals
			var start, end, ty time.Time
			err := tx.QueryRow(ctx, payslipCTE+`
				SELECT ps.id, r.id, r.doc_no, r.status, ps.period_start, ps.period_end, s.ty, e.id, e.employee_no, p.name, dp.name,
				       ps.gross, ps.deductions, ps.employer_contributions, ps.net, ps.taxable_gross, ps.tax, ps.error,
				       t.gross, t.deductions, t.net, t.taxable_gross, t.tax, t.n
				FROM s
				JOIN payroll.payslips ps ON ps.id = s.id
				JOIN payroll.runs r ON r.id = ps.run_id
				JOIN hr.employees e ON e.id = ps.employee_id
				JOIN core.parties p ON p.id = e.party_id
				LEFT JOIN hr.departments dp ON dp.id = ps.department_id
				CROSS JOIN (SELECT coalesce(sum(gross), 0) AS gross, coalesce(sum(deductions), 0) AS deductions, coalesce(sum(net), 0) AS net,
				                   coalesce(sum(taxable_gross), 0) AS taxable_gross, coalesce(sum(tax), 0) AS tax, count(*) AS n FROM y) t`, base...).
				Scan(&t.PayslipID, &t.RunID, &t.RunNo, &t.RunStatus, &start, &end, &ty, &t.EmployeeID, &t.EmployeeNo, &t.Name, &t.Department,
					&t.Gross, &t.Deductions, &t.EmployerContributions, &t.Net, &t.TaxableGross, &t.Tax, &t.Error,
					&t.YTDGross, &t.YTDDeductions, &t.YTDNet, &t.YTDTaxableGross, &t.YTDTax, &t.YTDPayslips)
			if err == pgx.ErrNoRows {
				return nil, apperr.NotFound("payslip")
			}
			t.PeriodStart, t.PeriodEnd, t.TaxYearStart = ymd(start), ymd(end), ymd(ty)
			return t, err
		})
}
