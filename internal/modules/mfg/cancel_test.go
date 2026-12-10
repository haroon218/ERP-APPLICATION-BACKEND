package mfg_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func count(f *testkit.Fixture, q string, args ...any) int {
	var n int
	f.Tx(func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&n) })
	return n
}

func (g giftSet) componentsAt(t *testing.T, f *testkit.Fixture, qty string, values [5]string) {
	t.Helper()
	for i, c := range []inventory.Item{g.necklace, g.earrings, g.ring, g.box, g.ribbon} {
		eq(t, c.Name+" stock", f.StockQty(c.ID), qty)
		eq(t, c.Name+" value", f.StockValue(c.ID), values[i])
	}
}

var fullComponents = [5]string{"12000", "4000", "6000", "500", "100"}

// Cancelling an assembly puts the components back at their stored cost and reverses the journal.
func TestCancelAssembly(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	res := g.assemble(t, f, "10")
	f.AssertInvariants()

	doc := ok(svc(f).CancelTransformation(f.Ctx, mfg.CancelInput{ID: res.ID, Date: testkit.Day(6), Reason: "wrong product"}))
	f.AssertInvariants()
	if doc.Status != "cancelled" || doc.CancelReason != "wrong product" || doc.CancelledAt == nil || doc.ReversalJournalID == uuid.Nil {
		t.Fatalf("cancelled document: %+v", doc.TransformationSummary)
	}
	eq(t, "gift set stock", f.StockQty(g.set.ID), "0")
	eq(t, "gift set value", f.StockValue(g.set.ID), "0")
	g.componentsAt(t, f, "10", fullComponents)
	eq(t, "wages payable", f.AccountBalance("2200"), "0")
	eq(t, "inventory account", f.AccountBalance("1400"), "22600")

	if n := count(f, `SELECT count(*) FROM acct.journals WHERE id = $1 AND kind = 'reversal' AND reverses_journal_id = $2`, doc.ReversalJournalID, doc.JournalID); n != 1 {
		t.Errorf("reversal journal not linked to the original (%d)", n)
	}
	if n := count(f, `SELECT count(*) FROM audit.audit_log WHERE entity = 'mfg.transformation' AND entity_id = $1 AND action = 'cancel'`, res.ID); n != 1 {
		t.Errorf("cancel audit rows: %d", n)
	}
	if n := count(f, `SELECT count(*) FROM core.outbox WHERE event_type = 'mfg.transformation.cancelled' AND aggregate_id = $1`, res.ID); n != 1 {
		t.Errorf("cancel events: %d", n)
	}
	// The stock moves of the cancellation point at the same document.
	if n := count(f, `SELECT count(*) FROM inventory.stock_moves WHERE source_id = $1`, res.ID); n != 12 {
		t.Errorf("stock moves of the document: %d, want 6 posted + 6 reversed", n)
	}

	if _, err := svc(f).CancelTransformation(f.Ctx, mfg.CancelInput{ID: res.ID}); apperr.Code(err) != "wrong_state" {
		t.Fatalf("cancelling twice: got %v", err)
	}
	if _, err := svc(f).CancelTransformation(f.Ctx, mfg.CancelInput{ID: uuid.New()}); apperr.Code(err) != "not_found" {
		t.Fatalf("cancelling an unknown document: got %v", err)
	}
	got := ok(svc(f).GetTransformation(f.Ctx, res.ID))
	if got.Status != "cancelled" || len(got.Inputs) != 5 || len(got.Outputs) != 1 || len(got.Charges) != 1 {
		t.Fatalf("document after cancel: %+v", got)
	}
	if got.Inputs[0].ItemName != "Necklace" || got.Outputs[0].ItemName != "Bridal Gift Set" || got.MainItemName != "Bridal Gift Set" {
		t.Errorf("names: %q %q %q", got.Inputs[0].ItemName, got.Outputs[0].ItemName, got.MainItemName)
	}
	eq(t, "stored output cost", got.Outputs[0].Cost, "23000")

	// The components can be assembled again.
	g.assemble(t, f, "10")
	f.AssertInvariants()
	eq(t, "gift set value after re-assembly", f.StockValue(g.set.ID), "23000")
}

