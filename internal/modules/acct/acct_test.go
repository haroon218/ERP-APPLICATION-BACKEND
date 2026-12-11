package acct_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

var (
	eq  = testkit.Eq
	day = testkit.Day
)

func d(s string) dec.Decimal { return dec.S(s) }

func svc(f *testkit.Fixture) *acct.Service { return &acct.Service{Pool: f.Pool} }

// must returns v or panics, which fails the test with the error and a stack trace.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want error %s, got nil", code)
	}
	if got := apperr.Code(err); got != code {
		t.Fatalf("want error %s, got %s (%v)", code, got, err)
	}
}

// book is a tiny posting kit standing in for the purchase and sales modules: it writes the same
// stock moves, journals, party ledger rows and open items those modules write.
type book struct {
	t    *testing.T
	f    *testkit.Fixture
	item inventory.Item
}

func newBook(t *testing.T, f *testkit.Fixture) *book {
	it := f.Item(inventory.ItemInput{Code: "W1", Name: "Widget", Uom: "pcs", SalePrice: d("300")})
	return &book{t: t, f: f, item: it}
}

// buyOnCredit receives qty at price from the vendor: Dr Inventory / Cr AP.
func (b *book) buyOnCredit(vendor uuid.UUID, qty, price string, on, due int) {
	b.t.Helper()
	value := dec.Money(d(qty).Mul(d(price)))
	b.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		src := ids.New()
		if _, err := inventory.Post(ctx, tx, b.f.CompanyID, []inventory.Move{{
			Date: day(on), ItemID: b.item.ID, WarehouseID: b.f.WarehouseID, Qty: d(qty), Value: &value,
			MoveType: "purchase", SourceType: "purchase.vendor_bill", SourceID: src, PartyID: vendor,
		}}); err != nil {
			return err
		}
		j, err := acct.Post(ctx, tx, acct.Journal{CompanyID: b.f.CompanyID, Date: day(on), SourceType: "purchase.vendor_bill", SourceID: src,
			Lines: []acct.Line{acct.Dr(acct.RoleInventory, value).WithItem(b.item.ID, uuid.Nil), acct.Cr(acct.RoleAP, value).WithParty(vendor)}})
		if err != nil {
			return err
		}
		due := day(due)
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{CompanyID: b.f.CompanyID, PartyID: vendor, Side: acct.SideAP, Date: day(on), DueDate: &due,
			SourceType: "purchase.vendor_bill", SourceID: src, DocNo: "BILL-" + src.String()[30:], Credit: value, JournalID: j}); err != nil {
			return err
		}
		_, err = acct.AddOpenItem(ctx, tx, acct.OpenItem{CompanyID: b.f.CompanyID, PartyID: vendor, Side: acct.SideAP, SourceType: "purchase.vendor_bill",
			SourceID: src, DocNo: "BILL-" + src.String()[30:], Date: day(on), DueDate: due, Amount: value})
		return err
	})
}

// sell sells qty at price: on credit to a customer (Dr AR) or for cash to a walk-in (customer Nil,
// Dr Cash), with Dr COGS / Cr Inventory at the pool cost.
func (b *book) sell(customer uuid.UUID, qty, price string, on, due int) {
	b.t.Helper()
	total := dec.Money(d(qty).Mul(d(price)))
	b.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		src := ids.New()
		posted, err := inventory.Post(ctx, tx, b.f.CompanyID, []inventory.Move{{
			Date: day(on), ItemID: b.item.ID, WarehouseID: b.f.WarehouseID, Qty: d(qty).Neg(),
			MoveType: "sale", SourceType: "sales.invoice", SourceID: src, PartyID: customer,
		}})
		if err != nil {
			return err
		}
		cost := posted[0].Cost()
		debit := acct.Dr(acct.RoleCash, total)
		if customer != uuid.Nil {
			debit = acct.Dr(acct.RoleAR, total).WithParty(customer)
		}
		j, err := acct.Post(ctx, tx, acct.Journal{CompanyID: b.f.CompanyID, Date: day(on), SourceType: "sales.invoice", SourceID: src,
			Lines: []acct.Line{debit, acct.Cr(acct.RoleSales, total), acct.Dr(acct.RoleCOGS, cost), acct.Cr(acct.RoleInventory, cost).WithItem(b.item.ID, uuid.Nil)}})
		if err != nil || customer == uuid.Nil {
			return err
		}
		due := day(due)
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{CompanyID: b.f.CompanyID, PartyID: customer, Side: acct.SideAR, Date: day(on), DueDate: &due,
			SourceType: "sales.invoice", SourceID: src, DocNo: "INV-" + src.String()[30:], Debit: total, JournalID: j}); err != nil {
			return err
		}
		_, err = acct.AddOpenItem(ctx, tx, acct.OpenItem{CompanyID: b.f.CompanyID, PartyID: customer, Side: acct.SideAR, SourceType: "sales.invoice",
			SourceID: src, DocNo: "INV-" + src.String()[30:], Date: day(on), DueDate: due, Amount: total})
		return err
	})
}

