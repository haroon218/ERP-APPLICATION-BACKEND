package pos_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/testkit"
)

// Electronics (ADR-0035): IMEIs are recorded on purchase, a phone is found at the till by its IMEI, the sale
// needs one IMEI per unit and starts the warranty, a void puts the unit back, and an IMEI cannot be sold twice.
func TestSerialNumbersBuySellVoid(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	inv := &inventory.Service{Pool: f.Pool}
	phone := f.Item(inventory.ItemInput{Code: "A15", Name: "Galaxy A15", Barcode: "8806095000015", SalePrice: d("45000")})
	must(inv.SetFeature(f.Ctx, phone.ID, inventory.FeatureSerial, true, inventory.FeatureOptions{}))
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE core.companies SET settings = settings || '{"default_warranty_months": 12}' WHERE id = $1`, f.CompanyID)
		return err
	})

	ps := &purchase.Service{Pool: f.Pool}
	buy := func(serials ...string) error {
		_, err := ps.QuickPurchase(f.Ctx, purchase.QuickPurchaseInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, VendorID: f.Vendor("Phone House"),
			Date: testkit.Day(1), Payment: &purchase.PaymentInput{Method: "cash"},
			Lines: []purchase.QuickPurchaseLine{{ItemID: phone.ID, Qty: d("2"), UnitPrice: d("40000"), Serials: serials}}})
		return err
	}
	wantCode(t, buy("IMEI-1"), "serials_count")
	if err := buy("IMEI-1", " IMEI-2 "); err != nil {
		t.Fatal(err)
	}
	wantCode(t, buy("IMEI-2", "IMEI-3"), "serial_exists")

	hit := must(sh.s.Lookup(f.Ctx, sh.term.ID, "IMEI-2"))
	if hit.ItemID != phone.ID || hit.Serial != "IMEI-2" || hit.Source != "serial" || hit.Tracking != "serial" {
		t.Fatalf("lookup by IMEI = %+v", hit)
	}

	shift := sh.open(t, "0")
	sell := func(serials ...string) (pos.SaleResult, error) {
		return sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{{ItemID: phone.ID, Qty: d("1"), Serials: serials}},
			Tenders: []sales.Tender{tender("cash", "45000")}})
	}
	_, err := sell()
	wantCode(t, err, "serials_required")
	_, err = sell("IMEI-9")
	wantCode(t, err, "serial_not_in_stock")
	res := must(sell("IMEI-2"))
	_, err = sell("IMEI-2")
	wantCode(t, err, "serial_not_in_stock")

	var rows []inventory.SerialRow
	find := func() {
		f.Tx(func(ctx context.Context, tx pgx.Tx) (err error) {
			rows, err = inventory.FindSerials(ctx, tx, f.CompanyID, "IMEI-2", uuid.Nil, 10)
			return err
		})
	}
	find()
	if len(rows) != 1 || rows[0].Status != "sold" || rows[0].InvoiceNo != res.DocNo || rows[0].WarrantyUntil == nil || rows[0].BillNo == "" {
		t.Fatalf("IMEI-2 after the sale = %+v", rows)
	}
	eq(t, "unit cost recorded", rows[0].Cost, "40000")
	if got, want := rows[0].WarrantyUntil.Format("2006-01-02"), res.Date.AddDate(1, 0, 0).Format("2006-01-02"); got != want {
		t.Fatalf("warranty until %s, want %s", got, want)
	}

	if err := sh.s.Void(f.Ctx, pos.VoidInput{InvoiceID: res.ID, Reason: "wrong phone"}); err != nil {
		t.Fatal(err)
	}
	find()
	if rows[0].Status != "in_stock" || rows[0].InvoiceID != nil || rows[0].WarrantyUntil != nil {
		t.Fatalf("IMEI-2 after the void = %+v", rows[0])
	}
	must(sell("IMEI-2"))
	f.AssertInvariants()
}
