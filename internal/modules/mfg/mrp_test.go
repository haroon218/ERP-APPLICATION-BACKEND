package mfg_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// MRP with sales-order demand, purchase-order supply, lead times and lot sizing.
//
// A sales order for 30 fans is expected on 20 January; 5 fans are in stock, so 25 are made. A fan
// takes 3 days to make, so production starts on 17 January, and that is when its parts are
// needed: 25 motors and 50 blades.
//
//   - Motors: none in stock. The minimum order is 50, in multiples of 25: 50 are bought. The
//     preferred vendor takes 20 days (the item's own 10 days do not count for a purchase), so the
//     order should have gone out on 28 December: it is late.
//   - Blades: 20 in stock and 20 on an approved purchase order due on 5 January: 10 short, bought
//     in multiples of 100.
//   - Gears (no recipe): reorder level 10, 4 in stock, ordered up to the maximum of 60: 56, needed
//     now.
func TestMRPWithOrdersLeadTimesAndLotSizing(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	inv := &inventory.Service{Pool: f.Pool}
	ten := d("10")
	motor := f.Item(inventory.ItemInput{Name: "Motor", Uom: "pcs"})
	blade := stocked(f, "Blade", "pcs", "20", "200")
	gear := f.Item(inventory.ItemInput{Name: "Gear", Uom: "pcs", ReorderLevel: &ten})
	f.Stock(gear.ID, uuid.Nil, d("4"), dec.Zero, d("40"))
	fan := f.Item(inventory.ItemInput{Name: "Fan", ItemType: "kit", SalePrice: d("2000")})
	f.Stock(fan.ID, uuid.Nil, d("5"), dec.Zero, d("5000"))
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: fan.ID,
		Lines: []mfg.BomLineInput{{ItemID: motor.ID, Qty: d("1")}, {ItemID: blade.ID, Qty: d("2")}}}))

	intp := func(n int) *int { return &n }
	decp := func(s string) *dec.Decimal { v := d(s); return &v }
	strp := func(s string) *string { return &s }
	ok(inv.SetItemPlanning(f.Ctx, motor.ID, inventory.ItemPlanningInput{LeadTimeDays: intp(10), MinOrderQty: decp("50"), Multiple: decp("25")}))
	ok(inv.SetItemPlanning(f.Ctx, fan.ID, inventory.ItemPlanningInput{LeadTimeDays: intp(3)}))
	ok(inv.SetItemPlanning(f.Ctx, blade.ID, inventory.ItemPlanningInput{Multiple: decp("100")}))
	ok(inv.SetItemPlanning(f.Ctx, gear.ID, inventory.ItemPlanningInput{LotSizing: strp(inventory.OrderUpTo), MaxQty: decp("60")}))
	acme := f.Vendor("Acme")
	if err := inv.SetItemVendor(f.Ctx, motor.ID, inventory.ItemVendorInput{PartyID: acme, LeadTimeDays: intp(20), Preferred: true}); err != nil {
		t.Fatal(err)
	}

	// 20 blades on order, due on 5 January.
	ps := &purchase.Service{Pool: f.Pool}
	due := testkit.Day(5)
	po := ok(ps.CreateOrder(f.Ctx, purchase.OrderInput{VendorID: acme, WarehouseID: f.WarehouseID, Date: testkit.Day(1), ExpectedDate: &due,
		Lines: []purchase.OrderLineInput{{ItemID: blade.ID, Qty: d("20"), UnitPrice: d("10")}}}))
	ok(ps.SetOrderStatus(f.Ctx, po.ID, purchase.ActionApprove, 0, ""))

	// 30 fans ordered for 20 January.
	kamran := f.Customer("Kamran", d("1000000"), 30)
	price := d("2000")
	ok((&sales.Service{Pool: f.Pool}).CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: kamran, WarehouseID: f.WarehouseID,
		Date: testkit.Day(1), ExpectedDate: testkit.Day(20), AllowBackorder: true, OverrideCredit: true,
		Lines: []sales.OrderLine{{ItemID: fan.ID, Qty: d("30"), UnitPrice: &price}}}))

	res := ok(s.RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(1), HorizonDays: 30}))
	got := map[uuid.UUID]mfg.Suggestion{}
	for _, sg := range res.Suggestions {
		got[sg.ItemID] = sg
	}
	if len(res.Suggestions) != 4 || res.Suggestions[0].ItemID != fan.ID {
		t.Fatalf("suggestions: %+v", res.Suggestions)
	}
	sameDay := func(what string, got, want time.Time) {
		t.Helper()
		if !got.Equal(want) {
			t.Errorf("%s: %s, want %s", what, got.Format("2006-01-02"), want.Format("2006-01-02"))
		}
	}

	fs := got[fan.ID]
	if fs.Kind != "produce" || fs.Late || fs.LeadTimeDays != 3 {
		t.Errorf("fan: %+v", fs)
	}
	eq(t, "fans to make", fs.Qty, "25")
	eq(t, "fan demand", fs.Demand, "30")
	sameDay("fans needed", fs.NeedDate, testkit.Day(20))
	sameDay("fan production starts", fs.OrderDate, testkit.Day(17))

	ms := got[motor.ID]
	if ms.Kind != "purchase" || !ms.Late || ms.LeadTimeDays != 20 || ms.VendorID == nil || *ms.VendorID != acme {
		t.Errorf("motor: %+v", ms)
	}
	eq(t, "motors short", ms.NetQty, "25")
	eq(t, "motors to buy (minimum 50)", ms.Qty, "50")
	sameDay("motors needed", ms.NeedDate, testkit.Day(17))
	sameDay("motors to order", ms.OrderDate, time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC))

	bs := got[blade.ID]
	if bs.Kind != "purchase" || bs.Late {
		t.Errorf("blade: %+v", bs)
	}
	eq(t, "blades on order", bs.OnOrder, "20")
	eq(t, "blades short", bs.NetQty, "10")
	eq(t, "blades to buy (multiple of 100)", bs.Qty, "100")
	sameDay("blades needed", bs.NeedDate, testkit.Day(17))

	gs := got[gear.ID]
	eq(t, "gears short", gs.NetQty, "6")
	eq(t, "gears up to 60", gs.Qty, "56")
	sameDay("gears needed now", gs.NeedDate, testkit.Day(1))
	if gs.Late {
		t.Errorf("gear: %+v", gs)
	}

	// A purchase order due after the horizon is not supply.
	res = ok(s.RunMRP(f.Ctx, mfg.MRPInput{CompanyID: f.CompanyID, Date: testkit.Day(1), HorizonDays: 2}))
	for _, sg := range res.Suggestions {
		if sg.ItemID == fan.ID {
			t.Errorf("fans expected on 20 January planned with a 2-day horizon: %+v", sg)
		}
		if sg.ItemID == blade.ID {
			t.Errorf("blades planned without the fan demand: %+v", sg)
		}
	}
}

