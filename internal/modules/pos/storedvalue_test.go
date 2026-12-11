package pos_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// assertStoredValue checks that what the shop owes on cards and points equals the stored-value
// liability account (2400).
func assertStoredValue(t *testing.T, f *testkit.Fixture, want string) {
	t.Helper()
	var cards, points dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(balance), 0) FROM pos.gift_cards`).Scan(&cards); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT coalesce(sum(value), 0) FROM pos.loyalty_accounts`).Scan(&points)
	})
	owed := cards.Add(points)
	eq(t, "cards + points owed", owed, want)
	eq(t, "Stored value 2400", f.AccountBalance("2400").Neg(), want)
	// Each card's balance is the sum of its movements.
	if n := count(t, f, `
		SELECT count(*) FROM pos.gift_cards c
		WHERE c.balance <> (SELECT coalesce(sum(x.amount), 0) FROM pos.gift_card_txns x WHERE x.card_id = c.id)`); n != 0 {
		t.Errorf("%d cards whose balance is not the sum of their movements", n)
	}
	if n := count(t, f, `
		SELECT count(*) FROM pos.loyalty_accounts a
		WHERE a.points <> (SELECT coalesce(sum(x.points), 0) FROM pos.loyalty_txns x WHERE x.account_id = a.id)
		   OR a.value <> (SELECT coalesce(sum(x.value), 0) FROM pos.loyalty_txns x WHERE x.account_id = a.id)`); n != 0 {
		t.Errorf("%d loyalty accounts that are not the sum of their movements", n)
	}
	f.AssertInvariants()
}

