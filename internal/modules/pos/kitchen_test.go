package pos_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
)

// Kitchens (R4, ADR-0041): dishes route to the item's station, else the category's, else the first station;
// tickets are numbered per day; the Kitchen Display moves dishes forward only; taking back a sent dish needs
// pos.kitchen.void or a supervisor's approval and is logged.
func TestKitchenTickets(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	var drinks inventory.Category
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		drinks, err = inventory.CreateCategoryTx(ctx, tx, inventory.CategoryInput{CompanyID: f.CompanyID, Code: "DRK", Name: "Drinks"})
		return err
	})
	coke := f.Item(inventory.ItemInput{Code: "COKE", Name: "Coke", SalePrice: d("150"), CategoryID: drinks.ID})
	tikka := f.Item(inventory.ItemInput{Code: "TIKKA", Name: "Tikka", SalePrice: d("900")})
	burger := f.Item(inventory.ItemInput{Code: "BURGER", Name: "Burger", SalePrice: d("600")})

	kitchen := must(sh.s.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Kitchen", Sort: 1}))
	bar := must(sh.s.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Bar", Sort: 2, CategoryIDs: []uuid.UUID{drinks.ID}}))
	grill := must(sh.s.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Grill", Sort: 3, ItemIDs: []uuid.UUID{tikka.ID}}))
	_, err := sh.s.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Bar"})
	wantCode(t, err, "duplicate_name")
	if len(bar.CategoryIDs) != 1 || len(grill.ItemIDs) != 1 {
		t.Fatalf("routes: bar %+v grill %+v", bar, grill)
	}

	shift := sh.open(t, "0")
	tbl := must(sh.s.SaveTable(f.Ctx, uuid.Nil, pos.TableInput{Code: "T1"}))
	_, err = sh.s.SendTicket(f.Ctx, pos.TicketInput{ShiftID: shift.ID})
	wantCode(t, err, "lines_required")
	k1 := must(sh.s.SendTicket(f.Ctx, pos.TicketInput{ShiftID: shift.ID, TableID: tbl.ID, Label: "Table T1", OrderType: pos.OrderDineIn, Covers: 2, Lines: []pos.KitchenLineInput{
		{ItemID: burger.ID, Name: "Burger", Qty: d("2"), Detail: "No onion"},
		{ItemID: coke.ID, Name: "Coke", Qty: d("2")},
		{ItemID: tikka.ID, Name: "Tikka", Qty: d("1")},
	}}))
	if k1.TicketNo != 1 || k1.TableCode != "T1" || len(k1.Lines) != 3 {
		t.Fatalf("ticket 1 = %+v", k1)
	}
	for i, want := range []string{"Kitchen", "Bar", "Grill"} {
		if k1.Lines[i].StationName != want || k1.Lines[i].Status != "new" {
			t.Errorf("line %d station %q status %q, want %s new", i+1, k1.Lines[i].StationName, k1.Lines[i].Status, want)
		}
	}
	k2 := must(sh.s.SendTicket(f.Ctx, pos.TicketInput{ShiftID: shift.ID, Label: "Takeaway", Lines: []pos.KitchenLineInput{{ItemID: coke.ID, Name: "Coke", Qty: d("1")}}}))
	if k2.TicketNo != 2 {
		t.Fatalf("second ticket no = %d", k2.TicketNo)
	}

	// The bar sees only its drinks.
	barView := must(sh.s.ListTickets(f.Ctx, bar.ID, false))
	if len(barView) != 2 || len(barView[0].Lines) != 1 || barView[0].Lines[0].Name != "Coke" {
		t.Fatalf("bar view = %+v", barView)
	}
	_ = kitchen

	// Forward only: ready stamps started and ready; going back to preparing changes nothing.
	burgerLine := k1.Lines[0].ID
	moved := must(sh.s.MoveLines(f.Ctx, pos.LineStatusInput{LineIDs: []uuid.UUID{burgerLine}, Status: "ready"}))
	if moved[0].Status != "ready" || moved[0].StartedAt == nil || moved[0].ReadyAt == nil {
		t.Fatalf("moved = %+v", moved[0])
	}
	moved = must(sh.s.MoveLines(f.Ctx, pos.LineStatusInput{LineIDs: []uuid.UUID{burgerLine}, Status: "preparing"}))
	if moved[0].Status != "ready" {
		t.Fatalf("went back to %s", moved[0].Status)
	}
	_, err = sh.s.MoveLines(f.Ctx, pos.LineStatusInput{LineIDs: []uuid.UUID{burgerLine}, Status: "cooked"})
	wantCode(t, err, "bad_status")

	// A cashier takes one burger back: a supervisor approves, the log keeps it.
	cid, cashier := sh.cashier(t, pos.PermSaleCreate, pos.PermKitchenSend)
	_, err = sh.s.VoidKitchenLine(cashier, burgerLine, pos.KitchenVoidInput{Qty: d("1"), Reason: "Guest changed mind"})
	wantCode(t, err, "override_required")
	_, err = sh.s.VoidKitchenLine(cashier, burgerLine, pos.KitchenVoidInput{Qty: d("1")})
	wantCode(t, err, "reason_required")
	tok := sh.approve(t, cid, pos.PermKitchenVoid, burgerLine, "0")
	v := must(sh.s.VoidKitchenLine(cashier, burgerLine, pos.KitchenVoidInput{Qty: d("1"), Reason: "Guest changed mind", OverrideToken: tok}))
	eq(t, "voided", v.VoidedQty, "1")
	if v.Status != "ready" {
		t.Fatalf("half-voided line status %s", v.Status)
	}
	_, err = sh.s.VoidKitchenLine(f.Ctx, burgerLine, pos.KitchenVoidInput{Qty: d("2"), Reason: "x"})
	wantCode(t, err, "over_void")
	v = must(sh.s.VoidKitchenLine(f.Ctx, burgerLine, pos.KitchenVoidInput{Reason: "Burnt"}))
	if v.Status != "voided" {
		t.Fatalf("fully voided line status %s", v.Status)
	}
	var logged int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pos.kitchen_voids WHERE line_id = $1 AND status_at_void = 'ready'`, burgerLine).Scan(&logged)
	})
	if logged != 2 {
		t.Fatalf("void log rows = %d, want 2", logged)
	}

	// Serving the rest finishes ticket 1: it leaves the display.
	must(sh.s.MoveLines(f.Ctx, pos.LineStatusInput{LineIDs: []uuid.UUID{k1.Lines[1].ID, k1.Lines[2].ID}, Status: "served"}))
	open := must(sh.s.ListTickets(f.Ctx, uuid.Nil, false))
	if len(open) != 1 || open[0].TicketNo != 2 {
		t.Fatalf("open tickets = %+v, want only ticket 2", open)
	}
	if all := must(sh.s.ListTickets(f.Ctx, uuid.Nil, true)); len(all) != 2 {
		t.Fatalf("with served = %d tickets", len(all))
	}
}
