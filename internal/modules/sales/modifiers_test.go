package sales_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// TestMenuModifiers (R1, ADR-0038): Pizza 1,000 with a required Size (Regular 0 / Large +300) and
// Toppings (at most 2: Extra cheese sells the Cheese stock item at 150, No onion is an instruction).
// Two Large pizzas with extra cheese and no onion: pizza line 2 × 1,300 = 2,600, a cheese child line
// 2 × 150 = 300, total 2,900; cheese stock 10 → 8 at cost 50 (COGS 100 on the child).
func TestMenuModifiers(t *testing.T) {
	f := testkit.StandardCompany(t)
	pizza := f.Item(inventory.ItemInput{Name: "Pizza", SalePrice: d("1000")})
	cheese := f.Item(inventory.ItemInput{Name: "Cheese", SalePrice: d("200")})
	burger := f.Item(inventory.ItemInput{Name: "Burger", SalePrice: d("700")})
	f.Stock(pizza.ID, uuid.Nil, d("10"), dec.Zero, d("4000"))
	f.Stock(cheese.ID, uuid.Nil, d("10"), dec.Zero, d("500"))
	f.Stock(burger.ID, uuid.Nil, d("10"), dec.Zero, d("3000"))
	inv := &inventory.Service{Pool: f.Pool}
	on := true

	size, err := inv.SaveModifierGroup(f.Ctx, uuid.Nil, inventory.GroupInput{Name: "Size", MinChoices: 1, MaxChoices: 1,
		Options: []inventory.OptionInput{{Name: "Regular"}, {Name: "Large", Price: d("300")}}})
	if err != nil {
		t.Fatal(err)
	}
	tops, err := inv.SaveModifierGroup(f.Ctx, uuid.Nil, inventory.GroupInput{Name: "Toppings", MinChoices: 0, MaxChoices: 2,
		Options: []inventory.OptionInput{{Name: "Extra cheese", Price: d("150"), ItemID: cheese.ID}, {Name: "No onion"}, {Name: "Olives", Price: d("100"), IsActive: &on}}})
	if err != nil {
		t.Fatal(err)
	}
	sauce, err := inv.SaveModifierGroup(f.Ctx, uuid.Nil, inventory.GroupInput{Name: "Burger sauce", MaxChoices: 1,
		Options: []inventory.OptionInput{{Name: "Garlic"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []inventory.ModifierGroup{size, tops} {
		if err := inv.SetModifierItems(f.Ctx, g.ID, []uuid.UUID{pizza.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if err := inv.SetModifierItems(f.Ctx, sauce.ID, []uuid.UUID{burger.ID}); err != nil {
		t.Fatal(err)
	}
	_, err = inv.SaveModifierGroup(f.Ctx, uuid.Nil, inventory.GroupInput{Name: "Size"})
	wantCode(t, err, "duplicate_name")
	_, err = inv.SaveModifierGroup(f.Ctx, uuid.Nil, inventory.GroupInput{Name: "Bad", MinChoices: 2, MaxChoices: 1})
	wantCode(t, err, "bad_choices")

	menu, err := inv.GetMenu(f.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(menu.Groups) != 3 || len(menu.Items[pizza.ID.String()]) != 2 || menu.Items[pizza.ID.String()][0] != size.ID {
		t.Fatalf("menu %+v", menu)
	}

	list, err := inv.ListModifierGroups(f.Ctx, true)
	if err != nil || len(list) != 3 || list[2].Name != "Toppings" || len(list[2].ItemNames) != 1 || list[2].ItemNames[0] != "Pizza" {
		t.Fatalf("list %+v %v", list, err)
	}

	large, extra, noOnion, olives := size.Options[1].ID, tops.Options[0].ID, tops.Options[1].ID, tops.Options[2].ID
	s := svc(f)
	res := sell(t, f, s, sales.SaleInput{Kind: "pos", Payments: cash("0"), Lines: []sales.SaleLine{
		{ItemID: pizza.ID, Qty: d("2"), Modifiers: []uuid.UUID{extra, large, noOnion}, Note: "well done"},
		{ItemID: burger.ID, Qty: d("1")}, // optional group, nothing chosen
	}})
	eq(t, "total", res.Total, "3600")
	if len(res.Lines) != 3 {
		t.Fatalf("lines %+v", res.Lines)
	}
	eq(t, "pizza price", res.Lines[0].UnitPrice, "1300")
	eq(t, "pizza line", res.Lines[0].LineTotal, "2600")
	if res.Lines[0].Note != "Large, No onion; well done" {
		t.Errorf("note %q", res.Lines[0].Note)
	}
	if res.Lines[1].ItemID != cheese.ID || res.Lines[1].ParentLineID != res.Lines[0].ID || res.Lines[1].Note != "Extra cheese" {
		t.Errorf("child %+v", res.Lines[1])
	}
	eq(t, "cheese qty", res.Lines[1].Qty, "2")
	eq(t, "cheese line", res.Lines[1].LineTotal, "300")
	eq(t, "cheese cost", res.Lines[1].CostTotal, "100")
	eq(t, "cheese stock", f.StockQty(cheese.ID), "8")
	eq(t, "burger", res.Lines[2].LineTotal, "700")

	got, err := s.GetInvoice(f.Ctx, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lines[1].ParentLineID != got.Lines[0].ID || got.Lines[0].Note != "Large, No onion; well done" {
		t.Errorf("stored lines %+v", got.Lines)
	}

	bad := func(mods []uuid.UUID, item uuid.UUID) error {
		_, err := s.CreateSale(f.Ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Kind: "pos", Payments: cash("0"),
			Lines: []sales.SaleLine{{ItemID: item, Qty: d("1"), Modifiers: mods}}})
		return err
	}
	wantCode(t, bad(nil, pizza.ID), "choice_required")
	wantCode(t, bad([]uuid.UUID{large, extra, noOnion, olives}, pizza.ID), "too_many_choices")
	wantCode(t, bad([]uuid.UUID{size.Options[0].ID, size.Options[1].ID}, pizza.ID), "too_many_choices")
	wantCode(t, bad([]uuid.UUID{large}, burger.ID), "bad_modifier")
	wantCode(t, bad([]uuid.UUID{uuid.New()}, cheese.ID), "bad_modifier")

	// Switching an option off keeps old sales and refuses it on new ones.
	_, err = inv.SaveModifierGroup(f.Ctx, tops.ID, inventory.GroupInput{Name: "Toppings", MaxChoices: 2,
		Options: []inventory.OptionInput{{ID: extra, Name: "Extra cheese", Price: d("150"), ItemID: cheese.ID}, {ID: noOnion, Name: "No onion"}}})
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, bad([]uuid.UUID{large, olives}, pizza.ID), "bad_modifier")
	f.AssertInvariants()
}
