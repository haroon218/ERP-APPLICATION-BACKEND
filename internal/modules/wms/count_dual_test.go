package wms

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// A cycle count of dual-unit items in pieces and weight (ADR-0023). The piece variance is a count
// loss or gain at the line's own weight per piece; the weight found beyond that is a weight
// variance; the second measure becomes what was counted and the lot average follows.
//
//   - Chicken, stocked in pieces (500 each) and weighed in kg: 100 pieces, 160 kg. Counted 98
//     pieces, 152 kg. Two pieces (3.2 kg at 1.6 kg each) are a loss of 1,000; the other 4.8 kg
//     only change the weight (no value): 152 kg stay, 1.5510204082 kg a piece.
//   - Cheese, stocked by weight (100 a kg) in wheels: 200 kg, 20 wheels. Counted 176 kg, 19
//     wheels (after a recount). One wheel (10 kg) is a loss of 1,000; the other 14 kg are a weight
//     loss of 1,400 posted to Weight Variance.
//   - Prawns, stocked by weight (100 a kg) and counted in pieces: 50 kg, 500 pieces. Counted
//     53 kg, 520 pieces. 20 pieces (2 kg) are a gain of 200; the other 1 kg a weight gain of 100.
func TestDualUnitCountPostsWeightVariance(t *testing.T) {
	e := setup(t)
	f := e.f
	b1, b2 := e.bin("D-01", BinBulk, 1), e.bin("D-02", BinBulk, 2)
	placed := func(bin uuid.UUID, item inventory.Item, lot uuid.UUID, qty, qty2, value string) {
		t.Helper()
		f.Stock(item.ID, lot, d(qty), d(qty2), d(value))
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			return ReceiveIntoBin(ctx, tx, PlaceInput{CompanyID: f.CompanyID, BinID: bin, ItemID: item.ID, LotID: lot, Qty: d(qty), Qty2: d(qty2)})
		})
	}
	chicken := f.Item(inventory.ItemInput{Code: "CHK", Name: "Chicken", Uom: "pcs", SecondaryUom: "kg", StdQty2PerQty: d("1.5"), Lots: true})
	l1 := f.Lot(chicken.ID, "L1", d("1.6"))
	placed(b1.ID, chicken, l1, "100", "160", "50000")
	cheese := f.Item(inventory.ItemInput{Code: "CHS", Name: "Cheese", Uom: "kg", SecondaryUom: "pcs", StdQty2PerQty: d("0.1"), Lots: true})
	w1 := f.Lot(cheese.ID, "W1", d("0.1"))
	placed(b2.ID, cheese, w1, "200", "20", "20000")
	prawns := f.Item(inventory.ItemInput{Code: "PRW", Name: "Prawns", Uom: "kg", SecondaryUom: "pcs", StdQty2PerQty: d("10")})
	placed(b2.ID, prawns, uuid.Nil, "50", "500", "5000")
	plain := e.item("PLN", 10)
	e.stockIn(plain, uuid.Nil, "10", "100", b1.ID)
	f.AssertInvariants()

	cnt, err := e.s.CreateCount(f.Ctx, CountInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(10), Kind: "cycle",
		BinIDs: []uuid.UUID{b1.ID, b2.ID}, Freeze: true, TolerancePct: d("10")})
	if err != nil {
		t.Fatal(err)
	}
	sheet, err := e.s.CountSheet(f.Ctx, cnt.ID)
	if err != nil {
		t.Fatal(err)
	}
	line := map[uuid.UUID]CountSheetLine{}
	for _, l := range sheet {
		line[l.ItemID] = l
	}
	if len(sheet) != 4 || line[chicken.ID].SystemQty2 == nil || !line[chicken.ID].SystemQty2.Equal(d("160")) || line[plain.ID].SystemQty2 != nil {
		t.Fatalf("sheet %+v", sheet)
	}
	record := func(item uuid.UUID, qty string, qty2 *dec.Decimal) (string, error) {
		return e.s.RecordCount(f.Ctx, CountEntry{CountID: cnt.ID, LineID: line[item].LineID, Qty: d(qty), Qty2: qty2})
	}
	expect := func(item uuid.UUID, qty string, qty2 *dec.Decimal, want string) {
		t.Helper()
		got, err := record(item, qty, qty2)
		if err != nil || got != want {
			t.Fatalf("count %s: %q %v, want %q", line[item].ItemName, got, err, want)
		}
	}
	_, err = record(plain.ID, "10", dp("1"))
	wantCode(t, err, "not_dual_unit")
	_, err = record(chicken.ID, "98", dp("-1"))
	wantCode(t, err, "bad_qty")
	expect(plain.ID, "10", nil, "counted")
	expect(chicken.ID, "98", dp("152"), "counted")
	expect(cheese.ID, "170", dp("18"), "recount") // 15% off: counted again, and the second count is the truth
	expect(cheese.ID, "176", dp("19"), "final")
	expect(prawns.ID, "53", dp("520"), "counted")

	post, err := e.s.PostCount(f.Ctx, cnt.ID, testkit.Day(10))
	if err != nil {
		t.Fatal(err)
	}
	f.AssertInvariants()
	if post.Adjusted != 3 || post.WeightLines != 3 {
		t.Fatalf("posting %+v", post)
	}
	testkit.Eq(t, "loss", post.LossValue, "2000")
	testkit.Eq(t, "gain", post.GainValue, "200")
	testkit.Eq(t, "weight loss", post.WeightLossValue, "1400")
	testkit.Eq(t, "weight gain", post.WeightGainValue, "100")
	testkit.Eq(t, "shrinkage", f.AccountBalance("5250"), "2000")
	testkit.Eq(t, "weight variance", f.AccountBalance("5240"), "1300")
	testkit.Eq(t, "inventory gain", f.AccountBalance("4210"), "-200")

	for _, c := range []struct {
		name               string
		item, lot, bin     uuid.UUID
		qty, qty2, value   string
		avg                string
		expected, actual   string
		diff, weightValue  string
		lineVar, lineVar2  string
		lineWeightVariance string
	}{
		{"chicken", chicken.ID, l1, b1.ID, "98", "152", "49000", "1.5510204082", "156.8", "152", "-4.8", "0", "-2", "-8", "-4.8"},
		{"cheese", cheese.ID, w1, b2.ID, "176", "19", "17600", "0.1079545455", "190", "176", "-14", "1400", "-24", "-1", "-14"},
		{"prawns", prawns.ID, uuid.Nil, b2.ID, "53", "520", "5300", "", "52", "53", "1", "100", "3", "20", "1"},
	} {
		testkit.Eq(t, c.name+" qty", f.StockQty(c.item), c.qty)
		testkit.Eq(t, c.name+" qty2", f.StockQty2(c.item), c.qty2)
		testkit.Eq(t, c.name+" value", f.StockValue(c.item), c.value)
		testkit.Eq(t, c.name+" bin qty", e.scalar(`SELECT qty FROM wms.bin_stock WHERE bin_id = $1 AND item_id = $2 AND state = 'available'`, c.bin, c.item), c.qty)
		testkit.Eq(t, c.name+" bin qty2", e.scalar(`SELECT qty2 FROM wms.bin_stock WHERE bin_id = $1 AND item_id = $2 AND state = 'available'`, c.bin, c.item), c.qty2)
		if c.avg != "" {
			testkit.Eq(t, c.name+" lot average", e.scalar(`SELECT avg_qty2_per_qty FROM inventory.lots WHERE id = $1`, c.lot), c.avg)
		}
		testkit.Eq(t, c.name+" expected weight", e.scalar(`SELECT expected_qty2 FROM inventory.weight_variances WHERE source_type = 'wms.count' AND source_id = $1 AND item_id = $2`, cnt.ID, c.item), c.expected)
		testkit.Eq(t, c.name+" weighed", e.scalar(`SELECT actual_qty2 FROM inventory.weight_variances WHERE source_type = 'wms.count' AND source_id = $1 AND item_id = $2`, cnt.ID, c.item), c.actual)
		testkit.Eq(t, c.name+" weight variance", e.scalar(`SELECT diff_qty2 FROM inventory.weight_variances WHERE source_type = 'wms.count' AND source_id = $1 AND item_id = $2`, cnt.ID, c.item), c.diff)
		testkit.Eq(t, c.name+" weight variance value", e.scalar(`SELECT value FROM inventory.weight_variances WHERE source_type = 'wms.count' AND source_id = $1 AND item_id = $2`, cnt.ID, c.item), c.weightValue)
		testkit.Eq(t, c.name+" line variance", e.scalar(`SELECT variance FROM wms.count_lines WHERE count_id = $1 AND item_id = $2`, cnt.ID, c.item), c.lineVar)
		testkit.Eq(t, c.name+" line variance qty2", e.scalar(`SELECT variance_qty2 FROM wms.count_lines WHERE count_id = $1 AND item_id = $2`, cnt.ID, c.item), c.lineVar2)
		testkit.Eq(t, c.name+" line weight variance", e.scalar(`SELECT weight_variance FROM wms.count_lines WHERE count_id = $1 AND item_id = $2`, cnt.ID, c.item), c.lineWeightVariance)
	}
	testkit.Eq(t, "cheese line weight value", e.scalar(`SELECT weight_variance_value FROM wms.count_lines WHERE count_id = $1 AND item_id = $2`, cnt.ID, cheese.ID), "-1400")
	testkit.Eq(t, "weight variance moves", e.scalar(`SELECT count(*) FROM inventory.stock_moves WHERE source_type = 'wms.count' AND source_id = $1 AND move_type = 'weight_variance'`, cnt.ID), "3")
	testkit.Eq(t, "plain item untouched", f.StockQty(plain.ID), "10")
}
