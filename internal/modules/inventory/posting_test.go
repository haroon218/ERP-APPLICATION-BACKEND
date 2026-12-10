package inventory_test

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

func TestMain(m *testing.M) { testdb.Main(m) }

func newItem(t *testing.T, f *testkit.Fixture, in inventory.ItemInput) inventory.Item {
	t.Helper()
	in.CompanyID = f.CompanyID
	it, err := (&inventory.Service{Pool: f.Pool}).CreateItem(f.Ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func post(f *testkit.Fixture, moves ...inventory.Move) ([]inventory.Posted, error) {
	var out []inventory.Posted
	src := ids.New()
	for i := range moves {
		moves[i].Date = testkit.Day(1)
		moves[i].WarehouseID = f.WarehouseID
		moves[i].SourceType, moves[i].SourceID = "test", src
	}
	err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = inventory.Post(ctx, tx, f.CompanyID, moves)
		return err
	})
	return out, err
}

func in(item uuid.UUID, qty, value string) inventory.Move {
	v := dec.S(value)
	return inventory.Move{ItemID: item, Qty: dec.S(qty), Value: &v, MoveType: "purchase"}
}

func out(item uuid.UUID, qty string) inventory.Move {
	return inventory.Move{ItemID: item, Qty: dec.S(qty).Neg(), MoveType: "sale"}
}

func TestWeightedAverage(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	it := newItem(t, f, inventory.ItemInput{Name: "Notebook"})
	if _, err := post(f, in(it.ID, "100", "5000"), in(it.ID, "100", "6000")); err != nil {
		t.Fatal(err)
	}
	p, err := post(f, out(it.ID, "50"))
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "cost of 50 at average 55", p[0].Cost(), "2750")
	testkit.Eq(t, "qty", f.StockQty(it.ID), "150")
	testkit.Eq(t, "value", f.StockValue(it.ID), "8250")
}

func TestFIFO(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{Valuation: "fifo"})
	it := newItem(t, f, inventory.ItemInput{Name: "Notebook"})
	if _, err := post(f, in(it.ID, "100", "5000"), in(it.ID, "100", "6000")); err != nil {
		t.Fatal(err)
	}
	p, err := post(f, out(it.ID, "50"))
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "cost of first 50 under FIFO", p[0].Cost(), "2500")
	p, err = post(f, out(it.ID, "100")) // 50 @ 50 + 50 @ 60
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "cost across two layers", p[0].Cost(), "5500")
	testkit.Eq(t, "value left", f.StockValue(it.ID), "3000")
}

// The last units out take all remaining value, so no cents are stranded (ADR-0005).
func TestLastUnitTakesRemainder(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	it := newItem(t, f, inventory.ItemInput{Name: "Piece"})
	if _, err := post(f, in(it.ID, "3", "10")); err != nil {
		t.Fatal(err)
	}
	total := dec.Zero
	for i := 0; i < 3; i++ {
		p, err := post(f, out(it.ID, "1"))
		if err != nil {
			t.Fatal(err)
		}
		total = total.Add(p[0].Cost())
	}
	testkit.Eq(t, "total cost out", total, "10")
	testkit.Eq(t, "value left", f.StockValue(it.ID), "0")
}

func TestNegativeStockBlocked(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	it := newItem(t, f, inventory.ItemInput{Name: "Shampoo"})
	if _, err := post(f, in(it.ID, "5", "500")); err != nil {
		t.Fatal(err)
	}
	_, err := post(f, out(it.ID, "6"))
	if apperr.Code(err) != "insufficient_stock" {
		t.Fatalf("err = %v, want insufficient_stock", err)
	}
	testkit.Eq(t, "qty unchanged", f.StockQty(it.ID), "5")
}

