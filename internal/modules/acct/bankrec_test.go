package acct_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/testkit"
)

// bookLineID finds the bank line of a journal by account, date and signed amount (debit − credit).
func bookLineID(t *testing.T, f *testkit.Fixture, account uuid.UUID, on time.Time, amount string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id FROM acct.journal_lines WHERE company_id = $1 AND account_id = $2 AND doc_date = $3 AND debit - credit = $4::numeric`,
			f.CompanyID, account, on, amount).Scan(&id)
	})
	return id
}

// stmtLineID finds an imported statement line by its signed amount.
func stmtLineID(t *testing.T, f *testkit.Fixture, account uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id FROM acct.bank_statement_lines WHERE company_id = $1 AND bank_account_id = $2 AND amount = $3::numeric`,
			f.CompanyID, account, amount).Scan(&id)
	})
	return id
}

// TestBankReconciliation: the register, a CSV statement import with auto-match (amount, date and the
// cheque number), duplicate-safe re-import, journals posted from statement lines, manual match and
// unmatch, and a reconciliation whose difference is zero at every step.
func TestBankReconciliation(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	cust := f.Customer("Rec Customer", d("100000"), 10)
	vendor := f.Vendor("Rec Vendor")
	b := newBook(t, f)
	b.buyOnCredit(vendor, "10", "100", 2, 30) // AP 1,000
	bank := accountID(t, f, "1200")
	opening := f.AccountBalance("1200") // all of it dated before day 10

	// Register details: reconciliation starts on day 10 with the bank's balance the day before.
	ba := must(s.GetBankAccount(f.Ctx, f.CompanyID, bank))
	if ba.Kind != "bank" || ba.Version != 0 {
		t.Fatalf("bank account before details: %+v", ba)
	}
	from := acct.DateOf(day(10))
	ba = must(s.UpdateBankAccount(f.Ctx, bank, acct.BankAccountInput{CompanyID: f.CompanyID, Kind: "bank", BankName: "Habib Bank",
		AccountNumber: "0012-3456789", IBAN: "pk36 habb 0000 0012 3456 7890", ReconcileFrom: &from, StatementOpeningBalance: &opening}))
	if ba.Version != 1 || ba.IBAN != "PK36HABB0000001234567890" || ba.ReconcileFrom == nil {
		t.Fatalf("bank account details: %+v", ba)
	}
	_, err := s.UpdateBankAccount(f.Ctx, bank, acct.BankAccountInput{CompanyID: f.CompanyID, Kind: "bank", Version: 7})
	wantCode(t, err, "version_conflict")

	// Book: receipt by bank 1,000 (day 10), cheque to the vendor 600 (day 11), rent by bank 250
	// (day 12), receipt 300 (day 14).
	must(s.Receive(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: cust, DocDate: acct.DateOf(day(10)), Method: "bank", AccountID: bank,
		Amount: d("1000"), Reference: "R-77"}))
	chq := must(s.CreateCheque(f.Ctx, acct.ChequeInput{CompanyID: f.CompanyID, Direction: "out", PartyID: vendor, ChequeNo: "700001",
		Amount: d("600"), DocDate: acct.DateOf(day(11)), ChequeDate: acct.DateOf(day(11)), BankAccountID: &bank}))
	must(s.RecordExpense(f.Ctx, acct.ExpenseInput{CompanyID: f.CompanyID, Date: day(12), Method: "bank", AccountID: bank,
		Lines: []acct.ExpenseLine{{AccountCode: "6200", Amount: d("250")}}}))
	must(s.Receive(f.Ctx, acct.MoneyInput{CompanyID: f.CompanyID, PartyID: cust, DocDate: acct.DateOf(day(14)), Method: "bank", AccountID: bank,
		Amount: d("300")}))

	// Statement: the receipt, the cheque, a bank charge and profit the books do not have yet.
	bal := opening
	row := func(on time.Time, desc, ref string, debit, credit string) string {
		if debit != "" {
			bal = bal.Sub(d(debit))
		} else {
			bal = bal.Add(d(credit))
		}
		return fmt.Sprintf("%s,%s,%s,%s,%s,\"%s\"\n", on.Format("02/01/2006"), desc, ref, debit, credit, bal.StringFixed(2))
	}
	csv := "Date,Description,Cheque No,Debit,Credit,Balance\n" + ",Opening balance,,,,\"" + opening.StringFixed(2) + "\"\n" +
		row(day(10), "IBFT R-77 REC CUSTOMER", "", "", "1000.00") +
		row(day(12), "CHQ CLEARING", "700001", "600.00", "") +
		row(day(13), "BANK CHARGES", "", "45.00", "") +
		row(day(13), "PROFIT CREDIT", "", "", "12.50")
	imp := must(s.ImportStatement(f.Ctx, acct.StatementImportInput{CompanyID: f.CompanyID, BankAccountID: bank, FileName: "hbl-jan.csv", CSV: csv}))
	if imp.Lines != 4 || imp.Skipped != 1 || imp.Duplicates != 0 || imp.Matched != 2 || imp.DateFormat != "DD/MM/YYYY" {
		t.Fatalf("import: %+v", imp)
	}
	if imp.ClosingBalance == nil || !imp.ClosingBalance.Equal(bal) {
		t.Fatalf("closing balance: %v, want %s", imp.ClosingBalance, bal)
	}
	// The cheque's line was matched (by amount and the cheque number), so the cheque is cleared.
	if c := must(s.GetCheque(f.Ctx, f.CompanyID, chq.ID)); c.Status != "cleared" || c.ClearedDate == nil || !c.ClearedDate.Equal(day(12)) {
		t.Fatalf("cheque after auto-match: %+v", c)
	}
	// Re-importing the same file adds nothing.
	again := must(s.ImportStatement(f.Ctx, acct.StatementImportInput{CompanyID: f.CompanyID, BankAccountID: bank, CSV: csv}))
	if again.Lines != 0 || again.Duplicates != 4 {
		t.Fatalf("re-import: %+v", again)
	}

	checkRec := func(what string, wantUnrecIn, wantUnrecOut, wantDep, wantOut string) acct.Reconciliation {
		t.Helper()
		rec := must(s.BankReconciliation(f.Ctx, f.CompanyID, bank, day(15)))
		if !rec.Reconciled || !rec.Difference.IsZero() {
			t.Fatalf("%s: difference %s (statement %s, book %s, adjusted %s / %s)", what, rec.Difference, rec.StatementBalance, rec.BookBalance,
				rec.AdjustedBank, rec.AdjustedBook)
		}
		eq(t, what+": unrecorded receipts", rec.UnrecordedReceipts, wantUnrecIn)
		eq(t, what+": unrecorded payments", rec.UnrecordedPayments, wantUnrecOut)
		eq(t, what+": deposits in transit", rec.DepositsInTransit, wantDep)
		eq(t, what+": outstanding payments", rec.OutstandingPayments, wantOut)
		if rec.StatementReported == nil || !rec.StatementReported.Equal(rec.StatementBalance) {
			t.Fatalf("%s: reported balance %v, computed %s", what, rec.StatementReported, rec.StatementBalance)
		}
		return rec
	}
	rec := checkRec("after import", "12.5", "45", "300", "250")
	if len(rec.UnclearedBook) != 2 || len(rec.UnmatchedStatement) != 2 || rec.OpeningFromBook {
		t.Fatalf("lists: %d uncleared, %d unmatched, opening from book %v", len(rec.UnclearedBook), len(rec.UnmatchedStatement), rec.OpeningFromBook)
	}

	// Post the bank charge and the profit from their statement lines.
	profit := must(s.CreateAccount(f.Ctx, acct.AccountInput{CompanyID: f.CompanyID, Code: "4220", Name: "Bank Profit", Type: "income", Subtype: "other_income"}))
	chargeLine := stmtLineID(t, f, bank, "-45")
	posted := must(s.PostStatementLine(f.Ctx, acct.StatementJournalInput{CompanyID: f.CompanyID, StatementLineID: chargeLine, AccountCode: "6350"}))
	if posted.MatchKind != "journal" || posted.MatchedJournalID == nil {
		t.Fatalf("journal from statement line: %+v", posted)
	}
	must(s.PostStatementLine(f.Ctx, acct.StatementJournalInput{CompanyID: f.CompanyID, StatementLineID: stmtLineID(t, f, bank, "12.5"), AccountID: profit.ID}))
	_, err = s.PostStatementLine(f.Ctx, acct.StatementJournalInput{CompanyID: f.CompanyID, StatementLineID: chargeLine, AccountCode: "6350"})
	wantCode(t, err, "already_matched")
	eq(t, "bank charges", f.AccountBalance("6350"), "45")
	checkRec("after posting", "0", "0", "300", "250")
	// A journal matched to the statement cannot be reversed until it is unmatched.
	_, err = s.ReverseJournal(f.Ctx, acct.ReverseInput{CompanyID: f.CompanyID, JournalID: *posted.MatchedJournalID})
	wantCode(t, err, "matched_to_statement")

	// A second statement repeats the first and adds the rent: imported without auto-match, then
	// matched by hand.
	csv2 := csv + row(day(15), "POS PURCHASE", "", "250.00", "")
	imp2 := must(s.ImportStatement(f.Ctx, acct.StatementImportInput{CompanyID: f.CompanyID, BankAccountID: bank, CSV: csv2, AutoMatch: ptr(false)}))
	if imp2.Lines != 1 || imp2.Duplicates != 4 || imp2.Matched != 0 {
		t.Fatalf("second import: %+v", imp2)
	}
	rentStmt := stmtLineID(t, f, bank, "-250")
	_, err = s.MatchStatementLine(f.Ctx, acct.MatchInput{CompanyID: f.CompanyID, StatementLineID: rentStmt, JournalLineID: bookLineID(t, f, bank, day(14), "300")})
	wantCode(t, err, "amount_mismatch")
	_, err = s.MatchStatementLine(f.Ctx, acct.MatchInput{CompanyID: f.CompanyID, StatementLineID: rentStmt, JournalLineID: bookLineID(t, f, accountID(t, f, "6200"), day(12), "250")})
	wantCode(t, err, "wrong_account")
	rentBook := bookLineID(t, f, bank, day(12), "-250")
	m := must(s.MatchStatementLine(f.Ctx, acct.MatchInput{CompanyID: f.CompanyID, StatementLineID: rentStmt, JournalLineID: rentBook}))
	if m.MatchKind != "manual" || m.MatchedLineID == nil || *m.MatchedLineID != rentBook {
		t.Fatalf("manual match: %+v", m)
	}
	// The rent cleared after day 15? No: dated day 15, so it is cleared as of day 15.
	checkRec("after manual match", "0", "0", "300", "0")
	_, err = s.MatchStatementLine(f.Ctx, acct.MatchInput{CompanyID: f.CompanyID, StatementLineID: rentStmt, JournalLineID: rentBook})
	wantCode(t, err, "already_matched")

	// Unmatch the cheque's line: the cheque goes back to issued and is outstanding again.
	chqStmt := stmtLineID(t, f, bank, "-600")
	um := must(s.UnmatchStatementLine(f.Ctx, f.CompanyID, chqStmt))
	if um.MatchedLineID != nil || um.MatchKind != "" {
		t.Fatalf("unmatched: %+v", um)
	}
	if c := must(s.GetCheque(f.Ctx, f.CompanyID, chq.ID)); c.Status != "issued" || c.ClearedDate != nil {
		t.Fatalf("cheque after unmatch: %+v", c)
	}
	checkRec("after unmatch", "0", "600", "300", "600")
	_, err = s.UnmatchStatementLine(f.Ctx, f.CompanyID, chqStmt)
	wantCode(t, err, "not_matched")
	if n := must(s.AutoMatch(f.Ctx, f.CompanyID, bank)); n != 1 {
		t.Fatalf("auto-match again matched %d, want 1", n)
	}
	checkRec("after auto-match again", "0", "0", "300", "0")

	// Register: cleared flags and the cheque number on the cheque's line.
	reg := must(s.BankRegister(f.Ctx, acct.GLFilter{CompanyID: f.CompanyID, AccountID: bank, From: day(10), To: day(15), Limit: 50}))
	cleared, withCheque := 0, 0
	for _, r := range reg.Items {
		if r.Cleared {
			cleared++
		}
		if r.ChequeNo == "700001" {
			withCheque++
		}
	}
	if len(reg.Items) != 6 || cleared != 5 || withCheque != 1 {
		t.Fatalf("register: %d lines, %d cleared, %d with the cheque", len(reg.Items), cleared, withCheque)
	}
	lines := must(s.ListStatementLines(f.Ctx, acct.StatementLineFilter{CompanyID: f.CompanyID, BankAccountID: bank, Status: "unmatched"}))
	if len(lines) != 0 {
		t.Fatalf("unmatched statement lines: %d", len(lines))
	}
	f.AssertInvariants()

	// Without a statement opening balance the book balance before reconcile_from is used.
	ba = must(s.UpdateBankAccount(f.Ctx, bank, acct.BankAccountInput{CompanyID: f.CompanyID, Kind: "bank", ReconcileFrom: &from, Version: ba.Version}))
	if rec := must(s.BankReconciliation(f.Ctx, f.CompanyID, bank, day(15))); !rec.OpeningFromBook || !rec.Reconciled {
		t.Fatalf("opening from book: %+v", rec)
	}

	// New bank account through the register; a cash account is not reconciled.
	nb := must(s.CreateBankAccount(f.Ctx, acct.BankAccountInput{CompanyID: f.CompanyID, Code: "1230", Name: "Meezan Current", BankName: "Meezan"}))
	if nb.Kind != "bank" || nb.BankName != "Meezan" || nb.Version != 1 {
		t.Fatalf("new bank account: %+v", nb)
	}
	_, err = s.BankReconciliation(f.Ctx, f.CompanyID, accountID(t, f, "1100"), day(15))
	wantCode(t, err, "not_a_bank_account")
	all := must(s.ListBankAccounts(f.Ctx, f.CompanyID, false))
	found := false
	for _, a := range all {
		found = found || (a.Code == "1230" && a.Balance.IsZero())
	}
	if !found {
		t.Fatalf("bank accounts: %+v", all)
	}

	// HTTP.
	c := client{t: t, h: s.Routes(), ctx: f.Ctx}
	r := c.ok("GET", "/bank-accounts/"+bank.String()+"/reconciliation?as_of=2027-01-15", nil, http.StatusOK)
	if r["reconciled"] != true {
		t.Fatalf("reconciliation over HTTP: %v", r)
	}
	recd, body := c.do("POST", "/bank-accounts/"+bank.String()+"/statements", map[string]any{"csv": "Date,Amount\n2027-01-05,abc\n"})
	if recd.Code != http.StatusUnprocessableEntity || body["code"] != "invalid_csv" || body["fields"].(map[string]any)["line 1"] == nil {
		t.Fatalf("bad CSV over HTTP: %d %v", recd.Code, body)
	}
	ok := c.ok("POST", "/bank-accounts/"+bank.String()+"/auto-match", nil, http.StatusOK)
	if ok["matched"].(float64) != 0 {
		t.Fatalf("auto-match over HTTP: %v", ok)
	}
	sl := c.ok("GET", "/bank-accounts/"+bank.String()+"/statement-lines?limit=2", nil, http.StatusOK)
	if len(sl["items"].([]any)) != 2 || sl["next_cursor"] == nil {
		t.Fatalf("statement lines over HTTP: %v", sl)
	}
	c.ok("POST", "/bank-statement-lines/"+rentStmt.String()+"/unmatch", nil, http.StatusOK)
	c.ok("POST", "/bank-statement-lines/"+rentStmt.String()+"/match", map[string]any{"journal_line_id": rentBook}, http.StatusOK)
	regPage := c.ok("GET", "/bank-accounts/"+bank.String()+"/register?from=2027-01-10&to=2027-01-15&limit=2", nil, http.StatusOK)
	if len(regPage["items"].([]any)) != 2 || regPage["next_cursor"] == nil {
		t.Fatalf("register over HTTP: %v", regPage)
	}
	if _, ok := regPage["items"].([]any)[0].(map[string]any)["cleared"]; !ok {
		t.Fatalf("register row has no cleared flag: %v", regPage)
	}
	full := c.ok("GET", "/bank-accounts", nil, http.StatusOK)
	if len(full["items"].([]any)) < 4 {
		t.Fatalf("bank accounts over HTTP: %v", full)
	}
	f.AssertInvariants()
}
