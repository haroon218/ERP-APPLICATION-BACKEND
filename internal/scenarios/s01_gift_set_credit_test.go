package scenarios

import (
	"testing"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 1 — Buy from four vendors, pack a gift set, sell on credit, receive, return.
func TestS01GiftSetCredit(t *testing.T) {
	w := newWorld(t, testkit.Options{})
	f := w.f
	g := w.giftSetSteps1to6()

	// After step 6: components 0, Gift Set 10 @ 2,300 = 23,000; labor 400 owed.
	w.eq("assembly input cost", g.assembly.InputCost, "22600")
	w.eq("assembly labor", g.assembly.ChargeCost, "400")
	w.eq("assembly cost per set", g.assembly.Outputs[0].UnitCost, "2300")
	for _, c := range []inventory.Item{g.necklace, g.earrings, g.ring, g.box, g.ribbon} {
		w.eq(c.Name+" on hand", f.StockQty(c.ID), "0")
		w.eq(c.Name+" value", f.StockValue(c.ID), "0")
	}
	w.eq("gift sets", f.StockQty(g.set.ID), "10")
	w.eq("gift set value", f.StockValue(g.set.ID), "23000")
	w.eq("wages payable", w.cr("2200"), "400")

	// Step 7, day 3: Quick Sale to Ali, 6 @ 3,500 = 21,000, cash 10,000 received.
	ali := w.customer("Ali", "50000", 20)
	inv := w.sale(sales.SaleInput{Kind: "quick", Date: testkit.Day(3), CustomerID: ali,
		Lines: []sales.SaleLine{{ItemID: g.set.ID, Qty: d("6"), UnitPrice: pd("3500")}}, Payments: cash("10000")})
	w.eq("invoice total", inv.Total, "21000")
	w.eq("received", inv.Paid, "10000")
	w.eq("on credit", inv.Credit, "11000")
	if inv.DueDate == nil || !inv.DueDate.Equal(testkit.Day(23)) {
		t.Errorf("due date %v, want day 23", inv.DueDate)
	}
	w.eq("line unit cost", inv.Lines[0].UnitCost, "2300")
	w.eq("line cost", inv.Lines[0].CostTotal, "13800")
	w.eq("line profit", inv.Lines[0].Profit, "7200")

	// After step 7 (spec step 8).
	w.eq("P&L revenue", w.cr("4100"), "21000")
	w.eq("P&L COGS", w.acc("5100"), "13800")
	w.eq("P&L gross profit", w.profitLoss().net, "7200")
	w.eq("gift sets left", f.StockQty(g.set.ID), "4")
	w.eq("gift set value left", f.StockValue(g.set.ID), "9200")
	w.eq("Ali owes", f.PartyBalance(ali, "ar"), "11000")
	w.eq("vendor B payable", f.PartyBalance(g.b, "ap").Neg(), "4000")
	payables := ok(w.buy.Payables(f.Ctx, purchase.PayablesFilter{AsOf: testkit.Day(3)})).Items
	if len(payables) != 1 || payables[0].VendorID != g.b || !payables[0].DueDate.Equal(testkit.Day(31)) {
		t.Errorf("payables: %+v, want vendor B 4,000 due day 31", payables)
	} else {
		w.eq("vendor B open", payables[0].Open, "4000")
	}

	// Step 9, day 18: Receive Payment, Ali 5,000 cash; the open bill is taken oldest first.
	rcpt := ok(w.sell.ReceivePayment(f.Ctx, sales.ReceiptInput{CompanyID: f.CompanyID, CustomerID: ali, Date: testkit.Day(18), Method: "cash", Amount: d("5000")}))
	w.check()
	w.eq("Ali after receipt", rcpt.Balance, "6000")
	out := ok(w.sell.Outstanding(f.Ctx, f.CompanyID, ali, testkit.Day(18)))
	if len(out.OpenItems) != 1 {
		t.Fatalf("open items: %+v", out.OpenItems)
	}
	w.eq("open item amount", out.OpenItems[0].Amount, "21000")
	w.eq("open item open", out.OpenItems[0].Open, "6000")

	// Overdue list: empty on day 22, Ali 6,000 one day overdue on day 24.
	due := ok(w.sell.DueList(f.Ctx, sales.DueFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(22), OverdueOnly: true}))
	if len(due.Customers) != 0 {
		t.Errorf("day 22 overdue list should be empty: %+v", due.Customers)
	}
	due = ok(w.sell.DueList(f.Ctx, sales.DueFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(24), OverdueOnly: true}))
	if len(due.Customers) != 1 || due.Customers[0].PartyID != ali {
		t.Fatalf("day 24 overdue list: %+v", due.Customers)
	}
	w.eq("Ali overdue", due.Customers[0].Overdue, "6000")
	if due.Customers[0].MaxDaysOverdue != 1 {
		t.Errorf("Ali is %d days overdue, want 1", due.Customers[0].MaxDaysOverdue)
	}

	// Step 10, day 25: Sales Return of 1 Gift Set, credited to Ali's account.
	ret := ok(w.sell.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: inv.ID, Date: testkit.Day(25),
		Lines: []sales.ReturnLine{{InvoiceLineID: inv.Lines[0].ID, Qty: d("1")}}}))
	w.check()
	w.eq("return value", ret.Total, "3500")
	w.eq("return cost", ret.CostTotal, "2300")

	// The invoice screen: who, where, what came back and what is still owed (web Sell → Invoices).
	got := ok(w.sell.GetInvoice(f.Ctx, inv.ID))
	if got.CustomerName != "Ali" || got.WarehouseName == "" || got.Lines[0].BaseUomCode == "" || got.Lines[0].UomCode == "" {
		t.Errorf("invoice names: customer %q, warehouse %q, units %q / %q", got.CustomerName, got.WarehouseName, got.Lines[0].UomCode, got.Lines[0].BaseUomCode)
	}
	w.eq("invoice still owed", got.Open, "2500")
	w.eq("invoice returned qty", got.Lines[0].ReturnedQty, "1")
	rows, _, err := w.sell.ListInvoices(f.Ctx, sales.InvoiceFilter{CompanyID: f.CompanyID, CustomerID: ali})
	if err != nil || len(rows) != 1 {
		t.Fatalf("Ali's invoices: %+v", rows)
	}
	w.eq("invoice row still owed", rows[0].Open, "2500")
	w.eq("invoice row returned", rows[0].ReturnedAmount, "3500")
	w.eq("invoice row profit after the return", rows[0].Profit.Sub(rows[0].ReturnedProfit), "6000")

	// Ali's khata: sale +21,000, payment −10,000, payment −5,000, return −3,500 = 2,500.
	k := ok(w.sell.Khata(f.Ctx, sales.KhataFilter{CompanyID: f.CompanyID, PartyID: ali}))
	want := []struct{ dr, cr, bal string }{{"21000", "0", "21000"}, {"0", "10000", "11000"}, {"0", "5000", "6000"}, {"0", "3500", "2500"}}
	if len(k.Rows) != len(want) {
		t.Fatalf("khata rows: %+v", k.Rows)
	}
	for i, x := range want {
		w.eq("khata debit", k.Rows[i].Debit, x.dr)
		w.eq("khata credit", k.Rows[i].Credit, x.cr)
		w.eq("khata balance", k.Rows[i].Balance, x.bal)
	}
	w.eq("Ali balance", f.PartyBalance(ali, "ar"), "2500")

	// Stock: Gift Set 5, value 11,500.
	w.eq("gift sets after return", f.StockQty(g.set.ID), "5")
	w.eq("gift set value after return", f.StockValue(g.set.ID), "11500")

	// P&L: sales 21,000, returns 3,500, net revenue 17,500, COGS 11,500, profit 6,000.
	w.eq("sales", w.cr("4100"), "21000")
	w.eq("sales returns", w.acc("4110"), "3500")
	w.eq("COGS", w.acc("5100"), "11500")
	w.eq("profit", w.profitLoss().net, "6000")

	// Profit by product: Bridal Gift Set qty 5 net, revenue 17,500, cost 11,500, profit 6,000.
	p := w.profitByProduct()[g.set.ID]
	w.eq("profit by product qty", p.Qty, "5")
	w.eq("profit by product revenue", p.Revenue, "17500")
	w.eq("profit by product cost", p.Cost, "11500")
	w.eq("profit by product profit", p.Profit, "6000")

	// Balance sheet: Cash 102,400 · Bank 94,000 · Inventory 11,500 · AR 2,500 = 210,400;
	// AP 4,000 · Wages Payable 400 · Equity 200,000 + profit 6,000.
	w.eq("cash", w.acc("1100"), "102400")
	w.eq("bank", w.acc("1200"), "94000")
	w.eq("inventory", w.acc("1400"), "11500")
	w.eq("AR", w.acc("1300"), "2500")
	w.eq("total assets", w.acc("1100").Add(w.acc("1200")).Add(w.acc("1400")).Add(w.acc("1300")), "210400")
	w.eq("AP", w.cr("2100"), "4000")
	w.eq("wages payable", w.cr("2200"), "400")
	w.eq("owner's capital", w.cr("3100"), "200000")

	// Item Story inputs (the Item Story report itself is part of the reports engine): made 10 at
	// 2,300 each = components 2,260 + labor 40; sold Ali 6; returned 1; left 5 worth 11,500.
	w.eq("story: components per set", g.assembly.InputCost.Div(d("10")), "2260")
	w.eq("story: labor per set", g.assembly.ChargeCost.Div(d("10")), "40")
	if n := w.count(`SELECT count(DISTINCT vendor_id) FROM purchase.vendor_bills WHERE company_id = $1 AND status = 'posted'`, f.CompanyID); n != 4 {
		t.Errorf("story: bought from %d vendors, want 4", n)
	}
	w.check()
}
