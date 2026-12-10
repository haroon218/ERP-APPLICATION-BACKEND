package sales_test

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// widget is a simple item: 100 in stock at 60 each, sale price 100.
func widget(f *testkit.Fixture) inventory.Item {
	it := f.Item(inventory.ItemInput{Name: "Widget", SalePrice: d("100")})
	f.Stock(it.ID, uuid.Nil, d("100"), dec.Zero, d("6000"))
	return it
}

func TestCreditLimitBlock(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	zed := f.Customer("Zed", d("5000"), 30)
	setCreditPolicy(f, zed, "block")
	s := svc(f)
	in := sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, CustomerID: zed, Date: testkit.Day(2),
		Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("60")}}}

	_, err := s.CreateSale(f.Ctx, in)
	wantCode(t, err, "credit_limit_exceeded")
	eq(t, "stock untouched", f.StockQty(w.ID), "100")
	eq(t, "no debt", f.PartyBalance(zed, "ar"), "0")
	f.AssertInvariants()

	// Paying enough up front keeps the balance within the limit.
	r := sell(t, f, s, sales.SaleInput{CustomerID: zed, Date: testkit.Day(2), Lines: in.Lines, Payments: cash("1000")})
	eq(t, "credit", r.Credit, "5000")

	// Over the limit with an override: a user without the permission is refused, one with it passes.
	clerk := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{sales.PermSellOnCredit: true}})
	in.Lines[0].Qty, in.OverrideCredit = d("1"), true
	_, err = s.CreateSale(clerk, in)
	wantCode(t, err, "forbidden")
	r = sell(t, f, s, in)
	if len(r.Warnings) == 0 || r.Warnings[0] != "credit_limit_exceeded" {
		t.Errorf("warnings %v", r.Warnings)
	}

	// A user who may not sell on credit cannot leave anything unpaid.
	cashier := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID, Permissions: map[string]bool{}})
	in.OverrideCredit = false
	_, err = s.CreateSale(cashier, in)
	wantCode(t, err, "forbidden")
	f.AssertInvariants()
}

func TestCreditOverdueBlock(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	c := f.Customer("Late Payer", d("100000"), 10)
	setCreditPolicy(f, c, "block")
	s := svc(f)
	sell(t, f, s, sales.SaleInput{CustomerID: c, Date: testkit.Day(1), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	// Day 12: the first bill (due day 11) is overdue, so another credit sale is blocked.
	_, err := s.CreateSale(f.Ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, CustomerID: c, Date: testkit.Day(12),
		Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	wantCode(t, err, "credit_overdue")
	// A cash sale to the same customer is fine.
	sell(t, f, s, sales.SaleInput{CustomerID: c, Date: testkit.Day(12), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}, Payments: cash("100")})
	eq(t, "balance", f.PartyBalance(c, "ar"), "100")
}

func TestWalkInMustPayInFull(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	_, err := svc(f).CreateSale(f.Ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2),
		Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}, Payments: cash("50")})
	wantCode(t, err, "walkin_must_pay_in_full")
	eq(t, "stock untouched", f.StockQty(w.ID), "100")
	f.AssertInvariants()

	// Split tender: cash and card.
	r := sell(t, f, svc(f), sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("3")}},
		Payments: []sales.Tender{{Method: "cash", Amount: d("100")}, {Method: "card"}}})
	eq(t, "paid", r.Paid, "300")
	eq(t, "cash", f.AccountBalance("1100"), "100100")
	eq(t, "card clearing", f.AccountBalance("1210"), "200")
}

func TestAdvanceAndCreditNoteAutoApplied(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	hina := f.Customer("Hina", dec.Zero, 30)
	s := svc(f)

	adv := must(s.ReceivePayment(f.Ctx, sales.ReceiptInput{CompanyID: f.CompanyID, CustomerID: hina, Date: testkit.Day(1), Method: "cash", Amount: d("5000")}))
	f.AssertInvariants()
	eq(t, "advance", adv.Unallocated, "5000")
	eq(t, "customer advances", f.AccountBalance("2120"), "-5000")

	r := sell(t, f, s, sales.SaleInput{CustomerID: hina, Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("30")}}})
	eq(t, "paid from advance", r.Paid, "3000")
	eq(t, "credit", r.Credit, "0")
	eq(t, "balance", f.PartyBalance(hina, "ar"), "-2000")
	eq(t, "advances left", f.AccountBalance("2120"), "-2000")

	// A return beyond what is owed on the invoice stays on the account as a credit note…
	ret := must(s.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: r.ID, Date: testkit.Day(3),
		Lines: []sales.ReturnLine{{InvoiceLineID: r.Lines[0].ID, Qty: d("10")}}}))
	f.AssertInvariants()
	eq(t, "kept", ret.CreditKept, "1000")
	eq(t, "balance after return", f.PartyBalance(hina, "ar"), "-3000")

	// …and the next sale uses the credit note, then the advance.
	r2 := sell(t, f, s, sales.SaleInput{CustomerID: hina, Date: testkit.Day(4), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("35")}}})
	eq(t, "paid", r2.Paid, "3000")
	eq(t, "credit", r2.Credit, "500")
	eq(t, "balance", f.PartyBalance(hina, "ar"), "500")
	eq(t, "advances used up", f.AccountBalance("2120"), "0")
	if n := count(t, f, `SELECT count(*) FROM sales.invoice_payments WHERE invoice_id = $1 AND method IN ('credit_note', 'advance')`, r2.ID); n != 2 {
		t.Errorf("invoice payments from credits %d", n)
	}
}

