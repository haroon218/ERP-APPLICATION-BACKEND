package payroll

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/ids"
)

// simple creates a small structure: BASIC less loss of pay, a settlement amount paid only in a final
// settlement, an ARREARS input and the loan recovery.
func (f *fixture) simple() uuid.UUID {
	f.t.Helper()
	comps := []Component{
		c("BASIC", KindEarning, CalcFixed, "", true, "", 10),
		c("LOP", KindDeduct, CalcFormula, "round(BASIC / PERIOD_DAYS * LOP_DAYS, 2)", true, acct.RoleSalaryExpense, 20),
		c("SETTLEMENT", KindEarning, CalcFormula, "FINAL * 2000", true, "", 30),
		c("ARREARS", KindEarning, CalcInput, "", true, "", 40),
		c("LOAN", KindDeduct, CalcFormula, "LOAN_DUE", false, acct.RoleStaffAdvances, 90),
	}
	f.components(comps...)
	return f.structure("SIMPLE", comps...)
}

// days writes attendance from one date to another: present for 480 minutes, Sundays off.
func (f *fixture) days(emp uuid.UUID, from, to time.Time) {
	f.t.Helper()
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO hr.attendance_days (tenant_id, company_id, employee_id, work_date, worked_minutes, status)
			SELECT $1, $2, $3, d::date, CASE WHEN extract(isodow FROM d) = 7 THEN 0 ELSE 480 END,
			       CASE WHEN extract(isodow FROM d) = 7 THEN 'weekly_off' ELSE 'present' END
			FROM generate_series($4::date, $5::date, interval '1 day') d`, f.tenant, f.company, emp, from, to)
		return err
	})
}

// user creates a login and returns a context for it with the given permissions (none: self-service only).
func (f *fixture) user(perms ...string) (uuid.UUID, context.Context) {
	f.t.Helper()
	uid := ids.New()
	if _, err := f.db.Owner.Exec(context.Background(), `INSERT INTO core.users (id, tenant_id, email, password_hash, full_name) VALUES ($1, $2, $3, 'x', 'Test User')`,
		uid, f.tenant, uid.String()+"@example.test"); err != nil {
		f.t.Fatal(err)
	}
	set := map[string]bool{}
	for _, p := range perms {
		set[p] = true
	}
	return uid, tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: f.company, UserID: uid, Permissions: set})
}

func (f *fixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	f.tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, sql, args...).Scan(&n) })
	return n
}

// TestRunStateMachine checks every guard of draft → computed → approved → posted → paid, unlock and
// reversal, and that each move is audited and published.
func TestRunStateMachine(t *testing.T) {
	f := setup(t)
	st := f.simple()
	ali := f.employee("Ali Khan", uuid.Nil, hr.Date(2025, 1, 1), "monthly")
	f.salary(ali.ID, st, hr.Date(2025, 1, 1), "0", map[string]string{"BASIC": "31000"})
	f.attendance(ali.ID, 2026, 12, map[int]string{15: "absent"}, nil, nil)

	run := f.run(dec1(1), dec1(31))
	if run.Status != StatusDraft || run.DocNo == "" {
		t.Fatalf("new run: %+v", run)
	}
	_, err := f.svc.CreateRun(f.ctx, RunInput{CompanyID: f.company, PayGroupID: f.group, PeriodStart: dec1(1), PeriodEnd: dec1(31)})
	f.fails(err, "period_overlap")
	_, err = f.svc.CreateRun(f.ctx, RunInput{CompanyID: f.company, PayGroupID: f.group, PeriodStart: dec1(15), PeriodEnd: hr.Date(2027, 1, 14)})
	f.fails(err, "period_overlap")
	_, err = f.svc.CreateRun(f.ctx, RunInput{CompanyID: f.company, PayGroupID: f.group, PeriodStart: dec1(31), PeriodEnd: dec1(1)})
	f.fails(err, "bad_period")

	// A draft can only be computed.
	f.fails(f.svc.Approve(f.checker, run.ID), "bad_run_status")
	_, err = f.svc.Post(f.poster, run.ID)
	f.fails(err, "bad_run_status")
	_, err = f.svc.Pay(f.ctx, run.ID, "bank", time.Time{})
	f.fails(err, "bad_run_status")
	f.fails(f.svc.Unlock(f.ctx, run.ID), "bad_run_status")
	_, err = f.svc.Reverse(f.ctx, run.ID, time.Time{})
	f.fails(err, "bad_run_status")
	_, err = f.svc.BankFile(f.ctx, run.ID)
	f.fails(err, "bad_run_status")

	computed, err := f.svc.Compute(f.ctx, run.ID)
	f.ok(err)
	eq(t, "net with one day absent", computed.Net, "30000") // 31,000 − 31,000 ÷ 31
	lockedDays := `SELECT count(*) FROM hr.attendance_days WHERE company_id = $1 AND locked`
	if n := f.count(lockedDays, f.company); n != 31 {
		t.Fatalf("%d locked days after compute, want 31", n)
	}
	// Unlock gives the attendance back for correction and drops the payslips.
	f.ok(f.svc.Unlock(f.ctx, run.ID))
	if n := f.count(lockedDays, f.company); n != 0 {
		t.Fatalf("%d locked days after unlock", n)
	}
	if n := f.count(`SELECT count(*) FROM payroll.payslips WHERE run_id = $1`, run.ID); n != 0 {
		t.Fatalf("%d payslips after unlock", n)
	}
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE hr.attendance_days SET status = 'present', worked_minutes = 480 WHERE employee_id = $1 AND work_date = '2026-12-15'`, ali.ID)
		return err
	})
	computed, err = f.svc.Compute(f.ctx, run.ID)
	f.ok(err)
	eq(t, "net after the correction", computed.Net, "31000")
	_, err = f.svc.Post(f.poster, run.ID)
	f.fails(err, "bad_run_status") // computed, not approved
	_, err = f.svc.Pay(f.ctx, run.ID, "bank", time.Time{})
	f.fails(err, "bad_run_status")

	f.ok(f.svc.Approve(f.checker, run.ID))
	_, err = f.svc.Compute(f.ctx, run.ID)
	f.fails(err, "bad_run_status") // an approved run is frozen
	f.fails(f.svc.Unlock(f.ctx, run.ID), "bad_run_status")
	f.fails(f.svc.Approve(f.checker, run.ID), "bad_run_status")

	posted, err := f.svc.Post(f.poster, run.ID)
	f.ok(err)
	_, err = f.svc.Post(f.poster, run.ID)
	f.fails(err, "bad_run_status")
	debit, credit := f.journalTotals(posted.JournalID)
	eq(t, "journal debit", debit, "31000")
	eq(t, "journal credit", credit, "31000")
	_, err = f.svc.Pay(f.ctx, run.ID, "card", time.Time{})
	f.fails(err, "bad_payment_method")
	_, err = f.svc.Pay(f.ctx, run.ID, "bank", dec1(30))
	f.fails(err, "bad_payment_date")

	// Reversal: a mirror journal, attendance unlocked, the period free to run again.
	rev, err := f.svc.Reverse(f.ctx, run.ID, time.Time{})
	f.ok(err)
	if rev.Status != StatusReversed || rev.ReversalJournalID == uuid.Nil {
		t.Fatalf("reversed run: %+v", rev)
	}
	debit, credit = f.journalTotals(rev.ReversalJournalID)
	eq(t, "reversal debit", debit, "31000")
	eq(t, "reversal credit", credit, "31000")
	eq(t, "salary expense after reversal", f.roleBalance(acct.RoleSalaryExpense), "0")
	eq(t, "salary payable after reversal", f.roleBalance(acct.RoleSalaryPayable), "0")
	if n := f.count(lockedDays, f.company); n != 0 {
		t.Fatalf("%d locked days after reversal", n)
	}
	_, err = f.svc.Reverse(f.ctx, run.ID, time.Time{})
	f.fails(err, "bad_run_status")
	_, err = f.svc.Pay(f.ctx, run.ID, "bank", time.Time{})
	f.fails(err, "bad_run_status")

	again := f.through(f.run(dec1(1), dec1(31)))
	eq(t, "net of the new run", again.Net, "31000")
	paid, err := f.svc.Pay(f.ctx, again.ID, "cash", time.Time{})
	f.ok(err)
	if paid.Status != StatusPaid {
		t.Fatalf("paid run: %+v", paid)
	}
	_, err = f.svc.Reverse(f.ctx, again.ID, time.Time{})
	f.fails(err, "bad_run_status") // a paid run is not reversed

	// Every move of the first run is in the audit log and the outbox; refused moves left nothing.
	if n := f.count(`SELECT count(*) FROM audit.audit_log WHERE entity = 'payroll.run' AND entity_id = $1`, run.ID); n != 7 {
		t.Fatalf("%d audit rows for the run, want 7 (create, compute, unlock, compute, approve, post, reverse)", n)
	}
	var events []string
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT event_type FROM core.outbox WHERE aggregate_id = $1 ORDER BY occurred_at, id`, run.ID)
		if err != nil {
			return err
		}
		events, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if got := strings.Join(events, ","); got != "payroll.run.created,payroll.run.computed,payroll.run.unlocked,payroll.run.computed,payroll.run.approved,payroll.run.posted,payroll.run.reversed" {
		t.Fatalf("outbox events: %s", got)
	}

	// A payslip with an error blocks approval.
	casual, err := f.svc.CreatePayGroup(f.ctx, PayGroupInput{CompanyID: f.company, Code: "CASUAL", Frequency: "monthly"})
	f.ok(err)
	nosal, err := f.hr.CreateEmployee(f.ctx, hr.EmployeeInput{CompanyID: f.company, Name: "No Salary", JoinDate: hr.Date(2025, 1, 1), PayGroupID: casual})
	f.ok(err)
	f.attendance(nosal.ID, 2026, 12, nil, nil, nil)
	bad, err := f.svc.CreateRun(f.ctx, RunInput{CompanyID: f.company, PayGroupID: casual, PeriodStart: dec1(1), PeriodEnd: dec1(31)})
	f.ok(err)
	bad, err = f.svc.Compute(f.ctx, bad.ID)
	f.ok(err)
	if bad.ErrorCount != 1 {
		t.Fatalf("run with an employee without salary: %+v", bad)
	}
	slip, err := f.svc.EmployeePayslip(f.ctx, bad.ID, nosal.ID)
	f.ok(err)
	if !strings.Contains(slip.Error, "no salary structure") {
		t.Fatalf("payslip error %q", slip.Error)
	}
	f.fails(f.svc.Approve(f.checker, bad.ID), "run_has_errors")

	// An empty run cannot be approved.
	weekly, err := f.svc.CreatePayGroup(f.ctx, PayGroupInput{CompanyID: f.company, Code: "WEEKLY", Frequency: "weekly"})
	f.ok(err)
	empty, err := f.svc.CreateRun(f.ctx, RunInput{CompanyID: f.company, PayGroupID: weekly, PeriodStart: dec1(1), PeriodEnd: dec1(7)})
	f.ok(err)
	_, err = f.svc.Compute(f.ctx, empty.ID)
	f.ok(err)
	f.fails(f.svc.Approve(f.checker, empty.ID), "run_empty")
}

// TestLoansAndFinalSettlement follows a loan through a skipped installment, a regular deduction and a
// final settlement that recovers the whole balance, then reverses the settlement.
func TestLoansAndFinalSettlement(t *testing.T) {
	f := setup(t)
	st := f.simple()
	e := f.employee("Leaver", uuid.Nil, hr.Date(2025, 1, 1), "monthly")
	f.salary(e.ID, st, hr.Date(2025, 1, 1), "0", map[string]string{"BASIC": "31000"})
	loan, err := f.svc.DisburseLoan(f.ctx, LoanInput{CompanyID: f.company, EmployeeID: e.ID, Principal: dd("12000"), Date: hr.Date(2026, 11, 20), Method: "cash",
		InstallmentAmount: dd("3000"), StartPeriod: dec1(1)})
	f.ok(err)
	if loan.Installments != 4 || loan.DocNo == "" {
		t.Fatalf("loan: %+v", loan)
	}
	eq(t, "cash after the loan", f.roleBalance(acct.RoleCash), "-12000")

	// December's installment is skipped: it moves after the last one.
	var decInst uuid.UUID
	f.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id FROM payroll.loan_installments WHERE loan_id = $1 AND due_period = '2026-12-01'`, loan.ID).Scan(&decInst)
	})
	f.ok(f.svc.SkipInstallment(f.ctx, decInst))
	f.fails(f.svc.SkipInstallment(f.ctx, decInst), "bad_status")
	if n := f.count(`SELECT count(*) FROM payroll.loan_installments WHERE loan_id = $1 AND status = 'pending' AND due_period = '2027-04-01' AND amount = 3000`, loan.ID); n != 1 {
		t.Fatal("the skipped installment was not moved to April")
	}

	f.attendance(e.ID, 2026, 12, nil, nil, nil)
	dec := f.through(f.run(dec1(1), dec1(31)))
	p, l := f.slip(dec.ID, e.ID)
	if _, ok := l["LOAN"]; ok {
		t.Fatalf("December deducted a skipped installment: %v", l)
	}
	eq(t, "December net", p.Net, "31000")

	f.attendance(e.ID, 2027, 1, nil, nil, nil)
	jan := f.through(f.run(hr.Date(2027, 1, 1), hr.Date(2027, 1, 31)))
	p, l = f.slip(jan.ID, e.ID)
	eq(t, "January loan", l["LOAN"], "3000")
	eq(t, "January net", p.Net, "28000")
	got, err := f.svc.GetLoan(f.ctx, loan.ID)
	f.ok(err)
	eq(t, "outstanding after January", got.Outstanding, "9000")

	// Final settlement: last day 14 February 2027. February has 28 days; 14 are outside the
	// employment, the settlement amount applies, and the whole loan balance is recovered.
	fin, err := f.svc.CreateFinalRun(f.ctx, FinalInput{CompanyID: f.company, EmployeeID: e.ID, LastDay: hr.Date(2027, 2, 14)})
	f.ok(err)
	if fin.Kind != "final" || !fin.PeriodStart.Equal(hr.Date(2027, 2, 1)) || !fin.PeriodEnd.Equal(hr.Date(2027, 2, 14)) {
		t.Fatalf("final run: %+v", fin)
	}
	_, err = f.svc.CreateFinalRun(f.ctx, FinalInput{CompanyID: f.company, EmployeeID: e.ID, LastDay: hr.Date(2027, 2, 14)})
	f.fails(err, "run_in_progress")
	f.days(e.ID, hr.Date(2027, 2, 1), hr.Date(2027, 2, 14))
	fin = f.through(fin)
	p, l = f.slip(fin.ID, e.ID)
	eq(t, "final LOP", l["LOP"], "15500") // 31,000 ÷ 28 × 14
	eq(t, "final settlement amount", l["SETTLEMENT"], "2000")
	eq(t, "final loan recovery", l["LOAN"], "9000")
	eq(t, "final gross", p.Gross, "33000")
	eq(t, "final net", p.Net, "8500")
	debit, credit := f.journalTotals(fin.JournalID)
	eq(t, "final journal debit", debit, "17500")
	eq(t, "final journal credit", credit, "17500")
	debit, _ = f.journalRole(fin.JournalID, acct.RoleSalaryExpense)
	eq(t, "Dr salary expense net of LOP", debit, "17500")
	_, credit = f.journalRole(fin.JournalID, acct.RoleStaffAdvances)
	eq(t, "Cr staff advances", credit, "9000")
	_, credit = f.journalRole(fin.JournalID, acct.RoleSalaryPayable)
	eq(t, "Cr salary payable", credit, "8500")
	got, err = f.svc.GetLoan(f.ctx, loan.ID)
	f.ok(err)
	if !got.Outstanding.IsZero() || got.Status != "settled" {
		t.Fatalf("loan after settlement: %+v", got)
	}
	eq(t, "staff advances after settlement", f.roleBalance(acct.RoleStaffAdvances), "0")
	emp, err := f.hr.GetEmployee(f.ctx, e.ID)
	f.ok(err)
	if emp.Status != "exited" {
		t.Fatalf("employee status after settlement %s", emp.Status)
	}
	// The leaver is no longer in the group's regular runs.
	feb, err := f.svc.Compute(f.ctx, f.run(hr.Date(2027, 2, 1), hr.Date(2027, 2, 28)).ID)
	f.ok(err)
	if feb.EmployeeCount != 0 {
		t.Fatalf("February regular run includes the leaver: %+v", feb)
	}

	// Reversing the settlement gives the loan and the employee back.
	rev, err := f.svc.Reverse(f.ctx, fin.ID, time.Time{})
	f.ok(err)
	debit, credit = f.journalTotals(rev.ReversalJournalID)
	eq(t, "reversal debit", debit, "17500")
	eq(t, "reversal credit", credit, "17500")
	got, err = f.svc.GetLoan(f.ctx, loan.ID)
	f.ok(err)
	if got.Status != "active" {
		t.Fatalf("loan after reversal: %+v", got)
	}
	eq(t, "outstanding after reversal", got.Outstanding, "9000")
	eq(t, "staff advances after reversal", f.roleBalance(acct.RoleStaffAdvances), "9000")
	emp, err = f.hr.GetEmployee(f.ctx, e.ID)
	f.ok(err)
	if emp.Status != "on_notice" {
		t.Fatalf("employee status after reversal %s", emp.Status)
	}
}

