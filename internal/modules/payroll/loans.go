package payroll

import (
	"context"
	"errors"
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

// LoanInput gives an employee a loan or a salary advance.
type LoanInput struct {
	CompanyID         uuid.UUID       `json:"company_id"`
	EmployeeID        uuid.UUID       `json:"employee_id"`
	Kind              string          `json:"kind"` // loan or advance
	Principal         decimal.Decimal `json:"principal"`
	Date              time.Time       `json:"disbursed_on"`
	Method            string          `json:"method"` // cash or bank
	InstallmentAmount decimal.Decimal `json:"installment_amount"`
	StartPeriod       time.Time       `json:"start_period"` // first month of deduction
}

// Loan is a stored loan.
type Loan struct {
	ID           uuid.UUID       `json:"id"`
	DocNo        string          `json:"doc_no"`
	EmployeeID   uuid.UUID       `json:"employee_id"`
	Kind         string          `json:"kind"`
	Principal    decimal.Decimal `json:"principal"`
	Outstanding  decimal.Decimal `json:"outstanding"`
	Status       string          `json:"status"`
	Installments int             `json:"installments"`
}

// DisburseLoan pays out a loan (Dr staff advances for the employee, Cr cash or bank) and builds the
// monthly installment schedule. An advance is a loan with one installment.
func (s *Service) DisburseLoan(ctx context.Context, in LoanInput) (Loan, error) {
	var out Loan
	err := s.tx(ctx, PermLoanCreate, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		if in.Kind == "" {
			in.Kind = "loan"
		}
		if in.Kind != "loan" && in.Kind != "advance" {
			return apperr.Validation("bad_loan_kind", "kind must be loan or advance")
		}
		in.Principal = in.Principal.Round(2)
		if in.Kind == "advance" && in.InstallmentAmount.IsZero() {
			in.InstallmentAmount = in.Principal
		}
		in.InstallmentAmount = in.InstallmentAmount.Round(2)
		if !in.Principal.IsPositive() || !in.InstallmentAmount.IsPositive() || in.InstallmentAmount.GreaterThan(in.Principal) {
			return apperr.Validation("bad_loan_amount", "the principal and the installment must be more than zero, and the installment not more than the principal")
		}
		if in.Date.IsZero() {
			return apperr.Validation("date_required", "the disbursement date is required")
		}
		if in.StartPeriod.IsZero() {
			in.StartPeriod = in.Date
		}
		start := hr.Date(in.StartPeriod.Year(), in.StartPeriod.Month(), 1)
		emp, err := hr.GetEmployeeTx(ctx, tx, in.EmployeeID)
		if err != nil {
			return err
		}
		if emp.CompanyID != in.CompanyID {
			return apperr.NotFound("employee")
		}
		if emp.Status == "exited" {
			return apperr.Validation("employee_exited", "this employee has left")
		}
		role, err := acct.MethodRole(in.Method)
		if err != nil {
			return err
		}
		paidFrom, err := acct.AccountForRole(ctx, tx, in.CompanyID, role)
		if err != nil {
			return err
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "payroll.loan", "LN")
		if err != nil {
			return err
		}
		out = Loan{ID: ids.New(), DocNo: docNo, EmployeeID: in.EmployeeID, Kind: in.Kind, Principal: in.Principal, Outstanding: in.Principal, Status: "active"}
		journalID, err := acct.Post(ctx, tx, acct.Journal{
			CompanyID: in.CompanyID, Date: hr.DateOf(in.Date), SourceType: "payroll.loan", SourceID: out.ID,
			Memo: "Staff " + in.Kind + " " + docNo + " to " + emp.Name,
			Lines: []acct.Line{
				acct.Dr(acct.RoleStaffAdvances, in.Principal).WithParty(emp.PartyID),
				acct.Cr(role, in.Principal),
			},
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO payroll.loans (id, tenant_id, company_id, doc_no, employee_id, kind, principal, disbursed_on, paid_from_account_id, installment_amount, start_period, outstanding, journal_id, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $7, $12, $13)`,
			out.ID, id.TenantID, in.CompanyID, docNo, in.EmployeeID, in.Kind, in.Principal, hr.DateOf(in.Date), paidFrom, in.InstallmentAmount, start, journalID, nullUUID(id.UserID)); err != nil {
			return err
		}
		left := in.Principal
		for i := 0; left.IsPositive(); i++ {
			amt := decimal.Min(in.InstallmentAmount, left)
			if _, err := tx.Exec(ctx, `INSERT INTO payroll.loan_installments (id, tenant_id, loan_id, employee_id, due_period, amount) VALUES ($1, $2, $3, $4, $5, $6)`,
				ids.New(), id.TenantID, out.ID, in.EmployeeID, start.AddDate(0, i, 0), amt); err != nil {
				return err
			}
			left = left.Sub(amt)
			out.Installments++
			if out.Installments > 600 {
				return apperr.Validation("bad_loan_amount", "the installment is too small for this loan")
			}
		}
		return record(ctx, tx, "payroll.loan", out.ID, audit.ActionCreate, nil, out, "payroll.loan.disbursed",
			map[string]any{"employee_id": in.EmployeeID, "doc_no": docNo, "principal": in.Principal, "installments": out.Installments, "journal_id": journalID})
	})
	return out, err
}

// SkipInstallment skips an installment that is not yet paid and adds the same amount as a new
// installment after the last one, so the loan is still repaid in full.
func (s *Service) SkipInstallment(ctx context.Context, installmentID uuid.UUID) error {
	return s.tx(ctx, PermLoanEdit, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity) error {
		var loanID, employeeID, companyID uuid.UUID
		var amount decimal.Decimal
		var status string
		err := tx.QueryRow(ctx, `
			SELECT i.loan_id, i.employee_id, l.company_id, i.amount - i.paid_amount, i.status
			FROM payroll.loan_installments i JOIN payroll.loans l ON l.id = i.loan_id WHERE i.id = $1 FOR UPDATE OF i`, installmentID).
			Scan(&loanID, &employeeID, &companyID, &amount, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("installment")
		}
		if err != nil {
			return err
		}
		if err := hr.CheckCompany(ctx, companyID, "installment"); err != nil {
			return err
		}
		if status != "pending" {
			return apperr.Conflict("bad_status", "only a pending installment can be skipped; this one is %s", status)
		}
		if _, err := tx.Exec(ctx, `UPDATE payroll.loan_installments SET status = 'skipped' WHERE id = $1`, installmentID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO payroll.loan_installments (id, tenant_id, loan_id, employee_id, due_period, amount)
			SELECT $1, $2, $3, $4, (max(due_period) + interval '1 month')::date, $5 FROM payroll.loan_installments WHERE loan_id = $3`,
			ids.New(), id.TenantID, loanID, employeeID, amount)
		if err != nil {
			return err
		}
		return record(ctx, tx, "payroll.loan_installment", installmentID, audit.ActionUpdate,
			map[string]any{"status": status}, map[string]any{"status": "skipped", "moved_amount": amount, "loan_id": loanID}, "payroll.loan.installment_skipped", nil)
	})
}

// GetLoan loads a loan.
func (s *Service) GetLoan(ctx context.Context, loanID uuid.UUID) (Loan, error) {
	var out Loan
	err := s.tx(ctx, "", func(ctx context.Context, tx pgx.Tx, _ tenancy.Identity) error {
		var companyID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT l.id, l.company_id, l.doc_no, l.employee_id, l.kind, l.principal, l.outstanding, l.status, (SELECT count(*) FROM payroll.loan_installments i WHERE i.loan_id = l.id AND i.status <> 'skipped')
			FROM payroll.loans l WHERE l.id = $1`, loanID).Scan(&out.ID, &companyID, &out.DocNo, &out.EmployeeID, &out.Kind, &out.Principal, &out.Outstanding, &out.Status, &out.Installments)
		if errors.Is(err, pgx.ErrNoRows) {
			if aerr := auth.Check(ctx, PermLoanView); aerr != nil {
				return aerr // without the permission, a missing loan and someone else's look the same
			}
			return apperr.NotFound("loan")
		}
		if err != nil {
			return err
		}
		if err := hr.CheckCompany(ctx, companyID, "loan"); err != nil {
			return err
		}
		return hr.SelfOrTx(ctx, tx, out.EmployeeID, PermLoanView) // an employee may see their own loan
	})
	if err != nil {
		return Loan{}, err
	}
	return out, err
}

// recoverLoans applies a payslip's loan deduction to the employee's installments, oldest first.
// all = true (final settlement) may take installments that are not due yet.
func recoverLoans(ctx context.Context, tx pgx.Tx, companyID, employeeID, payslipID uuid.UUID, amount decimal.Decimal, upTo time.Time, all bool) error {
	type inst struct {
		id, loan uuid.UUID
		open     decimal.Decimal
	}
	rows, err := tx.Query(ctx, `
		SELECT i.id, i.loan_id, i.amount - i.paid_amount
		FROM payroll.loan_installments i JOIN payroll.loans l ON l.id = i.loan_id
		WHERE l.company_id = $1 AND i.employee_id = $2 AND l.status = 'active' AND i.status IN ('pending','partly_paid') AND ($4 OR i.due_period <= $3)
		ORDER BY i.due_period, i.id FOR UPDATE OF i`, companyID, employeeID, upTo, all)
	if err != nil {
		return err
	}
	var list []inst
	for rows.Next() {
		var x inst
		if err := rows.Scan(&x.id, &x.loan, &x.open); err != nil {
			rows.Close()
			return err
		}
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	left := amount
	for _, x := range list {
		if !left.IsPositive() {
			break
		}
		pay := decimal.Min(left, x.open)
		if _, err := tx.Exec(ctx, `
			UPDATE payroll.loan_installments SET paid_amount = paid_amount + $2, payslip_id = $3,
				status = CASE WHEN paid_amount + $2 >= amount THEN 'paid' ELSE 'partly_paid' END WHERE id = $1`, x.id, pay, payslipID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE payroll.loans SET outstanding = outstanding - $2, status = CASE WHEN outstanding - $2 <= 0 THEN 'settled' ELSE status END,
				updated_at = now(), version = version + 1 WHERE id = $1`, x.loan, pay); err != nil {
			return err
		}
		left = left.Sub(pay)
	}
	if left.IsPositive() {
		return apperr.Conflict("loan_over_recovered", "a payslip deducts %s more loan than the employee owes; compute the run again", left.StringFixed(2))
	}
	return nil
}
