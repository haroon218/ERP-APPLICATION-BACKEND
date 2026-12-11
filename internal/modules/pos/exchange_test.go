package pos_test

import (
	"context"
	"testing"

	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/reports"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/testkit"
)

// Exchanges in one cart (the credit pays the new sale, the rest is paid out in cash or as store
// credit, or the customer pays the difference) and a return without a receipt, which needs
// pos.return.no_receipt, comes back at the current cost and is listed in the void/discount audit.
func TestExchangeAndNoReceiptReturn(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	s := sh.s
	shift := sh.open(t, "1000")
	r1 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("4"), Tenders: []sales.Tender{tender("cash", "")}}) // 1,280

	// 1. Two back (640), one new (320): 320 is paid out in cash.
	ex := must(s.Exchange(f.Ctx, pos.ExchangeInput{ShiftID: shift.ID,
		Return: pos.ReturnInput{ReceiptNo: r1.DocNo, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("2")}}, Reason: "Wrong size"},
		Sale:   pos.SaleInput{Lines: sh.lines("1")}}))
	f.AssertInvariants()
	eq(t, "credit", ex.Credit, "640")
	eq(t, "applied", ex.Applied, "320")
	eq(t, "paid out", ex.Refunded, "320")
	eq(t, "net due", ex.NetDue, "-320")
	if ex.Sale == nil || ex.RefundMethod != "cash" || ex.Return.RefundMethod != "exchange" {
		t.Fatalf("exchange %+v", ex)
	}
	eq(t, "new receipt paid by the exchange", ex.Sale.Paid, "320")
	eq(t, "POS clearing 1240", f.AccountBalance("1240"), "0")
	eq(t, "stock", f.StockQty(sh.shampoo.ID), "97") // 100 − 4 + 2 − 1

	// 2. One back (320), three new (960): the customer pays 640, from 700 cash.
	ex2 := must(s.Exchange(f.Ctx, pos.ExchangeInput{ShiftID: shift.ID,
		Return: pos.ReturnInput{ReceiptNo: r1.DocNo, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("1")}}},
		Sale:   pos.SaleInput{Lines: sh.lines("3"), Tenders: []sales.Tender{tender("cash", "700")}}}))
	f.AssertInvariants()
	eq(t, "applied", ex2.Applied, "320")
	eq(t, "nothing paid out", ex2.Refunded, "0")
	eq(t, "net due", ex2.NetDue, "640")
	eq(t, "change", ex2.Sale.ChangeDue, "60")
	eq(t, "POS clearing 1240", f.AccountBalance("1240"), "0")

	// 3. Everything back, nothing new, the rest as store credit: a voucher of 320.
	r2 := sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cash", "")}})
	ex3 := must(s.Exchange(f.Ctx, pos.ExchangeInput{ShiftID: shift.ID, RefundMethod: "store_credit",
		Return: pos.ReturnInput{InvoiceID: r2.ID, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("1")}}}}))
	f.AssertInvariants()
	if ex3.Sale != nil || ex3.Voucher == nil {
		t.Fatalf("store credit exchange %+v", ex3)
	}
	eq(t, "voucher", ex3.Voucher.Balance, "320")
	eq(t, "Stored value 2400", f.AccountBalance("2400"), "-320")
	eq(t, "POS clearing 1240", f.AccountBalance("1240"), "0")

	// The new half of an exchange cannot be voided; "exchange" is not a tender of its own.
	wantCode(t, s.Void(f.Ctx, pos.VoidInput{InvoiceID: ex.Sale.ID, Reason: "oops"}), "exchange_receipt")
	_, err := s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("exchange", "320")}})
	wantCode(t, err, "bad_payment_method")
	_, err = s.Return(f.Ctx, pos.ReturnInput{ShiftID: shift.ID, InvoiceID: r2.ID, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("1")}}, RefundMethod: "exchange"})
	wantCode(t, err, "bad_refund_method")

	// 4. A return without a receipt: refused to a cashier without pos.return.no_receipt.
	items := []sales.NoInvoiceReturnLine{{ItemID: sh.shampoo.ID, Qty: d("1")}}
	cashier := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{pos.PermSaleCreate: true, pos.PermReturnCreate: true}})
	_, err = s.Return(cashier, pos.ReturnInput{ShiftID: shift.ID, NoReceipt: true, Items: items, Reason: "Gift, no receipt"})
	wantCode(t, err, "override_required")
	_, err = s.Return(f.Ctx, pos.ReturnInput{ShiftID: shift.ID, NoReceipt: true, Items: items})
	wantCode(t, err, "reason_required")
	nr := must(s.Return(f.Ctx, pos.ReturnInput{ShiftID: shift.ID, NoReceipt: true, Items: items, Reason: "Gift, no receipt"}))
	f.AssertInvariants()
	if !nr.NoReceipt || nr.RefundMethod != "cash" {
		t.Fatalf("no-receipt return %+v", nr)
	}
	eq(t, "refunded at the selling price", nr.Refunded, "320")
	eq(t, "back at the current cost", nr.CostTotal, "250")

	// 5. An exchange whose return has no receipt: one back, one new, nothing to pay.
	ex4 := must(s.Exchange(f.Ctx, pos.ExchangeInput{ShiftID: shift.ID,
		Return: pos.ReturnInput{NoReceipt: true, Items: items, Reason: "Swap, no receipt"},
		Sale:   pos.SaleInput{Lines: sh.lines("1")}}))
	f.AssertInvariants()
	eq(t, "net due", ex4.NetDue, "0")
	eq(t, "POS clearing 1240", f.AccountBalance("1240"), "0")

	x := must(s.XReport(f.Ctx, shift.ID))
	if x.Exchanges != 4 || x.NoReceiptReturns != 2 || x.Returns != 5 {
		t.Errorf("x: exchanges %d no-receipt %d returns %d", x.Exchanges, x.NoReceiptReturns, x.Returns)
	}
	eq(t, "cash refunds", x.CashRefunds, "640")    // 320 paid out in exchange 1 + 320 no-receipt refund
	eq(t, "other refunds", x.OtherRefunds, "320")  // the store-credit voucher
	eq(t, "cash sales", x.CashSales, "2240")       // r1 1,280 + exchange 2 640 + r2 320
	eq(t, "expected cash", x.ExpectedCash, "2600") // 1,000 + 2,240 − 640
	eq(t, "exchange tenders", tenderOf(x, "exchange").Amount, "960")

	// The void/discount audit lists the returns taken without a receipt.
	rs := &reports.Service{Pool: f.Pool}
	va := must(rs.VoidDiscountAudit(f.Ctx, reports.POSFilter{Range: reports.Range{From: testkit.Day(2), To: testkit.Day(2)}}, "return_no_receipt", reports.PageReq{}))
	if len(va.Items) != 2 || va.Items[0].Reason == nil || *va.Items[0].Reason != "Gift, no receipt" {
		t.Fatalf("void/discount audit %+v", va.Items)
	}
	eq(t, "audited amount", *va.Items[0].Amount, "320")
}
