package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/numbering"
)

// What happens, on the final receipt, to material sent that the goods did not use and the vendor
// did not give back (ADR-0022).
const (
	// ShortageAbsorb puts it into the cost of the goods received (the default).
	ShortageAbsorb = "absorb"
	// ShortageWriteOff books it to Loss – Theft and Shrinkage.
	ShortageWriteOff = "write_off"
	// ShortageChargeBack bills it to the vendor at cost by a debit note (Dr Accounts Payable).
	ShortageChargeBack = "charge_back"
)

// SubcontractSource is the source type of the stock moves and journals of a subcontract order.
const SubcontractSource = "mfg.subcontract"

// SubcontractReturn is material the subcontractor gives back unused.
type SubcontractReturn struct {
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"` // empty: any lot of the item that was sent, in the order sent
	Qty    dec.Decimal `json:"qty"`    // in the item's base unit
}

// SubcontractReceiveInput receives finished goods back from the subcontractor.
type SubcontractReceiveInput struct {
	OrderID    uuid.UUID   `json:"-"`
	Date       time.Time   `json:"date"`
	Qty        dec.Decimal `json:"qty"`
	LotNo      string      `json:"lot_no"`
	ExpiryDate *time.Time  `json:"expiry_date"`
	Final      bool        `json:"final"` // nothing more will come back: settle all materials sent
	// Returned and Shortage are settled on the final receipt only.
	Returned []SubcontractReturn `json:"returned"`
	Shortage string              `json:"shortage"` // absorb (default), write_off or charge_back
}

// SubcontractReceipt is the transformation that took the goods into stock and, on the final
// receipt, what was done with the material left at the vendor.
type SubcontractReceipt struct {
	Result
	Status            string      `json:"status"`
	ReturnedQty       dec.Decimal `json:"returned_qty"`
	ShortageAction    string      `json:"shortage_action,omitempty"`
	ShortageQty       dec.Decimal `json:"shortage_qty"`
	ShortageValue     dec.Decimal `json:"shortage_value"`
	ShortageJournalID uuid.UUID   `json:"shortage_journal_id"`
	DebitNoteNo       string      `json:"debit_note_no,omitempty"`
}

