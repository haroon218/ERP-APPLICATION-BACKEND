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
)

// relieveIssued is the work in progress an output report of share (of the planned quantity) uses
// on an order whose materials are issued by hand: each material at the recipe's proportion, the
// requirement times share, never more than is left of what was issued of it. The last units of a
// material take whatever cost is left of it. What the output does not use stays in work in
// progress until the order is closed (ADR-0022).
func relieveIssued(ctx context.Context, tx pgx.Tx, w WorkOrder, share dec.Decimal) (dec.Decimal, error) {
	total := dec.Zero
	for _, m := range w.Materials {
		left := m.QtyIssued.Sub(m.QtyConsumed)
		if !left.IsPositive() {
			continue
		}
		take := minDec(left, dec.Qty(m.QtyRequired.Mul(share)))
		if !take.IsPositive() {
			continue
		}
		cost := m.CostIssued.Sub(m.CostConsumed)
		if take.LessThan(left) {
			cost = dec.Money(dec.Div(cost.Mul(take), left))
		}
		if _, err := tx.Exec(ctx, `
			UPDATE mfg.work_order_materials SET qty_consumed = qty_consumed + $3, cost_consumed = cost_consumed + $4
			WHERE work_order_id = $1 AND item_id = $2`, w.ID, m.ItemID, take, cost); err != nil {
			return dec.Zero, err
		}
		total = total.Add(cost)
	}
	return total, nil
}

// CloseInput closes a finished work order.
type CloseInput struct {
	WorkOrderID uuid.UUID `json:"-"`
	Date        time.Time `json:"date"`
	// Returns are unused materials that go back to stock, in the recipe's unit; a lot on the line
	// sends them back to that lot. No returns: every material issued by hand that the output did
	// not use goes back.
	Returns []IssueLine `json:"returns"`
	// WriteOff sends nothing back: what the output did not use is gone, and its cost goes to
	// Production Variance with the rest of the work in progress.
	WriteOff bool `json:"write_off"`
}

// CloseWorkOrder closes a finished work order, returning every unused material issued by hand to
// stock (CloseWorkOrderWith without returns).
func (s *Service) CloseWorkOrder(ctx context.Context, woID uuid.UUID, date time.Time) (WorkOrder, error) {
	return s.CloseWorkOrderWith(ctx, CloseInput{WorkOrderID: woID, Date: date})
}

// unusedMaterial is what is left in work in progress of one material issued by hand.
type unusedMaterial struct {
	qty, cost dec.Decimal // recipe unit; cost at issue
	issued    dec.Decimal // net issued, recipe unit
}

