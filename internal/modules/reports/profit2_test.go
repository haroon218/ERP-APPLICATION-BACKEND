package reports

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/testkit"
)

// TestProfitByVendorSalespersonAndCombo covers what the owner-month fixture cannot: a lot-tracked
// item bought from two vendors (exact vendor), an item without lots whose vendor is the last one
// it was bought from by the end of the range (estimated), sales with and without a salesperson
// and a commission, and a virtual combo whose cost split is exact and taken off by a return.
//
//	Day 1  buy widget 100 × 50 from X (lot X-1), soap 10 × 20 from X, tea 10 × 50, biscuit 20 × 20, box 10 × 5 from X
//	Day 2  buy widget 100 × 60 from Y (lot Y-1)                       → widget moving average 55
//	Day 3  sale 1 by the user: 10 widgets of lot X-1 × 80 (5 % commission = 40)
//	       sale 2, no salesperson: 10 widgets of lot Y-1 × 80, 5 soap × 30
//	Day 4  buy soap 10 × 26 from Y                                     → soap's last vendor is now Y
//	Day 10 2 combos (tea + 2 biscuits + box) × 120; cost 50 + 40 + 5 = 95 each
//	Day 11 1 combo returned
func TestProfitByVendorSalespersonAndCombo(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := &Service{Pool: f.Pool}
	x, y := f.Vendor("Vendor X"), f.Vendor("Vendor Y")
	widget := f.Item(inventory.ItemInput{Name: "Widget", Uom: "pcs", Lots: true, SalePrice: d("80")})
	soap := f.Item(inventory.ItemInput{Name: "Soap", Uom: "pcs", SalePrice: d("30")})
	tea := f.Item(inventory.ItemInput{Name: "Tea", Uom: "pcs"})
	biscuit := f.Item(inventory.ItemInput{Name: "Biscuit", Uom: "pcs"})
	box := f.Item(inventory.ItemInput{Name: "Combo Box", Uom: "pcs"})
	combo := f.Item(inventory.ItemInput{Name: "Tea + Biscuit", ItemType: "combo", SalePrice: d("120")})
	must((&mfg.Service{Pool: f.Pool}).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: combo.ID, Kind: "virtual",
		Lines: []mfg.BomLineInput{{ItemID: tea.ID, Qty: d("1")}, {ItemID: biscuit.ID, Qty: d("2")}, {ItemID: box.ID, Qty: d("1"), IsPacking: true}}}))

	ps := &purchase.Service{Pool: f.Pool}
	cashPay := &purchase.PaymentInput{Method: "cash"}
	quick := func(vendor uuid.UUID, day int, lines ...purchase.QuickPurchaseLine) purchase.PurchaseResult {
		t.Helper()
		return must(ps.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{CompanyID: f.CompanyID, VendorID: vendor, WarehouseID: f.WarehouseID,
			Date: testkit.Day(day), Lines: lines, Payment: cashPay}))
	}
	lotX := quick(x, 1, purchase.QuickPurchaseLine{ItemID: widget.ID, Qty: d("100"), UnitPrice: d("50"), LotNo: "X-1"},
		line(soap.ID, "10", "20"), line(tea.ID, "10", "50"), line(biscuit.ID, "20", "20"), line(box.ID, "10", "5")).Lines[0].LotID
	lotY := quick(y, 2, purchase.QuickPurchaseLine{ItemID: widget.ID, Qty: d("100"), UnitPrice: d("60"), LotNo: "Y-1"}).Lines[0].LotID

	ss := &sales.Service{Pool: f.Pool, Combos: sales.MfgCombos} // combos take their components from the virtual BOM
	must(ss.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{CompanyID: f.CompanyID, Name: "User 5 %", SalespersonID: f.UserID, Rate: d("5")}))
	sell(t, f, sales.SaleInput{Kind: "quick", Date: testkit.Day(3), SalespersonID: f.UserID, Payments: cash("800"),
		Lines: []sales.SaleLine{{ItemID: widget.ID, LotID: lotX, Qty: d("10"), UnitPrice: pd("80")}}})
	sell(t, f, sales.SaleInput{Kind: "quick", Date: testkit.Day(3), Payments: cash("950"),
		Lines: []sales.SaleLine{{ItemID: widget.ID, LotID: lotY, Qty: d("10"), UnitPrice: pd("80")}, {ItemID: soap.ID, Qty: d("5"), UnitPrice: pd("30")}}})
	quick(y, 4, line(soap.ID, "10", "26"))
	comboSale := must(ss.CreateSale(f.Ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Kind: "quick",
		Date: testkit.Day(10), Payments: cash("240"), Lines: []sales.SaleLine{{ItemID: combo.ID, Qty: d("2"), UnitPrice: pd("120")}}}))
	must(ss.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: comboSale.ID, Date: testkit.Day(11), RefundMethod: "cash",
		Lines: []sales.ReturnLine{{InvoiceLineID: comboSale.Lines[0].ID, Qty: d("1")}}}))
	f.AssertInvariants()

	days := func(from, to int) Range { return Range{From: testkit.Day(from), To: testkit.Day(to)} }

	// ---- by vendor ----
	vendorRow := func(p Page[VendorProfitRow], id uuid.UUID) VendorProfitRow {
		t.Helper()
		for _, r := range p.Items {
			if (r.VendorID == nil && id == uuid.Nil) || (r.VendorID != nil && *r.VendorID == id) {
				return r
			}
		}
		t.Fatalf("no row for vendor %s in %+v", id, p.Items)
		return VendorProfitRow{}
	}
	// To day 3 the soap was last bought from X: X has its own lot (exact) and the soap (estimated).
	early := must(s.ProfitByVendor(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: days(1, 3)}, PageReq{}))
	if len(early.Items) != 2 || *early.Items[0].VendorID != x {
		t.Fatalf("by vendor to day 3: %+v", early.Items)
	}
	rx := vendorRow(early, x)
	eq(t, "X qty", rx.Qty, "15")
	eq(t, "X revenue", rx.Revenue, "950")
	eq(t, "X cost", rx.Cost, "650")
	eq(t, "X profit", rx.Profit, "300")
	eq(t, "X estimated revenue", rx.EstimatedRevenue, "150")
	if !rx.Estimated || rx.Name != "Vendor X" || rx.Code == nil {
		t.Errorf("X row %+v", rx)
	}
	ry := vendorRow(early, y)
	eq(t, "Y revenue", ry.Revenue, "800")
	eq(t, "Y cost", ry.Cost, "550")
	eq(t, "Y estimated revenue", ry.EstimatedRevenue, "0")
	if ry.Estimated {
		t.Errorf("a sale of one lot is exact: %+v", ry)
	}
	vt := early.Totals.(VendorProfitTotals)
	if vt.Rows != 2 {
		t.Errorf("vendor rows %d", vt.Rows)
	}
	eq(t, "vendor total revenue", vt.Revenue, "1750")
	eq(t, "vendor total profit", vt.Profit, "550")
	eq(t, "vendor total estimated", vt.EstimatedRevenue, "150")

	// By day 5 the soap's last vendor is Y; the combo (never bought) belongs to no vendor.
	all := must(s.ProfitByVendor(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: days(1, 11)}, PageReq{}))
	if len(all.Items) != 3 || *all.Items[0].VendorID != y || *all.Items[1].VendorID != x || all.Items[2].VendorID != nil {
		t.Fatalf("by vendor to day 11: %+v", all.Items)
	}
	eq(t, "Y revenue with the soap", all.Items[0].Revenue, "950")
	eq(t, "X revenue without the soap", all.Items[1].Revenue, "800")
	unknown := all.Items[2]
	eq(t, "unknown vendor revenue (combo net of the return)", unknown.Revenue, "120")
	eq(t, "unknown vendor cost", unknown.Cost, "95")
	if unknown.Name != "Unknown vendor" || unknown.Code != nil || !unknown.Estimated {
		t.Errorf("unknown vendor row %+v", unknown)
	}
	onlyX := must(s.ProfitByVendor(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: days(1, 11), VendorID: x}, PageReq{}))
	if len(onlyX.Items) != 1 || *onlyX.Items[0].VendorID != x {
		t.Fatalf("vendor filter: %+v", onlyX.Items)
	}
	// Keyset paging gives the same rows in the same order.
	p1 := must(s.ProfitByVendor(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: days(1, 11)}, PageReq{Limit: 2}))
	if len(p1.Items) != 2 || p1.NextCursor == "" {
		t.Fatalf("page 1: %+v", p1)
	}
	p2 := must(s.ProfitByVendor(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: days(1, 11)}, PageReq{Limit: 2, Cursor: p1.NextCursor}))
	if len(p2.Items) != 1 || p2.Items[0].VendorID != nil || p2.NextCursor != "" {
		t.Fatalf("page 2: %+v", p2)
	}

	// ---- by salesperson ----
	var userName string
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT full_name FROM core.users WHERE id = $1`, f.UserID).Scan(&userName)
	})
	sp := must(s.ProfitBySalesperson(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: days(1, 5)}, PageReq{}))
	if len(sp.Items) != 2 || sp.Items[0].SalespersonID != nil || sp.Items[0].Name != "Unassigned" ||
		sp.Items[1].SalespersonID == nil || *sp.Items[1].SalespersonID != f.UserID || sp.Items[1].Name != userName {
		t.Fatalf("by salesperson: %+v", sp.Items)
	}
	eq(t, "unassigned revenue", sp.Items[0].Revenue, "950")
	eq(t, "unassigned profit", sp.Items[0].Profit, "300")
	eq(t, "unassigned commission", sp.Items[0].Commission, "0")
	eq(t, "user qty", sp.Items[1].Qty, "10")
	eq(t, "user revenue", sp.Items[1].Revenue, "800")
	eq(t, "user cost", sp.Items[1].Cost, "550")
	eq(t, "user profit", sp.Items[1].Profit, "250")
	eq(t, "user commission", sp.Items[1].Commission, "40")
	eq(t, "user net profit", sp.Items[1].NetProfit, "210")
	eq(t, "user margin", *sp.Items[1].MarginPct, "31.25")
	st := sp.Totals.(SalespersonProfitTotals)
	eq(t, "salesperson total revenue", st.Revenue, "1750")
	eq(t, "salesperson total commission", st.Commission, "40")
	eq(t, "salesperson total net profit", st.NetProfit, "510")
	onlyUser := must(s.ProfitBySalesperson(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: days(1, 5), SalespersonID: f.UserID}, PageReq{}))
	if len(onlyUser.Items) != 1 || onlyUser.Items[0].Name != userName {
		t.Fatalf("salesperson filter: %+v", onlyUser.Items)
	}

	// ---- by bundle: a combo's split comes from the components on the sale, net of the return ----
	b := must(s.ProfitByBundle(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: days(1, 11)}, PageReq{}))
	if len(b.Items) != 1 || b.Items[0].ItemID != combo.ID || b.Items[0].ItemType != "combo" || b.Items[0].Estimated {
		t.Fatalf("by bundle: %+v", b.Items)
	}
	eq(t, "combo qty", b.Items[0].Qty, "1")
	eq(t, "combo revenue", b.Items[0].Revenue, "120")
	eq(t, "combo cost", b.Items[0].Cost, "95")
	eq(t, "combo component cost", b.Items[0].ComponentCost, "90")
	eq(t, "combo packing", b.Items[0].Packing, "5")
	eq(t, "combo labor", b.Items[0].Labor, "0")
	eq(t, "combo profit", b.Items[0].Profit, "25")

	// ---- the same reports through the catalog ----
	h := s.Routes()
	const firstDays = "from=2027-01-01&to=2027-01-05&format=csv"
	recs := runCSV(t, h, f.Ctx, "/run/profit.by_vendor?"+firstDays)
	if r := rowWith(recs, "Vendor", "Vendor Y"); r < 0 || cell(t, recs, r, "Revenue") != "950" || cell(t, recs, r, "Estimated revenue") != "150" {
		t.Errorf("by vendor csv %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/profit.by_vendor?vendor_id="+x.String()+"&"+firstDays)
	if len(recs) != 2 || cell(t, recs, 1, "Vendor") != "Vendor X" || cell(t, recs, 1, "Estimated") != "false" {
		t.Errorf("by vendor csv, one vendor %v", recs)
	}
	recs = runCSV(t, h, f.Ctx, "/run/profit.by_salesperson?"+firstDays)
	if r := rowWith(recs, "Salesperson", userName); r < 0 || cell(t, recs, r, "Commission") != "40" || cell(t, recs, r, "Net profit") != "210" {
		t.Errorf("by salesperson csv %v", recs)
	}
}
