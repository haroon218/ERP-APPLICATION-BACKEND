package scenarios

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 4 — a virtual combo holds no stock; selling it moves its components.
func TestS04VirtualCombo(t *testing.T) {
	w := newWorld(t, testkit.Options{})
	f := w.f
	tea := w.item(inventory.ItemInput{Name: "Tea", Uom: "pcs"})
	biscuit := w.item(inventory.ItemInput{Name: "Biscuit", Uom: "pcs"})
	combo := w.item(inventory.ItemInput{Name: "Tea + Biscuit", ItemType: "combo", SalePrice: d("70")})
	ok(w.mfg.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: combo.ID, Kind: "virtual",
		Lines: []mfg.BomLineInput{{ItemID: tea.ID, Qty: d("1")}, {ItemID: biscuit.ID, Qty: d("1")}}}))
	w.check()

	// Step 1: Vendor T, 50 Tea @ 30 and 50 Biscuit @ 20, cash.
	bill := w.purchase(purchase.QuickPurchaseInput{VendorID: w.vendor("Vendor T"), Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: tea.ID, Qty: d("50"), UnitPrice: d("30")}, {ItemID: biscuit.ID, Qty: d("50"), UnitPrice: d("20")}}})
	w.eq("bill", bill.Total, "2500")

	// The POS shows the combo as available: min over the components.
	var avail dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		avail, err = mfg.ComboAvailable(ctx, tx, f.CompanyID, combo.ID, f.WarehouseID)
		return
	})
	w.eq("combos available", avail, "50")

	// Step 2: POS, "Tea + Biscuit" × 1 @ 70, cash.
	s := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: combo.ID, Qty: d("1"), UnitPrice: pd("70")}}, Payments: cash("70")})
	w.eq("sale total", s.Total, "70")
	w.eq("line cost", s.Lines[0].CostTotal, "50")
	w.eq("line profit", s.Lines[0].Profit, "20")

	if n := w.count(`SELECT count(*) FROM inventory.stock_balances WHERE company_id = $1 AND item_id = $2`, f.CompanyID, combo.ID); n != 0 {
		t.Errorf("the combo must have no stock row, found %d", n)
	}
	w.eq("tea left", f.StockQty(tea.ID), "49")
	w.eq("biscuit left", f.StockQty(biscuit.ID), "49")
	if n := w.count(`SELECT count(*) FROM sales.invoice_line_components WHERE invoice_line_id = $1`, s.Lines[0].ID); n != 2 {
		t.Errorf("invoice line components: %d rows, want 2", n)
	}
	w.eq("tea component cost", w.scalar(`SELECT cost FROM sales.invoice_line_components WHERE invoice_line_id = $1 AND item_id = $2`, s.Lines[0].ID, tea.ID), "30")
	w.eq("biscuit component cost", w.scalar(`SELECT cost FROM sales.invoice_line_components WHERE invoice_line_id = $1 AND item_id = $2`, s.Lines[0].ID, biscuit.ID), "20")

	// Journal: Dr Cash 70 / Cr Sales 70 · Dr COGS 50 / Cr Inventory 50.
	w.eq("cash", w.acc("1100"), "97570")
	w.eq("sales", w.cr("4100"), "70")
	w.eq("COGS", w.acc("5100"), "50")
	w.eq("inventory", w.acc("1400"), "2450")

	// Profit by bundle: revenue 70, cost 50, profit 20.
	p := w.profitByProduct()[combo.ID]
	w.eq("bundle revenue", p.Revenue, "70")
	w.eq("bundle cost", p.Cost, "50")
	w.eq("bundle profit", p.Profit, "20")
	f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		avail, err = mfg.ComboAvailable(ctx, tx, f.CompanyID, combo.ID, f.WarehouseID)
		return
	})
	w.eq("combos still available", avail, "49")
	w.check()
}
