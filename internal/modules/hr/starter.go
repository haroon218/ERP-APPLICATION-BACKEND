package hr

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/core"
)

// A company that gets HR can add its first employee straight away: departments, designations, a day shift and the usual
// kinds of leave are there. The company changes them to its own rules.
func init() {
	core.RegisterStarter("hr_masters", "hr", `SELECT EXISTS (SELECT 1 FROM hr.departments WHERE company_id = $1)
		OR EXISTS (SELECT 1 FROM hr.shifts WHERE company_id = $1) OR EXISTS (SELECT 1 FROM hr.leave_types WHERE company_id = $1)`,
		func(ctx context.Context, _ pgx.Tx, companyID, _ uuid.UUID) error {
			s := &Service{}
			for _, d := range [][2]string{{"ADMIN", "Administration"}, {"SALES", "Sales"}, {"OPS", "Operations"}} {
				if _, err := s.CreateDepartment(ctx, OrgUnitInput{CompanyID: companyID, Code: d[0], Name: d[1]}); err != nil {
					return err
				}
			}
			for _, d := range [][2]string{{"MANAGER", "Manager"}, {"SUPERVISOR", "Supervisor"}, {"STAFF", "Staff"}} {
				if _, err := s.CreateDesignation(ctx, OrgUnitInput{CompanyID: companyID, Code: d[0], Name: d[1]}); err != nil {
					return err
				}
			}
			if _, err := s.CreateShift(ctx, ShiftInput{CompanyID: companyID, Code: "DAY", Name: "Day shift", Start: "09:00", End: "18:00", GraceMinutes: 15, BreakMinutes: 60}); err != nil {
				return err
			}
			for _, l := range []struct {
				code, name string
				days       int64
				paid       bool
			}{{"ANNUAL", "Annual leave", 14, true}, {"CASUAL", "Casual leave", 10, true}, {"SICK", "Sick leave", 8, true}, {"UNPAID", "Unpaid leave", 0, false}} {
				p := LeavePolicy{Accrual: "none"}
				if l.days > 0 {
					p = LeavePolicy{Accrual: "yearly_upfront", DaysPerYear: decimal.NewFromInt(l.days)}
				}
				if _, err := s.CreateLeaveType(ctx, LeaveTypeInput{CompanyID: companyID, Code: l.code, Name: l.name, IsPaid: l.paid, Policy: p}); err != nil {
					return err
				}
			}
			return nil
		})
}
