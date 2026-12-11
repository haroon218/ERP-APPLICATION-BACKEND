package payroll

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// login creates a user of the fixture's tenant, for an employee's user_id.
func login(k *testkit.Fixture, email string) uuid.UUID {
	k.T.Helper()
	id := ids.New()
	k.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO core.users (id, tenant_id, email, password_hash, full_name) VALUES ($1, $2, $3, 'x', $4)`, id, k.TenantID, email, "Test "+email)
		return err
	})
	return id
}

// TestCommissionFromSales: the commission the sales module accrued (sales.commissions, net of
// returns) becomes COMMISSION_AMOUNT and the salesperson's net sales SALES_AMOUNT. A salesperson is
// matched to an employee by the employee's id or login. The commission component clears
// Commission Payable instead of expensing it twice (ADR-0025).
func TestCommissionFromSales(t *testing.T) {
	k, f := kit(t)
	ss := &sales.Service{Pool: k.Pool}
	widget := k.Item(inventory.ItemInput{Name: "Widget", SalePrice: dd("1000")})
	k.Stock(widget.ID, uuid.Nil, dd("100"), dec.Zero, dd("50000"))
	if _, err := ss.CreateCommissionRule(k.Ctx, sales.CommissionRuleInput{Name: "Everyone", Basis: "revenue", Rate: dd("5")}); err != nil {
		t.Fatal(err)
	}

	group := f.payGroup("MONTHLY", "monthly", Calendar{})
	retainer := c("RETAINER", KindEarning, CalcFixed, "", true, "", 1)
	commission := c("COMMISSION", KindEarning, CalcFormula, "COMMISSION_AMOUNT", true, "commission_payable", 2)
	incentive := c("INCENTIVE", KindEarning, CalcFormula, "round(SALES_AMOUNT * 0.01, 2)", true, "", 3)
	basic := c("BASIC", KindEarning, CalcFixed, "", true, "", 1)
	f.components(retainer, commission, incentive, basic)
	five := dd("5000")
	retainer.Default = &five
	comm := f.structure("COMM", retainer, commission, incentive)
	staff := f.structure("STAFF", basic, commission)

	kamran := f.employeeIn(group, "Kamran Commission", "commission")
	sanaUser := login(k, "sana@test.local")
	sana, err := f.hr.CreateEmployee(f.ctx, hr.EmployeeInput{CompanyID: f.company, Name: "Sana Staff", JoinDate: hr.Date(2025, 1, 1), PayGroupID: group, PayType: "monthly", UserID: sanaUser})
	f.ok(err)
	f.salary(kamran.ID, comm, hr.Date(2026, 12, 1), "0", nil)
	f.salary(sana.ID, staff, hr.Date(2026, 12, 1), "0", map[string]string{"BASIC": "40000"})

	sell := func(salesperson uuid.UUID, day int, qty string) sales.SaleResult {
		t.Helper()
		res, err := ss.CreateSale(k.Ctx, sales.SaleInput{CompanyID: k.CompanyID, WarehouseID: k.WarehouseID, SalespersonID: salesperson, Date: testkit.Day(day),
			Payments: []sales.Tender{{Method: "cash"}}, Lines: []sales.SaleLine{{ItemID: widget.ID, Qty: dd(qty)}}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	s1 := sell(kamran.ID, 5, "10") // 10,000: commission 500
	if _, err := ss.CreateReturn(k.Ctx, sales.ReturnInput{InvoiceID: s1.ID, Date: testkit.Day(8), RefundMethod: "cash",
		Lines: []sales.ReturnLine{{InvoiceLineID: s1.Lines[0].ID, Qty: dd("1")}}}); err != nil { // −1,000: −50
		t.Fatal(err)
	}
	sell(kamran.ID, 20, "4") // 4,000: 200
	sell(sanaUser, 21, "2")  // Sana's login: 2,000: 100
	sell(kamran.ID, 33, "3") // 2 February: 150, next month
	k.AssertInvariants()
	testkit.Eq(t, "6120 Sales Commission after the sales", k.AccountBalance("6120"), "900")
	testkit.Eq(t, "2250 Commission Payable after the sales", k.AccountBalance("2250"), "-900")

	run, err := f.runFor(group, testkit.Day(1), testkit.Day(31))
	f.ok(err)
	run = f.through(run)
	p, l := f.slip(run.ID, kamran.ID)
	if p.Vars["COMMISSION_AMOUNT"] != "650" || p.Vars["SALES_AMOUNT"] != "13000" {
		t.Fatalf("Kamran variables %v", p.Vars)
	}
	eq(t, "Kamran retainer", l["RETAINER"], "5000")
	eq(t, "Kamran commission", l["COMMISSION"], "650")
	eq(t, "Kamran incentive", l["INCENTIVE"], "130")
	eq(t, "Kamran net", p.Net, "5780")
	p, l = f.slip(run.ID, sana.ID)
	eq(t, "Sana commission (by login)", l["COMMISSION"], "100")
	eq(t, "Sana net", p.Net, "40100")

	dr, _ := f.journalRole(run.JournalID, "commission_payable")
	eq(t, "the run clears Commission Payable", dr, "750")
	dr, _ = f.journalRole(run.JournalID, acct.RoleSalaryExpense)
	eq(t, "salary expense", dr, "45130")
	_, cr := f.journalRole(run.JournalID, acct.RoleSalaryPayable)
	eq(t, "salary payable", cr, "45880")
	// January's commission is paid; February's sale is still owed. The expense was booked once.
	testkit.Eq(t, "2250 after payroll", k.AccountBalance("2250"), "-150")
	testkit.Eq(t, "6120 after payroll", k.AccountBalance("6120"), "900")
	k.AssertInvariants()

	// A manual input still adds to the variable (a correction the sales module does not know of).
	f.ok(f.svc.AddInput(f.ctx, InputEntry{CompanyID: f.company, EmployeeID: kamran.ID, Code: "COMMISSION_AMOUNT", Amount: dd("70"), Date: testkit.Day(40), Note: "Bulk order bonus"}))
	feb, err := f.runFor(group, testkit.Day(32), testkit.Day(59))
	f.ok(err)
	_, err = f.svc.Compute(f.ctx, feb.ID)
	f.ok(err)
	p, l = f.slip(feb.ID, kamran.ID)
	eq(t, "Kamran February commission", l["COMMISSION"], "220") // 150 + 70
	eq(t, "Kamran February incentive", l["INCENTIVE"], "30")
}

// TestPieceWorkFromProduction: a piece-rate employee named as the worker of a work-order operation
// (by employee id or login) is paid for the good output of each completion at their piece rate.
// Payroll records the piece work when it computes, once per completion and worker; a cancelled
// completion is dropped; a preview counts unrecorded output without saving it.
func TestPieceWorkFromProduction(t *testing.T) {
	k, f := kit(t)
	ms := &mfg.Service{Pool: k.Pool}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	flour := k.Item(inventory.ItemInput{Name: "Flour", Uom: "kg"})
	k.Stock(flour.ID, uuid.Nil, dd("100"), dec.Zero, dd("5000"))
	bread := k.Item(inventory.ItemInput{Name: "Bread", ItemType: "kit"})
	wc, err := ms.CreateWorkCenter(k.Ctx, mfg.WorkCenterInput{CompanyID: k.CompanyID, Code: "OVEN", Name: "Oven", LaborRate: dd("60")})
	must(err)
	routing, err := ms.CreateRouting(k.Ctx, mfg.RoutingInput{CompanyID: k.CompanyID, ItemID: bread.ID, Code: "R-BREAD",
		Operations: []mfg.RoutingOpInput{{WorkCenterID: wc, Description: "Bake", RunMinutesPerUnit: dd("10")}}})
	must(err)
	_, err = ms.CreateBom(k.Ctx, mfg.BomInput{CompanyID: k.CompanyID, ItemID: bread.ID, RoutingID: routing, Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: dd("2")}}})
	must(err)

	group := f.payGroup("MONTHLY", "monthly", Calendar{})
	piecePay := c("PIECE_PAY", KindEarning, CalcFormula, "PIECE_AMOUNT", true, acct.RoleWagesPayable, 1)
	basic := c("BASIC", KindEarning, CalcFixed, "", true, "", 1)
	f.components(piecePay, basic)
	piece := f.structure("PIECE", piecePay)
	staff := f.structure("STAFF", basic)
	pervaiz := f.employeeIn(group, "Pervaiz Piece", "piece_rate")
	nadiaUser := login(k, "nadia@test.local")
	nadia, err := f.hr.CreateEmployee(f.ctx, hr.EmployeeInput{CompanyID: f.company, Name: "Nadia Piece", JoinDate: hr.Date(2025, 1, 1), PayGroupID: group, PayType: "piece_rate", UserID: nadiaUser})
	f.ok(err)
	omar := f.employeeIn(group, "Omar Monthly", "monthly")
	f.salary(pervaiz.ID, piece, hr.Date(2026, 12, 1), "15", nil) // 15 a loaf
	f.salary(nadia.ID, piece, hr.Date(2026, 12, 1), "20", nil)
	f.salary(omar.ID, staff, hr.Date(2026, 12, 1), "0", map[string]string{"BASIC": "30000"})

	// produce makes a work order whose operation is done by worker and reports output on the days given.
	produce := func(worker uuid.UUID, qty string, outputs map[int]string) map[int]uuid.UUID {
		t.Helper()
		wo, err := ms.CreateWorkOrder(k.Ctx, mfg.WorkOrderInput{CompanyID: k.CompanyID, WarehouseID: k.WarehouseID, Date: testkit.Day(2), ItemID: bread.ID, Qty: dd(qty)})
		must(err)
		_, err = ms.ReleaseWorkOrder(k.Ctx, wo.ID)
		must(err)
		_, err = ms.RecordOperation(k.Ctx, mfg.OperationInput{WorkOrderID: wo.ID, Seq: wo.Operations[0].Seq, Minutes: dd("30"), WorkerID: worker})
		must(err)
		done := map[int]uuid.UUID{}
		for day, q := range outputs {
			res, err := ms.CompleteWorkOrder(k.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Date: testkit.Day(day), Qty: dd(q)})
			must(err)
			done[day] = res.ID
		}
		return done
	}
	wo1 := produce(pervaiz.ID, "10", map[int]string{3: "4", 4: "6"})
	produce(nadiaUser, "5", map[int]string{10: "5"}) // the operation names Nadia's login
	produce(omar.ID, "3", map[int]string{12: "3"})   // Omar is paid monthly: no piece work
	wo4 := produce(pervaiz.ID, "2", map[int]string{33: "2"})
	k.AssertInvariants()

	production := func() string {
		return f.scalar(`SELECT count(*) FROM payroll.piece_work WHERE company_id = $1 AND transformation_id IS NOT NULL`, f.company).String()
	}
	run, err := f.runFor(group, testkit.Day(1), testkit.Day(31))
	f.ok(err)
	_, err = f.svc.Compute(f.ctx, run.ID)
	f.ok(err)
	if n := production(); n != "3" {
		t.Fatalf("production piece work rows %s, want 3", n)
	}
	p, l := f.slip(run.ID, pervaiz.ID)
	if p.Vars["PIECES"] != "10" || p.Vars["PIECE_AMOUNT"] != "150" {
		t.Fatalf("Pervaiz variables %v", p.Vars)
	}
	eq(t, "Pervaiz piece pay", l["PIECE_PAY"], "150")
	p, l = f.slip(run.ID, nadia.ID)
	eq(t, "Nadia piece pay (by login)", l["PIECE_PAY"], "100")
	p, _ = f.slip(run.ID, omar.ID)
	if p.Vars["PIECES"] != "" {
		t.Fatalf("Omar has piece work: %v", p.Vars)
	}
	// Computing again records nothing twice.
	_, err = f.svc.Compute(f.ctx, run.ID)
	f.ok(err)
	if n := production(); n != "3" {
		t.Fatalf("after a second compute: %s rows", n)
	}

	// A completion cancelled before payroll is approved drops its piece work. (Work-order output is
	// corrected from the work order; the status is set directly here.)
	setStatus := func(id uuid.UUID, status string) {
		t.Helper()
		if _, err := k.Owner.Exec(context.Background(), `UPDATE mfg.transformations SET status = $2 WHERE id = $1`, id, status); err != nil {
			t.Fatal(err)
		}
	}
	setStatus(wo1[4], "cancelled")
	_, err = f.svc.Compute(f.ctx, run.ID)
	f.ok(err)
	_, l = f.slip(run.ID, pervaiz.ID)
	eq(t, "Pervaiz after the cancellation", l["PIECE_PAY"], "60")
	eq(t, "audited removal", f.scalar(`SELECT count(*) FROM audit.audit_log WHERE entity = 'payroll.piece_work' AND action = 'delete'`), "1")
	setStatus(wo1[4], "posted")
	_, err = f.svc.Compute(f.ctx, run.ID)
	f.ok(err)
	_, l = f.slip(run.ID, pervaiz.ID)
	eq(t, "Pervaiz with both completions", l["PIECE_PAY"], "150")

	run = f.through(run)
	dr, _ := f.journalRole(run.JournalID, acct.RoleWagesPayable)
	eq(t, "piece pay clears Wages Payable", dr, "250")
	dr, _ = f.journalRole(run.JournalID, acct.RoleSalaryExpense)
	eq(t, "salary expense", dr, "30000")
	k.AssertInvariants()
	if _, err := f.svc.AddPieceWork(f.ctx, PieceWorkInput{CompanyID: f.company, EmployeeID: pervaiz.ID, Date: testkit.Day(5), Qty: dd("1"), Rate: dd("15")}); apperr.Code(err) != "period_paid" {
		t.Fatalf("piece work in a paid period: got %v", err)
	}

	// February: the preview counts the unrecorded output of 2 February without recording it.
	pv, err := f.svc.PreviewStructure(f.ctx, PreviewInput{CompanyID: f.company, StructureID: piece, EmployeeID: pervaiz.ID, PeriodStart: testkit.Day(33)})
	f.ok(err)
	if !pv.Valid || pv.Slip == nil || pv.PeriodEnd == nil || !pv.PeriodEnd.Equal(hr.Date(2027, 2, 28)) {
		t.Fatalf("preview %+v", pv)
	}
	eq(t, "preview pieces", pv.Vars["PIECES"], "2")
	eq(t, "preview net", pv.Slip.Net, "30")
	if n := production(); n != "3" {
		t.Fatalf("the preview saved piece work: %s rows", n)
	}
	// Recorded by hand with its completion, it is not recorded again; twice is refused.
	pw := PieceWorkInput{CompanyID: f.company, EmployeeID: pervaiz.ID, Date: testkit.Day(33), ItemID: bread.ID, Qty: dd("2"), Rate: dd("15"), TransformationID: wo4[33]}
	_, err = f.svc.AddPieceWork(f.ctx, pw)
	f.ok(err)
	if _, err := f.svc.AddPieceWork(f.ctx, pw); apperr.Code(err) != "piece_work_recorded" {
		t.Fatalf("the same output twice: got %v", err)
	}
	feb, err := f.runFor(group, testkit.Day(32), testkit.Day(59))
	f.ok(err)
	_, err = f.svc.Compute(f.ctx, feb.ID)
	f.ok(err)
	_, l = f.slip(feb.ID, pervaiz.ID)
	eq(t, "Pervaiz February", l["PIECE_PAY"], "30")
	if n := production(); n != "4" {
		t.Fatalf("production rows after February %s, want 4", n)
	}
}