// TestSalaryRevisionArrears revises a salary back-dated into posted months and pays the difference.
func TestSalaryRevisionArrears(t *testing.T) {
	f := setup(t)
	st := f.simple()
	e := f.employee("Revised", uuid.Nil, hr.Date(2025, 1, 1), "monthly")
	f.salary(e.ID, st, hr.Date(2025, 1, 1), "0", map[string]string{"BASIC": "31000"})
	f.attendance(e.ID, 2026, 11, map[int]string{10: "absent"}, nil, nil)
	f.attendance(e.ID, 2026, 12, nil, nil, nil)
	nov := f.through(f.run(hr.Date(2026, 11, 1), hr.Date(2026, 11, 30)))
	eq(t, "November net", nov.Net, "29966.67") // 31,000 − 31,000 ÷ 30
	f.through(f.run(dec1(1), dec1(31)))

	revise := SalaryInput{CompanyID: f.company, EmployeeID: e.ID, StructureID: st, EffectiveFrom: hr.Date(2026, 11, 16),
		Values: map[string]decimal.Decimal{"BASIC": dd("37200")}, Reason: "Promotion"}
	// A salary that exists is never overwritten directly: it is revised, and someone else approves.
	_, err := f.svc.SetSalary(f.ctx, revise)
	f.fails(err, "revision_needs_approval")
	revise.ArrearsPayDate = dec1(31)
	_, err = f.svc.SetSalary(f.ctx, revise)
	f.fails(err, "arrears_on_revision_only")
	_, err = f.svc.ProposeSalary(f.ctx, revise)
	f.fails(err, "period_paid") // December is posted: arrears cannot be paid in it
	revise.ArrearsPayDate = time.Time{}
	_, err = f.svc.ProposeSalary(f.ctx, revise)
	f.fails(err, "arrears_pay_date_required") // November and December are posted

	revise.ArrearsPayDate = hr.Date(2027, 1, 31)
	rev, err := f.svc.ProposeSalary(f.ctx, revise)
	f.ok(err)
	if rev.Status != RevisionPending || rev.Arrears != nil || rev.ProposedBy == nil {
		t.Fatalf("proposed revision: %+v", rev)
	}
	if n := f.count(`SELECT count(*) FROM payroll.employee_salaries WHERE employee_id = $1`, e.ID); n != 1 {
		t.Fatalf("%d salaries before approval, want 1: a proposal changes nothing", n)
	}
	_, err = f.svc.DecideSalary(f.ctx, rev.ID, true, "")
	f.fails(err, "self_approval")

	// November: (6,200 − (1,240 − 1,033.33)) × 15 ÷ 30 days from the 16th = 2,996.67;
	// December: 6,200. Total 9,196.67.
	rev, err = f.svc.DecideSalary(f.checker, rev.ID, true, "Approved by the HR head")
	f.ok(err)
	if rev.Status != RevisionApproved || rev.Arrears == nil || rev.DecidedBy == nil || *rev.DecidedBy != f.checkerID {
		t.Fatalf("approved revision: %+v", rev)
	}
	eq(t, "arrears", *rev.Arrears, "9196.67")
	_, err = f.svc.DecideSalary(f.checker, rev.ID, false, "")
	f.fails(err, "bad_status")

	// Salary history, latest first, one row per page.
	hist, err := f.svc.SalaryHistory(f.ctx, f.company, e.ID, time.Time{}, 1)
	f.ok(err)
	if len(hist) != 1 || !hist[0].EffectiveFrom.Equal(hr.Date(2026, 11, 16)) || hist[0].RevisionID == nil || *hist[0].RevisionID != rev.ID ||
		hist[0].ApprovedBy == nil || *hist[0].ApprovedBy != f.checkerID {
		t.Fatalf("salary history page 1: %+v", hist)
	}
	eq(t, "revised basic in history", hist[0].Values["BASIC"], "37200")
	hist, err = f.svc.SalaryHistory(f.ctx, f.company, e.ID, hist[0].EffectiveFrom, 1)
	f.ok(err)
	if len(hist) != 1 || !hist[0].EffectiveFrom.Equal(hr.Date(2025, 1, 1)) || hist[0].RevisionID != nil {
		t.Fatalf("salary history page 2: %+v", hist)
	}
	hist, err = f.svc.SalaryHistory(f.ctx, f.company, e.ID, hist[0].EffectiveFrom, 1)
	f.ok(err)
	if len(hist) != 0 {
		t.Fatalf("salary history page 3: %+v", hist)
	}

	f.attendance(e.ID, 2027, 1, nil, nil, nil)
	jan := f.through(f.run(hr.Date(2027, 1, 1), hr.Date(2027, 1, 31)))
	p, l := f.slip(jan.ID, e.ID)
	eq(t, "January basic at the new rate", l["BASIC"], "37200")
	eq(t, "January arrears", l["ARREARS"], "9196.67")
	eq(t, "January net", p.Net, "46396.67")
	if n := f.count(`SELECT count(*) FROM core.outbox WHERE aggregate_id = $1 AND event_type = 'payroll.salary.revised'`, e.ID); n != 2 {
		t.Fatalf("%d salary events, want 2 (assignment and revision)", n)
	}
}