// An assembly whose sets were already taken apart cannot be cancelled until the unpack is.
func TestCancelRefusedWhenOutputsUsed(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	asm := g.assemble(t, f, "10")
	unp := ok(svc(f).Unpack(f.Ctx, mfg.UnpackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(8), ItemID: g.set.ID, Qty: d("1")}))
	f.AssertInvariants()

	_, err := svc(f).CancelTransformation(f.Ctx, mfg.CancelInput{ID: asm.ID})
	if apperr.Code(err) != "insufficient_stock" {
		t.Fatalf("cancelling an assembly whose output was used: got %v", err)
	}
	f.AssertInvariants()
	eq(t, "sets untouched", f.StockQty(g.set.ID), "9")
	if doc := ok(svc(f).GetTransformation(f.Ctx, asm.ID)); doc.Status != "posted" {
		t.Fatalf("status after refused cancel: %s", doc.Status)
	}

	ok(svc(f).CancelTransformation(f.Ctx, mfg.CancelInput{ID: unp.ID, Date: testkit.Day(9)}))
	f.AssertInvariants()
	eq(t, "sets back", f.StockQty(g.set.ID), "10")
	eq(t, "sets value back", f.StockValue(g.set.ID), "23000")
	eq(t, "loss on unpack reversed", f.AccountBalance("5230"), "0")
	g.componentsAt(t, f, "0", [5]string{"0", "0", "0", "0", "0"})

	ok(svc(f).CancelTransformation(f.Ctx, mfg.CancelInput{ID: asm.ID, Date: testkit.Day(9)}))
	f.AssertInvariants()
	eq(t, "sets", f.StockQty(g.set.ID), "0")
	g.componentsAt(t, f, "10", fullComponents)
	eq(t, "wages payable", f.AccountBalance("2200"), "0")
}

// Cancelling a break bulk returns the bulk lot, drops the pieces and ends the lot trail.
func TestCancelBreakBulk(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := newBulk(f)
	piece := f.Item(inventory.ItemInput{Name: "Jewelry Piece", Lots: true})
	res := ok(svc(f).BreakBulk(f.Ctx, mfg.BreakBulkInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3),
		Input:   mfg.InputLine{ItemID: s.jewelry.ID, LotID: s.j1, Qty: d("10")},
		Outputs: []mfg.OutputLine{{ItemID: piece.ID, LotNo: "P1", Qty: d("480")}, wasteLine}}))
	f.AssertInvariants()
	pieceLot := res.Outputs[0].LotID

	ok(svc(f).CancelTransformation(f.Ctx, mfg.CancelInput{ID: res.ID, Date: testkit.Day(4)}))
	f.AssertInvariants()
	eq(t, "bulk lot J1 back (kg)", f.StockQty(s.jewelry.ID), "10")
	eq(t, "bulk lot J1 value", f.StockValue(s.jewelry.ID), "10000")
	eq(t, "pieces", f.StockQty(piece.ID), "0")
	eq(t, "pieces value", f.StockValue(piece.ID), "0")
	if back := ok(svc(f).TraceBackward(f.Ctx, f.CompanyID, piece.ID, pieceLot)); len(back) != 0 {
		t.Errorf("trace through a cancelled document: %+v", back)
	}
	if fwd := ok(svc(f).TraceForward(f.Ctx, f.CompanyID, s.jewelry.ID, s.j1)); len(fwd) != 0 {
		t.Errorf("forward trace through a cancelled document: %+v", fwd)
	}
	// The lot can be broken again.
	ok(svc(f).BreakBulk(f.Ctx, mfg.BreakBulkInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5),
		Input:   mfg.InputLine{ItemID: s.jewelry.ID, LotID: s.j1, Qty: d("10")},
		Outputs: []mfg.OutputLine{{ItemID: piece.ID, LotNo: "P2", Qty: d("480")}, wasteLine}}))
	f.AssertInvariants()
	eq(t, "pieces after the second break", f.StockValue(piece.ID), "10000")
}