// accountID returns an account id by code.
func accountID(t *testing.T, f *testkit.Fixture, code string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		id, err = acct.AccountByCode(ctx, tx, f.CompanyID, code)
		return err
	})
	return id
}

// --------------------------------------------------------------------------------------------

func TestStatementsAgreeAndBalance(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	b := newBook(t, f)
	vendor := f.Vendor("Vendor V")
	cust := f.Customer("Customer C", d("50000"), 5)

	b.buyOnCredit(vendor, "100", "250", 2, 32) // Inventory 25,000 / AP 25,000
	b.sell(cust, "30", "300", 5, 10)           // AR 9,000, COGS 7,500
	b.sell(uuid.Nil, "10", "300", 6, 6)        // Cash 3,000, COGS 2,500
	must(s.RecordExpense(f.Ctx, acct.ExpenseInput{CompanyID: f.CompanyID, Date: day(7), Method: "cash",
		Lines: []acct.ExpenseLine{{AccountCode: "6200", Amount: d("1500"), Memo: "January rent"}}}))
	rcv := must(s.Receive(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: cust, DocDate: acct.DateOf(day(8)), Method: "cash", Amount: d("4000"), AutoAllocate: "oldest_first"}))
	eq(t, "receipt allocated", rcv.Allocated, "4000")
	eq(t, "receipt unallocated", rcv.Unallocated, "0")
	eq(t, "customer balance after", rcv.BalanceAfter, "5000")
	pay := must(s.Pay(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: vendor, DocDate: acct.DateOf(day(9)), Method: "bank", Amount: d("10000")}))
	eq(t, "vendor still owed", pay.BalanceAfter, "15000")
	f.AssertInvariants()

	// February: one more expense, so January sits in gl_period_balances as a whole month.
	must(s.RecordExpense(f.Ctx, acct.ExpenseInput{CompanyID: f.CompanyID, Date: day(40), Method: "cash",
		Lines: []acct.ExpenseLine{{AccountCode: "6210", Amount: d("200")}}}))
	f.AssertInvariants()

	// P&L for January (whole month from the summary table).
	pl := must(s.ProfitLoss(f.Ctx, f.CompanyID, day(1), day(31)))
	eq(t, "revenue", pl.Revenue, "12000")
	eq(t, "net sales", pl.NetSales, "12000")
	eq(t, "cost of sales", pl.CostOfSales, "10000")
	eq(t, "gross profit", pl.GrossProfit, "2000")
	eq(t, "expenses", pl.Expenses, "1500")
	eq(t, "net profit", pl.NetProfit, "500")
	// A range with partial months at both ends (Jan 6 – Feb 9) reads the edges from the lines.
	pl2 := must(s.ProfitLoss(f.Ctx, f.CompanyID, day(6), day(40)))
	eq(t, "partial-range revenue", pl2.Revenue, "3000")
	eq(t, "partial-range COGS", pl2.CostOfSales, "2500")
	eq(t, "partial-range expenses", pl2.Expenses, "1700")
	eq(t, "partial-range net", pl2.NetProfit, "-1200")
	// Jan 1 – Feb 28 = whole months only.
	pl3 := must(s.ProfitLoss(f.Ctx, f.CompanyID, day(1), day(59)))
	eq(t, "two-month net", pl3.NetProfit, "300")

	// Trial balance as of Jan 31 from Jan 1.
	tb := must(s.TrialBalance(f.Ctx, f.CompanyID, day(1), day(31)))
	if !tb.Balanced {
		t.Fatalf("trial balance does not balance: %+v", tb.Totals)
	}
	eq(t, "TB closing debit", tb.Totals.ClosingDebit, "227000")
	eq(t, "TB closing credit", tb.Totals.ClosingCredit, "227000")
	// Every TB row equals a direct sum over the journal lines, for a range with partial months.
	tb2 := must(s.TrialBalance(f.Ctx, f.CompanyID, day(6), day(40)))
	if !tb2.Balanced {
		t.Fatalf("trial balance 2 does not balance: %+v", tb2.Totals)
	}
	for _, r := range tb2.Rows {
		var open, dr, cr dec.Decimal
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `
				SELECT coalesce(sum(debit - credit) FILTER (WHERE doc_date < $3), 0),
				       coalesce(sum(debit) FILTER (WHERE doc_date BETWEEN $3 AND $4), 0),
				       coalesce(sum(credit) FILTER (WHERE doc_date BETWEEN $3 AND $4), 0)
				FROM acct.journal_lines WHERE company_id = $1 AND account_id = $2`, f.CompanyID, r.AccountID, day(6), day(40)).Scan(&open, &dr, &cr)
		})
		eq(t, "TB opening "+r.Code, r.Opening, open.String())
		eq(t, "TB debit "+r.Code, r.Debit, dr.String())
		eq(t, "TB credit "+r.Code, r.Credit, cr.String())
	}

	// Balance sheet as of Jan 31.
	bs := must(s.BalanceSheet(f.Ctx, f.CompanyID, day(31)))
	if !bs.Balanced {
		t.Fatalf("balance sheet does not balance: assets %s, liabilities %s, equity %s", bs.TotalAssets, bs.TotalLiabilities, bs.TotalEquity)
	}
	eq(t, "total assets", bs.TotalAssets, "215500")
	eq(t, "total liabilities", bs.TotalLiabilities, "15000")
	eq(t, "total equity", bs.TotalEquity, "200500")
	eq(t, "profit for the year", bs.ProfitForYear, pl.NetProfit.String())
	// P&L net = change in equity (no capital movements in January after the opening entry).
	bs0 := must(s.BalanceSheet(f.Ctx, f.CompanyID, day(1)))
	eq(t, "equity change Jan 1 → Jan 31", bs.TotalEquity.Sub(bs0.TotalEquity), pl.NetProfit.String())
	bsFeb := must(s.BalanceSheet(f.Ctx, f.CompanyID, day(59)))
	if !bsFeb.Balanced {
		t.Fatalf("February balance sheet does not balance: %s", bsFeb.Difference)
	}
	eq(t, "equity change to Feb 28", bsFeb.TotalEquity.Sub(bs0.TotalEquity), pl3.NetProfit.String())

	// General ledger of Cash, paged two rows at a time.
	cash := accountID(t, f, "1100")
	var rows []acct.GLRow
	var cur *acct.GLCursor
	for {
		gl := must(s.GeneralLedger(f.Ctx, acct.GLFilter{CompanyID: f.CompanyID, AccountID: cash, From: day(2), To: day(59), After: cur, Limit: 2}))
		eq(t, "GL opening", gl.OpeningBalance, "100000")
		eq(t, "GL closing", gl.ClosingBalance, "105300")
		if len(rows) > 0 {
			eq(t, "page opening carries the running balance", gl.PageOpening, rows[len(rows)-1].Balance.String())
		}
		rows = append(rows, gl.Items...)
		if cur = gl.Next(); cur == nil {
			break
		}
	}
	if len(rows) != 4 {
		t.Fatalf("cash GL rows = %d, want 4", len(rows))
	}
	eq(t, "last running balance", rows[3].Balance, "105300")

	// Cash book: cash and bank together.
	cb := must(s.CashBook(f.Ctx, f.CompanyID, uuid.Nil, day(1), day(31), 0))
	eq(t, "cash book receipts", cb.Receipts, "207000") // opening journal on day 1 + 3,000 + 4,000
	eq(t, "cash book payments", cb.Payments, "11500")
	eq(t, "cash book closing", cb.Closing, "195500")
}