// ReceiveSubcontract takes the product into stock at the cost of the materials used plus the
// vendor's fee, and books the fee as a bill owed to the vendor. A partial receipt uses the
// materials in proportion to the quantity received. The final receipt settles everything still
// at the vendor: what the vendor gives back returns to available stock; under "absorb" the rest
// goes into the goods, under "write_off" and "charge_back" the goods take only their recipe
// share (materials sent times the quantity received over the quantity ordered) and the rest is a
// shortage, written off to Loss – Theft and Shrinkage or charged to the vendor by a debit note.
func (s *Service) ReceiveSubcontract(ctx context.Context, in SubcontractReceiveInput) (SubcontractReceipt, error) {
	var out SubcontractReceipt
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var companyID, vendorID, itemID, warehouseID uuid.UUID
		var ordered, received, fee dec.Decimal
		var status, docNo string
		err := tx.QueryRow(ctx, `
			SELECT company_id, vendor_id, item_id, warehouse_id, qty_ordered, qty_received, fee_per_unit, status, doc_no
			FROM mfg.subcontract_orders WHERE id = $1 FOR UPDATE`, in.OrderID).Scan(&companyID, &vendorID, &itemID, &warehouseID, &ordered, &received, &fee, &status, &docNo)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("subcontract order")
		}
		if err != nil {
			return err
		}
		if status != "sent" && status != "partially_received" {
			return apperr.Conflict("wrong_state", "subcontract order %s is %s: nothing can be received on it", docNo, status)
		}
		if !in.Qty.IsPositive() {
			return apperr.Validation("bad_qty", "the quantity received must be greater than zero")
		}
		action := in.Shortage
		if action == "" {
			action = ShortageAbsorb
		}
		if action != ShortageAbsorb && action != ShortageWriteOff && action != ShortageChargeBack {
			return apperr.Validation("bad_shortage", "shortage must be absorb, write_off or charge_back")
		}
		final := in.Final || !in.Qty.LessThan(ordered.Sub(received))
		if !final && (len(in.Returned) > 0 || in.Shortage != "") {
			return apperr.Validation("not_final", "returns and shortages are settled on the final receipt of %s: mark the receipt final", docNo)
		}
		date := dateOrToday(in.Date)
		share := dec.Div(in.Qty, ordered)
		rows, err := tx.Query(ctx, `SELECT id, item_id, lot_id, qty, qty2, qty_consumed FROM mfg.subcontract_order_lines WHERE subcontract_order_id = $1 ORDER BY line_no`, in.OrderID)
		if err != nil {
			return err
		}
		type line struct {
			id, item, lot    uuid.UUID
			qty, qty2, used  dec.Decimal
			take, ret, short dec.Decimal
		}
		var lines []*line
		for rows.Next() {
			l := &line{}
			if err := rows.Scan(&l.id, &l.item, &l.lot, &l.qty, &l.qty2, &l.used); err != nil {
				rows.Close()
				return err
			}
			lines = append(lines, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// What the vendor gives back, spread over the lines of the item (and lot) in the order sent.
		for _, r := range in.Returned {
			if !r.Qty.IsPositive() {
				return apperr.Validation("bad_qty", "a returned quantity must be greater than zero")
			}
			need, matched := r.Qty, false
			for _, l := range lines {
				if l.item != r.ItemID || (r.LotID != uuid.Nil && l.lot != r.LotID) {
					continue
				}
				matched = true
				give := minDec(need, l.qty.Sub(l.used).Sub(l.ret))
				if give.IsPositive() {
					l.ret, need = l.ret.Add(give), need.Sub(give)
				}
			}
			if !matched {
				return apperr.Validation("not_sent", "the item returned was not sent on %s", docNo)
			}
			if need.IsPositive() {
				return apperr.Validation("return_exceeds_left", "%s more is returned than is left at the vendor on %s", need.String(), docNo)
			}
		}

		t := TransformInput{CompanyID: companyID, WarehouseID: warehouseID, Date: in.Date, Kind: KindSubcontract, Notes: docNo,
			Outputs: []OutputLine{{ItemID: itemID, LotNo: in.LotNo, Qty: in.Qty, ExpiryDate: in.ExpiryDate}},
			Charges: []ChargeLine{{Type: "other", Description: "Subcontract fee " + docNo, Amount: dec.Money(fee.Mul(in.Qty)), CreditRole: acct.RoleAP, PartyID: vendorID}}}
		var moves []inventory.Move
		for _, l := range lines {
			left := l.qty.Sub(l.used).Sub(l.ret)
			switch {
			case !final:
				l.take = minDec(left, dec.Qty(l.qty.Mul(share)))
			case action == ShortageAbsorb:
				l.take = left
			default:
				std := dec.Qty(dec.Div(l.qty.Mul(received.Add(in.Qty)), ordered)).Sub(l.used)
				if std.IsNegative() {
					std = dec.Zero
				}
				l.take = minDec(left, std)
				l.short = left.Sub(l.take)
			}
			if l.take.IsPositive() {
				t.Inputs = append(t.Inputs, InputLine{ItemID: l.item, LotID: l.lot, Qty: l.take, State: inventory.StateInTransit})
			}
			base := inventory.Move{Date: date, ItemID: l.item, LotID: l.lot, WarehouseID: warehouseID, SourceType: SubcontractSource,
				SourceID: in.OrderID, SourceLineID: l.id, PartyID: vendorID}
			if l.ret.IsPositive() {
				q2 := part(l.qty2, l.ret, l.qty)
				from, to := base, base
				from.MoveType, from.PoolNeutral, from.State, from.Qty, from.Qty2 = "state_change", true, inventory.StateInTransit, l.ret.Neg(), q2.Neg()
				to.MoveType, to.PoolNeutral, to.State, to.Qty, to.Qty2 = "state_change", true, inventory.StateAvailable, l.ret, q2
				moves = append(moves, from, to)
			}
			if l.short.IsPositive() {
				m := base
				m.MoveType, m.State, m.Qty, m.Qty2 = "adjust_out", inventory.StateInTransit, l.short.Neg(), part(l.qty2, l.short, l.qty).Neg()
				moves = append(moves, m)
			}
			if _, err := tx.Exec(ctx, `
				UPDATE mfg.subcontract_order_lines SET qty_consumed = qty_consumed + $2, qty_returned = qty_returned + $3, qty_short = qty_short + $4
				WHERE id = $1`, l.id, l.take, l.ret, l.short); err != nil {
				return err
			}
			out.ReturnedQty, out.ShortageQty = out.ReturnedQty.Add(l.ret), out.ShortageQty.Add(l.short)
		}
		if out.Result, err = TransformTx(ctx, tx, t); err != nil {
			return err
		}
		posted, err := inventory.Post(ctx, tx, companyID, moves)
		if err != nil {
			return err
		}

		// The shortage leaves stock at what it cost: to the loss account or to the vendor's account.
		var jl []acct.Line
		for _, p := range posted {
			if p.Move.MoveType != "adjust_out" || !p.Cost().IsPositive() {
				continue
			}
			item, err := inventory.GetItem(ctx, tx, p.Move.ItemID)
			if err != nil {
				return err
			}
			v := dec.Money(p.Cost())
			out.ShortageValue = out.ShortageValue.Add(v)
			jl = append(jl, acct.Cr(acct.RoleInventory, v).WithItem(item.ID, item.CategoryID))
			if action == ShortageWriteOff {
				jl = append(jl, acct.Dr(acct.RoleLossShrinkage, v).WithItem(item.ID, item.CategoryID))
			}
		}
		if out.ShortageValue.IsPositive() {
			memo := "Material short at the subcontractor on " + docNo
			if action == ShortageChargeBack {
				if out.DebitNoteNo, err = numbering.Next(ctx, tx, companyID, "mfg.subcontract_debit_note", "SDN"); err != nil {
					return err
				}
				memo = "Debit note " + out.DebitNoteNo + ": " + memo
				jl = append(jl, acct.Dr(acct.RoleAP, out.ShortageValue).WithParty(vendorID).WithMemo(memo))
			}
			if out.ShortageJournalID, err = acct.Post(ctx, tx, acct.Journal{CompanyID: companyID, Date: date, SourceType: SubcontractSource,
				SourceID: in.OrderID, Memo: memo, Lines: jl}); err != nil {
				return err
			}
			if action == ShortageChargeBack {
				// The debit note is a credit in the vendor's ledger and an open credit to set
				// against what is owed to them.
				if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{CompanyID: companyID, PartyID: vendorID, Side: acct.SideAP, Date: date,
					SourceType: SubcontractSource, SourceID: in.OrderID, DocNo: out.DebitNoteNo, Description: memo,
					Debit: out.ShortageValue, JournalID: out.ShortageJournalID}); err != nil {
					return err
				}
				if _, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{CompanyID: companyID, PartyID: vendorID, Side: acct.SideAP,
					SourceType: SubcontractSource, SourceID: in.OrderID, DocNo: out.DebitNoteNo, Date: date, DueDate: date,
					Amount: out.ShortageValue.Neg()}); err != nil {
					return err
				}
			}
		}

		out.Status = "partially_received"
		if final {
			out.Status, out.ShortageAction = "received", action
		}
		if _, err = tx.Exec(ctx, `
			UPDATE mfg.subcontract_orders SET qty_received = qty_received + $2, status = $3, shortage_action = coalesce($4, shortage_action),
				shortage_value = shortage_value + $5, debit_note_no = coalesce($6, debit_note_no), updated_at = now(), version = version + 1
			WHERE id = $1`, in.OrderID, in.Qty, out.Status, nullStr(out.ShortageAction), out.ShortageValue, nullStr(out.DebitNoteNo)); err != nil {
			return err
		}
		after := SubcontractOrder{ID: in.OrderID, DocNo: docNo, Status: out.Status, VendorID: vendorID, ItemID: itemID, WarehouseID: warehouseID,
			QtyOrdered: ordered, QtyReceived: received.Add(in.Qty), FeePerUnit: fee, ShortageAction: out.ShortageAction,
			ShortageValue: out.ShortageValue, DebitNoteNo: out.DebitNoteNo}
		return record(ctx, tx, "mfg.subcontract_order", in.OrderID, audit.ActionPost, nil, after, "mfg.subcontract.received")
	})
	return out, err
}

// part is whole2 × q / whole: the second-unit quantity that goes with q of a line.
func part(whole2, q, whole dec.Decimal) dec.Decimal {
	if whole2.IsZero() || !whole.IsPositive() {
		return dec.Zero
	}
	if q.Equal(whole) {
		return whole2
	}
	return dec.Qty(dec.Div(whole2.Mul(q), whole))
}
