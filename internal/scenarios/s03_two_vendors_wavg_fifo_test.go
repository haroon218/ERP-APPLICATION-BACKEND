package scenarios

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 3 — the same item from two vendors at different prices, under three cost settings.
func TestS03TwoVendorsWavgFifo(t *testing.T) {
	// buyBoth posts the two cash purchases: X 100 @ 50 and Y 100 @ 60.
	buyBoth := func(w *world, nb inventory.Item, x, y uuid.UUID, lotX, lotY string) (purchase.PurchaseResult, purchase.PurchaseResult) {
		rx := w.purchase(purchase.QuickPurchaseInput{VendorID: x, Date: testkit.Day(1), Payment: payCash(),
			Lines: []purchase.QuickPurchaseLine{{ItemID: nb.ID, Qty: d("100"), UnitPrice: d("50"), LotNo: lotX}}})
		ry := w.purchase(purchase.QuickPurchaseInput{VendorID: y, Date: testkit.Day(2), Payment: payCash(),
			Lines: []purchase.QuickPurchaseLine{{ItemID: nb.ID, Qty: d("100"), UnitPrice: d("60"), LotNo: lotY}}})
		w.eq("X bill", rx.Total, "5000")
		w.eq("Y bill", ry.Total, "6000")
		w.eq("inventory after purchases", w.acc("1400"), "11000")
		return rx, ry
	}

	t.Run("3a wavg", func(t *testing.T) {
		w := newWorld(t, testkit.Options{Valuation: "wavg"})
		nb := w.item(inventory.ItemInput{Name: "Notebook", Uom: "pcs", SalePrice: d("80")})
		buyBoth(w, nb, w.vendor("Vendor X"), w.vendor("Vendor Y"), "", "")
		s := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: nb.ID, Qty: d("50"), UnitPrice: pd("80")}}, Payments: cash("4000")})
		w.eq("cost", s.CostTotal, "2750")
		w.eq("profit", s.Profit, "1250")
		w.eq("stock", w.f.StockQty(nb.ID), "150")
		w.eq("stock value", w.f.StockValue(nb.ID), "8250")
		w.eq("sales", w.cr("4100"), "4000")
		w.eq("COGS", w.acc("5100"), "2750")
	})

	t.Run("3b fifo", func(t *testing.T) {
		w := newWorld(t, testkit.Options{Valuation: "fifo"})
		nb := w.item(inventory.ItemInput{Name: "Notebook", Uom: "pcs", SalePrice: d("80")})
		buyBoth(w, nb, w.vendor("Vendor X"), w.vendor("Vendor Y"), "", "")
		s := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: nb.ID, Qty: d("50"), UnitPrice: pd("80")}}, Payments: cash("4000")})
		w.eq("cost", s.CostTotal, "2500")
		w.eq("profit", s.Profit, "1500")
		w.eq("stock", w.f.StockQty(nb.ID), "150")
		w.eq("stock value", w.f.StockValue(nb.ID), "8500")
		// Layers left: 50 @ 50 and 100 @ 60.
		type layer struct{ qty, value dec.Decimal }
		var layers []layer
		w.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `
				SELECT l.qty_left, l.value_left FROM inventory.cost_layers l JOIN inventory.cost_pools p ON p.id = l.cost_pool_id
				WHERE p.company_id = $1 AND p.item_id = $2 AND l.qty_left > 0 ORDER BY l.received_date, l.seq`, w.f.CompanyID, nb.ID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var l layer
				if err := rows.Scan(&l.qty, &l.value); err != nil {
					return err
				}
				layers = append(layers, l)
			}
			return rows.Err()
		})
		if len(layers) != 2 {
			t.Fatalf("open FIFO layers: %+v", layers)
		}
		w.eq("layer 1 qty", layers[0].qty, "50")
		w.eq("layer 1 value", layers[0].value, "2500")
		w.eq("layer 2 qty", layers[1].qty, "100")
		w.eq("layer 2 value", layers[1].value, "6000")
	})

	t.Run("3c cost by lot", func(t *testing.T) {
		w := newWorld(t, testkit.Options{})
		x, y := w.vendor("Vendor X"), w.vendor("Vendor Y")
		nb := w.item(inventory.ItemInput{Name: "Notebook", Uom: "pcs", SalePrice: d("80"), Lots: true, CostByLot: true})
		rx, ry := buyBoth(w, nb, x, y, "X", "Y")
		lotX, lotY := rx.Lines[0].LotID, ry.Lines[0].LotID
		if lotX == uuid.Nil || lotY == uuid.Nil || lotX == lotY {
			t.Fatalf("each purchase must create its own lot: %s / %s", lotX, lotY)
		}
		s1 := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: nb.ID, Qty: d("50"), UnitPrice: pd("80"), LotID: lotX}}, Payments: cash("4000")})
		s2 := w.sale(sales.SaleInput{Kind: "pos", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: nb.ID, Qty: d("50"), UnitPrice: pd("80"), LotID: lotY}}, Payments: cash("4000")})
		w.eq("sale 1 cost", s1.CostTotal, "2500")
		w.eq("sale 1 profit", s1.Profit, "1500")
		w.eq("sale 2 cost", s2.CostTotal, "3000")
		w.eq("sale 2 profit", s2.Profit, "1000")
		qx, vx := w.lot(nb.ID, lotX)
		qy, vy := w.lot(nb.ID, lotY)
		w.eq("lot X qty", qx, "50")
		w.eq("lot X value", vx, "2500")
		w.eq("lot Y qty", qy, "50")
		w.eq("lot Y value", vy, "3000")

		// Profit by vendor's products: each sold lot traced back to the vendor that supplied it.
		type vrow struct{ qty, revenue, cost, profit dec.Decimal }
		byVendor := map[uuid.UUID]vrow{}
		w.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `
				SELECT lo.vendor_id, sum(l.qty - l.returned_qty), sum(l.line_total - l.returned_amount), sum(l.cost_total - l.returned_cost), sum(l.profit)
				FROM sales.invoice_lines l JOIN sales.invoices v ON v.id = l.invoice_id JOIN inventory.lots lo ON lo.id = l.lot_id
				WHERE v.company_id = $1 GROUP BY lo.vendor_id`, w.f.CompanyID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id uuid.UUID
				var r vrow
				if err := rows.Scan(&id, &r.qty, &r.revenue, &r.cost, &r.profit); err != nil {
					return err
				}
				byVendor[id] = r
			}
			return rows.Err()
		})
		for _, c := range []struct {
			name             string
			vendor           uuid.UUID
			cost, profit, mg string
		}{{"X", x, "2500", "1500", "37.5"}, {"Y", y, "3000", "1000", "25"}} {
			r := byVendor[c.vendor]
			w.eq("vendor "+c.name+" qty sold", r.qty, "50")
			w.eq("vendor "+c.name+" revenue", r.revenue, "4000")
			w.eq("vendor "+c.name+" cost", r.cost, c.cost)
			w.eq("vendor "+c.name+" profit", r.profit, c.profit)
			if r.revenue.IsPositive() {
				w.eq("vendor "+c.name+" margin %", r.profit.Div(r.revenue).Mul(dec.I(100)).Round(2), c.mg)
			}
		}
	})
}
