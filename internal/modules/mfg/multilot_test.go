package mfg_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// beadLot creates a lot of an item with an expiry date and puts qty of it in stock at unit cost.
func beadLot(f *testkit.Fixture, itemID uuid.UUID, lotNo string, expiry time.Time, qty, unitCost int64) uuid.UUID {
	f.T.Helper()
	var lot uuid.UUID
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		lot, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: f.CompanyID, ItemID: itemID, LotNo: lotNo, ExpiryDate: &expiry})
		return err
	})
	f.Stock(itemID, lot, dec.I(qty), dec.Zero, dec.I(qty*unitCost))
	return lot
}

func lotQty(f *testkit.Fixture, lot uuid.UUID) dec.Decimal {
	f.T.Helper()
	var q dec.Decimal
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances WHERE lot_id = $1`, lot).Scan(&q)
	})
	return q
}

type beadKit struct {
	bead, box, kit inventory.Item
}

// newBeadKit is a kit of 4 beads (lot-tracked, with expiry) and 1 box.
func newBeadKit(t *testing.T, f *testkit.Fixture) beadKit {
	t.Helper()
	k := beadKit{
		bead: f.Item(inventory.ItemInput{Name: "Bead", Lots: true, Expiry: true, CostByLot: true}), // each lot keeps its own cost
		box:  stocked(f, "Box", "pcs", "10", "50"),
		kit:  f.Item(inventory.ItemInput{Name: "Bead kit", ItemType: "kit"}),
	}
	ok(svc(f).CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: k.kit.ID,
		Lines: []mfg.BomLineInput{{ItemID: k.bead.ID, Qty: d("4")}, {ItemID: k.box.ID, Qty: d("1")}}}))
	return k
}

func TestAssembleFromSeveralLotsPerComponent(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	k := newBeadKit(t, f)
	b1 := beadLot(f, k.bead.ID, "B1", testkit.Day(100), 3, 10)
	b2 := beadLot(f, k.bead.ID, "B2", testkit.Day(200), 10, 12)
	b3 := beadLot(f, k.bead.ID, "B3", testkit.Day(50), 10, 11) // first to expire
	assemble := func(qty string, lots ...mfg.ComponentLot) mfg.Result {
		t.Helper()
		return ok(s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5),
			ItemID: k.kit.ID, Qty: d(qty), ComponentLots: lots}))
	}

	// 2 kits need 8 beads. Picked: 3 from B1 and 6 from B2; only 5 of B2 are needed.
	r := assemble("2", mfg.ComponentLot{ItemID: k.bead.ID, LotID: b1, Qty: d("3")}, mfg.ComponentLot{ItemID: k.bead.ID, LotID: b2, Qty: d("6")})
	f.AssertInvariants()
	eq(t, "B1", lotQty(f, b1), "0")
	eq(t, "B2", lotQty(f, b2), "5")
	eq(t, "B3 untouched", lotQty(f, b3), "10")
	eq(t, "kit cost: 3×10 + 5×12 + 2 boxes × 5", r.OutputCost, "100")
	var beadInputs int
	for _, in := range r.Inputs {
		if in.ItemID == k.bead.ID {
			beadInputs++
		}
	}
	if beadInputs != 2 {
		t.Errorf("bead inputs %d, want one per lot", beadInputs)
	}

	// The old form: one lot without a quantity gives the whole need.
	assemble("1", mfg.ComponentLot{ItemID: k.bead.ID, LotID: b2})
	eq(t, "B2 after one-lot form", lotQty(f, b2), "1")

	// A lot quantity that falls short: the rest comes first-expiring-first (B3).
	assemble("1", mfg.ComponentLot{ItemID: k.bead.ID, LotID: b2, Qty: d("1")})
	eq(t, "B2 used up", lotQty(f, b2), "0")
	eq(t, "B3 gave the rest", lotQty(f, b3), "7")

	// A lot with a quantity plus a lot without one: the second covers the rest.
	b4 := beadLot(f, k.bead.ID, "B4", testkit.Day(300), 10, 13)
	assemble("1", mfg.ComponentLot{ItemID: k.bead.ID, LotID: b3, Qty: d("1")}, mfg.ComponentLot{ItemID: k.bead.ID, LotID: b4})
	eq(t, "B3 gave 1", lotQty(f, b3), "6")
	eq(t, "B4 gave 3", lotQty(f, b4), "7")
	f.AssertInvariants()

	_, err := s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), ItemID: k.kit.ID, Qty: d("1"),
		ComponentLots: []mfg.ComponentLot{{ItemID: k.bead.ID, LotID: b4, Qty: d("-1")}}})
	if apperr.Code(err) != "bad_qty" {
		t.Fatalf("negative lot quantity: %v", err)
	}
}

func TestAssembleSkipsExpiredAndHeldLots(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	k := newBeadKit(t, f)
	early := beadLot(f, k.bead.ID, "E", testkit.Day(3), 10, 10)
	held := beadLot(f, k.bead.ID, "H", testkit.Day(100), 10, 10)
	good := beadLot(f, k.bead.ID, "G", testkit.Day(200), 10, 10)
	if err := (&inventory.Service{Pool: f.Pool}).SetLotStatus(f.Ctx, inventory.LotStatusInput{LotID: held, Status: inventory.LotBlocked}); err != nil {
		t.Fatal(err)
	}
	assemble := func(day int) {
		t.Helper()
		ok(s.Assemble(f.Ctx, mfg.AssembleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(day), ItemID: k.kit.ID, Qty: d("1")}))
	}
	// Day 5: lot E expired on day 3 and H is on hold, so the beads come from G.
	assemble(5)
	eq(t, "expired lot kept", lotQty(f, early), "10")
	eq(t, "held lot kept", lotQty(f, held), "10")
	eq(t, "good lot used", lotQty(f, good), "6")
	// Day 2 (back-dated): lot E is still good then and expires first.
	assemble(2)
	eq(t, "E used on day 2", lotQty(f, early), "6")
	f.AssertInvariants()
}

// TestKitterConsumesEveryPickedLot checks the WMS kitting hook: a component picked from two lots
// is consumed from both, by the picked quantities.
func TestKitterConsumesEveryPickedLot(t *testing.T) {
	f := testkit.StandardCompany(t)
	svc(f)
	k := newBeadKit(t, f)
	b1 := beadLot(f, k.bead.ID, "K1", testkit.Day(100), 5, 10)
	b2 := beadLot(f, k.bead.ID, "K2", testkit.Day(50), 5, 10)
	var res wms.KitResult
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		res, err = wms.MfgKitter{}.AssembleKit(ctx, tx, wms.KitOrder{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5),
			KitDocNo: "KIT-T", KitItemID: k.kit.ID, Qty: d("2"), Components: []wms.KitComponent{
				{ItemID: k.bead.ID, LotID: b1, Qty: d("3")},
				{ItemID: k.bead.ID, LotID: b1, Qty: d("2")}, // two pick tasks from the same lot
				{ItemID: k.bead.ID, LotID: b2, Qty: d("3")},
				{ItemID: k.box.ID, Qty: d("2")},
			}})
		return err
	})
	eq(t, "K1 (picked 5)", lotQty(f, b1), "0")
	eq(t, "K2 (picked 3)", lotQty(f, b2), "2")
	consumed := map[uuid.UUID]dec.Decimal{}
	for _, c := range res.Consumed {
		consumed[c.LotID] = consumed[c.LotID].Add(c.Qty)
	}
	eq(t, "consumed K1", consumed[b1], "5")
	eq(t, "consumed K2", consumed[b2], "3")
	f.AssertInvariants()
}