// TestPayslipAccess checks self-service, permissions and the company boundary on payslips and loans.
func TestPayslipAccess(t *testing.T) {
	f := setup(t)
	st := f.simple()
	uid, staff := f.user() // no payroll permission at all
	me, err := f.hr.CreateEmployee(f.ctx, hr.EmployeeInput{CompanyID: f.company, Name: "Self", JoinDate: hr.Date(2025, 1, 1), PayGroupID: f.group, UserID: uid})
	f.ok(err)
	other := f.employee("Other", uuid.Nil, hr.Date(2025, 1, 1), "monthly")
	for _, x := range []uuid.UUID{me.ID, other.ID} {
		f.salary(x, st, hr.Date(2025, 1, 1), "0", map[string]string{"BASIC": "31000"})
		f.attendance(x, 2026, 12, nil, nil, nil)
	}
	run := f.run(dec1(1), dec1(31))
	_, err = f.svc.Compute(f.ctx, run.ID)
	f.ok(err)
	mine, _ := f.slip(run.ID, me.ID)
	theirs, _ := f.slip(run.ID, other.ID)

	_, err = f.svc.GetPayslip(staff, mine.ID)
	f.fails(err, "not_found") // not approved yet
	f.ok(f.svc.Approve(f.checker, run.ID))
	got, err := f.svc.GetPayslip(staff, mine.ID)
	f.ok(err)
	eq(t, "own payslip net", got.Net, "31000")
	if len(got.Lines) == 0 {
		t.Fatal("own payslip has no lines")
	}
	_, err = f.svc.GetPayslip(staff, theirs.ID)
	f.fails(err, "forbidden")
	_, err = f.svc.GetPayslip(staff, ids.New())
	f.fails(err, "forbidden") // a missing payslip looks the same as someone else's
	_, err = f.svc.EmployeePayslip(staff, run.ID, other.ID)
	f.fails(err, "forbidden")
	_, err = f.svc.ListPayslips(staff, run.ID, "", 10)
	f.fails(err, "forbidden")
	_, err = f.svc.GetRun(staff, run.ID)
	f.fails(err, "forbidden")
	_, err = f.svc.Post(staff, run.ID)
	f.fails(err, "forbidden")
	_, err = f.svc.BankFile(staff, run.ID)
	f.fails(err, "forbidden")

	_, officer := f.user(PermPayslipView)
	_, err = f.svc.GetPayslip(officer, theirs.ID)
	f.ok(err)
	_, err = f.svc.Post(officer, run.ID)
	f.fails(err, "forbidden")

	// Loans: an employee sees their own, not a colleague's.
	myLoan, err := f.svc.DisburseLoan(f.ctx, LoanInput{CompanyID: f.company, EmployeeID: me.ID, Kind: "advance", Principal: dd("3000"), Date: dec1(5), Method: "cash", StartPeriod: hr.Date(2027, 3, 1)})
	f.ok(err)
	theirLoan, err := f.svc.DisburseLoan(f.ctx, LoanInput{CompanyID: f.company, EmployeeID: other.ID, Kind: "advance", Principal: dd("3000"), Date: dec1(5), Method: "cash", StartPeriod: hr.Date(2027, 3, 1)})
	f.ok(err)
	_, err = f.svc.GetLoan(staff, myLoan.ID)
	f.ok(err)
	_, err = f.svc.GetLoan(staff, theirLoan.ID)
	f.fails(err, "forbidden")
	_, err = f.svc.GetLoan(staff, ids.New())
	f.fails(err, "forbidden")

	// A caller working in another company of the tenant reaches nothing of this one, even with every permission.
	elsewhere := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, CompanyID: ids.New(), UserID: ids.New()})
	_, err = f.svc.GetRun(elsewhere, run.ID)
	f.fails(err, "not_found")
	_, err = f.svc.Post(elsewhere, run.ID)
	f.fails(err, "not_found")
	_, err = f.svc.GetPayslip(elsewhere, theirs.ID)
	f.fails(err, "not_found")
	_, err = f.svc.GetLoan(elsewhere, theirLoan.ID)
	f.fails(err, "not_found")
	_, err = f.hr.GetEmployee(elsewhere, other.ID)
	f.fails(err, "not_found")
}

