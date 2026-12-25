package purchase

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// CancelInput cancels a posted document. Posted documents are never deleted: cancelling posts
// reversal entries and keeps the document, marked cancelled, with the reason.
type CancelInput struct {
	ID     uuid.UUID `json:"id"`
	Reason string    `json:"reason"`
	// Date of the reversal entries. Zero uses the document's own date.
	Date time.Time `json:"-"`
}

// CancelBill cancels a posted vendor bill.
//
// A Quick Purchase bill takes its goods out of stock again at their current cost; it fails with
// insufficient_stock when they were already sold or used (return what is left instead):
//
//	Dr AP (bill amount not yet returned) / Cr Inventory (current cost) · difference to Purchase Price Variance
//
// A bill posted against goods receipts is reversed on its own; the receipts stay in stock and can
// be billed again (a bill with returns cannot be cancelled: has_returns):
//
//	Dr AP / Cr GRNI, and the price difference the bill booked is taken back (stock or variance)
//
// The tax the bill recorded (input tax, withholding) is reversed for what was not returned yet,
// with negative entries in the tax register. What was already paid on the bill becomes a credit
// with the vendor. Charges paid to other parties (freight companies, cash) are not undone.
func (s *Service) CancelBill(ctx context.Context, in CancelInput) (Bill, error) {
	var out Bill
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		if in.Reason == "" {
			return apperr.Validation("reason_required", "give a reason for cancelling")
		}
		b, err := loadBill(ctx, tx, companyID, in.ID, true)
		if err != nil {
			return err
		}
		if b.Status != "posted" {
			return apperr.Conflict("wrong_status", "bill %s is %s: only a posted bill can be cancelled", b.DocNo, b.Status)
		}
		date := b.Date
		if !in.Date.IsZero() {
			date = dateOnly(in.Date)
		}
		lines, err := loadBillLines(ctx, tx, b.ID)
		if err != nil {
			return err
		}
		var jl []acct.Line
		var moves []inventory.Move
		credit := dec.Zero // what the vendor is no longer owed

		// The tax the bill recorded, per line; reversed below for what is undone.
		entries, err := tax.JournalEntries(ctx, tx, b.JournalID)
		if err != nil {
			return err
		}
		byLine := map[uuid.UUID][]tax.Entry{}
		var chargeEntries []tax.Entry
		for _, e := range entries {
			switch {
			case e.SourceLineID != uuid.Nil:
				byLine[e.SourceLineID] = append(byLine[e.SourceLineID], e)
			case e.SourceType == SrcLandedCost:
				chargeEntries = append(chargeEntries, e)
			}
		}
		var reversed []tax.Entry
		// reverse takes back the tax of part units of a line (done already taken back, out of whole) and
		// returns the tax, the part not recoverable and the withholding taken back.
		reverse := func(l BillLine, done, part dec.Decimal) (dec.Decimal, dec.Decimal, dec.Decimal) {
			rev := tax.Reversal(byLine[l.ID], done, part, l.Qty, nil)
			reversed = append(reversed, rev...)
			t, _, nonrec, wht := tax.Sum(rev)
			return t.Neg(), nonrec.Neg(), wht.Neg()
		}

		if b.Kind == "quick" {
			var live []BillLine
			for _, l := range lines {
				left := l.Qty.Sub(l.ReturnedQty)
				if !left.IsPositive() {
					continue
				}
				live = append(live, l)
				moves = append(moves, inventory.Move{
					Date: date, ItemID: l.ItemID, LotID: l.LotID, WarehouseID: b.WarehouseID, Qty: left.Neg(), Qty2: dec.Qty(l.Qty2.Mul(left).Div(l.Qty)).Neg(),
					MoveType: "purchase_return", SourceType: SrcVendorBill, SourceID: b.ID, SourceLineID: l.ID, PartyID: b.VendorID,
				})
			}
			posted, err := inventory.Post(ctx, tx, companyID, moves)
			if err != nil {
				return err
			}
			for i, l := range live {
				item, err := inventory.GetItem(ctx, tx, l.ItemID)
				if err != nil {
					return err
				}
				amount := l.LineTotal.Sub(dec.Money(l.LineTotal.Mul(l.ReturnedQty).Div(l.Qty)))
				lineTax, nonrec, wht := reverse(l, l.ReturnedQty, l.Qty.Sub(l.ReturnedQty))
				cost := posted[i].Cost()
				jl = append(jl, acct.Cr(acct.RoleInventory, cost).WithItem(item.ID, item.CategoryID))
				if v := cost.Sub(amount).Sub(nonrec); !v.IsZero() {
					jl = append(jl, acct.Dr(RolePurchasePriceVariance, v).WithItem(item.ID, item.CategoryID).WithMemo("Cancelled bill: stock cost differs from bill price"))
				}
				credit = credit.Add(amount).Add(lineTax).Sub(wht)
				if _, err := tx.Exec(ctx, `UPDATE purchase.vendor_bill_lines SET returned_qty = qty WHERE id = $1`, l.ID); err != nil {
					return err
				}
			}
			// The vendor's own charges are no longer owed either (with their tax); their cost left with
			// the stock. Charges paid to others keep their tax.
			if b.Freight.IsPositive() {
				chargeTax, chargeNonrec := dec.Zero, dec.Zero
				own, err := ownCharges(ctx, tx, b)
				if err != nil {
					return err
				}
				for _, e := range chargeEntries {
					if !own[e.SourceID] {
						continue
					}
					rev := tax.Reversal([]tax.Entry{e}, dec.Zero, dec.I(1), dec.I(1), nil)
					rev[0].SourceType, rev[0].SourceID, rev[0].DocNo, rev[0].PartyID = e.SourceType, e.SourceID, e.DocNo, e.PartyID
					reversed = append(reversed, rev...)
					chargeTax = chargeTax.Add(e.Amount)
					if !e.Recoverable {
						chargeNonrec = chargeNonrec.Add(e.Amount)
					}
				}
				jl = append(jl, acct.Cr(RolePurchasePriceVariance, b.Freight.Add(chargeNonrec)).WithMemo("Cancelled bill: vendor charges"))
				credit = credit.Add(b.Freight).Add(chargeTax)
			}
		} else {
			for _, l := range lines {
				if l.ReturnedQty.IsPositive() {
					return apperr.Conflict("has_returns", "goods of bill %s were returned to the vendor: a bill with returns cannot be cancelled", b.DocNo)
				}
			}
			pools := newPoolTracker(companyID)
			var grnIDs []uuid.UUID
			seenGRN := map[uuid.UUID]bool{}
			for _, l := range lines {
				item, err := inventory.GetItem(ctx, tx, l.ItemID)
				if err != nil {
					return err
				}
				if !seenGRN[l.GRNID] {
					seenGRN[l.GRNID] = true
					grnIDs = append(grnIDs, l.GRNID)
				}
				grnValue := l.GRNValue
				var stockDiff dec.Decimal
				if err := tx.QueryRow(ctx, `
					SELECT coalesce(sum(value), 0) FROM inventory.stock_moves
					WHERE company_id = $1 AND source_type = $2 AND source_id = $3 AND source_line_id = $4 AND move_type = 'revalue'`,
					companyID, SrcVendorBill, b.ID, l.ID).Scan(&stockDiff); err != nil {
					return err
				}
				lineTax, nonrec, wht := reverse(l, dec.Zero, l.Qty)
				// The bill booked (price − receipt value + tax not recoverable) to stock and variance.
				ppv := l.LineTotal.Add(nonrec).Sub(grnValue).Sub(stockDiff)
				jl = append(jl, acct.Cr(acct.RoleGRNI, grnValue).WithParty(b.VendorID).WithItem(item.ID, item.CategoryID))
				if !stockDiff.IsZero() {
					// Take the difference out of stock again when the goods are still there, else to variance.
					ps, err := pools.pool(ctx, tx, item, l.LotID)
					if err != nil {
						return err
					}
					if ps.Qty.IsPositive() && !ps.Value.Sub(stockDiff).IsNegative() {
						ps.Value = ps.Value.Sub(stockDiff)
						val := stockDiff.Neg()
						moves = append(moves, inventory.Move{
							Date: date, ItemID: item.ID, LotID: l.LotID, WarehouseID: l.WarehouseID, Value: &val,
							MoveType: "revalue", SourceType: SrcVendorBill, SourceID: b.ID, SourceLineID: l.ID, PartyID: b.VendorID,
						})
						jl = append(jl, acct.Cr(acct.RoleInventory, stockDiff).WithItem(item.ID, item.CategoryID))
					} else {
						ppv = ppv.Add(stockDiff)
					}
				}
				if !ppv.IsZero() {
					jl = append(jl, acct.Cr(RolePurchasePriceVariance, ppv).WithItem(item.ID, item.CategoryID))
				}
				credit = credit.Add(l.LineTotal).Add(lineTax).Sub(wht)
				if _, err := tx.Exec(ctx, `UPDATE purchase.grn_lines SET qty_billed = qty_billed - $2 WHERE id = $1`, l.GRNLineID, l.Qty); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					UPDATE purchase.purchase_order_lines pl SET qty_billed = pl.qty_billed - $2
					FROM purchase.grn_lines gl WHERE gl.id = $1 AND pl.id = gl.po_line_id`, l.GRNLineID, l.Qty); err != nil {
					return err
				}
			}
			if _, err := inventory.Post(ctx, tx, companyID, moves); err != nil {
				return err
			}
			// Every receipt on the bill can be billed again.
			for _, g := range grnIDs {
				if err := refreshGRNStatus(ctx, tx, g); err != nil {
					return err
				}
			}
		}

		jl = append(jl, tax.PostingLines(reversed)...)
		jl = append(jl, acct.Dr(acct.RoleAP, credit).WithParty(b.VendorID))
		journalID, err := acct.Post(ctx, tx, acct.Journal{
			CompanyID: companyID, Date: date, Kind: "reversal", SourceType: SrcVendorBill, SourceID: b.ID, Reverses: b.JournalID,
			Memo: "Cancelled bill " + b.DocNo + ": " + in.Reason, Lines: jl,
		})
		if err != nil {
			return err
		}
		if err := tax.Record(ctx, tx, tax.Doc{
			CompanyID: companyID, Date: date, SourceType: SrcVendorBill, SourceID: b.ID, DocNo: b.DocNo, PartyID: b.VendorID, JournalID: journalID,
		}, reversed); err != nil {
			return err
		}
		if err := creditVendor(ctx, tx, companyID, b.VendorID, b.OpenItemID, credit, date, SrcVendorBill, b.ID, b.DocNo, "Bill cancelled: "+in.Reason, journalID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE purchase.vendor_bills SET status = 'cancelled', cancelled_at = now(), cancelled_by = $2, cancel_reason = $3,
				version = version + 1, updated_at = now(), updated_by = $2 WHERE id = $1`, b.ID, nullUUID(id.UserID), in.Reason); err != nil {
			return err
		}
		if err := inventory.DropSerials(ctx, tx, "vendor_bill", b.ID); err != nil {
			return err
		}
		if out, err = loadBill(ctx, tx, companyID, b.ID, false); err != nil {
			return err
		}
		if out.Lines, err = loadBillLines(ctx, tx, b.ID); err != nil {
			return err
		}
		return record(ctx, tx, SrcVendorBill, b.ID, audit.ActionCancel, EventBillCancelled, b,
			map[string]any{"status": out.Status, "reason": in.Reason, "reversal_journal_id": journalID, "vendor_credit": credit})
	})
	return out, err
}

