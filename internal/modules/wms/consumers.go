package wms

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Event consumers (doc 05 §3). Other modules know nothing about bins; the warehouse reacts to
// what they post:
//
//	purchase.grn.posted          putaway tasks for received stock; goods held for QC go to a QC bin first
//	purchase.grn.qc_decided      putaway tasks for the accepted goods, from where they wait
//	purchase.grn.cancelled       open putaway tasks of the receipt are cancelled
//	sales.order.confirmed        pick tasks to the staging bin
//	sales.order.cancelled        open pick tasks of the order are cancelled
//	inventory.transfer.received  putaway tasks for received lines that were not put in a bin
//	mfg.work_order.*             picks for released work orders, putaway of output (consumers_mfg.go)
//
// Events arrive at least once. A consumer records the event id in wms.processed_events in the
// same transaction as the tasks it creates, so a redelivered event creates nothing. Tenants with
// no bins cost one indexed lookup per event and write nothing; warehouses without bins are skipped.
// A line the warehouse cannot serve (no bin with room, no stock left to pick) is skipped and noted
// on the processed event instead of failing the event, which would only fail again on retry.

// Consumer names, also stored in wms.processed_events.
const (
	ConsumerGRNPutaway      = "wms.grn_putaway"
	ConsumerQCPutaway       = "wms.qc_putaway"
	ConsumerGRNCancel       = "wms.grn_cancel"
	ConsumerOrderPicks      = "wms.order_picks"
	ConsumerOrderCancel     = "wms.order_cancel"
	ConsumerTransferPutaway = "wms.transfer_putaway"
)

// Event types consumed from other modules (purchase constants are used where purchase exports them).
const (
	EventSalesOrderConfirmed = "sales.order.confirmed"
	EventSalesOrderCancelled = "sales.order.cancelled"
)

// SourceGRN is the source type of putaway tasks of a goods receipt.
const SourceGRN = "purchase.grn"

// Subscribe registers the warehouse consumers on the bus an outbox dispatcher publishes to. The
// API and the worker both run a dispatcher, so both must call it on their bus.
func Subscribe(bus events.Bus, pool *pgxpool.Pool) {
	(&Service{Pool: pool}).Subscribe(bus)
}

// Subscribe registers the consumers of this service.
func (s *Service) Subscribe(bus events.Bus) {
	bus.Subscribe(purchase.EventGRNPosted, s.OnGRNPosted)
	bus.Subscribe(purchase.EventGRNQCDecided, s.OnGRNQCDecided)
	bus.Subscribe(purchase.EventGRNCancelled, s.OnGRNCancelled)
	bus.Subscribe(EventSalesOrderConfirmed, s.OnSalesOrderConfirmed)
	bus.Subscribe(EventSalesOrderCancelled, s.OnSalesOrderCancelled)
	bus.Subscribe(EventTransferReceived, s.OnTransferReceived)
	s.subscribeMfg(bus)
}

// consumption is the state of one consumer run.
type consumption struct {
	companyID uuid.UUID
	notes     []string
	binned    map[uuid.UUID]bool // warehouse -> uses bins
}

func (c *consumption) note(s string) {
	if s != "" {
		c.notes = append(c.notes, s)
	}
}

