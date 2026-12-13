package payroll

import (
	"context"
	"encoding/csv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

func TestMain(m *testing.M) { testdb.Main(m) }

type fixture struct {
	t                   testing.TB
	ctx                 context.Context
	checker             context.Context // another person: approves what f.ctx computed
	poster              context.Context // a third person: posts what f.checker approved
	checkerID, posterID uuid.UUID
	svc                 *Service
	hr                  *hr.Service
	db                  *testdb.DB
	tenant              uuid.UUID
	company             uuid.UUID
	group               uuid.UUID
}

func setup(t testing.TB) *fixture {
	t.Helper()
	db := testdb.Get(t)
	f := &fixture{t: t, db: db, svc: &Service{Pool: db.App}, hr: &hr.Service{Pool: db.App}, tenant: ids.New(), company: ids.New()}
	slug := "pay-" + f.tenant.String()
	if _, err := db.Owner.Exec(context.Background(), `INSERT INTO platform.tenants (id, name, slug) VALUES ($1, $2, $2)`, f.tenant, slug); err != nil {
		t.Fatal(err)
	}
	f.ctx = tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: f.company, UserID: ids.New()})
	f.checkerID, f.posterID = ids.New(), ids.New()
	f.checker = tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: f.company, UserID: f.checkerID})
	f.poster = tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: f.company, UserID: f.posterID})
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.companies (id, tenant_id, code, name) VALUES ($1, $2, 'C1', 'Test Co')`, f.company, f.tenant); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO core.branches (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, 'HO', 'Head Office')`, ids.New(), f.tenant, f.company); err != nil {
			return err
		}
		return acct.SeedCompany(ctx, tx, f.tenant, f.company)
	})
	var err error
	f.group, err = f.svc.CreatePayGroup(f.ctx, PayGroupInput{CompanyID: f.company, Code: "MONTHLY", Frequency: "monthly"})
	f.ok(err)
	return f
}

func (f *fixture) tx(fn func(ctx context.Context, tx pgx.Tx) error) {
	f.t.Helper()
	if err := tenancy.WithTx(f.ctx, f.db.App, fn); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) ok(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) fails(err error, code string) {
	f.t.Helper()
	if err == nil {
		f.t.Fatalf("expected error %s, got none", code)
	}
	if got := apperr.Code(err); got != code {
		f.t.Fatalf("expected error %s, got %s (%v)", code, got, err)
	}
}

// components creates components; a non-nil Default is kept for the structure.
func (f *fixture) components(comps ...Component) {
	f.t.Helper()
	for _, x := range comps {
		_, err := f.svc.CreateComponent(f.ctx, ComponentInput{CompanyID: f.company, Code: x.Code, Name: x.Name, Kind: x.Kind, Calc: x.Calc, Formula: x.Formula,
			Taxable: x.Taxable, AccountRole: x.AccountRole, Sort: x.Sort})
		f.ok(err)
	}
}

func (f *fixture) structure(code string, comps ...Component) uuid.UUID {
	f.t.Helper()
	in := StructureInput{CompanyID: f.company, Code: code}
	for _, x := range comps {
		in.Lines = append(in.Lines, StructureLineInput{Component: x.Code, DefaultValue: x.Default})
	}
	id, err := f.svc.CreateStructure(f.ctx, in)
	f.ok(err)
	return id
}

func (f *fixture) employee(name string, dept uuid.UUID, join time.Time, payType string) hr.Employee {
	f.t.Helper()
	e, err := f.hr.CreateEmployee(f.ctx, hr.EmployeeInput{CompanyID: f.company, Name: name, JoinDate: join, DepartmentID: dept, PayGroupID: f.group, PayType: payType,
		Bank: []byte(`{"bank_name":"HBL","account_no":"0012345","iban":"PK36HABB0000001234567890"}`)})
	f.ok(err)
	return e
}

func (f *fixture) salary(emp, structure uuid.UUID, from time.Time, rate string, values map[string]string) {
	f.t.Helper()
	vals := map[string]decimal.Decimal{}
	for k, v := range values {
		vals[k] = dd(v)
	}
	_, err := f.svc.SetSalary(f.ctx, SalaryInput{CompanyID: f.company, EmployeeID: emp, StructureID: structure, EffectiveFrom: from, Rate: dd(rate), Values: vals})
	f.ok(err)
}

