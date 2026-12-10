package scenarios

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 2 — Buy in bags, sell in kg and by amount.
func TestS02BagsToKg(t *testing.T) {
	w := newWorld(t, testkit.Options{})
	f := w.f
	rice := w.item(inventory.ItemInput{Name: "Basmati Rice", Uom: "kg", SalePrice: d("260"),
		AltUoms: []inventory.AltUom{{UomCode: "bag", Factor: d("25"), PurchaseDefault: true}}})
	r := w.vendor("Vendor R")

	// Step 1: 10 Bag @ 5,000 = 50,000 cash; the line is 250 kg @ 200/kg.
	bill := w.purchase(purchase.QuickPurchaseInput{VendorID: r, Date: testkit.Day(1), Payment: payCash(),
		Lines: []purchase.QuickPurchaseLine{{ItemID: rice.ID, Qty: d("10"), UnitPrice: d("5000")}}})
	w.eq("bill total", bill.Total, "50000")
	w.eq("line kg", bill.Lines[0].Qty, "250")
	w.eq("line cost per kg", bill.Lines[0].UnitCost, "200")
	w.eq("rice in stock", f.StockQty(rice.ID), "250")

	// Step 2: POS 7.5 kg @ 260 = 1,950 cash.
	s1 := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: rice.ID, Qty: d("7.5")}}, Payments: cash("1950")})
	w.eq("step 2 total", s1.Total, "1950")
	w.eq("step 2 cost", s1.CostTotal, "1500")
	w.eq("step 2 profit", s1.Profit, "450")

	// Step 3: POS by amount 520 → 2.000 kg, total 520.
	s2 := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: rice.ID, Amount: d("520")}}, Payments: cashInFull()})
	w.eq("step 3 qty", s2.Lines[0].Qty, "2")
	w.eq("step 3 total", s2.Total, "520")
	w.eq("step 3 cost", s2.CostTotal, "400")
	w.eq("step 3 profit", s2.Profit, "120")

	// Stock on hand: 240.5 kg shown as "9 Bag + 15.5 kg", value 48,100 at 200/kg.
	w.eq("rice kg", f.StockQty(rice.ID), "240.5")
	w.eq("rice value", f.StockValue(rice.ID), "48100")
	var shown string
	f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		shown, err = inventory.MixedUnits(ctx, tx, rice, f.StockQty(rice.ID))
		return
	})
	if !strings.EqualFold(shown, "9 Bag + 15.5 kg") {
		t.Errorf("stock shown as %q, want \"9 Bag + 15.5 kg\"", shown)
	}

	// P&L: sales 2,470, COGS 1,900, profit 570.
	w.eq("sales", w.cr("4100"), "2470")
	w.eq("COGS", w.acc("5100"), "1900")
	w.eq("profit", w.profitLoss().net, "570")
	w.eq("cash", w.acc("1100"), "52470")

	// Sell-by-amount rounding: Rs 500 at 260/kg → 1.923 kg → 499.98, rounding 0.02, receipt 500.
	s3 := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: rice.ID, Amount: d("500")}}, Payments: cashInFull()})
	w.eq("rounding sale qty", s3.Lines[0].Qty, "1.923")
	w.eq("rounding sale line", s3.Lines[0].LineTotal, "499.98")
	w.eq("rounding line", s3.Rounding, "0.02")
	w.eq("rounding sale receipt total", s3.Total, "500")
	w.check()
}
