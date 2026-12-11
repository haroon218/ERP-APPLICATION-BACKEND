package scenarios

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 0 — Simple product: new item, Quick Purchase paid in cash, POS sale by barcode.
func TestS00SimpleProduct(t *testing.T) {
	w := newWorld(t, testkit.Options{})
	f := w.f

	// Step 1: New Item with only the simple fields.
	cat := ok(w.inv.CreateCategory(f.Ctx, inventory.CategoryInput{CompanyID: f.CompanyID, Name: "Toiletries"}))
	reorder := d("75")
	sh := w.item(inventory.ItemInput{Name: "Shampoo 200ml", Barcode: "8961000000017", Uom: "pcs", CostPrice: d("250"), SalePrice: d("320"),
		CategoryID: cat.ID, ReorderLevel: &reorder})
	var sections []inventory.FormSection
	f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		sections, err = inventory.FormSchema(ctx, tx, sh.ID)
		return
	})
	if len(sections) != 1 || sections[0].Key != "basic" {
		t.Errorf("item form of a simple item shows %+v, want only the basic section (no lot, weight, BOM or bin)", sections)
	}
	w.check()

	// Step 2: Quick Purchase from vendor X, 100 pcs @ 250, paid in cash.
	x := w.vendor("Vendor X")
	bill := w.purchase(purchase.QuickPurchaseInput{VendorID: x, Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: sh.ID, Qty: d("100"), UnitPrice: d("250")}}})
	w.eq("bill total", bill.Total, "25000")
	w.eq("bill paid", bill.Paid, "25000")
	w.eq("inventory", w.acc("1400"), "25000")
	w.eq("cash after purchase", w.acc("1100"), "75000")
	for _, r := range ok(w.inv.ReorderList(f.Ctx, f.CompanyID)) {
		if r.ItemID == sh.ID {
			t.Errorf("with 100 in stock Shampoo must not be on the reorder list (level 75)")
		}
	}

	// Step 3: POS (pos.Lookup and pos.Sell), scan the barcode, 30 @ 320, cash 9,600, no customer.
	reg := w.openRegister(2)
	hit := reg.lookup("8961000000017")
	if hit.ItemID != sh.ID {
		t.Fatalf("barcode scan found %s, want Shampoo", hit.Name)
	}
	w.eq("scan price", hit.Price, "320")
	w.eq("scan stock", hit.Stock, "100")
	res := reg.sale(2, []sales.SaleLine{{ItemID: hit.ItemID, Qty: d("30"), UnitPrice: pd("320")}}, cash("9600"))
	w.eq("change", res.ChangeDue, "0")
	w.eq("sale total", res.Total, "9600")
	w.eq("sale cost", res.CostTotal, "7500")
	w.eq("sale profit", res.Profit, "2100")

	// Stock on hand: 70 pcs, 17,500, average 250.
	w.eq("stock", f.StockQty(sh.ID), "70")
	w.eq("stock value", f.StockValue(sh.ID), "17500")
	var avg dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		avg, err = inventory.AvgCost(ctx, tx, f.CompanyID, sh, res.Lines[0].LotID)
		return
	})
	w.eq("average cost", avg, "250")

	// Profit by product: qty 30, revenue 9,600, cost 7,500, profit 2,100, margin 21.88%.
	p := w.profitByProduct()[sh.ID]
	w.eq("profit by product qty", p.Qty, "30")
	w.eq("profit by product revenue", p.Revenue, "9600")
	w.eq("profit by product cost", p.Cost, "7500")
	w.eq("profit by product profit", p.Profit, "2100")
	w.eq("profit by product margin %", p.Profit.Div(p.Revenue).Mul(dec.I(100)).Round(2), "21.88")

	// P&L: sales 9,600, COGS 7,500, gross profit 2,100. Walk-in sale: straight to cash, no AR.
	w.eq("sales", w.cr("4100"), "9600")
	w.eq("COGS", w.acc("5100"), "7500")
	w.eq("net profit", w.profitLoss().net, "2100")
	w.eq("AR untouched", w.acc("1300"), "0")

	// Cash book: 100,000 − 25,000 + 9,600.
	w.eq("cash", w.acc("1100"), "84600")

	// Vendor X ledger: bill 25,000, payment 25,000, balance 0.
	led := ok(w.buy.VendorLedger(f.Ctx, purchase.LedgerFilter{VendorID: x}))
	if len(led.Rows) != 2 {
		t.Fatalf("vendor X ledger rows: %+v", led.Rows)
	}
	billRow, payRow := led.Rows[0], led.Rows[1]
	if billRow.Credit.IsZero() {
		billRow, payRow = payRow, billRow
	}
	w.eq("ledger bill", billRow.Credit, "25000")
	w.eq("ledger payment", payRow.Debit, "25000")
	w.eq("ledger closing", led.Closing, "0")
	w.eq("vendor X balance", f.PartyBalance(x, "ap"), "0")

	// Reorder report: 70 ≤ 75, so Shampoo is listed now.
	listed := false
	for _, r := range ok(w.inv.ReorderList(f.Ctx, f.CompanyID)) {
		if r.ItemID == sh.ID {
			listed = true
			w.eq("reorder on hand", r.OnHand, "70")
			w.eq("reorder level", r.ReorderLevel, "75")
		}
	}
	if !listed {
		t.Errorf("Shampoo (70 ≤ 75) is missing from the reorder list")
	}
	w.check()
}