// CloseWorkOrderWith closes a finished work order. Unused materials issued by hand come back to
// stock at the cost they were issued at (Dr Inventory / Cr WIP), to the lots they were issued from,
// latest issue first; whatever is still in work in progress after that goes to Production
// Variance (Dr Production Variance / Cr WIP). One journal, one transaction.
func (s *Service) CloseWorkOrderWith(ctx context.Context, in CloseInput) (WorkOrder, error) {
	var out WorkOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		w, err := loadWorkOrder(ctx, tx, in.WorkOrderID, true)
		if err != nil {
			return err
		}
		if w.Status != "done" {
			return wrongState(w, "closed")
		}
		if in.WriteOff && len(in.Returns) > 0 {
			return apperr.Validation("returns_with_write_off", "a close either returns unused materials or writes them off, not both")
		}
		date := dateOrToday(in.Date)
		unused := map[uuid.UUID]*unusedMaterial{}
		var order []uuid.UUID
		if !w.Backflush {
			for _, m := range w.Materials {
				q := m.QtyIssued.Sub(m.QtyConsumed)
				if !q.IsPositive() {
					continue
				}
				u, ok := unused[m.ItemID]
				if !ok {
					u = &unusedMaterial{}
					unused[m.ItemID] = u
					order = append(order, m.ItemID)
				}
				u.qty, u.cost, u.issued = u.qty.Add(q), u.cost.Add(m.CostIssued.Sub(m.CostConsumed)), u.issued.Add(m.QtyIssued)
			}
		}
		returns := in.Returns
		if len(returns) == 0 && !in.WriteOff {
			for _, item := range order {
				returns = append(returns, IssueLine{ItemID: item, Qty: unused[item].qty})
			}
		}

		bal := w.WipIssued.Sub(w.WipRelieved)
		returned := dec.Zero
		var jl []acct.Line
		var moves []inventory.Move
		taken := map[[2]uuid.UUID]dec.Decimal{} // (item, lot) → base quantity returned so far
		for _, r := range returns {
			u, ok := unused[r.ItemID]
			if !ok || !u.qty.IsPositive() {
				return apperr.Validation("nothing_to_return", "work order %s has no unused material of this item", w.DocNo)
			}
			if !r.Qty.IsPositive() {
				return apperr.Validation("bad_qty", "a returned quantity must be greater than zero")
			}
			if r.Qty.GreaterThan(u.qty) {
				return apperr.Validation("return_exceeds_unused", "%s returned is more than the %s left unused", r.Qty.String(), u.qty.String())
			}
			cost := u.cost
			if r.Qty.LessThan(u.qty) {
				cost = dec.Money(dec.Div(u.cost.Mul(r.Qty), u.qty))
			}
			ms, err := returnMoves(ctx, tx, w, r, u.issued, cost, date, taken)
			if err != nil {
				return err
			}
			moves = append(moves, ms...)
			item, err := inventory.GetItem(ctx, tx, r.ItemID)
			if err != nil {
				return err
			}
			if cost.IsPositive() {
				jl = append(jl, acct.Dr(acct.RoleInventory, cost).WithItem(item.ID, item.CategoryID))
			}
			if _, err := tx.Exec(ctx, `
				UPDATE mfg.work_order_materials SET qty_issued = qty_issued - $3, cost_issued = cost_issued - $4,
					qty_returned = qty_returned + $3, cost_returned = cost_returned + $4
				WHERE work_order_id = $1 AND item_id = $2`, w.ID, r.ItemID, r.Qty, cost); err != nil {
				return err
			}
			u.qty, u.cost = u.qty.Sub(r.Qty), u.cost.Sub(cost)
			returned = returned.Add(cost)
		}
		if returned.GreaterThan(bal) {
			return apperr.Conflict("wip_mismatch", "work order %s holds %s in work in progress, less than the %s to return", w.DocNo, bal.String(), returned.String())
		}
		if len(moves) > 0 {
			if _, err := inventory.Post(ctx, tx, w.CompanyID, moves); err != nil {
				return err
			}
		}
		left := bal.Sub(returned)
		if left.IsPositive() {
			jl = append(jl, acct.Dr(roleProductionVariance, left))
		}
		if bal.IsPositive() {
			jl = append(jl, acct.Cr(roleWIP, bal))
			if _, err := acct.Post(ctx, tx, acct.Journal{CompanyID: w.CompanyID, Date: date, SourceType: WorkOrderSource, SourceID: w.ID,
				Memo: "Close " + w.DocNo + ": unused materials and work in progress", Lines: jl}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE mfg.work_orders SET status = 'closed', wip_issued = wip_issued - $2, wip_relieved = wip_issued - $2, wip_returned = wip_returned + $2,
				actual_cost = actual_cost + $3, variance = variance + $3, variance_posted = variance_posted + $3, updated_at = now(), version = version + 1
			WHERE id = $1`, w.ID, returned, left); err != nil {
			return err
		}
		if out, err = loadWorkOrder(ctx, tx, w.ID, false); err != nil {
			return err
		}
		return record(ctx, tx, "mfg.work_order", w.ID, audit.ActionUpdate, w, out, "mfg.work_order.closed")
	})
	return out, err
}

// returnMoves are the stock moves that bring r back from work in progress: the base quantity in
// proportion to what was issued of the material (issued, recipe unit, before this close), to the
// lots it was issued from, latest issue first (or to r's lot), valued at cost. taken holds what
// earlier lines of the same close already sent back to each (item, lot). A return is a consume
// move with a positive quantity: it undoes part of the issue.
func returnMoves(ctx context.Context, tx pgx.Tx, w WorkOrder, r IssueLine, issued, cost dec.Decimal, date time.Time, taken map[[2]uuid.UUID]dec.Decimal) ([]inventory.Move, error) {
	type lotOut struct {
		lot              uuid.UUID
		qty, qty2, avail dec.Decimal
	}
	rows, err := tx.Query(ctx, `
		SELECT lot_id, -sum(qty), -sum(qty2) FROM inventory.stock_moves
		WHERE company_id = $1 AND source_type = $2 AND source_id = $3 AND item_id = $4 AND move_type = 'consume'
		GROUP BY lot_id HAVING -sum(qty) > 0
		ORDER BY max(seq) DESC, lot_id DESC`, w.CompanyID, WorkOrderSource, w.ID, r.ItemID)
	if err != nil {
		return nil, err
	}
	var lots []lotOut
	base := dec.Zero
	for rows.Next() {
		var l lotOut
		if err := rows.Scan(&l.lot, &l.qty, &l.qty2); err != nil {
			rows.Close()
			return nil, err
		}
		base = base.Add(l.qty)
		l.avail = l.qty.Sub(taken[[2]uuid.UUID{r.ItemID, l.lot}])
		if (r.LotID == uuid.Nil || l.lot == r.LotID) && l.avail.IsPositive() {
			lots = append(lots, l)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !issued.IsPositive() || !base.IsPositive() || len(lots) == 0 {
		return nil, apperr.Validation("nothing_to_return", "nothing of this item is left to return to that lot on work order %s", w.DocNo)
	}
	need := dec.Qty(dec.Div(base.Mul(r.Qty), issued)) // in the item's base unit
	var out []inventory.Move
	left, valueLeft := need, cost
	for _, l := range lots {
		if !left.IsPositive() {
			break
		}
		take := minDec(left, l.avail)
		v := dec.Money(dec.Div(cost.Mul(take), need))
		if take.Equal(left) {
			v = valueLeft // the last part takes what is left of the value
		}
		q2 := dec.Zero
		if l.qty2.IsPositive() {
			q2 = dec.Qty(dec.Div(l.qty2.Mul(take), l.qty))
		}
		val := v
		out = append(out, inventory.Move{Date: date, ItemID: r.ItemID, LotID: l.lot, WarehouseID: w.WarehouseID, Qty: take, Qty2: q2, Value: &val,
			MoveType: "consume", SourceType: WorkOrderSource, SourceID: w.ID})
		taken[[2]uuid.UUID{r.ItemID, l.lot}] = taken[[2]uuid.UUID{r.ItemID, l.lot}].Add(take)
		left, valueLeft = left.Sub(take), valueLeft.Sub(v)
	}
	if left.IsPositive() {
		return nil, apperr.Validation("return_exceeds_unused", "only %s of this item can go back to that lot", need.Sub(left).String())
	}
	return out, nil
}