// attendance writes computed attendance days directly: day number → status; days not listed are
// present for 480 minutes, Sundays are the weekly off. ot gives overtime minutes per day.
func (f *fixture) attendance(emp uuid.UUID, year int, month time.Month, status map[int]string, worked map[int]int, ot map[int]int) {
	f.t.Helper()
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		last := hr.Date(year, month, 1).AddDate(0, 1, -1).Day()
		for day := 1; day <= last; day++ {
			date := hr.Date(year, month, day)
			st, minutes := "present", 480
			if date.Weekday() == time.Sunday {
				st, minutes = "weekly_off", 0
			}
			if s, ok := status[day]; ok {
				st = s
				if s != "present" {
					minutes = 0
				}
			}
			if w, ok := worked[day]; ok {
				minutes = w
			}
			mult := "1"
			if ot[day] > 0 {
				mult = "1.5"
			}
			if _, err := tx.Exec(ctx, `INSERT INTO hr.attendance_days (tenant_id, company_id, employee_id, work_date, worked_minutes, ot_minutes, ot_multiplier, status) VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8)`,
				f.tenant, f.company, emp, date, minutes, ot[day], mult, st); err != nil {
				return err
			}
		}
		return nil
	})
}

func (f *fixture) run(from, to time.Time) Run {
	f.t.Helper()
	r, err := f.svc.CreateRun(f.ctx, RunInput{CompanyID: f.company, PayGroupID: f.group, PeriodStart: from, PeriodEnd: to})
	f.ok(err)
	return r
}

// through takes a run from draft to posted.
func (f *fixture) through(r Run) Run {
	f.t.Helper()
	c, err := f.svc.Compute(f.ctx, r.ID)
	f.ok(err)
	if c.ErrorCount != 0 {
		slips, _ := f.svc.ListPayslips(f.ctx, r.ID, "", 500)
		for _, s := range slips {
			if s.Error != "" {
				f.t.Fatalf("payslip %s: %s", s.Name, s.Error)
			}
		}
	}
	f.ok(f.svc.Approve(f.checker, r.ID))
	p, err := f.svc.Post(f.poster, r.ID)
	f.ok(err)
	return p
}

func (f *fixture) slip(run, emp uuid.UUID) (Payslip, map[string]decimal.Decimal) {
	f.t.Helper()
	p, err := f.svc.EmployeePayslip(f.ctx, run, emp)
	f.ok(err)
	if p.Error != "" {
		f.t.Fatalf("payslip of %s has an error: %s", p.Name, p.Error)
	}
	lines := map[string]decimal.Decimal{}
	for _, l := range p.Lines {
		lines[l.Code] = l.Amount
	}
	return p, lines
}

// journalRole returns the debit and credit a journal put on a role's account.
func (f *fixture) journalRole(journal uuid.UUID, role string) (debit, credit decimal.Decimal) {
	f.t.Helper()
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		acc, err := acct.AccountForRole(ctx, tx, f.company, role)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT coalesce(sum(debit), 0), coalesce(sum(credit), 0) FROM acct.journal_lines WHERE journal_id = $1 AND account_id = $2`, journal, acc).Scan(&debit, &credit)
	})
	return
}

func (f *fixture) journalTotals(journal uuid.UUID) (debit, credit decimal.Decimal) {
	f.t.Helper()
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(sum(debit), 0), coalesce(sum(credit), 0) FROM acct.journal_lines WHERE journal_id = $1`, journal).Scan(&debit, &credit)
	})
	return
}