// TestHTTPRoutes checks the route guards, the company header rule, cursor paging and no-store.
func TestHTTPRoutes(t *testing.T) {
	f := setup(t)
	h := f.svc.Routes()
	do := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	body := func(from, to string) string {
		return `{"pay_group_id":"` + f.group.String() + `","period_start":"` + from + `T00:00:00Z","period_end":"` + to + `T00:00:00Z"}`
	}
	_, viewer := f.user(PermRunView)
	if w := do(viewer, http.MethodPost, "/runs", body("2026-12-01", "2026-12-31")); w.Code != http.StatusForbidden {
		t.Fatalf("create without permission: %d %s", w.Code, w.Body)
	}
	noCompany := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.tenant, UserID: ids.New()})
	if w := do(noCompany, http.MethodGet, "/runs", ""); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "company_required") {
		t.Fatalf("no company: %d %s", w.Code, w.Body)
	}
	for _, p := range [][2]string{{"2026-12-01", "2026-12-31"}, {"2027-01-01", "2027-01-31"}} {
		if w := do(f.ctx, http.MethodPost, "/runs", body(p[0], p[1])); w.Code != http.StatusCreated {
			t.Fatalf("create run: %d %s", w.Code, w.Body)
		}
	}
	if w := do(f.ctx, http.MethodPost, "/runs", `{"pay_group_id":"`+f.group.String()+`","surprise":1}`); w.Code != http.StatusBadRequest && w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown field accepted: %d %s", w.Code, w.Body)
	}
	type page struct {
		Items      []Run  `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	w := do(viewer, http.MethodGet, "/runs?limit=1", "")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list runs: %d %v %s", w.Code, w.Header(), w.Body)
	}
	var p1, p2 page
	f.ok(json.Unmarshal(w.Body.Bytes(), &p1))
	if len(p1.Items) != 1 || p1.NextCursor == "" || p1.Items[0].PeriodStart.Month() != time.January {
		t.Fatalf("first page: %+v", p1)
	}
	w = do(viewer, http.MethodGet, "/runs?limit=1&cursor="+p1.NextCursor, "")
	f.ok(json.Unmarshal(w.Body.Bytes(), &p2))
	if len(p2.Items) != 1 || p2.Items[0].PeriodStart.Month() != time.December {
		t.Fatalf("second page: %+v", p2)
	}
	if w := do(viewer, http.MethodGet, "/runs?cursor=garbage", ""); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad cursor: %d", w.Code)
	}
	if w := do(viewer, http.MethodPost, "/runs/"+p1.Items[0].ID.String()+"/compute", ""); w.Code != http.StatusForbidden {
		t.Fatalf("compute without permission: %d", w.Code)
	}
	if w := do(f.ctx, http.MethodPost, "/runs/"+p1.Items[0].ID.String()+"/compute", ""); w.Code != http.StatusOK {
		t.Fatalf("compute: %d %s", w.Code, w.Body)
	}
	if w := do(viewer, http.MethodGet, "/payslips/"+ids.New().String(), ""); w.Code != http.StatusForbidden {
		t.Fatalf("payslip probe: %d", w.Code)
	}
}

// TestRun5000Employees times a run of 5,000 monthly employees (155,000 attendance days, 45,000
// payslip lines) from compute to payment. Skipped with -short.
func TestRun5000Employees(t *testing.T) {
	if testing.Short() {
		t.Skip("5,000-employee timing test: run without -short")
	}
	const n = 5000
	f := setup(t)
	comps := saraComponents()
	f.components(comps...)
	st := f.structure("STAFF", comps...)
	f.ok(f.svc.SetTaxSlabs(f.ctx, f.company, "PK", 2027, pkSlabs))

	start := time.Now()
	ctx, seed := context.Background(), f.tenant.String()
	// Set-based inserts through the owner pool (the tenant is given explicitly); ids are derived
	// from the row number so the statements can refer to each other's rows.
	base := []any{f.tenant, f.company, n, seed}
	for _, s := range []struct {
		q     string
		extra any
	}{
		{`INSERT INTO core.parties (id, tenant_id, company_id, code, name, kind, is_employee)
		  SELECT md5('p' || $4 || i)::uuid, $1, $2, 'EMP-B' || lpad(i::text, 6, '0'), 'Bulk Employee ' || i, 'person', true FROM generate_series(1, $3::int) i`, nil},
		{`INSERT INTO hr.employees (id, tenant_id, company_id, party_id, employee_no, join_date, pay_type, pay_group_id, bank)
		  SELECT md5('e' || $4 || i)::uuid, $1, $2, md5('p' || $4 || i)::uuid, 'B' || lpad(i::text, 6, '0'), DATE '2025-01-01', 'monthly', $5,
		         jsonb_build_object('bank_name', 'HBL', 'account_no', lpad(i::text, 10, '0'))
		  FROM generate_series(1, $3::int) i`, f.group},
		{`INSERT INTO payroll.employee_salaries (id, tenant_id, company_id, employee_id, structure_id, effective_from, "values")
		  SELECT md5('s' || $4 || i)::uuid, $1, $2, md5('e' || $4 || i)::uuid, $5, DATE '2025-01-01', '{"BASIC":"50000","OTHER_ANNUAL_INCOME":"335219.61"}'
		  FROM generate_series(1, $3::int) i`, st},
		{`INSERT INTO hr.attendance_days (tenant_id, company_id, employee_id, work_date, worked_minutes, status)
		  SELECT $1, $2, md5('e' || $4 || i)::uuid, d::date, CASE WHEN extract(isodow FROM d) = 7 THEN 0 ELSE 480 END,
		         CASE WHEN extract(isodow FROM d) = 7 THEN 'weekly_off' ELSE 'present' END
		  FROM generate_series(1, $3::int) i CROSS JOIN generate_series(DATE '2026-12-01', DATE '2026-12-31', interval '1 day') d`, nil},
	} {
		args := base
		if s.extra != nil {
			args = append(append([]any{}, base...), s.extra)
		}
		if _, err := f.db.Owner.Exec(ctx, s.q, args...); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("set-up: %d employees, %d attendance days in %s", n, n*31, time.Since(start).Round(time.Millisecond))

	run := f.run(dec1(1), dec1(31))
	t0 := time.Now()
	computed, err := f.svc.Compute(f.ctx, run.ID)
	computeTime := time.Since(t0)
	f.ok(err)
	if computed.EmployeeCount != n || computed.ErrorCount != 0 {
		t.Fatalf("computed run: %+v", computed)
	}
	// Each employee: 77,500 gross; PF 4,165, EOBI 370, tax 1,984 (877,719.61 projected → 13,885.98 ÷ 7); net 70,981.
	eq(t, "gross", computed.Gross, "387500000")
	eq(t, "deductions", computed.Deductions, "32595000")
	eq(t, "employer contributions", computed.EmployerContributions, "30075000")
	eq(t, "net", computed.Net, "354905000")
	f.ok(f.svc.Approve(f.checker, run.ID))
	t1 := time.Now()
	posted, err := f.svc.Post(f.poster, run.ID)
	postTime := time.Since(t1)
	f.ok(err)
	debit, credit := f.journalTotals(posted.JournalID)
	eq(t, "journal debit", debit, "417575000")
	eq(t, "journal credit", credit, "417575000")
	t2 := time.Now()
	file, err := f.svc.BankFile(f.ctx, run.ID)
	f.ok(err)
	fileTime := time.Since(t2)
	if lines := strings.Count(string(file), "\n"); lines != n+1 {
		t.Fatalf("bank file has %d lines", lines)
	}
	t3 := time.Now()
	paid, err := f.svc.Pay(f.ctx, run.ID, "bank", time.Time{})
	payTime := time.Since(t3)
	f.ok(err)
	debit, credit = f.journalTotals(paid.PaymentJournalID)
	eq(t, "payment debit", debit, "354905000")
	eq(t, "payment credit", credit, "354905000")
	t.Logf("5,000 employees: compute %s, post %s, bank file %s, pay %s",
		computeTime.Round(time.Millisecond), postTime.Round(time.Millisecond), fileTime.Round(time.Millisecond), payTime.Round(time.Millisecond))
	if computeTime > 2*time.Minute {
		t.Errorf("compute took %s for %d employees", computeTime, n)
	}
}