func TestAgingBuckets(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	c1 := f.Customer("Asad", d("100000"), 30)
	c2 := f.Customer("Bina", d("100000"), 30)
	c3 := f.Customer("Chand", d("100000"), 30)
	asOf := day(100)
	// Opening receivables entered as journals on AR with due dates (the manual-journal path).
	openAR := func(party uuid.UUID, amount string, due int) {
		t.Helper()
		dd := acct.DateOf(day(due))
		must(s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: day(1), Kind: "opening", Memo: "Opening receivable",
			Lines: []acct.ManualLine{{AccountCode: "1300", PartyID: party, Debit: d(amount), DueDate: &dd}, {AccountCode: "3200", Credit: d(amount)}}}))
	}
	openAR(c1, "1000", 100) // not due
	openAR(c1, "2000", 80)  // 20 days
	openAR(c2, "3000", 50)  // 50 days
	openAR(c2, "4000", 20)  // 80 days
	openAR(c3, "5000", 5)   // 95 days
	// An advance from a new customer: a negative open item.
	c4 := f.Customer("Dina", d("0"), 0)
	must(s.Receive(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: c4, DocDate: acct.DateOf(day(3)), Method: "cash", Amount: d("700")}))
	f.AssertInvariants()

	ag := must(s.AgingReport(f.Ctx, acct.AgingFilter{CompanyID: f.CompanyID, Side: acct.SideAR, AsOf: asOf}))
	tt := ag.Totals
	eq(t, "not due", tt.NotDue, "1000")
	eq(t, "1-30", tt.D1to30, "2000")
	eq(t, "31-60", tt.D31to60, "3000")
	eq(t, "61-90", tt.D61to90, "4000")
	eq(t, "90+", tt.Over90, "5000")
	eq(t, "credits", tt.Credits, "-700")
	eq(t, "total", tt.Total, "14300")
	eq(t, "GL check", tt.GLBalance, "14300")
	eq(t, "difference", tt.Difference, "0")
	if len(ag.Items) != 4 || ag.Items[0].PartyID != c2 || ag.Items[3].PartyID != c4 {
		t.Fatalf("aging order: %+v", ag.Items)
	}
	eq(t, "Bina 31-60", ag.Items[0].D31to60, "3000")
	eq(t, "Bina 61-90", ag.Items[0].D61to90, "4000")

	// Keyset paging, two parties a page, gives the same rows in the same order.
	var paged []acct.AgingRow
	var cur *acct.AgingCursor
	for {
		p := must(s.AgingReport(f.Ctx, acct.AgingFilter{CompanyID: f.CompanyID, Side: acct.SideAR, AsOf: asOf, After: cur, Limit: 2}))
		paged = append(paged, p.Items...)
		if cur = p.Next(); cur == nil {
			break
		}
	}
	if len(paged) != 4 {
		t.Fatalf("paged aging rows = %d", len(paged))
	}
	for i := range paged {
		if paged[i].PartyID != ag.Items[i].PartyID {
			t.Fatalf("paged row %d differs", i)
		}
	}

	// AP aging: a bill due on day 60 is 40 days late on day 100.
	b := newBook(t, f)
	v := f.Vendor("Vendor V")
	b.buyOnCredit(v, "10", "100", 30, 60)
	ap := must(s.AgingReport(f.Ctx, acct.AgingFilter{CompanyID: f.CompanyID, Side: acct.SideAP, AsOf: asOf}))
	eq(t, "AP 31-60", ap.Totals.D31to60, "1000")
	eq(t, "AP GL check", ap.Totals.GLBalance, "1000")
	eq(t, "AP difference", ap.Totals.Difference, "0")
	f.AssertInvariants()
}

