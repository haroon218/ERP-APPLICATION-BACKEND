package payroll

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/core"
)

// A company that gets payroll can pay a salary: basic pay and an allowance, one structure with both, and a monthly pay
// group. Loans and advances given to staff are taken back from the salary, installment by installment. Attendance is not needed to be paid until the company says so.
func init() {
	core.RegisterStarter("payroll_masters", "payroll", `SELECT EXISTS (SELECT 1 FROM payroll.components WHERE company_id = $1)
		OR EXISTS (SELECT 1 FROM payroll.pay_groups WHERE company_id = $1)`,
		func(ctx context.Context, tx pgx.Tx, companyID, _ uuid.UUID) error {
			s := &Service{}
			for i, c := range [][2]string{{"BASIC", "Basic salary"}, {"ALLOWANCE", "Allowance"}} {
				if _, err := s.CreateComponent(ctx, ComponentInput{CompanyID: companyID, Code: c[0], Name: c[1], Kind: KindEarning, Calc: CalcFixed, Taxable: true, Sort: i + 1}); err != nil {
					return err
				}
			}
			if _, err := s.CreateComponent(ctx, ComponentInput{CompanyID: companyID, Code: "LOAN", Name: "Loan installment", Kind: KindDeduct, Calc: CalcFormula,
				Formula: "LOAN_DUE", AccountRole: acct.RoleStaffAdvances, Sort: 90}); err != nil {
				return err
			}
			if _, err := s.CreateStructure(ctx, StructureInput{CompanyID: companyID, Code: "STANDARD", Name: "Standard salary",
				Lines: []StructureLineInput{{Component: "BASIC"}, {Component: "ALLOWANCE"}, {Component: "LOAN"}}}); err != nil {
				return err
			}
			var country string
			if err := tx.QueryRow(ctx, `SELECT coalesce(country::text, '') FROM core.companies WHERE id = $1`, companyID).Scan(&country); err != nil {
				return err
			}
			_, err := s.CreatePayGroup(ctx, PayGroupInput{CompanyID: companyID, Code: "MONTHLY", Name: "Monthly staff", Frequency: "monthly", Country: country, PayWithoutAttendance: true})
			return err
		})
}
