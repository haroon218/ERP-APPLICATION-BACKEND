package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// EventWorkOrderInspected is emitted when output waiting in QC is accepted or rejected.
const EventWorkOrderInspected = "mfg.work_order.inspected"

// InspectInput decides on work-order output waiting in stock state "qc", in the product's base
// unit. Accepted units become available; rejected units move to damaged (still owned and valued:
// write them off or rework them separately).
type InspectInput struct {
	WorkOrderID uuid.UUID   `json:"-"`
	Date        time.Time   `json:"date"`
	LotID       uuid.UUID   `json:"lot_id"` // required when the product is lot tracked
	AcceptQty   dec.Decimal `json:"accept_qty"`
	RejectQty   dec.Decimal `json:"reject_qty"`
	Notes       string      `json:"notes"`
}

// InspectOutput posts a QC decision on a work order's output in one transaction. The moves are
// pool-neutral state changes (qc → available, qc → damaged): the stock keeps its cost and no
// journal is needed because every state is on the same Inventory account.
func (s *Service) InspectOutput(ctx context.Context, in InspectInput) (WorkOrder, error) {
	var out WorkOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = inspectOutputTx(ctx, tx, in)
		return err
	})
	return out, err
}

func inspectOutputTx(ctx context.Context, tx pgx.Tx, in InspectInput) (WorkOrder, error) {
	id, _ := tenancy.From(ctx)
	w, err := loadWorkOrder(ctx, tx, in.WorkOrderID, true)
	if err != nil {
		return w, err
	}
	if !w.QCRequired {
		return w, apperr.Validation("qc_not_required", "work order %s does not hold its output for inspection", w.DocNo)
	}
	if in.AcceptQty.IsNegative() || in.RejectQty.IsNegative() {
		return w, apperr.Validation("bad_qty", "quantities cannot be negative")
	}
	n := in.AcceptQty.Add(in.RejectQty)
	if !n.IsPositive() {
		return w, apperr.Validation("bad_qty", "accept or reject a quantity")
	}
	if n.GreaterThan(w.QtyQCPending) {
		return w, apperr.Validation("over_inspection", "only %s of %s is waiting for inspection", w.QtyQCPending.String(), w.DocNo)
	}
	item, err := inventory.GetItem(ctx, tx, w.ItemID)
	if err != nil {
		return w, err
	}
	if item.Tracking == "lot" && in.LotID == uuid.Nil {
		// One batch of the order waiting for inspection is the one inspected (X8).
		lots, err := tx.Query(ctx, `
			SELECT lot_id FROM inventory.stock_moves
			WHERE company_id = $1 AND item_id = $4 AND state = $5 AND lot_id IS NOT NULL AND lot_id <> '00000000-0000-0000-0000-000000000000'
			  AND ((source_type = $2 AND source_id = $3) OR (source_type = $6 AND source_id IN (SELECT t.id FROM mfg.transformations t WHERE t.work_order_id = $3)))
			GROUP BY lot_id HAVING sum(qty) > 0 LIMIT 2`, w.CompanyID, WorkOrderSource, w.ID, w.ItemID, inventory.StateQC, SourceType)
		if err != nil {
			return w, err
		}
		found, err := pgx.CollectRows(lots, pgx.RowTo[uuid.UUID])
		if err != nil {
			return w, err
		}
		if len(found) != 1 {
			return w, apperr.Validation("lot_required", "choose the lot that was inspected")
		}
		in.LotID = found[0]
	}
	date := dateOrToday(in.Date)
	avg, err := inventory.LotAvg(ctx, tx, item, in.LotID)
	if err != nil {
		return w, err
	}
	src := ids.New() // the decision: one source for its moves
	move := func(state string, qty dec.Decimal) inventory.Move {
		q2 := dec.Zero
		if item.Dual() {
			q2 = dec.Qty(qty.Mul(avg))
		}
		return inventory.Move{Date: date, ItemID: item.ID, LotID: in.LotID, WarehouseID: w.WarehouseID, State: state, Qty: qty, Qty2: q2,
			MoveType: "state_change", SourceType: WorkOrderSource, SourceID: w.ID, SourceLineID: src, PoolNeutral: true}
	}
	var moves []inventory.Move
	if in.AcceptQty.IsPositive() {
		from, to := move(inventory.StateQC, in.AcceptQty.Neg()), move(inventory.StateAvailable, in.AcceptQty)
		moves = append(moves, from, to)
	}
	if in.RejectQty.IsPositive() {
		moves = append(moves, move(inventory.StateQC, in.RejectQty.Neg()), move(inventory.StateDamaged, in.RejectQty))
	}
	if _, err := inventory.Post(ctx, tx, w.CompanyID, moves); err != nil {
		return w, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE mfg.work_orders SET qty_qc_pending = qty_qc_pending - $2, qty_qc_accepted = qty_qc_accepted + $3, qty_qc_rejected = qty_qc_rejected + $4,
			updated_at = now(), updated_by = $5, version = version + 1 WHERE id = $1`,
		w.ID, n, in.AcceptQty, in.RejectQty, nullUUID(id.UserID)); err != nil {
		return w, err
	}
	after, err := loadWorkOrder(ctx, tx, w.ID, false)
	if err != nil {
		return w, err
	}
	if err := record(ctx, tx, "mfg.work_order", w.ID, audit.ActionUpdate, w, after, EventWorkOrderInspected); err != nil {
		return w, err
	}
	return after, nil
}
