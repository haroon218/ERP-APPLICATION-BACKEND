package wms

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// What a sales order still has to pick. Every way to plan a pick for an order (the consumer of
// sales.order.confirmed, POST /wms/picks, cross-docking) goes through planOrderPicks with the order
// locked, so the picks of an order never add up to more than it can still deliver, whichever came
// first. Shipping spreads cartons over the order's lines by item, so the limit is per item.
//
//	left = ordered - delivered - on its way
//	on its way = open pick tasks + goods picked and not shipped yet
//
// Goods picked and then shipped are delivered: they count once. Goods that a delivery posted in
// Sales took out of the staging bin are no longer there to be shipped, so of the picked goods no
// more counts than the staging bins still hold.

// orderLine is a sales order line with what is left to pick on it.
type orderLine struct {
	id, item uuid.UUID
	itemType string
	left     dec.Decimal
}

// orderLeft returns the lines of a sales order in line order with what each has left to pick. Picks
// that name a line count on that line first; the others fill the lines of their item in order. The
// caller holds the lock on the order row.
func orderLeft(ctx context.Context, tx pgx.Tx, orderID uuid.UUID) ([]*orderLine, error) {
	rows, err := tx.Query(ctx, `
		SELECT l.id, l.item_id, i.item_type, l.qty - l.qty_delivered
		FROM sales.sales_order_lines l JOIN inventory.items i ON i.id = l.item_id
		WHERE l.sales_order_id = $1 ORDER BY l.line_no`, orderID)
	if err != nil {
		return nil, err
	}
	var lines []*orderLine
	byID := map[uuid.UUID]*orderLine{}
	for rows.Next() {
		l := &orderLine{}
		if err := rows.Scan(&l.id, &l.item, &l.itemType, &l.left); err != nil {
			rows.Close()
			return nil, err
		}
		if l.left.IsNegative() {
			l.left = dec.Zero
		}
		lines = append(lines, l)
		byID[l.id] = l
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// On its way, per item. Cartons shipped without a sales delivery (nothing posted it) stay on
	// their way: the order still shows the goods as undelivered.
	way := map[uuid.UUID]dec.Decimal{}
	rows, err = tx.Query(ctx, `
		WITH picks AS (
			SELECT item_id, lot_id, to_bin_id, qty_done,
			       CASE WHEN status IN ('open','assigned','in_progress') THEN qty - qty_done ELSE 0 END AS qty_open
			FROM wms.tasks WHERE source_id = $1 AND task_type = 'pick' AND status <> 'cancelled'),
		shipped AS (
			SELECT pl.item_id, sum(pl.qty) AS qty, coalesce(sum(pl.qty) FILTER (WHERE s.delivery_id IS NULL), 0) AS undelivered
			FROM wms.packages p JOIN wms.package_lines pl ON pl.package_id = p.id LEFT JOIN wms.shipments s ON s.id = p.shipment_id
			WHERE p.source_id = $1 AND p.status = 'shipped' GROUP BY pl.item_id),
		staged AS (
			SELECT b.item_id, sum(b.qty) AS qty FROM wms.bin_stock b
			WHERE b.state = 'available' AND (b.bin_id, b.item_id, b.lot_id) IN (SELECT to_bin_id, item_id, lot_id FROM picks)
			GROUP BY b.item_id)
		SELECT p.item_id,
		       sum(p.qty_open) + coalesce(max(s.undelivered), 0)
		       + greatest(least(sum(p.qty_done) - coalesce(max(s.qty), 0),
		                        CASE WHEN bool_or(p.to_bin_id IS NULL) THEN NULL ELSE coalesce(max(g.qty), 0) END), 0)
		FROM picks p LEFT JOIN shipped s ON s.item_id = p.item_id LEFT JOIN staged g ON g.item_id = p.item_id
		GROUP BY p.item_id`, orderID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var item uuid.UUID
		var q dec.Decimal
		if err := rows.Scan(&item, &q); err != nil {
			rows.Close()
			return nil, err
		}
		way[item] = q
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	take := func(l *orderLine, most dec.Decimal) {
		q := decimal.Min(most, decimal.Min(l.left, way[l.item]))
		if q.IsPositive() {
			l.left, way[l.item] = l.left.Sub(q), way[l.item].Sub(q)
		}
	}
	rows, err = tx.Query(ctx, `
		SELECT source_line_id, sum(CASE WHEN status IN ('done','short') THEN qty_done ELSE qty END) FROM wms.tasks
		WHERE source_id = $1 AND task_type = 'pick' AND status <> 'cancelled' AND source_line_id IS NOT NULL
		GROUP BY source_line_id ORDER BY source_line_id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var line uuid.UUID
		var q dec.Decimal
		if err := rows.Scan(&line, &q); err != nil {
			return nil, err
		}
		if l := byID[line]; l != nil {
			take(l, q)
		}
	}
	for _, l := range lines {
		take(l, l.left)
	}
	return lines, rows.Err()
}

// planOrderPicks checks the picks asked for a sales order against what the order has left and
// returns them with the order line each serves; a request that names no line is spread over the
// lines of its item. Demand of another kind (a kit, a work order, a document outside this system)
// is returned as it came. The order row stays locked until the transaction ends.
func planOrderPicks(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID, o PickOrder) (PickOrder, error) {
	var docNo, status string
	var company, warehouse uuid.UUID
	err := tx.QueryRow(ctx, `SELECT doc_no, status, company_id, warehouse_id FROM sales.sales_orders WHERE id = $1 FOR UPDATE`, o.SourceID).
		Scan(&docNo, &status, &company, &warehouse)
	if err == pgx.ErrNoRows {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	if company != companyID {
		return o, apperr.NotFound("sales order")
	}
	if warehouse != warehouseID {
		return o, apperr.Validation("wrong_warehouse", "sales order %s is delivered from another warehouse", docNo)
	}
	switch status {
	case "draft", "on_hold", "cancelled", "closed":
		return o, apperr.Conflict("order_not_open", "sales order %s is %s: nothing can be picked for it", docNo, status)
	}
	lines, err := orderLeft(ctx, tx, o.SourceID)
	if err != nil {
		return o, err
	}
	out := PickOrder{SourceType: SourceSalesOrder, SourceID: o.SourceID}
	for i, p := range o.Lines {
		if !p.Qty.IsPositive() {
			return o, apperr.Validation("bad_qty", "line %d: quantity must be greater than zero", i+1)
		}
		var serve []*orderLine
		left, onOrder := dec.Zero, false
		for _, l := range lines {
			if p.LineID != uuid.Nil && p.LineID != l.id {
				continue
			}
			if l.item != p.ItemID {
				continue
			}
			onOrder = true
			serve, left = append(serve, l), left.Add(l.left)
		}
		if !onOrder {
			if p.LineID != uuid.Nil {
				return o, apperr.Validation("line_not_found", "line %d is not a line of sales order %s for this item", i+1, docNo)
			}
			return o, apperr.Validation("item_not_on_order", "line %d: this item is not on sales order %s", i+1, docNo)
		}
		if p.Qty.GreaterThan(left) {
			return o, apperr.Conflict("pick_exceeds_order", "line %d: sales order %s has only %s of this item left to pick, not %s", i+1, docNo, left.String(), p.Qty.String())
		}
		need := p.Qty
		for _, l := range serve {
			q := decimal.Min(need, l.left)
			if !q.IsPositive() {
				continue
			}
			l.left, need = l.left.Sub(q), need.Sub(q)
			out.Lines = append(out.Lines, PickLine{LineID: l.id, ItemID: p.ItemID, LotID: p.LotID, Qty: q})
		}
	}
	return out, nil
}