// LotSize applies order-up-to, then the minimum order, then the multiple.
func TestLotSize(t *testing.T) {
	cases := []struct {
		p           inventory.ItemPlanning
		short, have string
		want        string
	}{
		{inventory.ItemPlanning{LotSizing: inventory.LotForLot}, "7", "0", "7"},
		{inventory.ItemPlanning{LotSizing: inventory.LotForLot}, "0", "0", "0"},
		{inventory.ItemPlanning{LotSizing: inventory.LotForLot, MinOrderQty: d("50")}, "7", "0", "50"},
		{inventory.ItemPlanning{LotSizing: inventory.LotForLot, Multiple: d("12")}, "13", "0", "24"},
		{inventory.ItemPlanning{LotSizing: inventory.LotForLot, MinOrderQty: d("50"), Multiple: d("25")}, "51", "0", "75"},
		{inventory.ItemPlanning{LotSizing: inventory.OrderUpTo, MaxQty: d("60")}, "6", "4", "56"},
		{inventory.ItemPlanning{LotSizing: inventory.OrderUpTo, MaxQty: d("60"), Multiple: d("25")}, "6", "4", "75"},
		{inventory.ItemPlanning{LotSizing: inventory.OrderUpTo}, "6", "4", "6"}, // no maximum: lot for lot
		{inventory.ItemPlanning{LotSizing: inventory.LotForLot, Multiple: d("0.5")}, "1.2", "0", "1.5"},
	}
	for i, c := range cases {
		eq(t, "case "+string(rune('a'+i)), c.p.LotSize(d(c.short), d(c.have)), c.want)
	}
}
