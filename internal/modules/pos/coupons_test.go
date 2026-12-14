package pos_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// Coupons (R5, ADR-0042): EID20 gives 20% off bills of at least 500, twice. A cashier with no discount right
// uses it without a supervisor; anything beyond the coupon still needs one; a void gives the use back.
func TestCoupons(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	two := 2
	min := d("500")
	eid := must(sh.s.SaveCoupon(f.Ctx, uuid.Nil, pos.CouponInput{Code: " eid20 ", Name: "Eid", Kind: "percent", Value: d("20"), MinBill: &min, MaxUses: &two}))
	if eid.Code != "EID20" || eid.Uses != 0 {
		t.Fatalf("coupon = %+v", eid)
	}
	_, err := sh.s.SaveCoupon(f.Ctx, uuid.Nil, pos.CouponInput{Code: "EID20", Kind: "amount", Value: d("100")})
	wantCode(t, err, "duplicate_name")
	_, err = sh.s.SaveCoupon(f.Ctx, uuid.Nil, pos.CouponInput{Code: "BIG", Kind: "percent", Value: d("120")})
	wantCode(t, err, "bad_value")

	offer := must(sh.s.CheckCoupon(f.Ctx, pos.CouponCheck{Code: "eid20", Subtotal: d("640"), Date: testkit.Day(2).Format("2006-01-02")}))
	eq(t, "offer on 640", offer.Discount, "128")
	_, err = sh.s.CheckCoupon(f.Ctx, pos.CouponCheck{Code: "EID20", Subtotal: d("320")})
	wantCode(t, err, "coupon_min_bill")
	_, err = sh.s.CheckCoupon(f.Ctx, pos.CouponCheck{Code: "NOPE", Subtotal: d("320")})
	wantCode(t, err, "coupon_not_found")

	shift := sh.open(t, "0")
	_, cashier := sh.cashier(t, pos.PermSaleCreate)
	// 2 shampoos = 640; the till spreads 128 over the line.
	sale := func(discount, cash string, code string) (pos.SaleResult, error) {
		return sh.s.Sell(cashier, pos.SaleInput{ShiftID: shift.ID, ClientUUID: ids.New(), CouponCode: code,
			Lines:   []sales.SaleLine{{ItemID: sh.shampoo.ID, Qty: d("2"), Discount: d(discount)}},
			Tenders: []sales.Tender{tender("cash", cash)}})
	}
	_, err = sale("128", "512", "")
	wantCode(t, err, "discount_over_limit")
	r1, err := sale("128", "512", "EID20")
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	eq(t, "coupon bill", r1.Total, "512")
	// More than the coupon still needs a supervisor.
	_, err = sale("200", "440", "EID20")
	wantCode(t, err, "discount_over_limit")
	must(sale("128", "512", "eid20"))
	_, err = sale("128", "512", "EID20")
	wantCode(t, err, "coupon_used_up")

	// A voided receipt gives its use back.
	if err := sh.s.Void(f.Ctx, pos.VoidInput{InvoiceID: r1.ID, Reason: "Wrong table"}); err != nil {
		t.Fatal(err)
	}
	list := must(sh.s.ListCoupons(f.Ctx))
	if list[0].Uses != 1 {
		t.Fatalf("uses after void = %d, want 1", list[0].Uses)
	}
	must(sale("128", "512", "EID20"))
	f.AssertInvariants()
}