func TestInstallmentsAndLateFee(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	k := f.Customer("Kamran", dec.Zero, 0)
	s := svc(f)

	r := sell(t, f, s, sales.SaleInput{CustomerID: k, Date: testkit.Day(1), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("90")}},
		Installments: &sales.InstallmentInput{Frequency: "monthly", Count: 3, LateFee: d("200")}})
	if r.PlanID == uuid.Nil {
		t.Fatal("no installment plan")
	}
	plan := must(s.Installments(f.Ctx, r.ID, testkit.Day(1)))
	if len(plan.Installments) != 3 {
		t.Fatalf("installments %d", len(plan.Installments))
	}
	for i, want := range []string{"2027-02-01", "2027-03-01", "2027-04-01"} {
		eq(t, "installment amount", plan.Installments[i].Amount, "3000")
		if plan.Installments[i].DueDate.Format("2006-01-02") != want {
			t.Errorf("installment %d due %s", i+1, plan.Installments[i].DueDate.Format("2006-01-02"))
		}
	}
	plan = must(s.Installments(f.Ctx, r.ID, testkit.Day(40)))
	if plan.Installments[0].Status != "overdue" || plan.Installments[1].Status != "pending" {
		t.Errorf("statuses %s %s", plan.Installments[0].Status, plan.Installments[1].Status)
	}

	_, err := s.ChargeLateFee(f.Ctx, plan.Installments[1].ID, testkit.Day(40))
	wantCode(t, err, "not_overdue")
	fee := must(s.ChargeLateFee(f.Ctx, plan.Installments[0].ID, testkit.Day(40)))
	f.AssertInvariants()
	eq(t, "fee", fee.Amount, "200")
	eq(t, "late fee income", f.AccountBalance("4200"), "-200")
	eq(t, "balance", f.PartyBalance(k, "ar"), "9200")
	_, err = s.ChargeLateFee(f.Ctx, plan.Installments[0].ID, testkit.Day(41))
	wantCode(t, err, "late_fee_already_charged")
	if fees := must(s.ChargeLateFees(f.Ctx, f.CompanyID, testkit.Day(41))); len(fees) != 0 {
		t.Errorf("late fee charged twice: %d", len(fees))
	}
	eq(t, "late fee income unchanged", f.AccountBalance("4200"), "-200")

	must(s.ReceivePayment(f.Ctx, sales.ReceiptInput{CompanyID: f.CompanyID, CustomerID: k, Date: testkit.Day(41), Method: "cash", Amount: d("3000")}))
	f.AssertInvariants()
	plan = must(s.Installments(f.Ctx, r.ID, testkit.Day(41)))
	if plan.Installments[0].Status != "paid" {
		t.Errorf("installment 1 is %s", plan.Installments[0].Status)
	}
	eq(t, "balance after payment", f.PartyBalance(k, "ar"), "6200")

	// The daily job charges installment 2 once it is overdue, and only once.
	fees := must(s.ChargeLateFees(f.Ctx, f.CompanyID, testkit.Day(70)))
	if len(fees) != 1 {
		t.Fatalf("fees charged %d", len(fees))
	}
	f.AssertInvariants()
	if fees = must(s.ChargeLateFees(f.Ctx, f.CompanyID, testkit.Day(71))); len(fees) != 0 {
		t.Errorf("charged again: %d", len(fees))
	}
	eq(t, "late fee income", f.AccountBalance("4200"), "-400")

	// An uneven split: the last installment takes the rounding remainder.
	r3 := sell(t, f, s, sales.SaleInput{CustomerID: k, Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("100")}}, NoAutoApply: true})
	pr := must(s.CreateInstallmentPlan(f.Ctx, sales.InstallmentInput{CompanyID: f.CompanyID, InvoiceID: r3.ID, Frequency: "weekly", Count: 3}))
	f.AssertInvariants()
	eq(t, "inst 1", pr.Installments[0].Amount, "33.33")
	eq(t, "inst 2", pr.Installments[1].Amount, "33.33")
	eq(t, "inst 3", pr.Installments[2].Amount, "33.34")
	_, err = s.CreateInstallmentPlan(f.Ctx, sales.InstallmentInput{CompanyID: f.CompanyID, InvoiceID: r3.ID, Count: 2})
	wantCode(t, err, "plan_exists")
}

