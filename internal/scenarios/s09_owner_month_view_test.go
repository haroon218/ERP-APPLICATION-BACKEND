package scenarios

import (
	"testing"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 9 — one month in one company: Scenario 0, Scenario 1, a loss-making lamp and two
// expenses, then the owner's month view.
//
// The Owner Dashboard report belongs to the reports engine, which is not built yet. Each tile is
// computed here from the ledger and the module reports that exist (vendor bills, profit by product,
// due list), with the same definition the dashboard uses (doc 23).
func TestS09OwnerMonthView(t *testing.T) {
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

	// A: Vendor L, 1 Old Lamp @ 500 cash.
	lamp := w.item(inventory.ItemInput{Name: "Old Lamp", Uom: "pcs", SalePrice: d("600")})
	w.purchase(purchase.QuickPurchaseInput{VendorID: w.vendor("Vendor L"), Date: testkit.Day(26), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: lamp.ID, Qty: d("1"), UnitPrice: d("500")}}})
	// B: POS, 1 Old Lamp @ 400 cash, below cost: the line is flagged.
	ls := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(27), Lines: []sales.SaleLine{{ItemID: lamp.ID, Qty: d("1"), UnitPrice: pd("400")}}, Payments: cash("400")})
	if !ls.Lines[0].BelowCost {
		t.Errorf("the Old Lamp line sold below cost must be flagged")
	}
	w.eq("lamp profit", ls.Profit, "-100")
	// C and D: Rent 2,000 and Electricity 500, cash.
	w.expense("6200", "2000", "Rent", 28)
	w.expense("6210", "500", "Electricity", 29)

	// The month view as of day 31.
	var purchases dec.Decimal
	for _, b := range ok(w.buy.ListBills(f.Ctx, purchase.ListFilter{CompanyID: f.CompanyID, Status: "posted", Limit: 200})).Items {
		purchases = purchases.Add(b.Total)
	}
	w.eq("total purchases", purchases, "48100")
	netSales := w.cr("4100").Sub(w.acc("4110"))
	w.eq("total sales (net)", netSales, "27500")
	w.eq("cost of goods sold", w.acc("5100"), "19500")
	w.eq("gross profit", netSales.Sub(w.acc("5100")), "8000")
	w.eq("expenses", w.acc("6200").Add(w.acc("6210")), "2500")
	w.eq("net profit", w.profitLoss().net, "5500")
	w.eq("cash in hand", w.acc("1100"), "84400")
	w.eq("bank balance", w.acc("1200"), "94000")
	w.eq("customers owe", w.acc("1300"), "2500")
	w.eq("we owe vendors", w.cr("2100"), "4000")
	w.eq("we owe vendor B", f.PartyBalance(g.b, "ap").Neg(), "4000")
	w.eq("stock value", w.acc("1400"), "29000")
	w.eq("stock value: Shampoo", f.StockValue(sh.ID), "17500")
	w.eq("stock value: Gift Set", f.StockValue(g.set.ID), "11500")

	due := ok(w.sell.DueList(f.Ctx, sales.DueFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(31), OverdueOnly: true}))
	if len(due.Customers) != 1 || due.Customers[0].PartyID != ali {
		t.Fatalf("overdue list at month end: %+v", due.Customers)
	}
	w.eq("overdue: Ali", due.Customers[0].Overdue, "2500")

	// Top-profit and loss-making products.
	p := w.profitByProduct()
	w.eq("profit: Bridal Gift Set", p[g.set.ID].Profit, "6000")
	w.eq("profit: Shampoo", p[sh.ID].Profit, "2100")
	w.eq("profit: Old Lamp", p[lamp.ID].Profit, "-100")
	var top, second, loss dec.Decimal
	for _, r := range p {
		switch {
		case r.Profit.GreaterThan(top):
			top, second = r.Profit, top
		case r.Profit.GreaterThan(second):
			second = r.Profit
		}
		if r.Profit.IsNegative() {
			loss = loss.Add(r.Profit)
		}
	}
	w.eq("top product profit", top, "6000")
	w.eq("second product profit", second, "2100")
	w.eq("loss-making products", loss, "-100")

	// Balance check: assets 209,900 = liabilities 4,400 + equity 200,000 + 5,500.
	assets := w.acc("1100").Add(w.acc("1200")).Add(w.acc("1400")).Add(w.acc("1300"))
	w.eq("assets", assets, "209900")
	w.eq("liabilities", w.cr("2100").Add(w.cr("2200")), "4400")
	w.eq("equity + profit", w.cr("3100").Add(w.profitLoss().net), "205500")
	w.check()
}
