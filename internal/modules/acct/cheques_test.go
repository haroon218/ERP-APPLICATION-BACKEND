package acct_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/testkit"
)

// openItems sums a party's open amounts on a side and counts the open items.
func openItems(t *testing.T, f *testkit.Fixture, party uuid.UUID, side string) (string, int) {
	t.Helper()
	var sum string
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(sum(open_amount), 0)::numeric(20,4)::text, count(*) FILTER (WHERE open_amount <> 0)
			FROM acct.open_items WHERE company_id = $1 AND party_id = $2 AND side = $3`, f.CompanyID, party, side).Scan(&sum, &n)
	})
	return sum, n
}

// TestChequeLifecycle: a post-dated cheque from a customer waits until its date, posts the receipt
// when deposited, clears, and bounces back onto the customer's account with the bank's charge; a
// cheque issued to a vendor posts the payment on its date and a stop-payment reverses it.
func TestChequeLifecycle(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	b := newBook(t, f)
	cust := f.Customer("Cheque Customer", d("100000"), 10)
	vendor := f.Vendor("Cheque Vendor")
	b.buyOnCredit(vendor, "20", "100", 2, 20) // AP 2,000
	b.sell(cust, "5", "300", 3, 13)           // AR 1,500
	bank := accountID(t, f, "1200")
	bank0 := f.AccountBalance("1200")

	// Received, post-dated: nothing is posted yet.
	chq := must(s.CreateCheque(f.Ctx, acct.ChequeInput{CompanyID: f.CompanyID, Direction: "in", PartyID: cust, ChequeNo: "000123", DrawnOn: "HBL",
		Amount: d("1000"), DocDate: acct.DateOf(day(4)), ChequeDate: acct.DateOf(day(10)), BankAccountID: &bank}))
	if chq.Status != "received" || !chq.PostDated || chq.JournalID != nil || chq.DocNo == "" {
		t.Fatalf("received cheque: %+v", chq)
	}
	eq(t, "AR before deposit", f.PartyBalance(cust, acct.SideAR), "1500")
	_, err := s.CreateCheque(f.Ctx, acct.ChequeInput{CompanyID: f.CompanyID, Direction: "in", PartyID: cust, ChequeNo: "000123", DrawnOn: "HBL",
		Amount: d("5"), DocDate: acct.DateOf(day(4)), ChequeDate: acct.DateOf(day(4))})
	wantCode(t, err, "duplicate_cheque")
	_, err = s.CreateCheque(f.Ctx, acct.ChequeInput{CompanyID: f.CompanyID, Direction: "in", PartyID: cust, Amount: d("5")})
	wantCode(t, err, "invalid_cheque")

	// Deposit: not before the cheque date; then the receipt posts.
	_, err = s.DepositCheque(f.Ctx, acct.ChequeAction{CompanyID: f.CompanyID, ID: chq.ID, Date: acct.DateOf(day(8))})
	wantCode(t, err, "cheque_not_due")
	chq = must(s.DepositCheque(f.Ctx, acct.ChequeAction{CompanyID: f.CompanyID, ID: chq.ID, Date: acct.DateOf(day(10))}))
	if chq.Status != "deposited" || chq.JournalID == nil || chq.PaymentID == nil || chq.DepositDate == nil {
		t.Fatalf("deposited: %+v", chq)
	}
	eq(t, "AR after deposit", f.PartyBalance(cust, acct.SideAR), "500")
	eq(t, "bank after deposit", f.AccountBalance("1200").Sub(bank0), "1000")
	f.AssertInvariants()
	_, err = s.DepositCheque(f.Ctx, acct.ChequeAction{CompanyID: f.CompanyID, ID: chq.ID, Date: acct.DateOf(day(10))})
	wantCode(t, err, "bad_cheque_status")

	chq = must(s.ClearCheque(f.Ctx, acct.ChequeAction{CompanyID: f.CompanyID, ID: chq.ID, Date: acct.DateOf(day(11))}))
	if chq.Status != "cleared" || chq.ClearedDate == nil {
		t.Fatalf("cleared: %+v", chq)
	}

	// Bounce: needs a reason; puts the amount back on the customer as a new open item, and the
	// bank's charge goes to Bank Charges.
	_, err = s.BounceCheque(f.Ctx, acct.ChequeAction{CompanyID: f.CompanyID, ID: chq.ID, Date: acct.DateOf(day(12))})
	wantCode(t, err, "reason_required")
	chq = must(s.BounceCheque(f.Ctx, acct.ChequeAction{CompanyID: f.CompanyID, ID: chq.ID, Date: acct.DateOf(day(12)), Reason: "insufficient funds",
		BankCharge: d("150"), Version: chq.Version}))
	if chq.Status != "bounced" || chq.ReturnJournalID == nil || chq.ReturnReason != "insufficient funds" {
		t.Fatalf("bounced: %+v", chq)
	}
	eq(t, "AR after bounce", f.PartyBalance(cust, acct.SideAR), "1500")
	eq(t, "bank after bounce", f.AccountBalance("1200").Sub(bank0), "-150")
	eq(t, "bank charges", f.AccountBalance("6350"), "150")
	if sum, n := openItems(t, f, cust, acct.SideAR); sum != "1500.0000" || n != 2 {
		t.Fatalf("customer open items after bounce: %s in %d items, want 1500 in 2 (invoice rest + bounced cheque)", sum, n)
	}
	f.AssertInvariants()
	_, err = s.BounceCheque(f.Ctx, acct.ChequeAction{CompanyID: f.CompanyID, ID: chq.ID, Date: acct.DateOf(day(12)), Reason: "again"})
	wantCode(t, err, "bad_cheque_status")

	// A received cheque handed back before deposit: cancelled, nothing posted; its number is free again.
	back := must(s.CreateCheque(f.Ctx, acct.ChequeInput{CompanyID: f.CompanyID, Direction: "in", PartyID: cust, ChequeNo: "000124", DrawnOn: "HBL",
		Amount: d("200"), DocDate: acct.DateOf(day(5)), ChequeDate: acct.DateOf(day(5))}))
	back = must(s.CancelCheque(f.Ctx, acct.ChequeAction{CompanyID: f.CompanyID, ID: back.ID, Date: acct.DateOf(day(6)), Reason: "returned to customer"}))
	if back.Status != "cancelled" || back.ReturnJournalID != nil {
		t.Fatalf("cancelled received cheque: %+v", back)
	}
	again := must(s.CreateCheque(f.Ctx, acct.ChequeInput{CompanyID: f.CompanyID, Direction: "in", PartyID: cust, ChequeNo: "000124", DrawnOn: "HBL",
		Amount: d("200"), DocDate: acct.DateOf(day(6)), ChequeDate: acct.DateOf(day(25))}))

	// Issued to the vendor, post-dated: the payment posts on the cheque date.
	out := must(s.CreateCheque(f.Ctx, acct.ChequeInput{CompanyID: f.CompanyID, Direction: "out", PartyID: vendor, ChequeNo: "500001",
		Amount: d("800"), DocDate: acct.DateOf(day(5)), ChequeDate: acct.DateOf(day(7)), BankAccountID: &bank}))
	if out.Status != "issued" || out.JournalID == nil {
		t.Fatalf("issued cheque: %+v", out)
	}
	j := must(s.GetJournal(f.Ctx, f.CompanyID, *out.JournalID))
	if !j.Date.Equal(day(7)) {
		t.Fatalf("issued cheque posted on %s, want the cheque date", j.Date.Format("2006-01-02"))
	}
	eq(t, "AP after issue", f.PartyBalance(vendor, acct.SideAP), "-1200")
	_, err = s.CreateCheque(f.Ctx, acct.ChequeInput{CompanyID: f.CompanyID, Direction: "out", PartyID: vendor, ChequeNo: "500002",
		Amount: d("1"), ChequeDate: acct.DateOf(day(7))})
	wantCode(t, err, "invalid_cheque") // no bank account

	// Stop payment: the payment is reversed and the vendor is owed again.
	out = must(s.CancelCheque(f.Ctx, acct.ChequeAction{CompanyID: f.CompanyID, ID: out.ID, Date: acct.DateOf(day(8)), Reason: "stop payment"}))
	if out.Status != "cancelled" || out.ReturnJournalID == nil {
		t.Fatalf("stopped cheque: %+v", out)
	}
	eq(t, "AP after stop payment", f.PartyBalance(vendor, acct.SideAP), "-2000")
	if sum, _ := openItems(t, f, vendor, acct.SideAP); sum != "2000.0000" {
		t.Fatalf("vendor open items after stop payment: %s", sum)
	}
	f.AssertInvariants()

	// Register: by cheque date; due_by lists what still waits.
	all := must(s.ListCheques(f.Ctx, acct.ChequeFilter{CompanyID: f.CompanyID}))
	if len(all) != 4 {
		t.Fatalf("register: %d cheques, want 4", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].ChequeDate.Before(all[i-1].ChequeDate.Time) {
			t.Fatal("register is not in cheque-date order")
		}
	}
	due := must(s.ListCheques(f.Ctx, acct.ChequeFilter{CompanyID: f.CompanyID, DueBy: day(30)}))
	if len(due) != 1 || due[0].ID != again.ID {
		t.Fatalf("due cheques: %+v", due)
	}
	page1 := must(s.ListCheques(f.Ctx, acct.ChequeFilter{CompanyID: f.CompanyID, Limit: 2}))
	page2 := must(s.ListCheques(f.Ctx, acct.ChequeFilter{CompanyID: f.CompanyID, Limit: 2,
		After: &acct.ChequeCursor{Date: page1[1].ChequeDate.Format("2006-01-02"), ID: page1[1].ID}}))
	if len(page2) != 2 || page2[0].ID == page1[1].ID {
		t.Fatalf("register page 2: %+v", page2)
	}

	// HTTP: issuing needs acct.cheque.post as well as acct.cheque.create.
	c := client{t: t, h: s.Routes(), ctx: f.Ctx}
	created := c.ok("POST", "/cheques", map[string]any{"direction": "in", "party_id": cust, "cheque_no": "000777", "amount": "100",
		"doc_date": "2027-01-14", "cheque_date": "2027-01-14", "bank_account_id": bank}, http.StatusCreated)
	dep := c.ok("POST", "/cheques/"+created["id"].(string)+"/deposit", map[string]any{"date": "2027-01-15"}, http.StatusOK)
	if dep["status"] != "deposited" {
		t.Fatalf("deposit over HTTP: %v", dep)
	}
	reg := c.ok("GET", "/cheques?direction=in&status=deposited", nil, http.StatusOK)
	if len(reg["items"].([]any)) != 1 {
		t.Fatalf("register over HTTP: %v", reg)
	}
	clerk := client{t: t, h: c.h, ctx: tenancy.WithIdentity(context.Background(), tenancy.Identity{
		TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID, Permissions: map[string]bool{acct.PermChequeCreate: true},
	})}
	rec, body := clerk.do("POST", "/cheques", map[string]any{"direction": "out", "party_id": vendor, "cheque_no": "500009", "amount": "10",
		"cheque_date": "2027-01-14", "bank_account_id": bank})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("issue without acct.cheque.post: %d %v", rec.Code, body)
	}
	if rec, body := clerk.do("POST", "/cheques/"+again.ID.String()+"/deposit", map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("deposit without acct.cheque.post: %d %v", rec.Code, body)
	}
	f.AssertInvariants()
}
