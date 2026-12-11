package templates

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
)

// maskAccount keeps the last four characters of a bank account number.
func maskAccount(s string) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= 4 {
		return s
	}
	return "****" + string(r[len(r)-4:])
}

// bankLine prints an employee's bank details (bank jsonb: bank_name, account_no, iban) with the
// account number masked.
func bankLine(raw []byte) string {
	var b struct {
		BankName  string `json:"bank_name"`
		AccountNo string `json:"account_no"`
		IBAN      string `json:"iban"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &b) != nil {
		return ""
	}
	return strings.TrimSpace(b.BankName + " " + maskAccount(firstNonEmpty(b.AccountNo, b.IBAN)))
}

// loadPayslip reads one employee's payslip: earnings and deductions (employer contributions are
// not printed), attendance of the period and the tax year to date. A payslip the run could not
// compute is refused.
func loadPayslip(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	p := Payslip{DocType: DocPayslip, Title: "Payslip"}
	var (
		companyID, branchID    uuid.UUID
		runNo, status, errText string
		paidAt                 *time.Time
		bank                   []byte
		join                   time.Time
	)
	a := &p.Attendance
	err := tx.QueryRow(ctx, `
		SELECT p.company_id, coalesce(e.branch_id, '00000000-0000-0000-0000-000000000000'::uuid), r.doc_no, r.status, r.paid_at,
		       p.period_start, p.period_end, p.gross, p.deductions, p.net, coalesce(p.error, ''),
		       e.employee_no, pa.name, coalesce(dp.name, ''), coalesce(dg.name, ''), e.bank, e.join_date,
		       att.present, att.absent, att.leave, att.ot_hours, ytd.gross, ytd.deductions, ytd.net
		FROM payroll.payslips p
		JOIN payroll.runs r ON r.id = p.run_id
		JOIN payroll.pay_groups g ON g.id = r.pay_group_id
		JOIN hr.employees e ON e.id = p.employee_id
		JOIN core.parties pa ON pa.id = p.party_id
		LEFT JOIN hr.departments dp ON dp.id = coalesce(p.department_id, e.department_id)
		LEFT JOIN hr.designations dg ON dg.id = e.designation_id
		CROSS JOIN LATERAL (
			SELECT (count(*) FILTER (WHERE ad.status = 'present') + 0.5 * count(*) FILTER (WHERE ad.status = 'half_day'))::numeric AS present,
			       count(*) FILTER (WHERE ad.status = 'absent')::numeric AS absent,
			       count(*) FILTER (WHERE ad.status IN ('leave', 'unpaid_leave'))::numeric AS leave,
			       round(coalesce(sum(ad.ot_minutes), 0) / 60.0, 2) AS ot_hours
			FROM hr.attendance_days ad
			WHERE ad.employee_id = p.employee_id AND ad.work_date BETWEEN p.period_start AND p.period_end) att
		CROSS JOIN LATERAL (
			SELECT coalesce(sum(x.gross), 0) AS gross, coalesce(sum(x.deductions), 0) AS deductions, coalesce(sum(x.net), 0) AS net
			FROM payroll.payslips x JOIN payroll.runs xr ON xr.id = x.run_id
			WHERE x.employee_id = p.employee_id AND x.period_end <= p.period_end
			  AND x.period_start >= make_date(extract(year FROM p.period_end)::int
			                                  - CASE WHEN extract(month FROM p.period_end)::int < g.tax_year_start_month THEN 1 ELSE 0 END,
			                                  g.tax_year_start_month, 1)
			  AND (x.id = p.id OR xr.status IN ('approved', 'posted', 'paid'))) ytd
		WHERE p.id = $1 AND `+inScope("p"), id, printScope(ctx)).
		Scan(&companyID, &branchID, &runNo, &status, &paidAt, &p.Period.From, &p.Period.To, &p.Gross, &p.TotalDeductions, &p.Net, &errText,
			&p.Employee.No, &p.Employee.Name, &p.Employee.Department, &p.Employee.Designation, &bank, &join,
			&a.Present, &a.Absent, &a.Leave, &a.OTHours, &p.YTD.Gross, &p.YTD.Deductions, &p.YTD.Net)
	if err != nil {
		return p, found(err, "The payslip")
	}
	if errText != "" {
		return p, apperr.Validation("payslip_error", "This payslip could not be computed: %s", errText)
	}
	p.DocNo = runNo + "/" + p.Employee.No
	p.Employee.Bank = bankLine(bank)
	p.Employee.JoinDate = join.Format("2006-01-02")
	p.PaidOn = dateOf(paidAt)
	if f, t := p.Period.From, p.Period.To; f.Day() == 1 && t.Equal(f.AddDate(0, 1, -1)) {
		p.Period.Name = f.Format("January 2006")
	}
	if status == "reversed" {
		status = "cancelled"
	}
	if p.Header, err = docHeader(ctx, tx, companyID, branchID, status); err != nil {
		return p, err
	}
	p.NetWords = AmountInWords(p.Net, p.Company.Currency)

	rows, err := tx.Query(ctx, `
		SELECT name, kind, amount FROM payroll.payslip_lines
		WHERE payslip_id = $1 AND kind IN ('earning', 'deduction') AND amount <> 0
		ORDER BY sort_order, code`, id)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var it PayItem
		var kind string
		if err := rows.Scan(&it.Name, &kind, &it.Amount); err != nil {
			return p, err
		}
		if kind == "earning" {
			p.Earnings = append(p.Earnings, it)
		} else {
			p.Deductions = append(p.Deductions, it)
		}
	}
	return p, rows.Err()
}
