package wms

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// SourceSalesOrder is the source type of the picks, cartons and shipments of a sales order.
const SourceSalesOrder = "sales.order"

// ShipmentDelivery is what a shipment of a sales order delivers, per order line and lot.
type ShipmentDelivery struct {
	CompanyID  uuid.UUID
	OrderID    uuid.UUID
	ShipmentID uuid.UUID
	ShipmentNo string
	Date       time.Time
	Lines      []ShipmentDeliveryLine
}

// ShipmentDeliveryLine is a quantity of one lot shipped on one sales order line.
type ShipmentDeliveryLine struct {
	OrderLineID uuid.UUID
	ItemID      uuid.UUID
	LotID       uuid.UUID
	Qty, Qty2   dec.Decimal
}

// DeliveryRef is the sales delivery a shipment posted.
type DeliveryRef struct {
	ID    uuid.UUID
	DocNo string
}

// Deliverer posts the sales delivery of a shipment in the shipment's transaction: stock leaves at
// cost (Dr COGS / Cr Inventory) for exactly the lots shipped. Its stock moves must set
// inventory.Move.BinsHandled, because the shipment has already taken the goods out of their
// staging bin.
type Deliverer interface {
	DeliverShipment(ctx context.Context, tx pgx.Tx, d ShipmentDelivery) (DeliveryRef, error)
}

// SalesDeliverer is the Deliverer of the HTTP API. It stays nil until the sales module exports a
// delivery that runs in the caller's transaction (sales.DeliverOrderTx); until then a shipment of a
// sales order ships the cartons and the delivery is posted in sales, as before.
var SalesDeliverer Deliverer

// deliveryLines spreads shipped quantities over the open lines of a sales order, in line order.
// Shipping more of an item than the order still has open is refused.
func deliveryLines(ctx context.Context, tx pgx.Tx, orderID uuid.UUID, shipped []PackLine) ([]ShipmentDeliveryLine, error) {
	type openLine struct {
		id, item uuid.UUID
		open     dec.Decimal
	}
	rows, err := tx.Query(ctx, `SELECT id, item_id, qty - qty_delivered FROM sales.sales_order_lines WHERE sales_order_id = $1 ORDER BY line_no`, orderID)
	if err != nil {
		return nil, err
	}
	var open []*openLine
	for rows.Next() {
		l := &openLine{}
		if err := rows.Scan(&l.id, &l.item, &l.open); err != nil {
			rows.Close()
			return nil, err
		}
		open = append(open, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(open) == 0 {
		return nil, apperr.NotFound("sales order")
	}
	var out []ShipmentDeliveryLine
	for _, s := range shipped {
		left, left2 := s.Qty, s.Qty2
		for _, l := range open {
			if !left.IsPositive() {
				break
			}
			if l.item != s.ItemID || !l.open.IsPositive() {
				continue
			}
			q, q2 := left, left2
			if l.open.LessThan(left) {
				q, q2 = l.open, dec.Qty(s.Qty2.Mul(l.open).Div(s.Qty))
			}
			out = append(out, ShipmentDeliveryLine{OrderLineID: l.id, ItemID: s.ItemID, LotID: s.LotID, Qty: q, Qty2: q2})
			l.open, left, left2 = l.open.Sub(q), left.Sub(q), left2.Sub(q2)
		}
		if left.IsPositive() {
			return nil, apperr.Conflict("ship_exceeds_order", "the cartons hold %s more of an item than the sales order has left to deliver", left.String())
		}
	}
	return out, nil
}