// CancelGRN cancels a goods receipt that has not been billed. The goods still held (in QC or
// accepted) leave stock at their current cost (insufficient_stock when they were already used) and
// the order can be received again. Goods already rejected at QC stay on their return:
//
//	Dr GRNI (receipt value still held) / Cr Inventory (current cost) · difference to Purchase Price Variance
func (s *Service) CancelGRN(ctx context.Context, in CancelInput) (GRN, error) {
	var out GRN
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		if in.Reason == "" {
			return apperr.Validation("reason_required", "give a reason for cancelling")
		}
		g, err := loadGRN(ctx, tx, companyID, in.ID, true)
		if err != nil {
			return err
		}
		if g.Status != "posted" && g.Status != "qc_pending" {
			return apperr.Conflict("wrong_status", "receipt %s is %s: only a posted, unbilled receipt can be cancelled", g.DocNo, g.Status)
		}
		date := g.Date
		if !in.Date.IsZero() {
			date = dateOnly(in.Date)
		}
		lineIDs := make([]uuid.UUID, len(g.Lines))
		for i, l := range g.Lines {
			if l.QtyBilled.IsPositive() {
				return apperr.Conflict("already_billed", "receipt %s is partly billed: cancel its bill first", g.DocNo)
			}
			lineIDs[i] = l.ID
		}
		cleared, err := grniClearing(ctx, tx, lineIDs)
		if err != nil {
			return err
		}
		var moves []inventory.Move
		moveLine := []int{} // the receipt line of each move
		for i, l := range g.Lines {
			// Second quantity still in QC: what the decisions so far did not move (they are cumulative).
			pending2 := l.Qty2.Sub(dec.Qty(l.Qty2.Mul(l.Qty.Sub(l.QtyPending)).Div(l.Qty)))
			accepted2 := l.Qty2.Sub(pending2).Sub(cleared[l.ID].RejectedQty2)
			base := inventory.Move{
				Date: date, ItemID: l.ItemID, LotID: l.LotID, WarehouseID: l.WarehouseID,
				MoveType: "purchase_return", SourceType: SrcGRN, SourceID: g.ID, SourceLineID: l.ID, PartyID: g.VendorID,
			}
			if l.QtyPending.IsPositive() {
				m := base
				m.State, m.Qty, m.Qty2 = inventory.StateQC, l.QtyPending.Neg(), pending2.Neg()
				moves, moveLine = append(moves, m), append(moveLine, i)
			}
			if l.QtyAccepted.IsPositive() {
				m := base
				m.State, m.Qty, m.Qty2 = inventory.StateAvailable, l.QtyAccepted.Neg(), accepted2.Neg()
				moves, moveLine = append(moves, m), append(moveLine, i)
			}
		}
		posted, err := inventory.Post(ctx, tx, companyID, moves)
		if err != nil {
			return err
		}
		costs := make([]dec.Decimal, len(g.Lines))
		for k, p := range posted {
			costs[moveLine[k]] = costs[moveLine[k]].Add(p.Cost())
		}
		var jl []acct.Line
		held := dec.Zero // receipt value still in GRNI
		for i, l := range g.Lines {
			item, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return err
			}
			value := l.Value.Sub(cleared[l.ID].Value)
			held = held.Add(value)
			jl = append(jl, acct.Cr(acct.RoleInventory, costs[i]).WithItem(item.ID, item.CategoryID))
			if v := costs[i].Sub(value); !v.IsZero() {
				jl = append(jl, acct.Dr(RolePurchasePriceVariance, v).WithItem(item.ID, item.CategoryID).WithMemo("Cancelled receipt: stock cost differs from receipt value"))
			}
			// Rejected units were taken off the order line when they were rejected.
			if _, err := tx.Exec(ctx, `UPDATE purchase.purchase_order_lines SET qty_received = qty_received - $2 WHERE id = $1`,
				l.OrderLineID, l.Qty.Sub(l.QtyRejected)); err != nil {
				return err
			}
		}
		jl = append(jl, acct.Dr(acct.RoleGRNI, held).WithParty(g.VendorID))
		journalID, err := acct.Post(ctx, tx, acct.Journal{
			CompanyID: companyID, Date: date, Kind: "reversal", SourceType: SrcGRN, SourceID: g.ID, Reverses: g.JournalID,
			Memo: "Cancelled receipt " + g.DocNo + ": " + in.Reason, Lines: jl,
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase.grns SET status = 'cancelled', notes = coalesce(notes || E'\n', '') || $2, updated_at = now(), version = version + 1 WHERE id = $1`,
			g.ID, "Cancelled: "+in.Reason); err != nil {
			return err
		}
		if err := inventory.DropSerials(ctx, tx, "goods_receipt", g.ID); err != nil {
			return err
		}
		if err := refreshOrderStatus(ctx, tx, g.OrderID); err != nil {
			return err
		}
		if out, err = loadGRN(ctx, tx, companyID, g.ID, false); err != nil {
			return err
		}
		return record(ctx, tx, SrcGRN, g.ID, audit.ActionCancel, EventGRNCancelled, g,
			map[string]any{"status": out.Status, "reason": in.Reason, "reversal_journal_id": journalID})
	})
	return out, err
}

// ownCharges returns the charges posted with a Quick Purchase bill that the bill's vendor is owed
// on that bill (not those paid on the spot or owed to others).
func ownCharges(ctx context.Context, tx pgx.Tx, b Bill) (map[uuid.UUID]bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT id FROM inventory.landed_costs
		WHERE source_type = $1 AND source_id = $2 AND vendor_id = $3 AND pay_method IS NULL AND journal_id = $4`,
		SrcVendorBill, b.ID, b.VendorID, b.JournalID)
	if err != nil {
		return nil, err
	}
	list, err := collect(rows, func(r pgx.Rows) (uuid.UUID, error) {
		var id uuid.UUID
		return id, r.Scan(&id)
	})
	out := make(map[uuid.UUID]bool, len(list))
	for _, id := range list {
		out[id] = true
	}
	return out, err
}
