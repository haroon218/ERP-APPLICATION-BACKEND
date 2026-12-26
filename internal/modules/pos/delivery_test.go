package pos_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
)

// Order types and delivery (R3, ADR-0040): a delivery paid cash on delivery is booked to Cash with
// Riders, goes preparing → out → delivered, and the rider's cash moves into a drawer when settled. A
// returned delivery voids the receipt: the stock and the money come back.
func TestDeliveryOrders(t *testing.T) {
	sh := newShop(t)
	f := sh.f
	zone := must(sh.s.SaveZone(f.Ctx, uuid.Nil, pos.ZoneInput{Name: "Clifton", Charge: d("150")}))
	eq(t, "zone charge", zone.Charge, "150")
	if zone.ItemCode == "" {
		t.Fatalf("zone = %+v, want a charge item", zone)
	}
	_, err := sh.s.SaveZone(f.Ctx, uuid.Nil, pos.ZoneInput{Name: "Clifton", Charge: d("100")})
	wantCode(t, err, "duplicate_name")
	asif := must(sh.s.SaveRider(f.Ctx, uuid.Nil, pos.RiderInput{Name: "Asif", Phone: "0300-1111111"}))
	shift := sh.open(t, "1000")

	// Cash on delivery only on a delivery; a delivery needs a phone and an address.
	_, err = sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, OrderType: pos.OrderTakeaway, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cod", "320")}})
	wantCode(t, err, "bad_payment_method")
	_, err = sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Delivery: &pos.DeliveryInput{Address: "House 1"}, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cod", "320")}})
	wantCode(t, err, "phone_required")

	// 2 shampoos (640) + Clifton's charge (150) = 790, paid at the door.
	order := func(qty, total string) pos.SaleResult {
		lines := append(sh.lines(qty), sales.SaleLine{ItemID: zone.ItemID, Qty: d("1")})
		return sh.sell(t, pos.SaleInput{ShiftID: shift.ID, Lines: lines, Tenders: []sales.Tender{tender("cod", total)},
			Delivery: &pos.DeliveryInput{CustomerName: "Sara", Phone: "0321-5555555", Address: "House 7, Street 3", ZoneID: zone.ID}})
	}
	r1 := order("2", "790")
	eq(t, "delivery total", r1.Total, "790")
	eq(t, "cash with riders", f.AccountBalance("1250"), "790")
	board := must(sh.s.ListDeliveries(f.Ctx, ""))
	if len(board) != 1 || board[0].Status != "preparing" || board[0].Phone != "0321-5555555" || board[0].ZoneName != "Clifton" {
		t.Fatalf("board = %+v, want one preparing order to Clifton", board)
	}
	eq(t, "charge", board[0].Charge, "150")
	eq(t, "cod", board[0].CODAmount, "790")
	d1 := board[0].ID

	look := must(sh.s.LookupPhone(f.Ctx, " 0321-5555555 "))
	if look.Address != "House 7, Street 3" || look.ZoneID != zone.ID || look.Orders != 1 || look.CustomerName != "Sara" {
		t.Fatalf("lookup = %+v, want Sara's address and zone", look)
	}

	_, err = sh.s.MoveDelivery(f.Ctx, d1, pos.DeliveryAction{Action: "delivered"})
	wantCode(t, err, "bad_status")
	_, err = sh.s.MoveDelivery(f.Ctx, d1, pos.DeliveryAction{Action: "dispatch"})
	wantCode(t, err, "rider_required")
	out := must(sh.s.MoveDelivery(f.Ctx, d1, pos.DeliveryAction{Action: "dispatch", RiderID: asif.ID}))
	if out.Status != "out" || out.RiderName != "Asif" || out.OutAt == nil {
		t.Fatalf("dispatched = %+v, want out with Asif", out)
	}
	_, err = sh.s.SettleRider(f.Ctx, asif.ID, pos.SettleInput{ShiftID: shift.ID})
	wantCode(t, err, "nothing_to_settle")
	must(sh.s.MoveDelivery(f.Ctx, d1, pos.DeliveryAction{Action: "delivered"}))
	riders := must(sh.s.ListRiders(f.Ctx))
	eq(t, "asif owes", riders[0].CashDue, "790")

	// A second order comes back: the receipt is voided, stock and Cash with Riders return.
	order("1", "470")
	eq(t, "cash with riders, two orders", f.AccountBalance("1250"), "1260")
	eq(t, "stock with two orders", f.StockQty(sh.shampoo.ID), "97")
	d2 := must(sh.s.ListDeliveries(f.Ctx, "preparing"))[0].ID
	_, err = sh.s.MoveDelivery(f.Ctx, d2, pos.DeliveryAction{Action: "returned"})
	wantCode(t, err, "reason_required")
	ret := must(sh.s.MoveDelivery(f.Ctx, d2, pos.DeliveryAction{Action: "returned", Reason: "Customer not home"}))
	if ret.Status != "returned" {
		t.Fatalf("returned = %+v", ret)
	}
	f.AssertInvariants()
	eq(t, "stock after return", f.StockQty(sh.shampoo.ID), "98")
	eq(t, "cash with riders after return", f.AccountBalance("1250"), "790")

	// The same for a customer with an account, whose paid receipt cannot be voided: it is returned whole.
	sara := f.Customer("Sara", d("0"), 0)
	sh.sell(t, pos.SaleInput{ShiftID: shift.ID, CustomerID: sara, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cod", "320")},
		Delivery: &pos.DeliveryInput{CustomerName: "Sara", Phone: "0321-5555555", Address: "House 7"}})
	eq(t, "cash with riders, Sara's order", f.AccountBalance("1250"), "1110")
	d3 := must(sh.s.ListDeliveries(f.Ctx, "preparing"))[0].ID
	must(sh.s.MoveDelivery(f.Ctx, d3, pos.DeliveryAction{Action: "returned", Reason: "Customer not home"}))
	f.AssertInvariants()
	eq(t, "stock after Sara's return", f.StockQty(sh.shampoo.ID), "98")
	eq(t, "cash with riders after Sara's return", f.AccountBalance("1250"), "790")
	eq(t, "Sara owes", f.PartyBalance(sara, "ar"), "0")

	// Asif hands in 790: the drawer expects 1,000 + 790; Cash with Riders is empty.
	st := must(sh.s.SettleRider(f.Ctx, asif.ID, pos.SettleInput{ShiftID: shift.ID}))
	eq(t, "settled", st.Amount, "790")
	eq(t, "drawer", st.DrawerCash, "1790")
	if st.Orders != 1 {
		t.Fatalf("settled orders = %d, want 1", st.Orders)
	}
	f.AssertInvariants()
	eq(t, "cash with riders settled", f.AccountBalance("1250"), "0")
	rep := must(sh.s.XReport(f.Ctx, shift.ID))
	eq(t, "x report expected cash", rep.ExpectedCash, "1790")
	if riders = must(sh.s.ListRiders(f.Ctx)); !riders[0].CashDue.IsZero() {
		t.Fatalf("asif after settling = %+v", riders[0])
	}

	// Dine-in and takeaway are stored on the receipt; a table must exist.
	tbl := must(sh.s.SaveTable(f.Ctx, uuid.Nil, pos.TableInput{Code: "T1"}))
	sh.sell(t, pos.SaleInput{ShiftID: shift.ID, TableID: tbl.ID, Covers: 3, Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cash", "320")}})
	_, err = sh.s.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, TableID: uuid.New(), Lines: sh.lines("1"), Tenders: []sales.Tender{tender("cash", "320")}})
	wantCode(t, err, "table_not_found")
	var dineIn, covers int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE order_type = 'dine_in'), coalesce(sum(covers), 0) FROM sales.invoices`).Scan(&dineIn, &covers)
	})
	if dineIn != 1 || covers != 3 {
		t.Fatalf("dine-in receipts = %d covers %d, want 1 and 3", dineIn, covers)
	}
}
