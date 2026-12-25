package hr

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Once payroll locked the attendance of a date, only the name of its holiday can change.
func TestHolidayOfAPaidDate(t *testing.T) {
	f := setup(t)
	e := f.employee("Lock", Date(2026, 1, 1), f.shift(), "L1").ID
	day := Date(2026, 12, 3)
	id, err := f.svc.AddHoliday(f.ctx, HolidayInput{CompanyID: f.company, Date: day, Name: "Quaid dya"})
	if err != nil {
		t.Fatal(err)
	}
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO hr.attendance_days (tenant_id, company_id, employee_id, work_date, status, locked) VALUES ($1, $2, $3, $4, 'holiday', true)`,
			f.tenant, f.company, e, day)
		return err
	})
	_, err = f.svc.UpdateHoliday(f.ctx, id, HolidayInput{CompanyID: f.company, Date: Date(2026, 12, 4), Name: "Quaid day", Version: 1})
	f.fails(err, "holiday_in_use")
	f.fails(f.svc.DeleteHoliday(f.ctx, f.company, id), "holiday_in_use")
	if _, err := f.svc.UpdateHoliday(f.ctx, id, HolidayInput{CompanyID: f.company, Date: day, Name: "Quaid day", Version: 1}); err != nil {
		t.Fatalf("correcting the name: %v", err)
	}
}

// A deleted holiday is a working day again, and a deleted shift can no longer be planned.
func TestDeletedMastersStopCounting(t *testing.T) {
	f := setup(t)
	id, err := f.svc.AddHoliday(f.ctx, HolidayInput{CompanyID: f.company, Date: Date(2026, 12, 8), Name: "Gone"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteHoliday(f.ctx, f.company, id); err != nil {
		t.Fatal(err)
	}
	shift, err := f.svc.CreateShift(f.ctx, ShiftInput{CompanyID: f.company, Code: "TMP", Name: "Temp", Start: "08:00", End: "16:00"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteShift(f.ctx, f.company, shift); err != nil {
		t.Fatal(err)
	}
	e := f.employee("Later", Date(2026, 1, 1), f.shift(), "L2").ID
	err = f.svc.SetRoster(f.ctx, f.company, []RosterEntry{{EmployeeID: e, Date: Date(2026, 12, 8), ShiftID: shift}})
	f.fails(err, "not_found")
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		n, err := workingDays(ctx, tx, e, Date(2026, 12, 8), Date(2026, 12, 8))
		if err == nil && n != 1 {
			t.Errorf("working days = %v, want 1: the holiday was deleted", n)
		}
		return err
	})
}
