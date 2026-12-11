package pos_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/testkit"
)

// setPostingMode sets the company's POS posting mode (core.companies.settings).
func setPostingMode(t *testing.T, f *testkit.Fixture, mode string) {
	t.Helper()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE core.companies SET settings = coalesce(settings, '{}'::jsonb) || jsonb_build_object('posting_mode', $2::text) WHERE id = $1`,
			f.CompanyID, mode)
		return err
	})
}

// Posting mode shift_close (ADR-0020): receipts post stock and cost at once, revenue and counter
// money wait for one summary journal at close. The stock value equals the Inventory account at every
// step, the clearing account is back to zero after close, and the summary equals the Z report.
func TestShiftClosePosting(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	setPostingMode(t, f, "per_shift")
	shift := sh.open(t, "1000")
	if shift.PostingMode != pos.PostingShiftClose {
		t.Fatalf("shift posting mode %q", shift.PostingMode)
	}
	// A shift keeps the mode it was opened with.
	setPostingMode(t, f, "per_sale")

	r1 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("2"), Tenders: []sales.Tender{tender("cash", "1000")}})
	eq(t, "change", r1.ChangeDue, "360")
	sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("3"), Tenders: []sales.Tender{tender("card", "500"), tender("cash", "500")}})
	ali := f.Customer("Ali", d("20000"), 20)
	r3 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, CustomerID: ali, Lines: sh.lines("1"), Tenders: []sales.Tender{}})
	eq(t, "on the khata", r3.Credit, "320")
	r4 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("wallet", "320")}})
	if err := sh.s.Void(f.Ctx, pos.VoidInput{InvoiceID: r4.ID, Reason: "Wrong item"}); err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	must(sh.s.Return(f.Ctx, pos.ReturnInput{ShiftID: shift.ID, ReceiptNo: r1.DocNo, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("1")}}, Reason: "Torn"}))
	f.AssertInvariants()

	// Before close: no revenue and no counter money on the books; stock, cost, the khata and the
	// cash refund are.
	eq(t, "Sales 4100 before close", f.AccountBalance("4100"), "0")
	eq(t, "Card clearing 1210 before close", f.AccountBalance("1210"), "0")
	eq(t, "Cash 1100 before close", f.AccountBalance("1100"), "99680") // 100,000 − 320 refund
	eq(t, "COGS 5100", f.AccountBalance("5100"), "1250")               // 7 sold − 1 voided − 1 returned, at 250
	eq(t, "POS clearing 1240 before close", f.AccountBalance("1240"), "-320")
	eq(t, "Ali owes", f.PartyBalance(ali, "ar"), "320")
	if n := count(t, f, `
		SELECT count(*) FROM acct.journal_lines l JOIN acct.journals j ON j.id = l.journal_id JOIN acct.accounts a ON a.id = l.account_id
		WHERE j.company_id = $1 AND j.source_type = 'sales.invoice' AND a.code IN ('4100', '1100', '1210')`, f.CompanyID); n != 0 {
		t.Errorf("receipt journals carry %d revenue or money lines", n)
	}

	// Close with the exact cash: 1,000 + 640 + 460 − 320.
	closed := must(sh.s.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: shift.ID, Denominations: []pos.Denomination{{Value: d("1780"), Count: 1}}}))
	f.AssertInvariants()
	eq(t, "variance", *closed.Shift.Variance, "0")
	if closed.Shift.JournalID == nil {
		t.Fatal("no summary journal")
	}
	eq(t, "Sales 4100 after close", f.AccountBalance("4100"), "-1920")
	eq(t, "z net sales = summary revenue", closed.Report.NetSales, "1920")
	eq(t, "Cash 1100 after close", f.AccountBalance("1100"), "100780")
	eq(t, "Card clearing 1210 after close", f.AccountBalance("1210"), "500")
	eq(t, "POS clearing 1240 after close", f.AccountBalance("1240"), "0")
	if n := count(t, f, `SELECT count(*) FROM acct.journals WHERE source_type = 'pos.shift' AND source_id = $1`, shift.ID); n != 1 {
		t.Errorf("%d journals for the shift, want the one summary", n)
	}
	if n := count(t, f, `SELECT count(*) FROM acct.journal_lines WHERE journal_id = $1`, *closed.Shift.JournalID); n != 4 {
		t.Errorf("summary has %d lines, want 4 (sales, cash, card, clearing)", n)
	}

	// The next shift opens in the company's mode now (per_sale) and posts each receipt in full.
	next := sh.open(t, "500")
	if next.PostingMode != pos.PostingPerSale {
		t.Fatalf("next shift mode %q", next.PostingMode)
	}
	sh.sell(t, pos.SaleInput{ShiftID: next.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cash", "")}})
	eq(t, "Sales 4100 per sale", f.AccountBalance("4100"), "-2240")
	closed2 := must(sh.s.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: next.ID, Denominations: []pos.Denomination{{Value: d("820"), Count: 1}}}))
	if closed2.Shift.JournalID != nil {
		t.Error("a per_sale shift has a summary journal")
	}
	f.AssertInvariants()
}