func TestManualJournalSubledgerAndReversal(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	cust := f.Customer("Khalid", d("100000"), 15)

	// Plain manual journal.
	jid := must(s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: day(3), Memo: "Electricity",
		Lines: []acct.ManualLine{{AccountCode: "6210", Debit: d("800")}, {AccountCode: "1100", Credit: d("800")}}}))
	j := must(s.GetJournal(f.Ctx, f.CompanyID, jid))
	if j.Kind != "manual" || len(j.Lines) != 2 || j.Lines[0].AccountCode != "6210" {
		t.Fatalf("journal: %+v", j)
	}
	eq(t, "journal total", j.Total, "800")

	// Guards.
	_, err := s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: day(3),
		Lines: []acct.ManualLine{{AccountCode: "1400", Debit: d("100")}, {AccountCode: "1100", Credit: d("100")}}})
	wantCode(t, err, "system_account")
	_, err = s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: day(3),
		Lines: []acct.ManualLine{{AccountCode: "1300", Debit: d("100")}, {AccountCode: "4100", Credit: d("100")}}})
	wantCode(t, err, "party_required")
	_, err = s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: day(3),
		Lines: []acct.ManualLine{{AccountCode: "6210", Debit: d("100")}, {AccountCode: "1100", Credit: d("90")}}})
	wantCode(t, err, "journal_unbalanced")
	_, err = s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: day(3),
		Lines: []acct.ManualLine{{AccountCode: "2120", Debit: d("100")}, {AccountCode: "1100", Credit: d("100")}}})
	wantCode(t, err, "system_account")

	// Opening receivable on AR with a party: ledger row and open item follow.
	due := acct.DateOf(day(10))
	open := must(s.PostManualJournal(f.Ctx, acct.ManualJournalInput{CompanyID: f.CompanyID, Date: day(1), Kind: "opening", Memo: "Khalid opening",
		Lines: []acct.ManualLine{{AccountCode: "1300", PartyID: cust, Debit: d("5000"), DueDate: &due}, {AccountCode: "3200", Credit: d("5000")}}}))
	eq(t, "Khalid owes", f.PartyBalance(cust, acct.SideAR), "5000")
	f.AssertInvariants()
	must(s.Receive(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: cust, DocDate: acct.DateOf(day(5)), Method: "cash", Amount: d("2000")}))
	f.AssertInvariants()

	// Reverse the opening journal: 3,000 still open is cancelled, the 2,000 he paid becomes his credit.
	rev := must(s.ReverseJournal(f.Ctx, acct.ReverseInput{CompanyID: f.CompanyID, JournalID: open, DocDate: acct.DateOf(day(6))}))
	if rev.Kind != "reversal" || rev.Reverses == nil || *rev.Reverses != open {
		t.Fatalf("reversal: %+v", rev)
	}
	eq(t, "Khalid after reversal", f.PartyBalance(cust, acct.SideAR), "-2000")
	f.AssertInvariants()
	items := must(s.PartyOpenItems(f.Ctx, acct.OpenItemFilter{CompanyID: f.CompanyID, PartyID: cust}))
	if len(items) != 1 {
		t.Fatalf("open items after reversal: %+v", items)
	}
	eq(t, "credit left", items[0].OpenAmount, "-2000")

	// Reversed once only; document journals are cancelled through their documents.
	_, err = s.ReverseJournal(f.Ctx, acct.ReverseInput{CompanyID: f.CompanyID, JournalID: open})
	wantCode(t, err, "already_reversed")
	payJournals := must(s.ListJournals(f.Ctx, acct.JournalFilter{CompanyID: f.CompanyID, SourceType: "acct.payment"}))
	if len(payJournals) != 1 {
		t.Fatalf("payment journals: %d", len(payJournals))
	}
	_, err = s.ReverseJournal(f.Ctx, acct.ReverseInput{CompanyID: f.CompanyID, JournalID: payJournals[0].ID})
	wantCode(t, err, "source_document")

	// The ledger shows the four rows with a running balance.
	led := must(s.PartyLedger(f.Ctx, acct.LedgerFilter{CompanyID: f.CompanyID, PartyID: cust}))
	if len(led.Items) != 2+1 {
		t.Fatalf("ledger rows: %+v", led.Items)
	}
	eq(t, "ledger balance", led.Items[len(led.Items)-1].Balance, "-2000")

	// Journal list: newest first, keyset paging, source filter.
	all := must(s.ListJournals(f.Ctx, acct.JournalFilter{CompanyID: f.CompanyID, Limit: 100}))
	var paged []acct.JournalSummary
	var cur *acct.JournalCursor
	for {
		p := must(s.ListJournals(f.Ctx, acct.JournalFilter{CompanyID: f.CompanyID, After: cur, Limit: 2}))
		paged = append(paged, p...)
		if len(p) < 2 {
			break
		}
		last := p[len(p)-1]
		cur = &acct.JournalCursor{Date: last.Date.Format("2006-01-02"), ID: last.ID}
	}
	if len(paged) != len(all) {
		t.Fatalf("paged %d journals, want %d", len(paged), len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].Date.After(all[i-1].Date.Time) {
			t.Fatalf("journals not newest first")
		}
	}
	manual := must(s.ListJournals(f.Ctx, acct.JournalFilter{CompanyID: f.CompanyID, SourceType: acct.SourceManualJournal, Kind: "manual"}))
	if len(manual) != 1 || manual[0].ID != jid {
		t.Fatalf("manual journals: %+v", manual)
	}
}