// Gift cards sold and redeemed, a refund to a store-credit voucher used as a tender, loyalty points
// earned, redeemed, taken back by a return and a void, and revalued — with the stored-value
// liability equal to the cards and points owed at every step.
func TestStoredValueAndLoyalty(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	s := sh.s
	shift := sh.open(t, "1000")

	// Loyalty: one point per 10 of net sales, a point is worth 1, at least 10 points per redemption.
	prog := must(s.SaveLoyaltyProgram(f.Ctx, pos.LoyaltyProgram{PointsPerUnit: d("0.1"), PointValue: d("1"), MinRedeemPoints: d("10"), IsActive: true}))
	if prog.Version != 1 {
		t.Fatalf("programme %+v", prog)
	}

	// 1. A gift card of 1,000 sold for cash: Dr Cash / Cr Stored value.
	gc := must(s.SellGiftCard(f.Ctx, pos.GiftCardSaleInput{ShiftID: shift.ID, Code: "GC-0001", Amount: d("1000")}))
	if gc.Kind != "gift_card" || gc.Status != "active" {
		t.Fatalf("card %+v", gc)
	}
	eq(t, "card balance", gc.Balance, "1000")
	_, err := s.SellGiftCard(f.Ctx, pos.GiftCardSaleInput{ShiftID: shift.ID, Code: "GC-0001", Amount: d("50")})
	wantCode(t, err, "card_code_taken")
	auto := must(s.SellGiftCard(f.Ctx, pos.GiftCardSaleInput{ShiftID: shift.ID, Amount: d("200"), Method: "card", Reference: "slip 7"}))
	if len(auto.Code) != 14 {
		t.Errorf("generated code %q", auto.Code)
	}
	assertStoredValue(t, f, "1200")

	// 2. A walk-in pays 640 with 500 from the card and 200 cash: 60 change.
	r1 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("2"), Tenders: []sales.Tender{
		{Method: "gift_card", Amount: d("500"), Reference: "GC-0001"}, tender("cash", "200")}})
	eq(t, "change", r1.ChangeDue, "60")
	eq(t, "card after", must(s.GetCard(f.Ctx, "GC-0001")).Balance, "500")
	assertStoredValue(t, f, "700")
	_, err = s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("2"), Tenders: []sales.Tender{
		{Method: "gift_card", Amount: d("600"), Reference: "GC-0001"}, tender("cash", "")}})
	wantCode(t, err, "insufficient_balance")
	_, err = s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{
		{Method: "store_credit", Amount: d("100"), Reference: "GC-0001"}, tender("cash", "")}})
	wantCode(t, err, "wrong_card_kind")
	_, err = s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{
		{Method: "gift_card", Amount: d("100"), Reference: "NOPE"}, tender("cash", "")}})
	wantCode(t, err, "not_found")

	// 3. Ali buys five on credit (1,600) and earns 160 points (worth 160): Dr Loyalty expense / Cr Stored value.
	ali := f.Customer("Ali", d("50000"), 30)
	r2 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, CustomerID: ali, Lines: sh.lines("5"), Tenders: []sales.Tender{}})
	la := must(s.GetLoyaltyAccount(f.Ctx, ali))
	eq(t, "points earned", la.Points, "160")
	eq(t, "points value", la.Value, "160")
	eq(t, "Loyalty expense 6390", f.AccountBalance("6390"), "160")
	assertStoredValue(t, f, "860")

	// 4. Ali pays 320: 100 with points (100 points), 220 cash; he earns 22 points on the 220.
	sh.sell(t, pos.SaleInput{ShiftID: shift.ID, CustomerID: ali, Lines: sh.lines("1"), Tenders: []sales.Tender{
		{Method: "points", Amount: d("100")}, tender("cash", "220")}})
	la = must(s.GetLoyaltyAccount(f.Ctx, ali))
	eq(t, "points after redeeming", la.Points, "82")
	eq(t, "Ali owes nothing more", f.PartyBalance(ali, "ar"), "1600")
	assertStoredValue(t, f, "782")
	_, err = s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, CustomerID: ali, Lines: sh.lines("1"), Tenders: []sales.Tender{
		{Method: "points", Amount: d("5")}, tender("cash", "")}})
	wantCode(t, err, "points_below_minimum")
	_, err = s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, CustomerID: ali, Lines: sh.lines("1"), Tenders: []sales.Tender{
		{Method: "points", Amount: d("90")}, tender("cash", "")}})
	wantCode(t, err, "insufficient_points")
	_, err = s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{
		{Method: "points", Amount: d("50")}, tender("cash", "")}})
	wantCode(t, err, "customer_required")

	// 5. One of Ali's five comes back on his account: a fifth of the 160 points goes (32).
	must(s.Return(f.Ctx, pos.ReturnInput{ShiftID: shift.ID, InvoiceID: r2.ID, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("1")}}}))
	la = must(s.GetLoyaltyAccount(f.Ctx, ali))
	eq(t, "points after the return", la.Points, "50")
	assertStoredValue(t, f, "750")

	// 6. A walk-in returns one piece of r1 to store credit: a voucher of 320 (Cr Stored value).
	ret := must(s.Return(f.Ctx, pos.ReturnInput{ShiftID: shift.ID, InvoiceID: r1.ID, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("1")}},
		RefundMethod: "store_credit"}))
	if ret.Voucher == nil || ret.Voucher.Kind != "store_credit" || ret.RefundMethod != "store_credit" {
		t.Fatalf("store credit return %+v", ret)
	}
	eq(t, "voucher", ret.Voucher.Balance, "320")
	assertStoredValue(t, f, "1070")
	// ... used as a tender on the next sale.
	sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{
		{Method: "store_credit", Amount: d("320"), Reference: ret.Voucher.Code}}})
	eq(t, "voucher used", must(s.GetCard(f.Ctx, ret.Voucher.Code)).Balance, "0")
	assertStoredValue(t, f, "750")

	// 7. A receipt paid by gift card is voided: the card gets its money back. Ali's credit receipt
	// is voided: the points it earned go.
	r3 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{
		{Method: "gift_card", Amount: d("320"), Reference: "GC-0001"}}})
	eq(t, "card before void", must(s.GetCard(f.Ctx, "GC-0001")).Balance, "180")
	if err := s.Void(f.Ctx, pos.VoidInput{InvoiceID: r3.ID, Reason: "Wrong item"}); err != nil {
		t.Fatal(err)
	}
	eq(t, "card after void", must(s.GetCard(f.Ctx, "GC-0001")).Balance, "500")
	r4 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, CustomerID: ali, Lines: sh.lines("1"), Tenders: []sales.Tender{}})
	eq(t, "points before void", must(s.GetLoyaltyAccount(f.Ctx, ali)).Points, "82")
	if err := s.Void(f.Ctx, pos.VoidInput{InvoiceID: r4.ID, Reason: "Duplicate"}); err != nil {
		t.Fatal(err)
	}
	eq(t, "points after void", must(s.GetLoyaltyAccount(f.Ctx, ali)).Points, "50")
	assertStoredValue(t, f, "750")

	// 8. A blocked card cannot pay.
	must(s.SetCardStatus(f.Ctx, pos.CardStatusInput{Code: "GC-0001", Status: "blocked", Reason: "Reported lost"}))
	_, err = s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{
		{Method: "gift_card", Amount: d("100"), Reference: "GC-0001"}, tender("cash", "")}})
	wantCode(t, err, "card_blocked")

	// 9. A point is now worth 2: Ali's 50 points are revalued to 100 (Dr Loyalty expense 50).
	prog = must(s.SaveLoyaltyProgram(f.Ctx, pos.LoyaltyProgram{PointsPerUnit: d("0.1"), PointValue: d("2"), MinRedeemPoints: d("10"), IsActive: true,
		Version: prog.Version}))
	eq(t, "revalued", prog.Revalued, "50")
	eq(t, "Ali's points value", must(s.GetLoyaltyAccount(f.Ctx, ali)).Value, "100")
	assertStoredValue(t, f, "800")
	_, err = s.SaveLoyaltyProgram(f.Ctx, pos.LoyaltyProgram{PointsPerUnit: d("0.1"), PointValue: d("2"), IsActive: true, Version: 1})
	wantCode(t, err, "version_conflict")

	// The shift report: gift cards sold (cash in the drawer) and the stored-value tenders.
	x := must(s.XReport(f.Ctx, shift.ID))
	eq(t, "gift cards sold", x.GiftCardsSold, "1200")
	eq(t, "gift card cash", x.GiftCardCash, "1000")
	eq(t, "gift card tenders", tenderOf(x, "gift_card").Amount, "500")
	eq(t, "points tenders", tenderOf(x, "points").Amount, "100")
	eq(t, "store credit tenders", tenderOf(x, "store_credit").Amount, "320")
	// 1,000 float + 1,000 gift card + 140 (200 − 60 change) + 220 cash.
	eq(t, "expected cash", x.ExpectedCash, "2360")
	closed := must(s.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: shift.ID, Denominations: []pos.Denomination{{Value: d("2360"), Count: 1}}}))
	eq(t, "no variance", *closed.Shift.Variance, "0")
	assertStoredValue(t, f, "800")
}
