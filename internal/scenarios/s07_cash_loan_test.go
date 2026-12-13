package scenarios

import (
	"testing"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 7 — cash lent to a customer and recovered in four monthly installments.
func TestS07CashLoan(t *testing.T) {
	w := newWorld(t, testkit.Options{})
	f := w.f
	bilal := w.customer("Bilal", "0", 0)

	// Step 1, day 1: Lend Cash 10,000 from cash, 4 monthly installments of 2,500.
	loan := ok(w.sell.LendCash(f.Ctx, sales.LoanInput{CompanyID: f.CompanyID, PartyID: bilal, Date: testkit.Day(1), Principal: d("10000"),
		Method: "cash", Installments: 4, FirstDue: testkit.Day(31)}))
	w.check()
	if len(loan.Schedule) != 4 {
		t.Fatalf("schedule: %+v", loan.Schedule)
	}
	for i, due := range []string{"2027-01-31", "2027-02-28", "2027-03-31", "2027-04-30"} {
		w.eq("installment amount", loan.Schedule[i].Amount, "2500")
		if got := loan.Schedule[i].DueDate.Format("2006-01-02"); got != due {
			t.Errorf("installment %d due %s, want %s", i+1, got, due)
		}
	}
	w.eq("after 1: cash", w.acc("1100"), "90000")
	w.eq("after 1: loan balance", f.PartyBalance(bilal, "loan"), "10000")
	w.eq("after 1: loans receivable", w.acc("1310"), "10000")
	if got := ok(w.sell.GetLoan(f.Ctx, loan.ID)); got.PaidCount != 0 {
		t.Errorf("after 1: %d of 4 paid, want 0", got.PaidCount)
	}

	// Steps 2–5, days 31, 61, 91, 121: Receive Payment 2,500 cash, purpose loan repayment.
	repay := func(day int) {
		t.Helper()
		ok(w.sell.RepayLoan(f.Ctx, sales.LoanRepaymentInput{CompanyID: f.CompanyID, PartyID: bilal, Date: testkit.Day(day), Method: "cash", Amount: d("2500")}))
		w.check()
	}
	repay(31)
	repay(61)
	w.eq("after 3: cash", w.acc("1100"), "95000")
	w.eq("after 3: loan balance", f.PartyBalance(bilal, "loan"), "5000")
	if got := ok(w.sell.GetLoan(f.Ctx, loan.ID)); got.PaidCount != 2 {
		t.Errorf("after 3: %d of 4 paid, want 2", got.PaidCount)
	}
	w.eq("after 3: revenue", w.cr("4100"), "0")
	// Receive Payment shows the unpaid installments, oldest due first, apart from trade bills.
	out := ok(w.sell.Outstanding(f.Ctx, f.CompanyID, bilal, testkit.Day(61)))
	w.eq("after 3: outstanding loan", out.LoanBalance, "5000")
	if len(out.OpenItems) != 0 || len(out.LoanItems) != 2 {
		t.Fatalf("after 3: %d bills and %d installments open, want 0 and 2", len(out.OpenItems), len(out.LoanItems))
	}
	if got := out.LoanItems[0].DueDate.Format("2006-01-02"); got != "2027-03-31" {
		t.Errorf("oldest open installment due %s, want 2027-03-31", got)
	}
	w.eq("open installment", out.LoanItems[0].Open, "2500")
	if out.LoanItems[0].InstallmentNo != 3 || out.LoanItems[0].DocNo != loan.DocNo {
		t.Errorf("oldest open installment is %s no. %d, want %s no. 3", out.LoanItems[0].DocNo, out.LoanItems[0].InstallmentNo, loan.DocNo)
	}
	repay(91)
	repay(121)
	w.eq("after 5: cash", w.acc("1100"), "100000")
	w.eq("after 5: loan balance", f.PartyBalance(bilal, "loan"), "0")
	got := ok(w.sell.GetLoan(f.Ctx, loan.ID))
	if got.PaidCount != 4 {
		t.Errorf("after 5: %d of 4 paid, want 4", got.PaidCount)
	}
	w.eq("after 5: outstanding", got.Outstanding, "0")

	// Never in the P&L or sales; the trade balance stays 0.
	w.eq("revenue", w.cr("4100"), "0")
	w.eq("P&L", w.profitLoss().net, "0")
	w.eq("trade balance (ar)", f.PartyBalance(bilal, "ar"), "0")
	if n := w.count(`SELECT count(*) FROM sales.invoices WHERE company_id = $1`, f.CompanyID); n != 0 {
		t.Errorf("a loan must not create invoices, found %d", n)
	}

	// Money lent and recovered: lent 10,000, recovered 10,000, outstanding 0.
	sum := ok(w.sell.LoanSummary(f.Ctx, f.CompanyID, testkit.Day(1), testkit.Day(121), testkit.Day(121)))
	w.eq("lent", sum.Lent, "10000")
	w.eq("recovered", sum.Recovered, "10000")
	w.eq("outstanding", sum.Outstanding, "0")

	// Bilal's ledger on side loan: one loan and four repayments.
	if n := w.count(`SELECT count(*) FROM acct.party_ledger WHERE company_id = $1 AND party_id = $2 AND side = 'loan'`, f.CompanyID, bilal); n != 5 {
		t.Errorf("Bilal's loan ledger has %d rows, want 5", n)
	}
}