// usesBins reports whether a warehouse runs WMS: it has at least one bin.
func (c *consumption) usesBins(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID) (bool, error) {
	if v, ok := c.binned[warehouseID]; ok {
		return v, nil
	}
	var v bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM wms.bins WHERE warehouse_id = $1 AND level = 'bin' AND deleted_at IS NULL)`, warehouseID).Scan(&v)
	c.binned[warehouseID] = v
	return v, err
}

// consume runs fn once per event and consumer. companyOf finds the company of the event's
// document (uuid.Nil = the document does not exist: nothing to do). Everything runs in a savepoint
// of the caller's transaction: the outbox dispatcher passes its own transaction in the context, so
// the work, the processed-event row and the "published" mark commit together, and a failed
// consumer leaves nothing behind.
func (s *Service) consume(ctx context.Context, e events.Event, consumer string, companyOf func(ctx context.Context, tx pgx.Tx) (uuid.UUID, error),
	fn func(ctx context.Context, tx pgx.Tx, c *consumption) error) error {
	ctx = tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: e.TenantID})
	return s.tx(ctx, func(ctx context.Context, outer pgx.Tx) error {
		// Cheap exit for tenants that do not use bins at all.
		var uses bool
		if err := outer.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM wms.bins WHERE level = 'bin' AND deleted_at IS NULL)`).Scan(&uses); err != nil || !uses {
			return err
		}
		tx, err := outer.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		companyID, err := companyOf(ctx, tx)
		if err != nil || companyID == uuid.Nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO wms.processed_events (tenant_id, event_id, consumer, company_id) VALUES ($1, $2, $3, $4)
			ON CONFLICT DO NOTHING`, e.TenantID, e.ID, consumer, companyID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil // already done
		}
		ctx = tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: e.TenantID, CompanyID: companyID})
		c := &consumption{companyID: companyID, binned: map[uuid.UUID]bool{}}
		if err := fn(ctx, tx, c); err != nil {
			return err
		}
		if len(c.notes) > 0 {
			if _, err := tx.Exec(ctx, `UPDATE wms.processed_events SET note = $4 WHERE tenant_id = $1 AND event_id = $2 AND consumer = $3`,
				e.TenantID, e.ID, consumer, strings.Join(c.notes, "\n")); err != nil {
				return err
			}
		}
		return tx.Commit(ctx)
	})
}

// attempt runs fn in a savepoint. A business refusal (an apperr below 500) is rolled back and
// returned as a note; anything else fails the event so that it is retried.
func attempt(ctx context.Context, tx pgx.Tx, what string, fn func(tx pgx.Tx) error) (string, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return "", err
	}
	if err := fn(sp); err != nil {
		_ = sp.Rollback(ctx)
		var ae *apperr.Error
		if errors.As(err, &ae) && ae.Status < 500 {
			return what + ": " + ae.Code + " " + ae.Detail, nil
		}
		return "", err
	}
	return "", sp.Commit(ctx)
}

// companyOfRow returns a function that reads company_id of a document row.
func companyOfRow(table string, id uuid.UUID) func(ctx context.Context, tx pgx.Tx) (uuid.UUID, error) {
	return func(ctx context.Context, tx pgx.Tx) (uuid.UUID, error) {
		var c uuid.UUID
		err := tx.QueryRow(ctx, `SELECT company_id FROM `+table+` WHERE id = $1`, id).Scan(&c)
		if err == pgx.ErrNoRows {
			return uuid.Nil, nil
		}
		return c, err
	}
}

// firstBin returns the first usable bin of a type in a warehouse, in walking order (uuid.Nil if none).
func firstBin(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID, binType string) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id FROM wms.bins WHERE warehouse_id = $1 AND bin_type = $2 AND level = 'bin' AND NOT frozen AND is_active AND deleted_at IS NULL
		ORDER BY pick_sequence, code LIMIT 1`, warehouseID, binType).Scan(&id)
	if err == pgx.ErrNoRows {
		return uuid.Nil, nil
	}
	return id, err
}

