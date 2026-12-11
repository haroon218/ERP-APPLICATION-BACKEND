package pos_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 0 (docs/MASTER-PROMPT §6A, internal/scenarios/s00) run through the POS endpoints instead
// of sales.CreateSale: new item, Quick Purchase of 100 @ 250 paid in cash, then at the register a
// barcode scan and a walk-in sale of 30 @ 320 for 9,600 cash, and the shift closed with its Z report.
// The numbers are the scenario's: cash 84,600, COGS 7,500, stock 70 worth 17,500.
func TestScenario0ThroughPOS(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{OpeningCash: dec.I(100000), OpeningBank: dec.I(100000)})
	inv := &inventory.Service{Pool: f.Pool}
	cat := must(inv.CreateCategory(f.Ctx, inventory.CategoryInput{CompanyID: f.CompanyID, Name: "Toiletries"}))
	reorder := d("75")
	shampoo := f.Item(inventory.ItemInput{Name: "Shampoo 200ml", Barcode: "8961000000017", Uom: "pcs", CostPrice: d("250"), SalePrice: d("320"),
		CategoryID: cat.ID, ReorderLevel: &reorder})

	// Quick Purchase from vendor X, 100 pcs @ 250, paid in cash.
	x := f.Vendor("Vendor X")
	bill := must((&purchase.Service{Pool: f.Pool}).QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID,
		VendorID: x, Date: testkit.Day(1), Payment: &purchase.PaymentInput{Method: "cash"},
		Lines: []purchase.QuickPurchaseLine{{ItemID: shampoo.ID, Qty: d("100"), UnitPrice: d("250")}}}))
	eq(t, "bill total", bill.Total, "25000")
	eq(t, "inventory after purchase", f.AccountBalance("1400"), "25000")
	eq(t, "cash after purchase", f.AccountBalance("1100"), "75000")
	f.AssertInvariants()

	// The register, through the POS endpoints.
	api := client{t: t, h: pos.New(f.Pool).Routes(), ctx: context.WithoutCancel(f.Ctx)}
	var term pos.Terminal
	api.do("POST", "/terminals", map[string]any{"code": "POS1", "name": "Counter", "warehouse_id": f.WarehouseID}, http.StatusCreated, &term)
	var shift pos.Shift
	api.do("POST", "/shifts", map[string]any{"terminal_id": term.ID, "opening_float": "1000", "business_date": "2027-01-02"}, http.StatusCreated, &shift)

	// Scan the barcode.
	var hit pos.LookupResult
	api.do("GET", "/lookup?terminal_id="+term.ID.String()+"&code=8961000000017", nil, http.StatusOK, &hit)
	if hit.ItemID != shampoo.ID {
		t.Fatalf("barcode scan found %s, want Shampoo", hit.Name)
	}
	eq(t, "scan price", hit.Price, "320")
	eq(t, "scan stock", hit.Stock, "100")

	// 30 @ 320, cash 9,600, no customer.
	var sale pos.SaleResult
	api.do("POST", "/sales", map[string]any{"shift_id": shift.ID, "client_uuid": uuid.Must(uuid.NewV7()),
		"lines":   []map[string]any{{"item_id": hit.ItemID, "qty": "30", "unit_price": "320"}},
		"tenders": []map[string]any{{"method": "cash", "amount": "9600"}}}, http.StatusCreated, &sale)
	f.AssertInvariants()
	if sale.Kind != "pos" || sale.ShiftID != shift.ID {
		t.Errorf("receipt kind %s shift %s", sale.Kind, sale.ShiftID)
	}
	eq(t, "sale total", sale.Total, "9600")
	eq(t, "sale cost", sale.CostTotal, "7500")
	eq(t, "sale profit", sale.Profit, "2100")
	eq(t, "change", sale.ChangeDue, "0")

	// Stock: 70 pcs, 17,500, average 250.
	eq(t, "stock", f.StockQty(shampoo.ID), "70")
	eq(t, "stock value", f.StockValue(shampoo.ID), "17500")
	var avg dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		avg, err = inventory.AvgCost(ctx, tx, f.CompanyID, shampoo, sale.Lines[0].LotID)
		return
	})
	eq(t, "average cost", avg, "250")

	// Books: sales 9,600, COGS 7,500, walk-in straight to cash, no AR; cash 100,000 − 25,000 + 9,600.
	eq(t, "sales 4100", f.AccountBalance("4100").Neg(), "9600")
	eq(t, "COGS 5100", f.AccountBalance("5100"), "7500")
	eq(t, "AR untouched", f.AccountBalance("1300"), "0")
	eq(t, "inventory 1400", f.AccountBalance("1400"), "17500")
	eq(t, "cash", f.AccountBalance("1100"), "84600")
	eq(t, "vendor X balance", f.PartyBalance(x, "ap"), "0")

	// Close the shift: the float plus the sale are in the drawer, no variance, no journal.
	var closed pos.CloseResult
	api.do("POST", "/shifts/"+shift.ID.String()+"/close", map[string]any{"denominations": []map[string]any{
		{"value": "5000", "count": 2}, {"value": "500", "count": 1}, {"value": "100", "count": 1}}}, http.StatusOK, &closed)
	eq(t, "variance", *closed.Shift.Variance, "0")
	if closed.Shift.VarianceJournalID != nil {
		t.Errorf("a zero variance must post no journal")
	}
	eq(t, "cash after close", f.AccountBalance("1100"), "84600")
	f.AssertInvariants()

	// Z report.
	var z pos.Report
	api.do("GET", "/shifts/"+shift.ID.String()+"/z-report", nil, http.StatusOK, &z)
	if z.Kind != "z" || z.Status != "closed" || z.Receipts != 1 || z.FirstReceipt != sale.DocNo {
		t.Fatalf("z report header %+v", z)
	}
	eq(t, "z net sales", z.NetSales, "9600")
	eq(t, "z credit sales", z.CreditSales, "0")
	if len(z.Tenders) != 1 || z.Tenders[0].Method != "cash" || z.Tenders[0].Count != 1 {
		t.Fatalf("z tenders %+v", z.Tenders)
	}
	eq(t, "z cash", z.Tenders[0].Amount, "9600")
	if len(z.Categories) != 1 || z.Categories[0].Name != "Toiletries" {
		t.Fatalf("z categories %+v", z.Categories)
	}
	eq(t, "z Toiletries qty", z.Categories[0].Qty, "30")
	eq(t, "z Toiletries sales", z.Categories[0].Sales, "9600")
	eq(t, "z expected cash", z.ExpectedCash, "10600")
	eq(t, "z counted", *z.CountedCash, "10600")

	// Reorder report: 70 ≤ 75, so Shampoo is listed now.
	listed := false
	for _, r := range must(inv.ReorderList(f.Ctx, f.CompanyID)) {
		if r.ItemID == shampoo.ID {
			listed = true
			eq(t, "reorder on hand", r.OnHand, "70")
		}
	}
	if !listed {
		t.Errorf("Shampoo (70 ≤ 75) is missing from the reorder list")
	}
}