// Waste booked to a loss account, labor, and a fee owed to a vendor are all reversed.
func TestCancelReversesLossLaborAndVendorCharge(t *testing.T) {
	f := testkit.StandardCompany(t)
	cleaner := f.Vendor("Cleaning Contractor")
	rice := stocked(f, "Rice Sack", "kg", "100", "10000")
	clean := f.Item(inventory.ItemInput{Name: "Cleaned Rice", Uom: "kg"})
	res := ok(svc(f).BreakBulk(f.Ctx, mfg.BreakBulkInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), AllocMethod: mfg.AllocWeight,
		Input: mfg.InputLine{ItemID: rice.ID, Qty: d("100")},
		Outputs: []mfg.OutputLine{{ItemID: clean.ID, Qty: d("95")},
			{IsWaste: true, WasteAbsorbsCost: true, Qty: d("5"), Uom: "kg", ReasonCode: "WASTE"}},
		Charges: []mfg.ChargeLine{{Type: "labor", Amount: d("500")},
			{Type: "other", Description: "Cleaning fee", Amount: d("300"), CreditRole: "ap", PartyID: cleaner}}}))
	f.AssertInvariants()
	eq(t, "cleaned rice", f.StockValue(clean.ID), "10260")
	eq(t, "loss – waste", f.AccountBalance("5220"), "540")
	eq(t, "owed to the contractor", f.PartyBalance(cleaner, "ap"), "-300")

	ok(svc(f).CancelTransformation(f.Ctx, mfg.CancelInput{ID: res.ID, Date: testkit.Day(3)}))
	f.AssertInvariants()
	eq(t, "rice back", f.StockValue(rice.ID), "10000")
	eq(t, "rice qty back", f.StockQty(rice.ID), "100")
	eq(t, "cleaned rice", f.StockValue(clean.ID), "0")
	eq(t, "loss – waste", f.AccountBalance("5220"), "0")
	eq(t, "wages payable", f.AccountBalance("2200"), "0")
	eq(t, "accounts payable", f.AccountBalance("2100"), "0")
	eq(t, "contractor ledger", f.PartyBalance(cleaner, "ap"), "0")
	if n := count(f, `SELECT count(*) FROM acct.open_items WHERE party_id = $1 AND open_amount <> 0`, cleaner); n != 0 {
		t.Errorf("open bills left for the contractor: %d", n)
	}
}

// When the product's pool no longer holds the full assembly cost (it was mixed with cheaper stock and
// some was used at the average), the pool gives what it has and the rest goes to Production Variance.
func TestCancelWhenPoolWasMixed(t *testing.T) {
	f := testkit.StandardCompany(t)
	g := newGiftSet(t, f)
	asm := g.assemble(t, f, "10")                              // 10 sets at 2,300 = 23,000
	f.Stock(g.set.ID, uuid.Nil, d("10"), dec.Zero, d("20000")) // 10 more at 2,000: pool 20 sets, 43,000
	display := f.Item(inventory.ItemInput{Name: "Display Pack"})
	ok(svc(f).Repack(f.Ctx, mfg.RepackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(6),
		Inputs: []mfg.InputLine{{ItemID: g.set.ID, Qty: d("10")}}, Outputs: []mfg.OutputLine{{ItemID: display.ID, Qty: d("10")}}}))
	f.AssertInvariants()
	eq(t, "sets left value", f.StockValue(g.set.ID), "21500") // 10 used at the 2,150 average

	ok(svc(f).CancelTransformation(f.Ctx, mfg.CancelInput{ID: asm.ID, Date: testkit.Day(7)}))
	f.AssertInvariants()
	eq(t, "sets", f.StockQty(g.set.ID), "0")
	eq(t, "sets value", f.StockValue(g.set.ID), "0")
	g.componentsAt(t, f, "10", fullComponents)
	eq(t, "production variance", f.AccountBalance("5120"), "-1500")
	eq(t, "wages payable", f.AccountBalance("2200"), "0")
}

// Production output and subcontract receipts are corrected from their order, not cancelled alone.
func TestCancelWorkOrderOutputRefused(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	flour := stocked(f, "Flour", "kg", "10", "500")
	bread := f.Item(inventory.ItemInput{Name: "Bread", ItemType: "kit"})
	ok(s.CreateBom(f.Ctx, mfg.BomInput{CompanyID: f.CompanyID, ItemID: bread.ID, Lines: []mfg.BomLineInput{{ItemID: flour.ID, Qty: d("2")}}}))
	wo := ok(s.CreateWorkOrder(f.Ctx, mfg.WorkOrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, ItemID: bread.ID, Qty: d("2")}))
	ok(s.ReleaseWorkOrder(f.Ctx, wo.ID))
	res := ok(s.CompleteWorkOrder(f.Ctx, mfg.CompleteInput{WorkOrderID: wo.ID, Qty: d("2")}))
	f.AssertInvariants()
	if _, err := s.CancelTransformation(f.Ctx, mfg.CancelInput{ID: res.ID}); apperr.Code(err) != "cancel_not_supported" {
		t.Fatalf("cancelling production output: got %v", err)
	}
	eq(t, "bread untouched", f.StockQty(bread.ID), "2")
	f.AssertInvariants()
}