func TestApplyAdvancesUsesVendorCredits(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	v := f.Vendor("Vendor V")
	// A purchase return worth more than what was open left a 1,000 credit in AP.
	retID := ids.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		j, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: day(2), SourceType: "purchase.purchase_return", SourceID: retID,
			Lines: []acct.Line{acct.Dr(acct.RoleAP, d("1000")).WithParty(v), acct.Cr(acct.RolePurchaseVariance, d("1000"))}})
		if err != nil {
			return err
		}
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{CompanyID: f.CompanyID, PartyID: v, Side: acct.SideAP, Date: day(2),
			SourceType: "purchase.purchase_return", SourceID: retID, DocNo: "PRT-1", Debit: d("1000"), JournalID: j}); err != nil {
			return err
		}
		_, err = acct.AddOpenItem(ctx, tx, acct.OpenItem{CompanyID: f.CompanyID, PartyID: v, Side: acct.SideAP, SourceType: "purchase.purchase_return",
			SourceID: retID, DocNo: "PRT-1", Date: day(2), DueDate: day(2), Amount: d("-1000")})
		return err
	})
	// An advance of 500 paid with nothing open.
	adv := must(s.Pay(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: v, DocDate: acct.DateOf(day(3)), Method: "cash", Amount: d("500")}))
	eq(t, "advance unallocated", adv.Unallocated, "500")
	f.AssertInvariants()

	// A new bill of 2,000 uses both credits.
	billID := ids.New()
	var applied dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		j, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: day(4), SourceType: "purchase.vendor_bill", SourceID: billID,
			Lines: []acct.Line{acct.Dr("freight_expense", d("2000")), acct.Cr(acct.RoleAP, d("2000")).WithParty(v)}})
		if err != nil {
			return err
		}
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{CompanyID: f.CompanyID, PartyID: v, Side: acct.SideAP, Date: day(4),
			SourceType: "purchase.vendor_bill", SourceID: billID, DocNo: "BILL-1", Credit: d("2000"), JournalID: j}); err != nil {
			return err
		}
		oi, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{CompanyID: f.CompanyID, PartyID: v, Side: acct.SideAP, SourceType: "purchase.vendor_bill",
			SourceID: billID, DocNo: "BILL-1", Date: day(4), DueDate: day(34), Amount: d("2000")})
		if err != nil {
			return err
		}
		applied, err = acct.ApplyAdvances(ctx, tx, f.CompanyID, v, acct.SideAP, oi, d("2000"), day(4), "purchase.vendor_bill", billID)
		return err
	})
	eq(t, "applied", applied, "1500")
	eq(t, "vendor advances account", f.AccountBalance("1320"), "0")
	eq(t, "AP", f.AccountBalance("2100"), "-500")
	items := must(s.PartyOpenItems(f.Ctx, acct.OpenItemFilter{CompanyID: f.CompanyID, PartyID: v}))
	if len(items) != 1 {
		t.Fatalf("open items: %+v", items)
	}
	eq(t, "bill still open", items[0].OpenAmount, "500")
	f.AssertInvariants()
}