func TestWriteOffAndReminders(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	c := f.Customer("Gone", dec.Zero, 0)
	s := svc(f)
	sell(t, f, s, sales.SaleInput{CustomerID: c, Date: testkit.Day(1), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("25")}}})

	id := must(s.AddReminder(f.Ctx, sales.ReminderInput{CompanyID: f.CompanyID, PartyID: c, Channel: "whatsapp", Note: "Promised Friday", NextFollowUp: testkit.Day(5)}))
	rem := must(s.ListReminders(f.Ctx, f.CompanyID, c))
	if len(rem) != 1 || rem[0].ID != id || rem[0].Channel != "whatsapp" {
		t.Fatalf("reminders %+v", rem)
	}

	_, err := s.WriteOff(f.Ctx, sales.WriteOffInput{CompanyID: f.CompanyID, CustomerID: c, Date: testkit.Day(90), Amount: d("3000")})
	wantCode(t, err, "over_write_off")
	wo := must(s.WriteOff(f.Ctx, sales.WriteOffInput{CompanyID: f.CompanyID, CustomerID: c, Date: testkit.Day(90), Reason: "Moved away"}))
	f.AssertInvariants()
	eq(t, "written off", wo.Amount, "2500")
	eq(t, "bad debts", f.AccountBalance("6300"), "2500")
	eq(t, "balance", f.PartyBalance(c, "ar"), "0")
}

func TestCancelInvoice(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	c := f.Customer("Oops", dec.Zero, 0)
	s := svc(f)

	walk := sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("10")}}, Payments: cash("1000")})
	credit := sell(t, f, s, sales.SaleInput{CustomerID: c, Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("5")}}})
	paid := sell(t, f, s, sales.SaleInput{CustomerID: c, Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}, Payments: cash("100")})

	for _, id := range []uuid.UUID{walk.ID, credit.ID} {
		if err := s.CancelInvoice(f.Ctx, sales.CancelInput{CompanyID: f.CompanyID, InvoiceID: id, Reason: "entered twice"}); err != nil {
			t.Fatal(err)
		}
		f.AssertInvariants()
	}
	wantCode(t, s.CancelInvoice(f.Ctx, sales.CancelInput{CompanyID: f.CompanyID, InvoiceID: walk.ID}), "invoice_not_posted")
	wantCode(t, s.CancelInvoice(f.Ctx, sales.CancelInput{CompanyID: f.CompanyID, InvoiceID: paid.ID}), "invoice_settled")

	eq(t, "stock", f.StockQty(w.ID), "99")
	eq(t, "value", f.StockValue(w.ID), "5940")
	eq(t, "cash", f.AccountBalance("1100"), "100100")
	eq(t, "sales", f.AccountBalance("4100"), "-100")
	eq(t, "customer", f.PartyBalance(c, "ar"), "0")
	rows := must(s.ProfitByInvoice(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID}))
	if len(rows) != 1 || rows[0].InvoiceID != paid.ID {
		t.Fatalf("profit should only list the live invoice: %+v", rows)
	}
	eq(t, "profit", rows[0].Profit, "40")
}

func TestConcurrentSalesNeverOversell(t *testing.T) {
	f := testkit.StandardCompany(t)
	it := f.Item(inventory.ItemInput{Name: "Last units", SalePrice: d("10")})
	f.Stock(it.ID, uuid.Nil, d("10"), dec.Zero, d("50"))
	s := svc(f)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, short := 0, 0
	for i := 0; i < 14; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.CreateSale(f.Ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Kind: "pos", Date: testkit.Day(2),
				Lines: []sales.SaleLine{{ItemID: it.ID, Qty: d("1")}}, Payments: cash("10")})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
			} else if code := errCode(err); code == "insufficient_stock" {
				short++
			} else {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 10 || short != 4 {
		t.Errorf("ok %d short %d, want 10 and 4", ok, short)
	}
	eq(t, "stock", f.StockQty(it.ID), "0")
	eq(t, "value", f.StockValue(it.ID), "0")
	eq(t, "cash", f.AccountBalance("1100"), "100100")
	f.AssertInvariants()
}

func TestOfflineReplayIsIdempotent(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	s := svc(f)
	in := sales.SaleInput{Kind: "pos", Date: testkit.Day(2), ClientUUID: uuid.New(), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("2")}}, Payments: cash("200")}
	first := sell(t, f, s, in)
	again := sell(t, f, s, in)
	if again.ID != first.ID || !again.Replayed {
		t.Fatalf("replay posted a second sale")
	}
	eq(t, "stock", f.StockQty(w.ID), "98")
	eq(t, "cash", f.AccountBalance("1100"), "100200")
}
