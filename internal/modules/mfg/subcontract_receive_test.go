package mfg_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/testkit"
)

// The final receipt of a subcontract order settles all material still at the vendor: what comes
// back unused returns to available stock; the rest is absorbed into the goods (default), written
// off to Loss – Theft and Shrinkage, or charged back to the vendor by a debit note. Fabric costs
// 100 a metre and buttons 5 each throughout.
func TestSubcontractFinalReceiptReturnsAndShortage(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	tailor := f.Vendor("Tailor")
	fabric := stocked(f, "Fabric", "m", "30", "3000")
	buttons := stocked(f, "Buttons", "pcs", "100", "500")
	shirt := f.Item(inventory.ItemInput{Name: "Shirt"})
	send := func(day int, qty, fee string, mats ...mfg.InputLine) mfg.SubcontractOrder {
		t.Helper()
		o := ok(s.SendSubcontract(f.Ctx, mfg.SubcontractInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(day),
			VendorID: tailor, ItemID: shirt.ID, Qty: d(qty), FeePerUnit: d(fee), Materials: mats}))
		f.AssertInvariants()
		return o
	}
	receive := func(in mfg.SubcontractReceiveInput) mfg.SubcontractReceipt {
		t.Helper()
		r := ok(s.ReceiveSubcontract(f.Ctx, in))
		f.AssertInvariants()
		return r
	}
	line := func(order uuid.UUID, item uuid.UUID, col string) string {
		return woScalar(f, `SELECT `+col+` FROM mfg.subcontract_order_lines WHERE subcontract_order_id = $1 AND item_id = $2`, order, item).String()
	}

	// A: 5 shirts from 10 m of fabric and 40 buttons, 50 a shirt. Two shirts first (4 m, 16
	// buttons), then the last three; the tailor gives back 1 m and 4 buttons, the rest is absorbed.
	a := send(2, "5", "50", mfg.InputLine{ItemID: fabric.ID, Qty: d("10")}, mfg.InputLine{ItemID: buttons.ID, Qty: d("40")})
	r := receive(mfg.SubcontractReceiveInput{OrderID: a.ID, Date: testkit.Day(3), Qty: d("2")})
	eq(t, "A first receipt", r.OutputCost, "580") // 400 + 80 + fee 100
	if r.Status != "partially_received" || r.ShortageAction != "" {
		t.Fatalf("A partial receipt: %+v", r)
	}
	// Returns and shortages wait for the final receipt.
	if _, err := s.ReceiveSubcontract(f.Ctx, mfg.SubcontractReceiveInput{OrderID: a.ID, Qty: d("1"),
		Returned: []mfg.SubcontractReturn{{ItemID: fabric.ID, Qty: d("1")}}}); apperr.Code(err) != "not_final" {
		t.Fatalf("return on a partial receipt: got %v", err)
	}
	if _, err := s.ReceiveSubcontract(f.Ctx, mfg.SubcontractReceiveInput{OrderID: a.ID, Qty: d("3"), Shortage: "lose"}); apperr.Code(err) != "bad_shortage" {
		t.Fatalf("unknown shortage action: got %v", err)
	}
	if _, err := s.ReceiveSubcontract(f.Ctx, mfg.SubcontractReceiveInput{OrderID: a.ID, Qty: d("3"),
		Returned: []mfg.SubcontractReturn{{ItemID: shirt.ID, Qty: d("1")}}}); apperr.Code(err) != "not_sent" {
		t.Fatalf("returning an item that was not sent: got %v", err)
	}
	if _, err := s.ReceiveSubcontract(f.Ctx, mfg.SubcontractReceiveInput{OrderID: a.ID, Qty: d("3"),
		Returned: []mfg.SubcontractReturn{{ItemID: fabric.ID, Qty: d("6.5")}}}); apperr.Code(err) != "return_exceeds_left" {
		t.Fatalf("returning more than is at the vendor: got %v", err)
	}
	r = receive(mfg.SubcontractReceiveInput{OrderID: a.ID, Date: testkit.Day(4), Qty: d("3"),
		Returned: []mfg.SubcontractReturn{{ItemID: fabric.ID, Qty: d("1")}, {ItemID: buttons.ID, Qty: d("4")}}})
	eq(t, "A final receipt", r.OutputCost, "750") // 5 m 500 + 20 buttons 100 + fee 150
	eq(t, "A returned", r.ReturnedQty, "5")
	eq(t, "A shortage", r.ShortageQty, "0")
	if r.Status != "received" || r.ShortageAction != mfg.ShortageAbsorb || r.DebitNoteNo != "" {
		t.Fatalf("A final receipt: %+v", r)
	}
	eq(t, "fabric back on the shelf", f.StockQtyState(fabric.ID, inventory.StateAvailable), "21")
	eq(t, "no fabric at the tailor", f.StockQtyState(fabric.ID, inventory.StateInTransit), "0")
	eq(t, "fabric value", f.StockValue(fabric.ID), "2100")
	eq(t, "buttons", f.StockQtyState(buttons.ID, inventory.StateAvailable), "64")
	eq(t, "buttons value", f.StockValue(buttons.ID), "320")
	eq(t, "A fabric line returned", d(line(a.ID, fabric.ID, "qty_returned")), "1")
	eq(t, "A fabric line used", d(line(a.ID, fabric.ID, "qty_consumed")), "9")

	// B: 5 shirts from 10 m. Two shirts (4 m), then a final receipt of two more with 1 m back:
	// the four shirts need 8 m, so 1 m is short and written off.
	b := send(5, "5", "50", mfg.InputLine{ItemID: fabric.ID, Qty: d("10")})
	receive(mfg.SubcontractReceiveInput{OrderID: b.ID, Date: testkit.Day(6), Qty: d("2")})
	r = receive(mfg.SubcontractReceiveInput{OrderID: b.ID, Date: testkit.Day(7), Qty: d("2"), Final: true, Shortage: mfg.ShortageWriteOff,
		Returned: []mfg.SubcontractReturn{{ItemID: fabric.ID, Qty: d("1")}}})
	eq(t, "B final receipt", r.OutputCost, "500") // 4 m 400 + fee 100: the shortage is not in the shirts
	eq(t, "B shortage qty", r.ShortageQty, "1")
	eq(t, "B shortage value", r.ShortageValue, "100")
	if r.ShortageAction != mfg.ShortageWriteOff || r.DebitNoteNo != "" || r.ShortageJournalID == uuid.Nil {
		t.Fatalf("B final receipt: %+v", r)
	}
	eq(t, "shrinkage", f.AccountBalance("5250"), "100")
	eq(t, "fabric after B", f.StockQtyState(fabric.ID, inventory.StateAvailable), "12")
	eq(t, "no fabric at the tailor after B", f.StockQtyState(fabric.ID, inventory.StateInTransit), "0")
	eq(t, "fabric value after B", f.StockValue(fabric.ID), "1200")
	eq(t, "B line short", d(line(b.ID, fabric.ID, "qty_short")), "1")
	eq(t, "B line returned", d(line(b.ID, fabric.ID, "qty_returned")), "1")
	eq(t, "B line used", d(line(b.ID, fabric.ID, "qty_consumed")), "8")
	eq(t, "B shortage move", woScalar(f, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_moves WHERE source_type = 'mfg.subcontract' AND source_id = $1 AND move_type = 'adjust_out'`, b.ID), "-1")

	// C: 4 shirts from 8 m and 32 buttons at 25 a shirt; only three come back and nothing else:
	// the 2 m and 8 buttons the fourth shirt would have used are charged to the tailor.
	c := send(8, "4", "25", mfg.InputLine{ItemID: fabric.ID, Qty: d("8")}, mfg.InputLine{ItemID: buttons.ID, Qty: d("32")})
	r = receive(mfg.SubcontractReceiveInput{OrderID: c.ID, Date: testkit.Day(9), Qty: d("3"), Final: true, Shortage: mfg.ShortageChargeBack})
	eq(t, "C final receipt", r.OutputCost, "795") // 6 m 600 + 24 buttons 120 + fee 75
	eq(t, "C shortage qty", r.ShortageQty, "10")
	eq(t, "C shortage value", r.ShortageValue, "240") // 2 m 200 + 8 buttons 40
	if r.ShortageAction != mfg.ShortageChargeBack || r.DebitNoteNo == "" {
		t.Fatalf("C final receipt: %+v", r)
	}
	eq(t, "shrinkage unchanged", f.AccountBalance("5250"), "100")
	// Fees 250 + 200 + 75 = 525 owed, less the 240 debit note.
	eq(t, "we owe the tailor", f.PartyBalance(tailor, "ap"), "-285")
	eq(t, "accounts payable", f.AccountBalance("2100"), "-285")
	eq(t, "debit note open credit", woScalar(f, `SELECT open_amount FROM acct.open_items WHERE party_id = $1 AND doc_no = $2`, tailor, r.DebitNoteNo), "-240")
	eq(t, "fabric after C", f.StockQty(fabric.ID), "4")
	eq(t, "fabric value after C", f.StockValue(fabric.ID), "400")
	eq(t, "buttons after C", f.StockQty(buttons.ID), "32")
	eq(t, "buttons value after C", f.StockValue(buttons.ID), "160")
	eq(t, "shirts", f.StockQty(shirt.ID), "12")
	eq(t, "shirts value", f.StockValue(shirt.ID), "3125") // 580 + 750 + 500 + 500 + 795

	orders := ok(s.ListSubcontractOrders(f.Ctx, mfg.SubcontractFilter{CompanyID: f.CompanyID}))
	byID := map[uuid.UUID]mfg.SubcontractOrder{}
	for _, o := range orders.Items {
		byID[o.ID] = o
	}
	if o := byID[c.ID]; o.Status != "received" || o.ShortageAction != mfg.ShortageChargeBack || o.DebitNoteNo != r.DebitNoteNo {
		t.Fatalf("order C in the list: %+v", o)
	}
	eq(t, "C listed shortage value", byID[c.ID].ShortageValue, "240")
	if o := byID[a.ID]; o.ShortageAction != mfg.ShortageAbsorb || !o.ShortageValue.IsZero() {
		t.Fatalf("order A in the list: %+v", o)
	}
	if _, err := s.ReceiveSubcontract(f.Ctx, mfg.SubcontractReceiveInput{OrderID: c.ID, Qty: d("1")}); apperr.Code(err) != "wrong_state" {
		t.Fatalf("receiving on a settled order: got %v", err)
	}
}
