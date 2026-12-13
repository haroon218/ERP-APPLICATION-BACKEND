package sales_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// TestDeals (R2, ADR-0039): Lunch Deal 899, Monday–Friday 12:00–16:00 (company time, Asia/Karachi):
// Main (Burger 600, or Zinger 700 for +100), Side (Fries 250), Drink (Coke or Pepsi 150).
// Two deals with Zinger, Fries and Pepsi on Monday 2026-12-14 at 13:00: 2 × (899 + 100) = 1,998; the parts
// are zero-price lines that take stock and cost (2×300 + 2×60 + 2×80 = 880); revenue shares by list value
// 1,400 : 500 : 300 → 1,271.45 + 454.09 + 272.46 = 1,998. Family Deal: 2 mains from the list (the same
// one twice is fine).
func TestDeals(t *testing.T) {
	f := testkit.StandardCompany(t)
	item := func(name, price, qty, value string) inventory.Item {
		it := f.Item(inventory.ItemInput{Name: name, SalePrice: d(price)})
		f.Stock(it.ID, uuid.Nil, d(qty), dec.Zero, d(value))
		return it
	}
	burger := item("Burger", "600", "10", "2500")
	zinger := item("Zinger", "700", "10", "3000")
	fries := item("Fries", "250", "10", "600")
	coke := item("Coke", "150", "24", "1920")
	pepsi := item("Pepsi", "150", "24", "1920")
	inv := &inventory.Service{Pool: f.Pool}

	lunch, err := inv.SaveDeal(f.Ctx, uuid.Nil, inventory.DealInput{Name: "Lunch Deal", Price: d("899"),
		Window: inventory.DealWindow{Days: 31, FromTime: "12:00", ToTime: "16:00", IsActive: true},
		Slots: []inventory.DealSlotInput{
			{Name: "Main", Pick: 1, Parts: []inventory.DealPartInput{{ItemID: burger.ID}, {ItemID: zinger.ID, Upgrade: d("100")}}},
			{Name: "Side", Pick: 1, Parts: []inventory.DealPartInput{{ItemID: fries.ID}}},
			{Name: "Drink", Pick: 1, Parts: []inventory.DealPartInput{{ItemID: coke.ID}, {ItemID: pepsi.ID}}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if len(lunch.Slots) != 3 || lunch.Slots[0].Name != "Main" || lunch.Slots[2].Parts[1].ItemName != "Pepsi" {
		t.Fatalf("deal %+v", lunch)
	}
	eq(t, "list value", lunch.ListValue, "1000")
	family, err := inv.SaveDeal(f.Ctx, uuid.Nil, inventory.DealInput{Name: "Family Deal", Price: d("2000"), Window: inventory.DealWindow{IsActive: true},
		Slots: []inventory.DealSlotInput{
			{Name: "Main", Pick: 2, Parts: []inventory.DealPartInput{{ItemID: burger.ID}, {ItemID: zinger.ID}}},
			{Name: "Drink", Pick: 2, Parts: []inventory.DealPartInput{{ItemID: coke.ID, Qty: d("1")}}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if family.Window.Days != 127 {
		t.Errorf("days %d", family.Window.Days)
	}
	// A deal cannot be a part of another deal; menu choice groups do not list deal slots, and a choice
	// group may share a slot's name.
	_, err = inv.SaveDeal(f.Ctx, uuid.Nil, inventory.DealInput{Name: "Mega", Price: d("1"), Slots: []inventory.DealSlotInput{{Name: "X", Pick: 1, Parts: []inventory.DealPartInput{{ItemID: lunch.ItemID}}}}})
	wantCode(t, err, "deal_in_deal")
	_, err = inv.SaveDeal(f.Ctx, uuid.Nil, inventory.DealInput{Name: "Bad", Price: d("1"), Window: inventory.DealWindow{FromTime: "12:00"},
		Slots: []inventory.DealSlotInput{{Name: "X", Pick: 1, Parts: []inventory.DealPartInput{{ItemID: coke.ID}}}}})
	wantCode(t, err, "bad_time")
	if _, err := inv.SaveModifierGroup(f.Ctx, uuid.Nil, inventory.GroupInput{Name: "Drink", Options: []inventory.OptionInput{{Name: "Ice"}}}); err != nil {
		t.Fatal(err)
	}
	groups, _ := inv.ListModifierGroups(f.Ctx, true)
	if len(groups) != 1 {
		t.Fatalf("choice groups %d", len(groups))
	}
	menu, err := inv.GetMenu(f.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	if w := menu.Deals[lunch.ItemID.String()]; w.FromTime != "12:00" || w.Days != 31 || len(menu.Items[lunch.ItemID.String()]) != 3 {
		t.Fatalf("menu deal %+v %v", w, menu.Items[lunch.ItemID.String()])
	}

	kar := time.FixedZone("PKT", 5*3600)
	at := func(day, hour int) *time.Time { v := time.Date(2026, 12, day, hour, 0, 0, 0, kar); return &v }
	main, side, drink := lunch.Slots[0].Parts, lunch.Slots[1].Parts, lunch.Slots[2].Parts
	s := svc(f)
	res := sell(t, f, s, sales.SaleInput{Kind: "pos", Payments: cash("0"), OfflineAt: at(14, 13), Lines: []sales.SaleLine{
		{ItemID: lunch.ItemID, Qty: d("2"), Modifiers: []uuid.UUID{main[1].ID, side[0].ID, drink[1].ID}},
	}})
	eq(t, "total", res.Total, "1998")
	if len(res.Lines) != 4 {
		t.Fatalf("lines %+v", res.Lines)
	}
	eq(t, "deal price", res.Lines[0].UnitPrice, "999")
	eq(t, "deal line", res.Lines[0].LineTotal, "1998")
	cost := dec.Zero
	for i, want := range []struct {
		item        uuid.UUID
		cost, share string
	}{{zinger.ID, "600", "1271.45"}, {fries.ID, "120", "454.09"}, {pepsi.ID, "160", "272.46"}} {
		l := res.Lines[i+1]
		if l.ItemID != want.item || l.ParentLineID != res.Lines[0].ID {
			t.Errorf("part %d %+v", i, l)
		}
		eq(t, "part qty", l.Qty, "2")
		eq(t, "part total", l.LineTotal, "0")
		eq(t, "part cost", l.CostTotal, want.cost)
		if l.DealShare == nil {
			t.Fatalf("part %d has no share", i)
		}
		eq(t, "part share", *l.DealShare, want.share)
		cost = cost.Add(l.CostTotal)
	}
	eq(t, "cost", cost, "880")
	eq(t, "zinger", f.StockQty(zinger.ID), "8")
	eq(t, "fries", f.StockQty(fries.ID), "8")
	eq(t, "pepsi", f.StockQty(pepsi.ID), "22")
	got, err := s.GetInvoice(f.Ctx, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lines[3].DealShare == nil || !got.Lines[3].DealShare.Equal(d("272.46")) {
		t.Errorf("stored share %+v", got.Lines[3].DealShare)
	}

	// Family Deal: Burger twice, Coke twice → two Burger lines and two Coke lines, 2,000.
	fam := family.Slots
	res = sell(t, f, s, sales.SaleInput{Kind: "pos", Payments: cash("0"), Lines: []sales.SaleLine{
		{ItemID: family.ItemID, Qty: d("1"), Modifiers: []uuid.UUID{fam[0].Parts[0].ID, fam[0].Parts[0].ID, fam[1].Parts[0].ID, fam[1].Parts[0].ID}},
	}})
	eq(t, "family", res.Total, "2000")
	eq(t, "burgers", f.StockQty(burger.ID), "8")
	eq(t, "cokes", f.StockQty(coke.ID), "22")

	bad := func(when *time.Time, mods ...uuid.UUID) error {
		_, err := s.CreateSale(f.Ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Kind: "pos", Payments: cash("0"), OfflineAt: when,
			Lines: []sales.SaleLine{{ItemID: lunch.ItemID, Qty: d("1"), Modifiers: mods}}})
		return err
	}
	wantCode(t, bad(at(14, 10), main[0].ID, side[0].ID, drink[0].ID), "deal_not_available") // before lunch
	wantCode(t, bad(at(13, 13), main[0].ID, side[0].ID, drink[0].ID), "deal_not_available") // Sunday
	wantCode(t, bad(at(14, 13), main[0].ID, side[0].ID), "choice_required")
	wantCode(t, bad(at(14, 13), main[0].ID, side[0].ID, drink[0].ID, drink[1].ID), "too_many_choices")
	wantCode(t, bad(at(14, 13), main[0].ID, side[0].ID, drink[0].ID, fam[1].Parts[0].ID), "bad_modifier")

	// Change the deal: 949, Pepsi out, lunch window kept; then switch it off.
	lunch2, err := inv.SaveDeal(f.Ctx, lunch.ItemID, inventory.DealInput{Name: "Lunch Deal", Price: d("949"),
		Window: inventory.DealWindow{Days: 31, FromTime: "12:00", ToTime: "16:00", IsActive: true},
		Slots: []inventory.DealSlotInput{
			{ID: lunch.Slots[2].ID, Name: "Drink", Pick: 1, Parts: []inventory.DealPartInput{{ID: drink[0].ID, ItemID: coke.ID}}},
			{ID: lunch.Slots[0].ID, Name: "Main", Pick: 1, Parts: []inventory.DealPartInput{{ID: main[0].ID, ItemID: burger.ID}}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if len(lunch2.Slots) != 2 || lunch2.Slots[0].Name != "Drink" || lunch2.Slots[0].ID != lunch.Slots[2].ID || !lunch2.Price.Equal(d("949")) {
		t.Fatalf("changed %+v", lunch2)
	}
	wantCode(t, bad(at(15, 13), main[0].ID, drink[1].ID), "bad_modifier") // Pepsi is out
	res = sell(t, f, s, sales.SaleInput{Kind: "pos", Payments: cash("0"), OfflineAt: at(15, 13), Lines: []sales.SaleLine{
		{ItemID: lunch.ItemID, Qty: d("1"), Modifiers: []uuid.UUID{main[0].ID, drink[0].ID}},
	}})
	eq(t, "changed deal", res.Total, "949")
	_, err = inv.SaveDeal(f.Ctx, lunch.ItemID, inventory.DealInput{Name: "Lunch Deal", Price: d("949"), Window: inventory.DealWindow{Days: 31},
		Slots: []inventory.DealSlotInput{{ID: lunch.Slots[0].ID, Name: "Main", Pick: 1, Parts: []inventory.DealPartInput{{ID: main[0].ID, ItemID: burger.ID}}}}})
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, bad(at(15, 13), main[0].ID), "deal_not_available")
	deals, err := inv.ListDeals(f.Ctx)
	if err != nil || len(deals) != 2 || deals[1].Window.IsActive {
		t.Fatalf("deals %+v %v", deals, err)
	}
	f.AssertInvariants()
}
