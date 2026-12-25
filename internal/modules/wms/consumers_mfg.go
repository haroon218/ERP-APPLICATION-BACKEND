package wms

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/shared/dec"
)

// Work order consumers (doc 05 §3, M9):
//
//	mfg.work_order.released   pick tasks that stage the materials still to issue
//	mfg.work_order.cancelled  open pick tasks of the work order are cancelled
//	mfg.work_order.completed  putaway tasks for what each output report put into stock
//
// Picks and putaways carry source_type mfg.work_order; a pick's line is the work order material.

// Consumer names of the work order consumers.
const (
	ConsumerWorkOrderPicks   = "wms.work_order_picks"
	ConsumerWorkOrderCancel  = "wms.work_order_cancel"
	ConsumerWorkOrderPutaway = "wms.work_order_putaway"
)

// EventWorkOrderCancelled is sent by mfg when a work order is cancelled (its payload is the work order).
const EventWorkOrderCancelled = "mfg.work_order.cancelled"

// SourceWorkOrder is the source type of the picks and putaways of a work order.
const SourceWorkOrder = mfg.WorkOrderSource

func (s *Service) subscribeMfg(bus events.Bus) {
	bus.Subscribe(mfg.EventWorkOrderReleased, s.OnWorkOrderReleased)
	bus.Subscribe(EventWorkOrderCancelled, s.OnWorkOrderCancelled)
	bus.Subscribe(mfg.EventWorkOrderCompleted, s.OnWorkOrderCompleted)
}

// OnWorkOrderReleased creates pick tasks to the first staging bin for the materials a released
// work order still needs (the event's picks, in base units). Quantities already covered by pick
// tasks of the work order are not picked again; what no bin holds is noted as short.
func (s *Service) OnWorkOrderReleased(ctx context.Context, e events.Event) error {
	var r mfg.WorkOrderReleased
	if err := json.Unmarshal(e.Payload, &r); err != nil {
		return nil // not a payload this consumer understands: nothing to do
	}
	wo := e.AggregateID
	return s.consume(ctx, e, ConsumerWorkOrderPicks, companyOfRow("mfg.work_orders", wo), func(ctx context.Context, tx pgx.Tx, c *consumption) error {
		var status string
		var warehouseID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT status, warehouse_id FROM mfg.work_orders WHERE id = $1`, wo).Scan(&status, &warehouseID); err != nil {
			return err
		}
		if status != "released" && status != "in_progress" {
			c.note("work order is " + status + ": nothing to pick")
			return nil
		}
		if ok, err := c.usesBins(ctx, tx, warehouseID); err != nil || !ok {
			return err
		}
		var lines []PickLine
		for _, p := range r.Picks {
			var lineID uuid.UUID
			var picked dec.Decimal
			err := tx.QueryRow(ctx, `
				SELECT m.id, coalesce((SELECT sum(CASE WHEN t.status IN ('done','short') THEN t.qty_done ELSE t.qty END) FROM wms.tasks t
				                      WHERE t.task_type = 'pick' AND t.source_type = $3 AND t.source_id = $1
				                        AND (t.source_line_id = m.id OR (t.source_line_id IS NULL AND t.item_id = m.item_id)) AND t.status <> 'cancelled'), 0)
				FROM mfg.work_order_materials m WHERE m.work_order_id = $1 AND m.item_id = $2`, wo, p.ItemID, SourceWorkOrder).Scan(&lineID, &picked)
			if err == pgx.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			if q := p.Qty.Sub(picked); q.IsPositive() {
				lines = append(lines, PickLine{LineID: lineID, ItemID: p.ItemID, Qty: q})
			}
		}
		if len(lines) == 0 {
			return nil
		}
		staging, err := firstBin(ctx, tx, warehouseID, BinStaging)
		if err != nil {
			return err
		}
		n, err := attempt(ctx, tx, "picks", func(tx pgx.Tx) error {
			plan, err := CreatePicksTx(ctx, tx, PickRequest{CompanyID: c.companyID, WarehouseID: warehouseID, Strategy: PickSingle, StagingBinID: staging,
				Orders: []PickOrder{{SourceType: SourceWorkOrder, SourceID: wo, Lines: lines}}})
			for _, sh := range plan.Shortages {
				c.note("material " + sh.LineID.String() + ": " + sh.Qty.String() + " short in bins")
			}
			return err
		})
		c.note(n)
		return err
	})
}

// OnWorkOrderCancelled cancels the open pick tasks of a cancelled work order.
func (s *Service) OnWorkOrderCancelled(ctx context.Context, e events.Event) error {
	wo := e.AggregateID
	return s.consume(ctx, e, ConsumerWorkOrderCancel, companyOfRow("mfg.work_orders", wo), func(ctx context.Context, tx pgx.Tx, c *consumption) error {
		_, err := cancelOpenTasks(ctx, tx, `t.task_type = 'pick' AND t.source_type = $1 AND t.source_id = $2`, SourceWorkOrder, wo)
		return err
	})
}

// OnWorkOrderCompleted creates putaway tasks for the outputs of one output report (finished goods
// and by-products; scrap is not in the payload). The goods entered stock in no bin.
func (s *Service) OnWorkOrderCompleted(ctx context.Context, e events.Event) error {
	var p mfg.WorkOrderCompleted
	if err := json.Unmarshal(e.Payload, &p); err != nil || p.WarehouseID == uuid.Nil {
		return nil
	}
	return s.consume(ctx, e, ConsumerWorkOrderPutaway, companyOfRow("mfg.work_orders", p.WorkOrderID), func(ctx context.Context, tx pgx.Tx, c *consumption) error {
		if ok, err := c.usesBins(ctx, tx, p.WarehouseID); err != nil || !ok {
			return err
		}
		for _, o := range p.Outputs {
			// Output held for inspection (state "qc") is not put away until it is accepted.
			if !o.Qty.IsPositive() || o.State == "qc" {
				continue
			}
			if err := queuePutaway(ctx, tx, c, p.WarehouseID, nil, SourceWorkOrder, p.WorkOrderID,
				PutawayLine{ItemID: o.ItemID, LotID: o.LotID, Qty: o.Qty, Qty2: o.Qty2}, p.DocNo+" output "+o.ItemID.String()); err != nil {
				return err
			}
		}
		return nil
	})
}