// roleBalance is debit − credit over all journals of the company.
func (f *fixture) roleBalance(role string) (bal decimal.Decimal) {
	f.t.Helper()
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		acc, err := acct.AccountForRole(ctx, tx, f.company, role)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT coalesce(sum(debit - credit), 0) FROM acct.journal_lines WHERE company_id = $1 AND account_id = $2`, f.company, acc).Scan(&bal)
	})
	return
}

func (f *fixture) scalar(sql string, args ...any) (v decimal.Decimal) {
	f.t.Helper()
	f.tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, sql, args...).Scan(&v) })
	return
}

func dec1(day int) time.Time { return hr.Date(2026, 12, day) }

// TestMixedGroupRun is the full pipeline for one pay group with a monthly, a daily, an hourly and a
// piece-rate employee, with every payslip and the GL journal checked to the paisa.
func TestMixedGroupRun(t *testing.T) {
	f := setup(t)
	admin, err := f.hr.CreateDepartment(f.ctx, hr.OrgUnitInput{CompanyID: f.company, Code: "ADM", Name: "Admin"})
	f.ok(err)
	prod, err := f.hr.CreateDepartment(f.ctx, hr.OrgUnitInput{CompanyID: f.company, Code: "PRD", Name: "Production"})
	f.ok(err)

	sara := saraComponents()
	wageDaily := c("WAGE_DAILY", KindEarning, CalcFormula, "RATE * PRESENT_DAYS", true, "", 10)
	bonus := c("BONUS", KindEarning, CalcInput, "", true, "", 15)
	wageHourly := c("WAGE_HOURLY", KindEarning, CalcFormula, "round(RATE * WORKED_HOURS, 2)", true, "", 10)
	piecePay := c("PIECE_PAY", KindEarning, CalcFormula, "PIECE_AMOUNT", true, "", 10)
	f.components(append(sara, wageDaily, bonus, wageHourly, piecePay)...)
	monthly := f.structure("STAFF", sara...)
	daily := f.structure("DAILY", wageDaily, bonus)
	hourly := f.structure("HOURLY", wageHourly)
	piece := f.structure("PIECE", piecePay)
	f.ok(f.svc.SetTaxSlabs(f.ctx, f.company, "PK", 2027, pkSlabs))
	if got, err := f.svc.TaxSlabs(f.ctx, f.company, "PK", 2027); err != nil || len(got) != 4 || got[3].To != nil || !got[2].Fixed.Equal(dd("30000")) {
		t.Fatalf("TaxSlabs = %+v, %v", got, err)
	}

	eSara := f.employee("Sara Ahmed", admin, hr.Date(2024, 1, 1), "monthly")
	eDaily := f.employee("Daily Worker", prod, hr.Date(2025, 6, 1), "daily")
	eHourly := f.employee("Hourly Worker", prod, hr.Date(2025, 6, 1), "hourly")
	ePiece := f.employee("Piece Worker", prod, hr.Date(2025, 6, 1), "piece_rate")
	f.salary(eSara.ID, monthly, hr.Date(2026, 7, 1), "0", map[string]string{"BASIC": "50000", "OTHER_ANNUAL_INCOME": "335219.61"})
	f.salary(eDaily.ID, daily, hr.Date(2026, 7, 1), "1500", nil)
	f.salary(eHourly.ID, hourly, hr.Date(2026, 7, 1), "250", nil)
	f.salary(ePiece.ID, piece, hr.Date(2026, 7, 1), "0", nil)

	// December 2026 has 31 days and four Sundays (6, 13, 20, 27).
	// Sara: one day absent, ten hours of overtime.
	saraOT := map[int]int{}
	for _, day := range []int{1, 2, 3, 4, 5, 7, 8, 9, 10, 11} {
		saraOT[day] = 60
	}
	f.attendance(eSara.ID, 2026, 12, map[int]string{15: "absent"}, nil, saraOT)
	// Daily worker: 22 days present, 5 absent.
	f.attendance(eDaily.ID, 2026, 12, map[int]string{21: "absent", 22: "absent", 23: "absent", 24: "absent", 26: "absent"}, nil, nil)
	// Hourly worker: 20 days, 160.5 hours.
	f.attendance(eHourly.ID, 2026, 12, map[int]string{21: "absent", 22: "absent", 23: "absent", 24: "absent", 25: "absent", 26: "absent", 28: "absent"}, map[int]int{1: 510}, nil)
	f.attendance(ePiece.ID, 2026, 12, nil, nil, nil)
	for _, pw := range []PieceWorkInput{{Date: dec1(10), Qty: dd("1200"), Rate: dd("12.50")}, {Date: dec1(20), Qty: dd("300"), Rate: dd("15")}} {
		pw.CompanyID, pw.EmployeeID = f.company, ePiece.ID
		_, err := f.svc.AddPieceWork(f.ctx, pw)
		f.ok(err)
	}
	f.ok(f.svc.AddInput(f.ctx, InputEntry{CompanyID: f.company, EmployeeID: eDaily.ID, Code: "BONUS", Amount: dd("2000"), Date: dec1(31), Note: "Year-end bonus"}))
	// Sara's loan: 15,000 paid from the bank in November, 5,000 a month from December.
	loan, err := f.svc.DisburseLoan(f.ctx, LoanInput{CompanyID: f.company, EmployeeID: eSara.ID, Principal: dd("15000"), Date: hr.Date(2026, 11, 20), Method: "bank",
		InstallmentAmount: dd("5000"), StartPeriod: dec1(1)})
	f.ok(err)
	if loan.Installments != 3 {
		t.Fatalf("loan has %d installments, want 3", loan.Installments)
	}
	eq(t, "staff advances after the loan", f.roleBalance(acct.RoleStaffAdvances), "15000")

	run := f.run(dec1(1), dec1(31))
	computed, err := f.svc.Compute(f.ctx, run.ID)
	f.ok(err)
	if computed.Status != StatusComputed || computed.EmployeeCount != 4 || computed.ErrorCount != 0 {
		t.Fatalf("computed run: %+v", computed)
	}

	// Sara — the worked example of docs/12.
	p, l := f.slip(run.ID, eSara.ID)
	for code, want := range map[string]string{"BASIC": "50000", "HRA": "22500", "MEDICAL": "5000", "OT": "3605.77", "LOP": "2500", "PF": "4165", "EOBI": "370",
		"TAX": "2039", "LOAN": "5000", "PF_ER": "4165", "EOBI_ER": "1850"} {
		eq(t, "Sara "+code, l[code], want)
	}
	eq(t, "Sara gross", p.Gross, "81105.77")
	eq(t, "Sara deductions", p.Deductions, "14074")
	eq(t, "Sara employer contributions", p.EmployerContributions, "6015")
	eq(t, "Sara net", p.Net, "67031.77")
	eq(t, "Sara taxable gross", p.TaxableGross, "78605.77")
	if p.Vars["PERIOD_DAYS"] != "31" || p.Vars["LOP_DAYS"] != "1" || p.Vars["OT_HOURS"] != "10" || p.Vars["MONTHS_LEFT"] != "6" || p.Vars["PAID_DAYS"] != "30" || p.Vars["WORKING_DAYS"] != "27" {
		t.Fatalf("Sara variables %v", p.Vars)
	}
	// Daily: 22 days × 1,500 + 2,000 bonus.
	p, l = f.slip(run.ID, eDaily.ID)
	eq(t, "daily wage", l["WAGE_DAILY"], "33000")
	eq(t, "daily bonus", l["BONUS"], "2000")
	eq(t, "daily net", p.Net, "35000")
	// Hourly: 160.5 hours × 250.
	p, l = f.slip(run.ID, eHourly.ID)
	eq(t, "hourly wage", l["WAGE_HOURLY"], "40125")
	eq(t, "hourly net", p.Net, "40125")
	// Piece rate: 1,200 × 12.50 + 300 × 15.
	p, l = f.slip(run.ID, ePiece.ID)
	eq(t, "piece pay", l["PIECE_PAY"], "19500")
	eq(t, "piece net", p.Net, "19500")
	if p.Vars["PIECES"] != "1500" {
		t.Fatalf("pieces %v", p.Vars)
	}
	eq(t, "run gross", computed.Gross, "175730.77")
	eq(t, "run deductions", computed.Deductions, "14074")
	eq(t, "run employer contributions", computed.EmployerContributions, "6015")
	eq(t, "run net", computed.Net, "161656.77")
	f.checkSummary(t, run.ID, admin, prod) // what the approver reads: totals by department and component

	// Computing again gives the same result and no duplicate payslips.
	again, err := f.svc.Compute(f.ctx, run.ID)
	f.ok(err)
	eq(t, "run net after recompute", again.Net, "161656.77")
	eq(t, "payslips after recompute", f.scalar(`SELECT count(*)::numeric FROM payroll.payslips WHERE run_id = $1`, run.ID), "4")
	eq(t, "locked attendance days", f.scalar(`SELECT count(*)::numeric FROM hr.attendance_days WHERE company_id = $1 AND locked`, f.company), "124")
	// Piece work for a computed period is still accepted (the run is not approved yet) …
	// … but nothing is in the ledger before posting.
	eq(t, "salary payable before posting", f.roleBalance(acct.RoleSalaryPayable), "0")

	f.ok(f.svc.Approve(f.checker, run.ID))
	_, err = f.svc.AddPieceWork(f.ctx, PieceWorkInput{CompanyID: f.company, EmployeeID: ePiece.ID, Date: dec1(30), Qty: dd("10"), Rate: dd("15")})
	f.fails(err, "period_paid")
	posted, err := f.svc.Post(f.poster, run.ID)
	f.ok(err)
	if posted.Status != StatusPosted || posted.JournalID == uuid.Nil {
		t.Fatalf("posted run: %+v", posted)
	}

	// The journal: balanced, exact amounts per account.
	debit, credit := f.journalTotals(posted.JournalID)
	eq(t, "journal debit", debit, "179245.77")
	eq(t, "journal credit", credit, "179245.77")
	debit, credit = f.journalRole(posted.JournalID, acct.RoleSalaryExpense)
	eq(t, "Dr salary expense", debit, "173230.77") // 78,605.77 Admin + 94,625.00 Production
	eq(t, "Cr salary expense", credit, "0")
	debit, _ = f.journalRole(posted.JournalID, acct.RoleEmployerContribExp)
	eq(t, "Dr employer contribution expense", debit, "6015")
	_, credit = f.journalRole(posted.JournalID, acct.RoleProvidentPayable)
	eq(t, "Cr provident fund payable", credit, "8330")
	_, credit = f.journalRole(posted.JournalID, acct.RoleSocialSecPayable)
	eq(t, "Cr social security payable", credit, "2220")
	_, credit = f.journalRole(posted.JournalID, acct.RolePayrollTaxPayable)
	eq(t, "Cr payroll tax payable", credit, "2039")
	_, credit = f.journalRole(posted.JournalID, acct.RoleStaffAdvances)
	eq(t, "Cr staff advances", credit, "5000")
	_, credit = f.journalRole(posted.JournalID, acct.RoleSalaryPayable)
	eq(t, "Cr salary payable", credit, "161656.77")
	// Salary expense is split by department, and salary payable is per employee.
	eq(t, "Admin salary expense", f.scalar(`SELECT sum(debit) FROM acct.journal_lines WHERE journal_id = $1 AND memo = 'Department: Admin' AND debit = 78605.77`, posted.JournalID), "78605.77")
	eq(t, "Production salary expense", f.scalar(`SELECT sum(debit) FROM acct.journal_lines WHERE journal_id = $1 AND memo = 'Department: Production'`, posted.JournalID), "94625")
	eq(t, "Sara's salary payable", f.scalar(`SELECT sum(credit) FROM acct.journal_lines WHERE journal_id = $1 AND party_id = $2 AND credit = 67031.77`, posted.JournalID, eSara.PartyID), "67031.77")
	eq(t, "journal date is the period end", f.scalar(`SELECT count(*)::numeric FROM acct.journals WHERE id = $1 AND doc_date = '2026-12-31' AND source_type = 'payroll.run' AND source_id = $2`, posted.JournalID, run.ID), "1")

	// Loan and input bookkeeping happened in the same transaction.
	got, err := f.svc.GetLoan(f.ctx, loan.ID)
	f.ok(err)
	eq(t, "loan outstanding", got.Outstanding, "10000")
	eq(t, "staff advances after the run", f.roleBalance(acct.RoleStaffAdvances), "10000")
	eq(t, "bonus consumed", f.scalar(`SELECT count(*)::numeric FROM payroll.inputs WHERE company_id = $1 AND consumed AND run_id = $2`, f.company, run.ID), "1")

	// Bank file and payment.
	file, err := f.svc.BankFile(f.ctx, run.ID)
	f.ok(err)
	rows, err := csv.NewReader(strings.NewReader(string(file))).ReadAll()
	f.ok(err)
	if len(rows) != 5 || strings.Join(rows[0], ",") != "employee_no,name,bank_name,account_no,iban,amount" ||
		strings.Join(rows[1], ",") != "EMP-000001,Sara Ahmed,HBL,0012345,PK36HABB0000001234567890,67031.77" {
		t.Fatalf("bank file:\n%s", file)
	}
	paid, err := f.svc.Pay(f.ctx, run.ID, "bank", hr.Date(2027, 1, 2))
	f.ok(err)
	if paid.Status != StatusPaid || paid.PaymentJournalID == uuid.Nil {
		t.Fatalf("paid run: %+v", paid)
	}
	debit, credit = f.journalTotals(paid.PaymentJournalID)
	eq(t, "payment debit", debit, "161656.77")
	eq(t, "payment credit", credit, "161656.77")
	_, credit = f.journalRole(paid.PaymentJournalID, acct.RoleBank)
	eq(t, "Cr bank", credit, "161656.77")
	eq(t, "salary payable is cleared", f.roleBalance(acct.RoleSalaryPayable), "0")
	eq(t, "bank after loan and salaries", f.roleBalance(acct.RoleBank), "-176656.77")

	// January: year-to-date figures feed the tax projection, and the loan continues.
	f.attendance(eSara.ID, 2027, 1, nil, nil, nil)
	jan := f.through(f.run(hr.Date(2027, 1, 1), hr.Date(2027, 1, 31)))
	p, l = f.slip(jan.ID, eSara.ID)
	if p.Vars["YTD_TAXABLE"] != "78605.77" || p.Vars["YTD_TAX"] != "2039" || p.Vars["MONTHS_LEFT"] != "5" {
		t.Fatalf("January variables %v", p.Vars)
	}
	// Annual = 78,605.77 + 77,500 × 6 + 335,219.61 = 878,825.38 → tax 13,941.27; (13,941.27 − 2,039) ÷ 6 = 1,983.71 → 1,984.
	eq(t, "January tax", l["TAX"], "1984")
	eq(t, "January loan", l["LOAN"], "5000")
	eq(t, "January net", p.Net, "65981") // 77,500 − (4,165 + 370 + 1,984 + 5,000)
	got, err = f.svc.GetLoan(f.ctx, loan.ID)
	f.ok(err)
	eq(t, "loan outstanding after January", got.Outstanding, "5000")
}

// TestPayWithoutAttendance: a pay group that keeps no attendance pays the full month; only a day marked
// absent and the days before a mid-month joining are unpaid, and the run computes no attendance days.
func TestPayWithoutAttendance(t *testing.T) {
	f := setup(t)
	office, err := f.svc.CreatePayGroup(f.ctx, PayGroupInput{CompanyID: f.company, Code: "OFFICE", Frequency: "monthly", Country: "PK", TaxYearStartMonth: 7, PayWithoutAttendance: true})
	f.ok(err)
	basic := c("BASIC", KindEarning, CalcFixed, "", true, "salary_expense", 10)
	lop := c("LOP", KindDeduct, CalcFormula, "round(BASIC / PERIOD_DAYS * LOP_DAYS, 2)", true, "salary_expense", 20)
	f.components(basic, lop)
	st := f.structure("OFFICE", basic, lop)
	hire := func(name string, join time.Time) hr.Employee {
		e, err := f.hr.CreateEmployee(f.ctx, hr.EmployeeInput{CompanyID: f.company, Name: name, JoinDate: join, PayGroupID: office, PayType: "monthly"})
		f.ok(err)
		f.salary(e.ID, st, hr.Date(2026, 7, 1), "0", map[string]string{"BASIC": "31000"})
		return e
	}
	full := hire("Full Month", hr.Date(2024, 1, 1))
	joiner := hire("Mid Joiner", hr.Date(2026, 12, 16))
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO hr.attendance_days (tenant_id, company_id, employee_id, work_date, worked_minutes, ot_minutes, ot_multiplier, status) VALUES ($1, $2, $3, $4, 0, 0, 1, 'absent')`,
			f.tenant, f.company, full.ID, dec1(10))
		return err
	})
	r, err := f.svc.CreateRun(f.ctx, RunInput{CompanyID: f.company, PayGroupID: office, PeriodStart: dec1(1), PeriodEnd: dec1(31)})
	f.ok(err)
	_, err = f.svc.Compute(f.ctx, r.ID)
	f.ok(err)
	_, a := f.slip(r.ID, full.ID)
	_, b := f.slip(r.ID, joiner.ID)
	if !a["LOP"].Equal(dd("1000")) || !b["LOP"].Equal(dd("15000")) {
		t.Fatalf("LOP full %s (want 1000), joiner %s (want 15000)", a["LOP"], b["LOP"])
	}
	if n := f.scalar(`SELECT count(*) FROM hr.attendance_days WHERE company_id = $1`, f.company); !n.Equal(dd("1")) {
		t.Fatalf("attendance days = %s, want only the one marked absent", n)
	}
}