// putawayFree is how much of an item and lot can still get a putaway task from a bin (uuid.Nil:
// from stock in no bin): what is there in the available state minus what open putaway tasks
// already take from there.
func putawayFree(ctx context.Context, tx pgx.Tx, companyID, warehouseID, binID, itemID, lotID uuid.UUID) (dec.Decimal, error) {
	var have, promised dec.Decimal
	var err error
	if binID != uuid.Nil {
		have, err = binQty(ctx, tx, binID, itemID, lotID, inventory.StateAvailable)
	} else {
		have, err = Unassigned(ctx, tx, companyID, warehouseID, itemID, lotID, inventory.StateAvailable)
	}
	if err != nil {
		return dec.Zero, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(qty - qty_done), 0) FROM wms.tasks
		WHERE warehouse_id = $1 AND item_id = $2 AND lot_id = $3 AND task_type = 'putaway' AND state = 'available'
		  AND status IN ('open','assigned','in_progress') AND from_bin_id IS NOT DISTINCT FROM $4`,
		warehouseID, itemID, lotID, nullUUID(binID)).Scan(&promised); err != nil {
		return dec.Zero, err
	}
	return have.Sub(promised), nil
}

// queuePutaway creates putaway tasks for qty of a document line: from the given bins first (as
// much as each still has free), the rest from stock in no bin. What cannot be covered or placed is
// noted.
func queuePutaway(ctx context.Context, tx pgx.Tx, c *consumption, warehouseID uuid.UUID, fromBins []uuid.UUID, srcType string, srcID uuid.UUID,
	line PutawayLine, what string) error {
	remaining := line.Qty
	for _, from := range append(fromBins, uuid.Nil) {
		if !remaining.IsPositive() {
			break
		}
		free, err := putawayFree(ctx, tx, c.companyID, warehouseID, from, line.ItemID, line.LotID)
		if err != nil {
			return err
		}
		take := remaining
		if free.LessThan(take) {
			take = free
		}
		if !take.IsPositive() {
			continue
		}
		l := line
		l.Qty = take
		if !line.Qty.IsZero() {
			l.Qty2 = dec.Qty(line.Qty2.Mul(take).Div(line.Qty))
		}
		n, err := attempt(ctx, tx, what, func(tx pgx.Tx) error {
			_, err := CreatePutawayTasksTx(ctx, tx, PutawayInput{CompanyID: c.companyID, WarehouseID: warehouseID, FromBinID: from,
				SourceType: srcType, SourceID: srcID, Lines: []PutawayLine{l}})
			return err
		})
		if err != nil {
			return err
		}
		if n != "" {
			c.note(n)
			return nil
		}
		remaining = remaining.Sub(take)
	}
	if remaining.IsPositive() {
		c.note(what + ": " + remaining.String() + " is no longer waiting to be put away")
	}
	return nil
}

// cancelOpenTasks cancels the open tasks that match a condition on alias t and closes their waves
// when nothing is left in them. Work already done stays done.
func cancelOpenTasks(ctx context.Context, tx pgx.Tx, where string, args ...any) (int, error) {
	tasks, err := tasksWhere(ctx, tx, `t.status IN ('open','assigned','in_progress') AND `+where, args...)
	if err != nil {
		return 0, err
	}
	waves := map[uuid.UUID]bool{}
	for _, t := range tasks {
		if _, err := tx.Exec(ctx, `UPDATE wms.tasks SET status = 'cancelled', done_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`, t.ID); err != nil {
			return 0, err
		}
		if err := record(ctx, tx, "wms.task", t.ID, audit.ActionCancel, map[string]any{"qty_done": t.QtyDone, "source_type": t.SourceType, "source_id": t.SourceID}, ""); err != nil {
			return 0, err
		}
		waves[t.WaveID] = true
	}
	for w := range waves {
		if err := closeWaveIfDone(ctx, tx, w); err != nil {
			return 0, err
		}
	}
	return len(tasks), nil
}

// ---------- purchase ----------

type grnLineRow struct {
	id, item, lot, warehouse uuid.UUID
	qty, qty2, pending, rej  dec.Decimal
}

func grnLines(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]grnLineRow, error) {
	rows, err := tx.Query(ctx, `
		SELECT l.id, l.item_id, l.lot_id, l.warehouse_id, l.qty, l.qty2, l.qty_pending, l.qty_rejected
		FROM purchase.grn_lines l WHERE `+where+` ORDER BY l.line_no`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []grnLineRow
	for rows.Next() {
		var l grnLineRow
		if err := rows.Scan(&l.id, &l.item, &l.lot, &l.warehouse, &l.qty, &l.qty2, &l.pending, &l.rej); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (l grnLineRow) part2(q dec.Decimal) dec.Decimal {
	if !l.qty.IsPositive() {
		return dec.Zero
	}
	return dec.Qty(l.qty2.Mul(q).Div(l.qty))
}

// OnGRNPosted creates the warehouse work for a goods receipt. Accepted goods get putaway tasks
// from the dock (stock in no bin) to storage. Goods held for QC get a task to the warehouse's
// first QC bin, in the qc state; once QC decides, OnGRNQCDecided puts the accepted part away.
func (s *Service) OnGRNPosted(ctx context.Context, e events.Event) error {
	return s.consume(ctx, e, ConsumerGRNPutaway, companyOfRow("purchase.grns", e.AggregateID), func(ctx context.Context, tx pgx.Tx, c *consumption) error {
		lines, err := grnLines(ctx, tx, `l.grn_id = $1`, e.AggregateID)
		if err != nil {
			return err
		}
		for _, l := range lines {
			if ok, err := c.usesBins(ctx, tx, l.warehouse); err != nil || !ok {
				if err != nil {
					return err
				}
				continue
			}
			if l.pending.IsPositive() {
				qcBin, err := firstBin(ctx, tx, l.warehouse, BinQC)
				if err != nil {
					return err
				}
				if qcBin == uuid.Nil {
					c.note("line " + l.id.String() + ": no QC bin, the goods wait for QC at the dock")
				} else {
					t := Task{CompanyID: c.companyID, WarehouseID: l.warehouse, Type: TaskPutaway, ItemID: l.item, LotID: l.lot, State: inventory.StateQC,
						ToBinID: qcBin, SuggestedBinID: qcBin, Qty: l.pending, Qty2: l.part2(l.pending),
						SourceType: SourceGRN, SourceID: e.AggregateID, SourceLineID: l.id}
					if _, err := insertTask(ctx, tx, &t); err != nil {
						return err
					}
					if err := emitTasksCreated(ctx, tx, []Task{t}); err != nil {
						return err
					}
				}
			}
			if accepted := l.qty.Sub(l.pending).Sub(l.rej); accepted.IsPositive() {
				if err := queuePutaway(ctx, tx, c, l.warehouse, nil, SourceGRN, e.AggregateID,
					PutawayLine{LineID: l.id, ItemID: l.item, LotID: l.lot, Qty: accepted, Qty2: l.part2(accepted)}, "line "+l.id.String()); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// OnGRNQCDecided puts away what QC accepted. The goods are taken from the QC bin they were put in
// (the QC task of the line), else from the dock. A QC task not started yet is cancelled once
// nothing of its line waits for QC any more.
func (s *Service) OnGRNQCDecided(ctx context.Context, e events.Event) error {
	var payload struct {
		Lines []purchase.QCLine `json:"lines"`
	}
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		return nil // not a payload this consumer understands: nothing to do
	}
	return s.consume(ctx, e, ConsumerQCPutaway, companyOfRow("purchase.grns", e.AggregateID), func(ctx context.Context, tx pgx.Tx, c *consumption) error {
		for _, d := range payload.Lines {
			lines, err := grnLines(ctx, tx, `l.id = $1 AND l.grn_id = $2`, d.GRNLineID, e.AggregateID)
			if err != nil || len(lines) == 0 {
				if err != nil {
					return err
				}
				continue
			}
			l := lines[0]
			if ok, err := c.usesBins(ctx, tx, l.warehouse); err != nil || !ok {
				if err != nil {
					return err
				}
				continue
			}
			if !l.pending.IsPositive() {
				if _, err := cancelOpenTasks(ctx, tx, `t.task_type = 'putaway' AND t.state = 'qc' AND t.source_line_id = $1 AND t.qty_done = 0`, l.id); err != nil {
					return err
				}
			}
			if !d.Accepted.IsPositive() {
				continue
			}
			var from []uuid.UUID
			if err := tx.QueryRow(ctx, `
				SELECT coalesce(array_agg(DISTINCT to_bin_id), '{}') FROM wms.tasks
				WHERE task_type = 'putaway' AND state = 'qc' AND source_line_id = $1 AND qty_done > 0 AND to_bin_id IS NOT NULL`, l.id).Scan(&from); err != nil {
				return err
			}
			if err := queuePutaway(ctx, tx, c, l.warehouse, from, SourceGRN, e.AggregateID,
				PutawayLine{LineID: l.id, ItemID: l.item, LotID: l.lot, Qty: d.Accepted, Qty2: l.part2(d.Accepted)}, "line "+l.id.String()); err != nil {
				return err
			}
		}
		return nil
	})
}

// OnGRNCancelled cancels the open putaway tasks of a cancelled receipt.
func (s *Service) OnGRNCancelled(ctx context.Context, e events.Event) error {
	return s.consume(ctx, e, ConsumerGRNCancel, companyOfRow("purchase.grns", e.AggregateID), func(ctx context.Context, tx pgx.Tx, c *consumption) error {
		_, err := cancelOpenTasks(ctx, tx, `t.source_type = $1 AND t.source_id = $2`, SourceGRN, e.AggregateID)
		return err
	})
}

// ---------- sales ----------

// orderID reads the sales order of a sales event (the aggregate, or sales_order_id in the payload).
func orderID(e events.Event) uuid.UUID {
	var p struct {
		OrderID uuid.UUID `json:"sales_order_id"`
	}
	if json.Unmarshal(e.Payload, &p) == nil && p.OrderID != uuid.Nil {
		return p.OrderID
	}
	return e.AggregateID
}

// OnSalesOrderConfirmed creates pick tasks for what is still to deliver on a confirmed order, to
// the warehouse's first staging bin. Lines already covered by pick tasks (for example picks made by
// hand) are not picked again; what no bin holds is noted as short.
func (s *Service) OnSalesOrderConfirmed(ctx context.Context, e events.Event) error {
	order := orderID(e)
	return s.consume(ctx, e, ConsumerOrderPicks, companyOfRow("sales.sales_orders", order), func(ctx context.Context, tx pgx.Tx, c *consumption) error {
		var status string
		var warehouseID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT status, warehouse_id FROM sales.sales_orders WHERE id = $1`, order).Scan(&status, &warehouseID); err != nil {
			return err
		}
		if status != "confirmed" && status != "picking" && status != "partially_delivered" {
			c.note("order is " + status + ": nothing to pick")
			return nil
		}
		if ok, err := c.usesBins(ctx, tx, warehouseID); err != nil || !ok {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT l.id, l.item_id, l.qty - l.qty_delivered
			       - coalesce((SELECT sum(CASE WHEN t.status IN ('done','short') THEN t.qty_done ELSE t.qty END) FROM wms.tasks t
			                   WHERE t.task_type = 'pick' AND t.source_line_id = l.id AND t.status <> 'cancelled'), 0)
			FROM sales.sales_order_lines l JOIN inventory.items i ON i.id = l.item_id
			WHERE l.sales_order_id = $1 AND i.item_type NOT IN ('service', 'combo', 'digital', 'non_inventory')
			ORDER BY l.line_no`, order)
		if err != nil {
			return err
		}
		var lines []PickLine
		for rows.Next() {
			var l PickLine
			if err := rows.Scan(&l.LineID, &l.ItemID, &l.Qty); err != nil {
				rows.Close()
				return err
			}
			if l.Qty.IsPositive() {
				lines = append(lines, l)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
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
				Orders: []PickOrder{{SourceType: SourceSalesOrder, SourceID: order, Lines: lines}}})
			for _, sh := range plan.Shortages {
				c.note("line " + sh.LineID.String() + ": " + sh.Qty.String() + " short in bins")
			}
			return err
		})
		c.note(n)
		return err
	})
}

// OnSalesOrderCancelled cancels the open pick tasks of a cancelled order.
func (s *Service) OnSalesOrderCancelled(ctx context.Context, e events.Event) error {
	order := orderID(e)
	return s.consume(ctx, e, ConsumerOrderCancel, companyOfRow("sales.sales_orders", order), func(ctx context.Context, tx pgx.Tx, c *consumption) error {
		_, err := cancelOpenTasks(ctx, tx, `t.task_type = 'pick' AND t.source_type = $1 AND t.source_id = $2`, SourceSalesOrder, order)
		return err
	})
}

// ---------- transfers ----------

// OnTransferReceived creates putaway tasks for the lines of a transfer receipt that were received
// without a bin.
func (s *Service) OnTransferReceived(ctx context.Context, e events.Event) error {
	var payload struct {
		Receipt ReceiveTransferInput `json:"receipt"`
	}
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		return nil
	}
	return s.consume(ctx, e, ConsumerTransferPutaway, companyOfRow("inventory.transfers", e.AggregateID), func(ctx context.Context, tx pgx.Tx, c *consumption) error {
		var to uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT to_warehouse_id FROM inventory.transfers WHERE id = $1`, e.AggregateID).Scan(&to); err != nil {
			return err
		}
		if ok, err := c.usesBins(ctx, tx, to); err != nil || !ok {
			return err
		}
		for _, rl := range payload.Receipt.Lines {
			if rl.ToBinID != uuid.Nil || !rl.Qty.IsPositive() {
				continue
			}
			var item, lot uuid.UUID
			err := tx.QueryRow(ctx, `SELECT item_id, lot_id FROM inventory.transfer_lines WHERE id = $1 AND transfer_id = $2`, rl.LineID, e.AggregateID).Scan(&item, &lot)
			if err == pgx.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			if err := queuePutaway(ctx, tx, c, to, nil, SourceTransfer, e.AggregateID,
				PutawayLine{LineID: rl.LineID, ItemID: item, LotID: lot, Qty: rl.Qty, Qty2: rl.Qty2}, "line "+rl.LineID.String()); err != nil {
				return err
			}
		}
		return nil
	})
}
