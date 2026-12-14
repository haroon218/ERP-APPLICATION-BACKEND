package reports

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// TestRestaurantReports (R6, ADR-0043) runs one restaurant day and reads every restaurant report with exact numbers.
//
// Menu: Burger 600 (cost 250), Pizza 1,000 (cost 400) with Toppings → Extra cheese +150 (the Cheese item, cost 50),
// Coke 150 (cost 80, Drinks). Stations Kitchen and Bar (Drinks). Tables T1 (Hall) and T2 (Roof). Clifton delivers
// for 150; rider Asif. Coupon EID10 = 10%.
//
//	r1 T1, 2 guests: 2 Burger + Coke = 1,350 cash; the kitchen got 3 burgers and one was taken back
//	r2 T2, 4 guests: Pizza + Extra cheese + 2 Coke = 1,450, coupon EID10 145 off = 1,305 cash
//	r3 takeaway: Burger 600 cash
//	r4 delivery: Pizza 1,000 + Clifton 150 = 1,150 cash on delivery; Asif delivers in 25 minutes and hands it in
//	r5 delivery: Burger 600 + 150 = 750; it comes back and the receipt is voided
func TestRestaurantReports(t *testing.T) {
	f := testkit.StandardCompany(t)
	ps := pos.New(f.Pool)
	inv := &inventory.Service{Pool: f.Pool}
	cat := func(code, name string) inventory.Category {
		var c inventory.Category
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			c, err = inventory.CreateCategoryTx(ctx, tx, inventory.CategoryInput{CompanyID: f.CompanyID, Code: code, Name: name})
			return err
		})
		return c
	}
	food, drinks := cat("FOOD", "Food"), cat("DRK", "Drinks")
	burger := f.Item(inventory.ItemInput{Code: "BURGER", Name: "Burger", SalePrice: d("600"), CategoryID: food.ID})
	pizza := f.Item(inventory.ItemInput{Code: "PIZZA", Name: "Pizza", SalePrice: d("1000"), CategoryID: food.ID})
	cheese := f.Item(inventory.ItemInput{Code: "CHEESE", Name: "Cheese", SalePrice: d("200"), CategoryID: food.ID})
	coke := f.Item(inventory.ItemInput{Code: "COKE", Name: "Coke", SalePrice: d("150"), CategoryID: drinks.ID})
	f.Stock(burger.ID, uuid.Nil, d("10"), dec.Zero, d("2500"))
	f.Stock(pizza.ID, uuid.Nil, d("10"), dec.Zero, d("4000"))
	f.Stock(cheese.ID, uuid.Nil, d("10"), dec.Zero, d("500"))
	f.Stock(coke.ID, uuid.Nil, d("10"), dec.Zero, d("800"))
	tops := must(inv.SaveModifierGroup(f.Ctx, uuid.Nil, inventory.GroupInput{Name: "Toppings", MaxChoices: 2,
		Options: []inventory.OptionInput{{Name: "Extra cheese", Price: d("150"), ItemID: cheese.ID}}}))
	if err := inv.SetModifierItems(f.Ctx, tops.ID, []uuid.UUID{pizza.ID}); err != nil {
		t.Fatal(err)
	}
	must(ps.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Kitchen", Sort: 1}))
	must(ps.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Bar", Sort: 2, CategoryIDs: []uuid.UUID{drinks.ID}}))
	t1 := must(ps.SaveTable(f.Ctx, uuid.Nil, pos.TableInput{Code: "T1", Area: "Hall"}))
	t2 := must(ps.SaveTable(f.Ctx, uuid.Nil, pos.TableInput{Code: "T2", Area: "Roof"}))
	zone := must(ps.SaveZone(f.Ctx, uuid.Nil, pos.ZoneInput{Name: "Clifton", Charge: d("150")}))
	asif := must(ps.SaveRider(f.Ctx, uuid.Nil, pos.RiderInput{Name: "Asif", Phone: "0300-1111111"}))
	must(ps.SaveCoupon(f.Ctx, uuid.Nil, pos.CouponInput{Code: "EID10", Name: "Eid", Kind: "percent", Value: d("10")}))
	term := must(ps.CreateTerminal(f.Ctx, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID}))
	shift := must(ps.OpenShift(f.Ctx, pos.OpenShiftInput{TerminalID: term.ID, OpeningFloat: d("1000"), Date: testkit.Day(2)}))
	cash := []sales.Tender{{Method: "cash"}}
	line := func(item uuid.UUID, qty string) sales.SaleLine { return sales.SaleLine{ItemID: item, Qty: d(qty)} }

	// The kitchen gets 3 burgers and a Coke for T1; one burger is taken back.
	k := must(ps.SendTicket(f.Ctx, pos.TicketInput{ShiftID: shift.ID, TableID: t1.ID, Label: "Table T1", OrderType: pos.OrderDineIn, Covers: 2,
		Lines: []pos.KitchenLineInput{{ItemID: burger.ID, Name: "Burger", Qty: d("3")}, {ItemID: coke.ID, Name: "Coke", Qty: d("1")}}}))
	must(ps.VoidKitchenLine(f.Ctx, k.Lines[0].ID, pos.KitchenVoidInput{Qty: d("1"), Reason: "Guest changed mind"}))
	// Kitchen: started 2, ready 16, served 20 minutes after the ticket; Bar: 1, 3 and 5.
	at := time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)
	mins := func(m int) time.Time { return at.Add(time.Duration(m) * time.Minute) }
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		for _, x := range []struct {
			id                     uuid.UUID
			start, ready, served int
		}{{k.Lines[0].ID, 2, 16, 20}, {k.Lines[1].ID, 1, 3, 5}} {
			if _, err := tx.Exec(ctx, `UPDATE pos.kitchen_lines SET status = 'served', created_at = $2, started_at = $3, ready_at = $4, served_at = $5 WHERE id = $1`,
				x.id, at, mins(x.start), mins(x.ready), mins(x.served)); err != nil {
				return err
			}
		}
		return nil
	})

	must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, TableID: t1.ID, Covers: 2, Lines: []sales.SaleLine{line(burger.ID, "2"), line(coke.ID, "1")}, Tenders: cash}))
	pz := line(pizza.ID, "1")
	pz.Modifiers, pz.Discount = []uuid.UUID{tops.Options[0].ID}, d("145")
	r2 := must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, TableID: t2.ID, Covers: 4, CouponCode: "eid10", Lines: []sales.SaleLine{pz, line(coke.ID, "2")}, Tenders: cash}))
	eq(t, "r2 total", r2.Total, "1305")
	must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, OrderType: pos.OrderTakeaway, Lines: []sales.SaleLine{line(burger.ID, "1")}, Tenders: cash}))
	deliver := func(item uuid.UUID, total string) uuid.UUID {
		must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{line(item, "1"), line(zone.ItemID, "1")},
			Tenders: []sales.Tender{{Method: "cod", Amount: d(total)}},
			Delivery: &pos.DeliveryInput{CustomerName: "Sara", Phone: "0321-5555555", Address: "House 7", ZoneID: zone.ID}}))
		return must(ps.ListDeliveries(f.Ctx, "preparing"))[0].ID
	}
	d4 := deliver(pizza.ID, "1150")
	must(ps.MoveDelivery(f.Ctx, d4, pos.DeliveryAction{Action: "dispatch", RiderID: asif.ID}))
	must(ps.MoveDelivery(f.Ctx, d4, pos.DeliveryAction{Action: "delivered"}))
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE pos.deliveries SET out_at = $2, delivered_at = $3 WHERE id = $1`, d4, at, mins(25))
		return err
	})
	must(ps.SettleRider(f.Ctx, asif.ID, pos.SettleInput{ShiftID: shift.ID}))
	d5 := deliver(burger.ID, "750")
	must(ps.MoveDelivery(f.Ctx, d5, pos.DeliveryAction{Action: "dispatch", RiderID: asif.ID}))
	must(ps.MoveDelivery(f.Ctx, d5, pos.DeliveryAction{Action: "returned", Reason: "Customer not home"}))
	f.AssertInvariants()

	s := &Service{Pool: f.Pool}
	pf := POSFilter{Range: day2()}

	types, tt, err := s.SalesByOrderType(f.Ctx, pf)
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != 3 || tt.Receipts != 4 {
		t.Fatalf("order types = %+v, totals %+v", types, tt)
	}
	eq(t, "all revenue", tt.Revenue, "4405")
	byType := map[string]OrderTypeRow{}
	for _, x := range types {
		byType[x.OrderType] = x
	}
	dine := byType["dine_in"]
	if dine.Receipts != 2 || dine.Covers != 6 || byType["takeaway"].Receipts != 1 || byType["delivery"].Receipts != 1 {
		t.Fatalf("order types = %+v", types)
	}
	eq(t, "dine-in", dine.Revenue, "2655")
	eq(t, "dine-in per receipt", dine.PerReceipt, "1327.5")
	eq(t, "dine-in share", dine.SharePct, "60.27")
	eq(t, "takeaway", byType["takeaway"].Revenue, "600")
	eq(t, "delivery", byType["delivery"].Revenue, "1150")
	eq(t, "delivery share", byType["delivery"].SharePct, "26.11")

	tables, _, err := s.SalesByTable(f.Ctx, pf)
	if err != nil || len(tables) != 2 || tables[0].Table != "T1" || tables[0].Area != "Hall" || tables[1].Covers != 4 {
		t.Fatalf("tables = %+v, %v", tables, err)
	}
	eq(t, "T1", tables[0].Revenue, "1350")
	eq(t, "T1 per guest", tables[0].PerCover, "675")
	eq(t, "T2 per guest", tables[1].PerCover, "326.25")

	mods, _, err := s.ModifierSales(f.Ctx, pf)
	if err != nil || len(mods) != 1 || mods[0].Group != "Toppings" || mods[0].Option != "Extra cheese" || mods[0].Lines != 1 {
		t.Fatalf("modifier sales = %+v, %v", mods, err)
	}
	eq(t, "extra cheese revenue", mods[0].Revenue, "150")
	eq(t, "extra cheese cost", mods[0].Cost, "50")

	voids, _, err := s.KitchenVoids(f.Ctx, pf)
	if err != nil || len(voids) != 1 || voids[0].Ticket != k.TicketNo || voids[0].Station != "Kitchen" || voids[0].Dish != "Burger" ||
		voids[0].Stage != "new" || voids[0].Reason != "Guest changed mind" || voids[0].By == "" {
		t.Fatalf("kitchen voids = %+v, %v", voids, err)
	}
	eq(t, "voided qty", voids[0].Qty, "1")

	times, _, err := s.KitchenTimes(f.Ctx, pf)
	if err != nil || len(times) != 2 || times[0].Station != "Bar" || times[1].Station != "Kitchen" || times[1].LateOver15 != 1 || times[0].LateOver15 != 0 {
		t.Fatalf("kitchen times = %+v, %v", times, err)
	}
	eq(t, "bar to ready", *times[0].ToReady, "3")
	eq(t, "kitchen to start", *times[1].ToStart, "2")
	eq(t, "kitchen to ready", *times[1].ToReady, "16")
	eq(t, "kitchen to serve", *times[1].ToServe, "20")

	riders, _, err := s.DeliveriesByRider(f.Ctx, pf)
	if err != nil || len(riders) != 1 || riders[0].Rider != "Asif" || riders[0].Deliveries != 2 || riders[0].Delivered != 1 ||
		riders[0].Returned != 1 || riders[0].OnTheRoad != 0 {
		t.Fatalf("riders = %+v, %v", riders, err)
	}
	eq(t, "delivered value", riders[0].Value, "1150")
	eq(t, "cash collected", riders[0].COD, "1150")
	eq(t, "handed in", riders[0].Settled, "1150")
	eq(t, "still with rider", riders[0].Unsettled, "0")
	eq(t, "minutes on the road", *riders[0].AvgMinutes, "25")

	coupons, _, err := s.CouponUses(f.Ctx, pf)
	if err != nil || len(coupons) != 1 || coupons[0].Code != "EID10" || coupons[0].Uses != 1 {
		t.Fatalf("coupons = %+v, %v", coupons, err)
	}
	eq(t, "coupon discount", coupons[0].Discount, "145")
	eq(t, "coupon sales", coupons[0].Sales, "1305")

	fc, tot, err := s.FoodCost(f.Ctx, pf)
	if err != nil || len(fc) != 2 || fc[0].Category != "Food" || fc[1].Category != "Drinks" {
		t.Fatalf("food cost = %+v, %v", fc, err)
	}
	eq(t, "food qty", fc[0].Qty, "6")
	eq(t, "food revenue", fc[0].Revenue, "3805")
	eq(t, "food cost", fc[0].Cost, "1600")
	eq(t, "food cost %", fc[0].FoodCostPct, "42.05")
	eq(t, "drinks revenue", fc[1].Revenue, "450")
	eq(t, "drinks cost %", fc[1].FoodCostPct, "53.33")
	eq(t, "all food cost %", tot.(map[string]any)["food_cost_pct"].(dec.Decimal), "43.24")

	// Wired into the catalog: the Reports page runs them like any other.
	page := must(s.RunPage(f.Ctx, "pos.order_types", Params{"from": "2027-01-02", "to": "2027-01-02"}, PageReq{Limit: 50}))
	if p, ok := page.(Page[OrderTypeRow]); !ok || len(p.Items) != 3 {
		t.Fatalf("pos.order_types page = %+v", page)
	}
}