func TestCostByLotKeepsLotsApart(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	it := newItem(t, f, inventory.ItemInput{Name: "Notebook", CostByLot: true})
	var lotX, lotY uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if lotX, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: f.CompanyID, ItemID: it.ID, LotNo: "X"}); err != nil {
			return err
		}
		lotY, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: f.CompanyID, ItemID: it.ID, LotNo: "Y"})
		return err
	})
	mx, my := in(it.ID, "100", "5000"), in(it.ID, "100", "6000")
	mx.LotID, my.LotID = lotX, lotY
	if _, err := post(f, mx, my); err != nil {
		t.Fatal(err)
	}
	ox, oy := out(it.ID, "50"), out(it.ID, "50")
	ox.LotID, oy.LotID = lotX, lotY
	p, err := post(f, ox, oy)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eq(t, "lot X cost", p[0].Cost(), "2500")
	testkit.Eq(t, "lot Y cost", p[1].Cost(), "3000")
}

// 20 cashiers sell the last 10 pieces at the same time: exactly 10 succeed and stock never goes negative.
func TestConcurrentSalesNeverOversell(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	it := newItem(t, f, inventory.ItemInput{Name: "Hot item"})
	if _, err := post(f, in(it.ID, "10", "1000")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, short := 0, 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := post(f, out(it.ID, "1"))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case apperr.Code(err) == "insufficient_stock":
				short++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 10 || short != 10 {
		t.Errorf("ok = %d, short = %d, want 10 and 10", ok, short)
	}
	testkit.Eq(t, "qty", f.StockQty(it.ID), "0")
	testkit.Eq(t, "value", f.StockValue(it.ID), "0")
}

func TestStockMovesAreAppendOnly(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	it := newItem(t, f, inventory.ItemInput{Name: "Ledger item"})
	if _, err := post(f, in(it.ID, "1", "10")); err != nil {
		t.Fatal(err)
	}
	err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inventory.stock_moves SET qty = 99 WHERE item_id = $1`, it.ID)
		return err
	})
	if err == nil {
		t.Error("stock move was updated")
	}
	if _, err := f.Owner.Exec(context.Background(), `DELETE FROM inventory.stock_moves WHERE item_id = $1`, it.ID); err == nil {
		t.Error("stock move was deleted by the owner role")
	}
}

func TestUnitConversion(t *testing.T) {
	f := testkit.NewCompany(t, testkit.Options{})
	rice := newItem(t, f, inventory.ItemInput{Name: "Rice", Uom: "kg", AltUoms: []inventory.AltUom{{UomCode: "bag", Factor: dec.I(25), PurchaseDefault: true}}})
	rings := newItem(t, f, inventory.ItemInput{Name: "Rings", Uom: "g", SecondaryUom: "pcs", StdQty2PerQty: dec.S("0.2"), Lots: true})
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		bag, _ := inventory.UomID(ctx, tx, "bag")
		g, _ := inventory.UomID(ctx, tx, "g")
		kg, _ := inventory.UomID(ctx, tx, "kg")
		pcs, _ := inventory.UomID(ctx, tx, "pcs")
		c, err := inventory.ToBase(ctx, tx, rice, dec.Zero, dec.I(10), bag)
		if err != nil {
			return err
		}
		testkit.Eq(t, "10 bags in kg", c.Qty, "250")
		if c, err = inventory.ToBase(ctx, tx, rice, dec.Zero, dec.I(500), g); err != nil {
			return err
		}
		testkit.Eq(t, "500 g in kg", c.Qty, "0.5")
		if c, err = inventory.ToBase(ctx, tx, rings, dec.S("0.2"), dec.S("1.5"), kg); err != nil {
			return err
		}
		testkit.Eq(t, "1.5 kg rings in g", c.Qty, "1500")
		testkit.Eq(t, "1.5 kg rings in pcs", c.Qty2, "300")
		if c, err = inventory.ToBase(ctx, tx, rings, dec.S("0.2"), dec.I(2), pcs); err != nil {
			return err
		}
		testkit.Eq(t, "2 rings in g", c.Qty, "10")
		testkit.Eq(t, "2 rings in pcs", c.Qty2, "2")
		s, err := inventory.MixedUnits(ctx, tx, rice, dec.S("240.5"))
		if err != nil {
			return err
		}
		if s != "9 bag + 15.5 kg" {
			t.Errorf("mixed units = %q", s)
		}
		_, err = inventory.ToBase(ctx, tx, rice, dec.Zero, dec.I(1), pcs)
		if apperr.Code(err) != "uom_not_convertible" {
			t.Errorf("kg item in pcs: err = %v", err)
		}
		return nil
	})
}
