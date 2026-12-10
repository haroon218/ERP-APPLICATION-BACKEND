package scenarios

import (
	"testing"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 6 — goods on approval: issue 3, the customer keeps 1 and returns 2.
func TestS06OnApproval(t *testing.T) {
	w := newWorld(t, testkit.Options{})
	f := w.f
	nk := w.item(inventory.ItemInput{Name: "Necklace", Uom: "pcs", SalePrice: d("1800")})
	sara := w.customer("Sara", "50000", 30)
	available := func() dec.Decimal { return f.StockQtyState(nk.ID, inventory.StateAvailable) }
	onApproval := func() dec.Decimal { return f.StockQtyState(nk.ID, inventory.StateOnApproval) }

	// Step 1: Quick Purchase, Vendor A, 5 @ 1,200 = 6,000 cash.
	bill := w.purchase(purchase.QuickPurchaseInput{VendorID: w.vendor("Vendor A"), Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: nk.ID, Qty: d("5"), UnitPrice: d("1200")}}})
	w.eq("bill", bill.Total, "6000")
	w.eq("after 1: available", available(), "5")
	w.eq("after 1: on approval", onApproval(), "0")
	w.eq("after 1: value", f.StockValue(nk.ID), "6000")
	w.eq("after 1: Sara", f.PartyBalance(sara, "ar"), "0")

	// Step 2: On Approval → New: Sara, 3 @ 1,800. No journal.
	journals := w.count(`SELECT count(*) FROM acct.journals WHERE company_id = $1`, f.CompanyID)
	note := ok(w.sell.IssueApproval(f.Ctx, sales.ApprovalInput{CompanyID: f.CompanyID, CustomerID: sara, WarehouseID: f.WarehouseID, Date: testkit.Day(2),
		Lines: []sales.ApprovalLine{{ItemID: nk.ID, Qty: d("3"), UnitPrice: pd("1800")}}}))
	w.check()
	w.eq("after 2: available", available(), "2")
	w.eq("after 2: on approval", onApproval(), "3")
	w.eq("after 2: value", f.StockValue(nk.ID), "6000")
	w.eq("after 2: inventory account", w.acc("1400"), "6000")
	w.eq("after 2: Sara", f.PartyBalance(sara, "ar"), "0")
	if n := w.count(`SELECT count(*) FROM acct.journals WHERE company_id = $1`, f.CompanyID); n != journals {
		t.Errorf("issuing on approval posted %d journals, want none", n-journals)
	}
	rows := ok(w.sell.ItemsOnApproval(f.Ctx, f.CompanyID, sara))
	if len(rows) != 1 {
		t.Fatalf("items on approval: %+v", rows)
	}
	w.eq("on approval report qty", rows[0].Qty, "3")
	w.eq("on approval report value at sale price", rows[0].SaleValue, "5400")
	w.eq("after 2: profit", w.profitLoss().net, "0")

	// Step 3: Settle: kept 1 (credit invoice 1,800), returned 2.
	res := ok(w.sell.SettleApproval(f.Ctx, sales.SettleInput{CompanyID: f.CompanyID, NoteID: note.ID, Date: testkit.Day(5),
		Lines: []sales.SettleLine{{LineID: note.Lines[0].ID, Kept: d("1"), Returned: d("2")}}}))
	w.check()
	if res.Invoice == nil {
		t.Fatalf("keeping 1 must create an invoice")
	}
	w.eq("invoice", res.Invoice.Total, "1800")
	w.eq("after 3: available", available(), "4")
	w.eq("after 3: on approval", onApproval(), "0")
	w.eq("after 3: value", f.StockValue(nk.ID), "4800")
	w.eq("after 3: Sara", f.PartyBalance(sara, "ar"), "1800")
	w.eq("after 3: AR", w.acc("1300"), "1800")
	w.eq("after 3: sales", w.cr("4100"), "1800")
	w.eq("after 3: COGS", w.acc("5100"), "1200")
	w.eq("after 3: profit", w.profitLoss().net, "600")
	if rows := ok(w.sell.ItemsOnApproval(f.Ctx, f.CompanyID, sara)); len(rows) != 0 {
		t.Errorf("nothing should be on approval after settling: %+v", rows)
	}
}
