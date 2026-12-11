package scenarios

import (
	"testing"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/reports"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 9 through the Owner Dashboard report itself (reports.Service.Dashboard) for January
// 2027. The month is built exactly as TestS09OwnerMonthView builds it; every tile must show the
// number in doc 23.
func TestS09OwnerDashboard(t *testing.T) {
	w := newWorld(t, testkit.Options{})
	f := w.f

	// Scenario 0: Shampoo bought for 25,000 cash on day 1, 30 sold at the POS on day 2.
	sh := w.item(inventory.ItemInput{Name: "Shampoo 200ml", Barcode: "8961000000017", Uom: "pcs", CostPrice: d("250"), SalePrice: d("320")})
	w.purchase(purchase.QuickPurchaseInput{VendorID: w.vendor("Vendor X"), Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: sh.ID, Qty: d("100"), UnitPrice: d("250")}}})
	w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: sh.ID, Qty: d("30"), UnitPrice: pd("320")}}, Payments: cash("9600")})

	// Scenario 1, all steps; Ali has 20 credit days so the bill is overdue at month end.
	g := w.giftSetSteps1to6()
	ali := w.customer("Ali", "50000", 20)
	inv := w.sale(sales.SaleInput{Kind: "quick", Date: testkit.Day(3), CustomerID: ali,
		Lines: []sales.SaleLine{{ItemID: g.set.ID, Qty: d("6"), UnitPrice: pd("3500")}}, Payments: cash("10000")})
	ok(w.sell.ReceivePayment(f.Ctx, sales.ReceiptInput{CompanyID: f.CompanyID, CustomerID: ali, Date: testkit.Day(18), Method: "cash", Amount: d("5000")}))
	w.check()
	ok(w.sell.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: inv.ID, Date: testkit.Day(25),
		Lines: []sales.ReturnLine{{InvoiceLineID: inv.Lines[0].ID, Qty: d("1")}}}))
	w.check()

	// A: Vendor L, 1 Old Lamp @ 500 cash. B: POS, 1 Old Lamp @ 400 cash, below cost.
	lamp := w.item(inventory.ItemInput{Name: "Old Lamp", Uom: "pcs", SalePrice: d("600")})
	w.purchase(purchase.QuickPurchaseInput{VendorID: w.vendor("Vendor L"), Date: testkit.Day(26), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: lamp.ID, Qty: d("1"), UnitPrice: d("500")}}})
	w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(27), Lines: []sales.SaleLine{{ItemID: lamp.ID, Qty: d("1"), UnitPrice: pd("400")}}, Payments: cash("400")})
	// C and D: Rent 2,000 and Electricity 500, cash.
	w.expense("6200", "2000", "Rent", 28)
	w.expense("6210", "500", "Electricity", 29)

	// The Owner Dashboard for the month, as the API serves it.
	db := ok((&reports.Service{Pool: f.Pool}).Dashboard(f.Ctx, f.CompanyID, reports.Range{From: testkit.Day(1), To: testkit.Day(31)}))
	if db.From != "2027-01-01" || db.To != "2027-01-31" {
		t.Errorf("dashboard range %s..%s, want 2027-01-01..2027-01-31", db.From, db.To)
	}
	w.eq("total purchases", db.Purchases, "48100")
	w.eq("total sales (net)", db.Sales, "27500")
	w.eq("cost of goods sold", db.COGS, "19500")
	w.eq("gross profit", db.GrossProfit, "8000")
	w.eq("other income", db.OtherIncome, "0")
	w.eq("expenses", db.Expenses, "2500")
	w.eq("net profit", db.NetProfit, "5500")
	w.eq("cash in hand", db.CashInHand, "84400")
	w.eq("bank balance", db.BankBalance, "94000")
	w.eq("customers owe", db.Receivable, "2500")
	w.eq("we owe vendors", db.Payable, "4000")
	w.eq("stock value", db.StockValue, "29000")

	// Overdue list: Ali 2,500.
	if db.OverdueCount != 1 || len(db.Overdue) != 1 || db.Overdue[0].PartyID != ali {
		t.Fatalf("overdue at month end: count %d, %+v; want Ali only", db.OverdueCount, db.Overdue)
	}
	w.eq("overdue: Ali", db.Overdue[0].Amount, "2500")
	w.eq("overdue total", db.OverdueAmount, "2500")
	if db.Overdue[0].DaysOverdue <= 0 {
		t.Errorf("Ali days overdue = %d, want > 0", db.Overdue[0].DaysOverdue)
	}
	overdueAlert := false
	for _, a := range db.Alerts {
		overdueAlert = overdueAlert || a.Kind == "overdue"
	}
	if !overdueAlert {
		t.Errorf("no overdue alert: %+v", db.Alerts)
	}

	// Top-profit products: Bridal Gift Set 6,000 · Shampoo 2,100. Loss-making: Old Lamp −100.
	if len(db.TopProfit) != 2 || db.TopProfit[0].ItemID != g.set.ID || db.TopProfit[1].ItemID != sh.ID {
		t.Fatalf("top-profit products: %+v, want Bridal Gift Set then Shampoo", db.TopProfit)
	}
	w.eq("top profit: Bridal Gift Set", db.TopProfit[0].Profit, "6000")
	w.eq("top profit: Shampoo", db.TopProfit[1].Profit, "2100")
	if len(db.LossMaking) != 1 || db.LossMaking[0].ItemID != lamp.ID {
		t.Fatalf("loss-making products: %+v, want Old Lamp only", db.LossMaking)
	}
	w.eq("loss-making: Old Lamp", db.LossMaking[0].Profit, "-100")
	w.check()
}
