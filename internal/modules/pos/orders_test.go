package pos_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/shared/ids"
)

// giveRole makes a role and gives it to a user.
func (sh *shop) giveRole(name string, user uuid.UUID) uuid.UUID {
	role := ids.New()
	sh.f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO core.roles (id, tenant_id, code, name) VALUES ($1, $2, $3, $3)`, role, sh.f.TenantID, name); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO core.user_roles (id, tenant_id, user_id, role_id) VALUES ($1, $2, $3, $4)`, ids.New(), sh.f.TenantID, user, role)
		return err
	})
	return role
}

func ruleFor(s *pos.OrderSettings, orderType string) *pos.OrderRule {
	i := slices.IndexFunc(s.Rules, func(r pos.OrderRule) bool { return r.OrderType == orderType })
	return &s.Rules[i]
}

// An order type can wait to be accepted, and its rule names the roles that decide. A refused dish leaves the ticket
// with its reason, is told to the till until read, and can be marked sold out in the same step.
func TestOrderAcceptAndReject(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	burger := f.Item(inventory.ItemInput{Code: "BURGER", Name: "Burger", SalePrice: d("600")})
	fries := f.Item(inventory.ItemInput{Code: "FRIES", Name: "Fries", SalePrice: d("200")})
	must(sh.s.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Kitchen"}))
	shift := sh.open(t, "0")
	chef, chefCtx := sh.cashier(t, pos.PermKitchenPrepare, pos.PermKitchenAccept, pos.PermKitchenReject, pos.PermKitchenSoldOut)
	_, helperCtx := sh.cashier(t, pos.PermKitchenPrepare, pos.PermKitchenAccept, pos.PermKitchenReject)
	_, waiterCtx := sh.cashier(t, pos.PermKitchenSend)
	chefRole := sh.giveRole("head-chef", chef)

	send := func(orderType string) pos.Ticket {
		t.Helper()
		return must(sh.s.SendTicket(waiterCtx, pos.TicketInput{ShiftID: shift.ID, Label: orderType, OrderType: orderType, Lines: []pos.KitchenLineInput{
			{ItemID: burger.ID, Name: "Burger", Qty: d("2")}, {ItemID: fries.ID, Name: "Fries", Qty: d("1")}}}))
	}
	if k := send(pos.OrderDelivery); k.State != pos.TicketAccepted || k.DueAt == nil {
		t.Fatalf("without a rule an order is cooked at once: %+v", k)
	}

	set := must(sh.s.GetOrderSettings(f.Ctx))
	*ruleFor(&set, pos.OrderDelivery) = pos.OrderRule{OrderType: pos.OrderDelivery, Accept: pos.AcceptManual, PrepMinutes: 30, AlertMinutes: 3,
		AcceptRoles: []uuid.UUID{chefRole}, RejectRoles: []uuid.UUID{chefRole}}
	in := pos.OrderSettingsInput{Rules: set.Rules, RejectReasons: []string{" Sold out ", "Sold out"}, VoidReasons: set.VoidReasons}
	set = must(sh.s.SaveOrderSettings(f.Ctx, in))
	if len(set.RejectReasons) != 1 || set.RejectReasons[0] != "Sold out" {
		t.Errorf("reasons = %q", set.RejectReasons)
	}
	_, err := sh.s.SaveOrderSettings(f.Ctx, pos.OrderSettingsInput{Rules: set.Rules[:2], RejectReasons: set.RejectReasons, VoidReasons: set.VoidReasons})
	wantCode(t, err, "bad_order_type")

	if k := send(pos.OrderTakeaway); k.State != pos.TicketAccepted {
		t.Errorf("takeaway state = %s, want accepted", k.State)
	}
	k := send(pos.OrderDelivery)
	if k.State != pos.TicketPending || k.DueAt != nil {
		t.Fatalf("delivery = %+v, want it to wait", k)
	}
	_, err = sh.s.MoveLines(chefCtx, pos.LineStatusInput{LineIDs: []uuid.UUID{k.Lines[0].ID}, Status: "preparing"})
	wantCode(t, err, "not_accepted")
	_, err = sh.s.DecideTicket(helperCtx, k.ID, pos.DecideInput{Action: "accept"})
	wantCode(t, err, "accept_not_allowed")
	_, err = sh.s.DecideTicket(helperCtx, k.ID, pos.DecideInput{Action: "reject", Reason: "busy"})
	wantCode(t, err, "reject_not_allowed")
	_, err = sh.s.DecideTicket(chefCtx, k.ID, pos.DecideInput{Action: "reject"})
	wantCode(t, err, "reason_required")

	// One dish refused, the rest accepted.
	k = must(sh.s.DecideTicket(chefCtx, k.ID, pos.DecideInput{Action: "reject", LineIDs: []uuid.UUID{k.Lines[1].ID}, Reason: "Sold out", SoldOut: true}))
	if k.State != pos.TicketPending || k.Lines[1].Status != "voided" || k.Lines[1].RejectReason != "Sold out" || !k.Lines[1].RejectUnread {
		t.Fatalf("after refusing the fries: %+v", k)
	}
	k = must(sh.s.DecideTicket(chefCtx, k.ID, pos.DecideInput{Action: "accept", PrepMinutes: 15}))
	if k.State != pos.TicketAccepted || k.DueAt == nil {
		t.Fatalf("accepted = %+v", k)
	}
	_, err = sh.s.DecideTicket(chefCtx, k.ID, pos.DecideInput{Action: "accept"})
	wantCode(t, err, "not_waiting")
	_, err = sh.s.SendTicket(waiterCtx, pos.TicketInput{ShiftID: shift.ID, Lines: []pos.KitchenLineInput{{ItemID: fries.ID, Name: "Fries", Qty: d("1")}}})
	wantCode(t, err, "sold_out")

	b := must(sh.s.OrderBoard(waiterCtx))
	if len(b.Tickets) != 3 || !slices.Equal(b.SoldOut, []uuid.UUID{fries.ID}) || b.Tickets[2].CanAccept {
		t.Fatalf("board = %+v", b)
	}
	must(sh.s.SetSoldOut(chefCtx, pos.SoldOutInput{ItemID: fries.ID}))
	if b = must(sh.s.OrderBoard(waiterCtx)); len(b.SoldOut) != 0 {
		t.Errorf("still sold out: %v", b.SoldOut)
	}

	// A whole order refused stays on the board until the till has read it.
	k = must(sh.s.DecideTicket(chefCtx, send(pos.OrderDelivery).ID, pos.DecideInput{Action: "reject", Reason: "Closing"}))
	if k.State != pos.TicketRejected {
		t.Fatalf("refused order = %+v", k)
	}
	unread := func() (n int) {
		for _, x := range must(sh.s.OrderBoard(waiterCtx)).Tickets {
			if x.ID == k.ID {
				n++
			}
		}
		return n
	}
	if unread() != 1 {
		t.Error("the till is not told of the refused order")
	}
	must(sh.s.SeenRejects(waiterCtx, pos.LinesInput{LineIDs: []uuid.UUID{k.Lines[0].ID, k.Lines[1].ID}}))
	if unread() != 0 {
		t.Error("a refused order that was read is still shown")
	}
	_, err = sh.s.DecideTicket(chefCtx, k.ID, pos.DecideInput{Action: "reject", Reason: "again"})
	wantCode(t, err, "too_late")
}

// The Kitchen Display can step back; a waiter may only hand out what is ready; a rule can let the till take back a
// dish nobody has started.
func TestKitchenRecallServeAndFreeChange(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	burger := f.Item(inventory.ItemInput{Code: "BURGER", Name: "Burger", SalePrice: d("600")})
	must(sh.s.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Kitchen"}))
	shift := sh.open(t, "0")
	_, waiterCtx := sh.cashier(t, pos.PermKitchenSend)
	send := func() uuid.UUID {
		t.Helper()
		return must(sh.s.SendTicket(waiterCtx, pos.TicketInput{ShiftID: shift.ID, OrderType: pos.OrderDineIn, Lines: []pos.KitchenLineInput{{ItemID: burger.ID, Name: "Burger", Qty: d("2")}}})).Lines[0].ID
	}
	line := send()
	move := func(ctx context.Context, status string) error {
		_, err := sh.s.MoveLines(ctx, pos.LineStatusInput{LineIDs: []uuid.UUID{line}, Status: status})
		return err
	}
	wantCode(t, move(waiterCtx, "preparing"), "prepare_not_allowed")
	wantCode(t, move(waiterCtx, "served"), "not_ready")
	if err := move(f.Ctx, "ready"); err != nil {
		t.Fatal(err)
	}
	if err := move(waiterCtx, "served"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ready", "preparing", "new"} {
		l := must(sh.s.RecallLines(f.Ctx, pos.LinesInput{LineIDs: []uuid.UUID{line}}))[0]
		if l.Status != want || l.ServedAt != nil || (want == "new") != (l.StartedAt == nil) || (want == "ready") != (l.ReadyAt != nil) {
			t.Fatalf("recalled = %+v, want %s", l, want)
		}
	}
	_, err := sh.s.RecallLines(f.Ctx, pos.LinesInput{LineIDs: []uuid.UUID{line}})
	wantCode(t, err, "cannot_recall")

	void := func(ctx context.Context, id uuid.UUID) error {
		_, err := sh.s.VoidKitchenLine(ctx, id, pos.KitchenVoidInput{Qty: d("1"), Reason: "changed"})
		return err
	}
	wantCode(t, void(waiterCtx, line), "override_required")
	set := must(sh.s.GetOrderSettings(f.Ctx))
	ruleFor(&set, pos.OrderDineIn).FreeChange = true
	must(sh.s.SaveOrderSettings(f.Ctx, pos.OrderSettingsInput{Rules: set.Rules, RejectReasons: set.RejectReasons, VoidReasons: set.VoidReasons}))
	if err := void(waiterCtx, line); err != nil {
		t.Fatalf("free change before cooking: %v", err)
	}
	if err := move(f.Ctx, "preparing"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, void(waiterCtx, line), "override_required")
}

// A table's order moves to a free table, or joins the order of a busy one; the kitchen's tickets follow.
func TestMoveAndJoinTables(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	burger := f.Item(inventory.ItemInput{Code: "BURGER", Name: "Burger", SalePrice: d("600")})
	must(sh.s.SaveStation(f.Ctx, uuid.Nil, pos.StationInput{Name: "Kitchen"}))
	shift := sh.open(t, "0")
	var tables []uuid.UUID
	for _, c := range []string{"T1", "T2", "T3"} {
		tables = append(tables, must(sh.s.SaveTable(f.Ctx, uuid.Nil, pos.TableInput{Code: c})).ID)
	}
	seat := func(table uuid.UUID, covers string) (pos.HeldCart, uuid.UUID) {
		t.Helper()
		k := must(sh.s.SendTicket(f.Ctx, pos.TicketInput{ShiftID: shift.ID, TableID: table, OrderType: pos.OrderDineIn, Lines: []pos.KitchenLineInput{{ItemID: burger.ID, Name: "Burger", Qty: d("1")}}}))
		cart := `{"lines":[{"key":1,"item_id":"x","qty":"1","price":"600.10","kot":[{"id":"` + k.Lines[0].ID.String() + `","qty":"1"}]},{"service":true,"price":"60"}],"customer":null,"covers":` + covers + `,"kots":1}`
		return must(sh.s.Hold(f.Ctx, pos.HoldInput{TerminalID: shift.TerminalID, TableID: table, Label: "x", Cart: json.RawMessage(cart)})), k.ID
	}
	a, ka := seat(tables[0], "2")
	b, _ := seat(tables[1], "3")
	_, err := sh.s.MoveTable(f.Ctx, a.ID, pos.MoveTableInput{TableID: tables[0]})
	wantCode(t, err, "same_table")

	a = must(sh.s.MoveTable(f.Ctx, a.ID, pos.MoveTableInput{TableID: tables[2], Label: "Table T3"}))
	if *a.TableID != tables[2] || a.Label != "Table T3" || must(sh.s.GetTicket(f.Ctx, ka)).TableCode != "T3" {
		t.Fatalf("moved = %+v", a)
	}
	got := must(sh.s.MoveTable(f.Ctx, a.ID, pos.MoveTableInput{TableID: tables[1]}))
	var cart struct {
		Lines []struct {
			Price   string `json:"price"`
			Service bool   `json:"service"`
		} `json:"lines"`
		Covers int `json:"covers"`
		Kots   int `json:"kots"`
	}
	if err := json.Unmarshal(got.Cart, &cart); err != nil {
		t.Fatal(err)
	}
	if got.ID != b.ID || len(cart.Lines) != 2 || cart.Lines[1].Price != "600.10" || cart.Lines[0].Service || cart.Covers != 5 || cart.Kots != 2 {
		t.Fatalf("joined = %s", got.Cart)
	}
	if must(sh.s.GetTicket(f.Ctx, ka)).TableCode != "T2" {
		t.Error("the kitchen ticket did not follow")
	}
	var open []string
	for _, x := range must(sh.s.ListTables(f.Ctx, false)) {
		if x.HeldCartID != nil {
			open = append(open, x.Code)
		}
	}
	if strings.Join(open, ",") != "T2" {
		t.Errorf("open tables = %v, want T2", open)
	}
	_, err = sh.s.MoveTable(f.Ctx, a.ID, pos.MoveTableInput{TableID: tables[0]})
	wantCode(t, err, "cart_not_held")
}