func TestSeedHasOverheadAbsorbed(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	roles := must(svc(f).ListAccountRoles(f.Ctx, f.CompanyID))
	found := false
	for _, r := range roles {
		if r.Role == acct.RoleOverheadAbsorbed {
			found = r.AccountCode == "5130"
		}
	}
	if !found {
		t.Fatal("role overhead_absorbed is not mapped to 5130")
	}
}

func TestSettlementHookRuns(t *testing.T) {
	f := testkit.StandardCompany(t)
	cust := f.Customer("Hook", d("1000"), 10)
	calls := 0
	acct.RegisterSettlementHook("test", func(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string) error {
		if partyID == cust && side == acct.SideAR {
			calls++
		}
		return nil
	})
	defer acct.RegisterSettlementHook("test", func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID, string) error { return nil })
	must(svc(f).Receive(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: cust, DocDate: acct.DateOf(day(2)), Method: "cash", Amount: d("10")}))
	if calls != 1 {
		t.Fatalf("hook calls = %d", calls)
	}
}

// --------------------------------------------------------------------------------------------
// HTTP

type client struct {
	t   *testing.T
	h   http.Handler
	ctx context.Context
}

func (c client) do(method, path string, body any) (*httptest.ResponseRecorder, map[string]any) {
	c.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf).WithContext(c.ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func (c client) ok(method, path string, body any, status int) map[string]any {
	c.t.Helper()
	rec, out := c.do(method, path, body)
	if rec.Code != status {
		c.t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
	}
	return out
}

func TestHTTP(t *testing.T) {
	f := testkit.StandardCompany(t)
	b := newBook(t, f)
	cust := f.Customer("Web Customer", d("100000"), 10)
	vendor := f.Vendor("Web Vendor")
	b.buyOnCredit(vendor, "20", "100", 2, 20)
	b.sell(cust, "5", "300", 3, 13)
	c := client{t: t, h: svc(f).Routes(), ctx: f.Ctx}

	// Accounts: keyset paging by code.
	p1 := c.ok("GET", "/accounts?limit=10", nil, 200)
	if items := p1["items"].([]any); len(items) != 10 || p1["next_cursor"] == nil {
		t.Fatalf("accounts page 1: %v", p1)
	}
	p2 := c.ok("GET", "/accounts?limit=10&cursor="+p1["next_cursor"].(string), nil, 200)
	first := p2["items"].([]any)[0].(map[string]any)["code"].(string)
	last := p1["items"].([]any)[9].(map[string]any)["code"].(string)
	if first <= last {
		t.Fatalf("page 2 starts at %s after %s", first, last)
	}
	acc := c.ok("POST", "/accounts", map[string]any{"code": "6400", "name": "Internet", "type": "expense"}, 201)
	if acc["subtype"] != "operating" {
		t.Fatalf("new account: %v", acc)
	}
	rec, out := c.do("POST", "/accounts", map[string]any{"code": "6400", "name": "Again", "type": "expense"})
	if rec.Code != 409 || out["code"] != "duplicate_code" {
		t.Fatalf("duplicate: %d %v", rec.Code, out)
	}
	rec, out = c.do("PUT", "/accounts/"+acc["id"].(string), map[string]any{"name": "Internet and phone", "version": 7})
	if rec.Code != 409 || out["code"] != "version_conflict" {
		t.Fatalf("stale version: %d %v", rec.Code, out)
	}
	upd := c.ok("PUT", "/accounts/"+acc["id"].(string), map[string]any{"name": "Internet and phone", "version": 1}, 200)
	if upd["name"] != "Internet and phone" || upd["version"].(float64) != 2 {
		t.Fatalf("update: %v", upd)
	}
	cashID := accountID(t, f, "1100").String()
	rec, out = c.do("PUT", "/accounts/"+cashID, map[string]any{"is_active": false, "version": 1})
	if rec.Code != 409 || out["code"] != "account_in_use" {
		t.Fatalf("deactivate mapped account: %d %v", rec.Code, out)
	}
	roles := c.ok("GET", "/account-roles", nil, 200)
	if len(roles["items"].([]any)) < 30 {
		t.Fatalf("roles: %v", roles)
	}
	banks := c.ok("GET", "/bank-accounts", nil, 200)
	kinds := map[string]string{}
	for _, it := range banks["items"].([]any) {
		m := it.(map[string]any)
		kinds[m["code"].(string)] = m["kind"].(string)
	}
	if kinds["1100"] != "cash" || kinds["1200"] != "bank" || kinds["1210"] != "wallet" {
		t.Fatalf("bank accounts: %v", kinds)
	}

	// Receive Payment in the shape the Angular screen sends.
	rcv := c.ok("POST", "/receipts", map[string]any{"party_id": cust, "doc_date": "2027-01-05", "method": "cash", "account_id": cashID,
		"amount": "1000", "reference": "R-1", "auto_allocate": "oldest_first"}, 201)
	if rcv["allocated"] != "1000" || rcv["unallocated"] != "0" || rcv["balance_after"] != "500" || rcv["doc_no"] == "" {
		t.Fatalf("receipt: %v", rcv)
	}
	pay := c.ok("POST", "/payments", map[string]any{"party_id": vendor, "doc_date": "2027-01-06", "method": "bank", "amount": "1500"}, 201)
	if pay["balance_after"] != "500" {
		t.Fatalf("payment: %v", pay)
	}
	c.ok("POST", "/vendor-payments", map[string]any{"party_id": vendor, "doc_date": "2027-01-06", "method": "cash", "amount": "100"}, 201)
	rec, out = c.do("POST", "/receipts", map[string]any{"party_id": cust, "amount": "1", "method": "cash", "auto_allocate": "newest"})
	if rec.Code != 422 || out["code"] != "bad_auto_allocate" {
		t.Fatalf("bad auto_allocate: %d %v", rec.Code, out)
	}
	exp := c.ok("POST", "/expenses", map[string]any{"doc_date": "2027-01-07", "method": "cash", "lines": []map[string]any{{"account_code": "6400", "amount": "250"}}}, 201)
	if exp["total"] != "250" {
		t.Fatalf("expense: %v", exp)
	}
	f.AssertInvariants()

	// Party data.
	oi := c.ok("GET", "/parties/"+cust.String()+"/open-items", nil, 200)
	items := oi["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["open_amount"] != "500" || items[0].(map[string]any)["due_date"] != "2027-01-13" {
		t.Fatalf("open items: %v", oi)
	}
	led := c.ok("GET", "/parties/"+cust.String()+"/ledger?limit=1", nil, 200)
	if len(led["items"].([]any)) != 1 || led["next_cursor"] == nil {
		t.Fatalf("ledger page 1: %v", led)
	}
	led2 := c.ok("GET", "/parties/"+cust.String()+"/ledger?limit=1&cursor="+led["next_cursor"].(string), nil, 200)
	row := led2["items"].([]any)[0].(map[string]any)
	if row["balance"] != "500" || row["doc_type"] != "acct.payment" || led2["opening_balance"] != "1500" {
		t.Fatalf("ledger page 2: %v", led2)
	}

	// Journals.
	jr := c.ok("POST", "/journals", map[string]any{"doc_date": "2027-01-08", "memo": "Bank charge", "lines": []map[string]any{
		{"account_code": "6350", "debit": "50"}, {"account_code": "1200", "credit": "50"}}}, 201)
	jid := jr["id"].(string)
	if jr["doc_no"] == "" || len(jr["lines"].([]any)) != 2 {
		t.Fatalf("journal: %v", jr)
	}
	list := c.ok("GET", "/journals?source=acct.manual_journal&from=2027-01-01&to=2027-01-31", nil, 200)
	if len(list["items"].([]any)) != 2 { // the opening journal and the bank charge
		t.Fatalf("journal list: %v", list)
	}
	c.ok("GET", "/journals/"+jid, nil, 200)
	rv := c.ok("POST", "/journals/"+jid+"/reverse", map[string]any{"doc_date": "2027-01-09"}, 201)
	if rv["kind"] != "reversal" || rv["reverses_journal_id"] != jid {
		t.Fatalf("reverse: %v", rv)
	}
	rec, out = c.do("POST", "/journals/"+jid+"/reverse", map[string]any{})
	if rec.Code != 409 || out["code"] != "already_reversed" {
		t.Fatalf("reverse twice: %d %v", rec.Code, out)
	}
	rec, _ = c.do("GET", "/journals/"+ids.New().String(), nil)
	if rec.Code != 404 {
		t.Fatalf("unknown journal: %d", rec.Code)
	}
	f.AssertInvariants()

	// Reports.
	tb := c.ok("GET", "/reports/trial-balance?as_of=2027-01-31", nil, 200)
	if tb["balanced"] != true || tb["from"] != "2027-01-01" {
		t.Fatalf("trial balance: %v", tb)
	}
	pl := c.ok("GET", "/reports/profit-loss?from=2027-01-01&to=2027-01-31", nil, 200)
	if pl["revenue"] != "1500" || pl["cost_of_sales"] != "500" || pl["net_profit"] != "750" {
		t.Fatalf("profit and loss: %v", pl)
	}
	bs := c.ok("GET", "/reports/balance-sheet?as_of=2027-01-31", nil, 200)
	if bs["balanced"] != true || bs["profit_for_year"] != "750" {
		t.Fatalf("balance sheet: %v", bs)
	}
	gl := c.ok("GET", "/reports/general-ledger?account_id="+cashID+"&from=2027-01-01&to=2027-01-31", nil, 200)
	if gl["closing_balance"] != "100650" {
		t.Fatalf("general ledger: %v", gl)
	}
	rec, out = c.do("GET", "/reports/general-ledger?from=2027-01-01", nil)
	if rec.Code != 422 || out["code"] != "account_required" {
		t.Fatalf("GL without account: %d %v", rec.Code, out)
	}
	cb := c.ok("GET", "/reports/cash-book?from=2027-01-02&to=2027-01-31", nil, 200)
	if cb["receipts"] != "1050" || cb["payments"] != "1900" {
		t.Fatalf("cash book: %v", cb)
	}
	ar := c.ok("GET", "/reports/ar-aging?as_of=2027-01-31", nil, 200)
	if ar["totals"].(map[string]any)["d1_30"] != "500" || ar["totals"].(map[string]any)["difference"] != "0" {
		t.Fatalf("ar aging: %v", ar)
	}
	ap := c.ok("GET", "/reports/ap-aging?as_of=2027-01-31", nil, 200)
	if ap["totals"].(map[string]any)["total"] != "400" || ap["totals"].(map[string]any)["difference"] != "0" {
		t.Fatalf("ap aging: %v", ap)
	}
	rec, out = c.do("GET", "/reports/trial-balance?as_of=31-01-2027", nil)
	if rec.Code != 422 || out["code"] != "invalid_date" || out["fields"].(map[string]any)["as_of"] == nil {
		t.Fatalf("bad query date: %d %v", rec.Code, out)
	}
	// A bad date in a body is invalid_date naming the field, not invalid_json; nested fields too.
	rec, out = c.do("POST", "/receipts", map[string]any{"party_id": cust, "doc_date": "05/01/2027", "method": "cash", "amount": "1"})
	if rec.Code != 422 || out["code"] != "invalid_date" || out["fields"].(map[string]any)["doc_date"] == nil {
		t.Fatalf("bad body date: %d %v", rec.Code, out)
	}
	rec, out = c.do("POST", "/journals", map[string]any{"doc_date": "2027-01-08", "lines": []map[string]any{
		{"account_code": "6350", "debit": "1", "due_date": "2027-02-30"}, {"account_code": "1200", "credit": "1"}}})
	if rec.Code != 422 || out["code"] != "invalid_date" || out["fields"].(map[string]any)["lines[0].due_date"] == nil {
		t.Fatalf("bad nested date: %d %v", rec.Code, out)
	}
	rec, out = c.do("POST", "/receipts", map[string]any{"party_id": cust, "doc_date": 20270105, "method": "cash", "amount": "1"})
	if rec.Code != 422 || out["code"] != "invalid_date" {
		t.Fatalf("number as date: %d %v", rec.Code, out)
	}
	rec, out = c.do("POST", "/receipts", map[string]any{"party_id": cust, "doc_date": "2027-01-05", "method": "cash", "amount": []int{1}})
	if rec.Code != 422 || out["code"] != "invalid_json" {
		t.Fatalf("other bad field stays invalid_json: %d %v", rec.Code, out)
	}
	rec, out = c.do("POST", "/journals", map[string]any{"doc_date": "2027-01-08", "nonsense": 1})
	if rec.Code != 422 || out["code"] != "unknown_field" {
		t.Fatalf("unknown field: %d %v", rec.Code, out)
	}

	// Permissions.
	clerk := client{t: t, h: c.h, ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{
		TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{acct.PermAccountView: true, acct.PermReceiptCreate: true},
	})}
	clerk.ok("GET", "/accounts", nil, 200)
	for _, tc := range []struct{ method, path string }{
		{"POST", "/journals"}, {"GET", "/reports/trial-balance"}, {"GET", "/reports/ap-aging"}, {"POST", "/payments"},
		{"POST", "/accounts"}, {"POST", "/journals/" + jid + "/reverse"},
	} {
		if rec, out := clerk.do(tc.method, tc.path, map[string]any{}); rec.Code != 403 || out["code"] != "forbidden" {
			t.Fatalf("%s %s without permission: %d %v", tc.method, tc.path, rec.Code, out)
		}
	}
	// Receiving is allowed, choosing the bills needs acct.payment.allocate.
	rec, out = clerk.do("POST", "/receipts", map[string]any{"party_id": cust, "method": "cash", "amount": "10",
		"allocations": []map[string]any{{"open_item_id": items[0].(map[string]any)["id"], "amount": "10"}}})
	if rec.Code != 403 {
		t.Fatalf("manual allocation without permission: %d %v", rec.Code, out)
	}
	clerk.ok("POST", "/receipts", map[string]any{"party_id": cust, "doc_date": "2027-01-10", "method": "cash", "amount": "10"}, 201)
	// No company selected.
	noCo := client{t: t, h: c.h, ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, UserID: f.UserID})}
	if rec, out := noCo.do("GET", "/accounts", nil); rec.Code != 422 || out["code"] != "company_required" {
		t.Fatalf("no company: %d %v", rec.Code, out)
	}
	f.AssertInvariants()
}
