package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Warehouse fulfilment time (doc 13 §3.3 wms.fulfillment_time): for each sales order of the range,
// when it was ordered, picked (the last pick task done, once none is open), packed (the last
// carton), shipped (the last shipment of its cartons) and delivered (proof of delivery of every
// shipment), and the hours between the steps.

// FulfillmentFilter selects the orders.
type FulfillmentFilter struct {
	CompanyID   uuid.UUID
	Range       Range
	WarehouseID uuid.UUID
	CustomerID  uuid.UUID
}

// FulfillmentRow is one sales order's way through the warehouse. A step not reached yet is nil.
type FulfillmentRow struct {
	Date         string       `json:"date"`
	OrderID      uuid.UUID    `json:"order_id"`
	DocNo        string       `json:"doc_no"`
	Status       string       `json:"status"`
	CustomerName string       `json:"customer_name"`
	Warehouse    string       `json:"warehouse"`
	OrderedAt    time.Time    `json:"ordered_at"`
	PickTasks    int64        `json:"pick_tasks"`
	PickedAt     *time.Time   `json:"picked_at"`
	Packages     int64        `json:"packages"`
	PackedAt     *time.Time   `json:"packed_at"`
	ShippedAt    *time.Time   `json:"shipped_at"`
	DeliveredAt  *time.Time   `json:"delivered_at"`
	PickHours    *dec.Decimal `json:"pick_hours"`    // ordered → picked
	PackHours    *dec.Decimal `json:"pack_hours"`    // picked → packed
	ShipHours    *dec.Decimal `json:"ship_hours"`    // packed → shipped
	DeliverHours *dec.Decimal `json:"deliver_hours"` // shipped → delivered
	TotalHours   *dec.Decimal `json:"total_hours"`   // ordered → shipped

	date time.Time
}

// FulfillmentTotals count the orders that reached each step and average the hours of each step
// over the orders that completed it.
type FulfillmentTotals struct {
	Orders          int64        `json:"orders"`
	Picked          int64        `json:"picked"`
	Packed          int64        `json:"packed"`
	Shipped         int64        `json:"shipped"`
	Delivered       int64        `json:"delivered"`
	AvgPickHours    *dec.Decimal `json:"avg_pick_hours"`
	AvgPackHours    *dec.Decimal `json:"avg_pack_hours"`
	AvgShipHours    *dec.Decimal `json:"avg_ship_hours"`
	AvgDeliverHours *dec.Decimal `json:"avg_deliver_hours"`
	AvgTotalHours   *dec.Decimal `json:"avg_total_hours"`
}

// The order's tasks and cartons are read through their source indexes (tasks_source_ix,
// packages_source_ix), the shipments by primary key from the cartons.
const fulfillmentFrom = `
	FROM sales.sales_orders o
	JOIN core.parties p ON p.id = o.customer_id
	JOIN core.warehouses w ON w.id = o.warehouse_id
	LEFT JOIN LATERAL (
		SELECT count(*) AS n,
		       CASE WHEN count(*) > 0 AND count(*) FILTER (WHERE t.status IN ('open', 'assigned', 'in_progress')) = 0 THEN max(t.done_at) END AS done_at
		FROM wms.tasks t
		WHERE t.source_type = 'sales.order' AND t.source_id = o.id AND t.task_type = 'pick' AND t.status <> 'cancelled') pk ON true
	LEFT JOIN LATERAL (
		SELECT count(*) AS n, max(k.created_at) AS packed_at,
		       CASE WHEN count(*) > 0 AND count(*) FILTER (WHERE s.id IS NULL) = 0 THEN max(s.dispatched_at) END AS shipped_at,
		       CASE WHEN count(*) > 0 AND count(*) FILTER (WHERE s.delivered_at IS NULL) = 0 THEN max(s.delivered_at) END AS delivered_at
		FROM wms.packages k
		LEFT JOIN wms.shipments s ON s.id = k.shipment_id AND s.status <> 'cancelled'
		WHERE k.source_type = 'sales.order' AND k.source_id = o.id AND k.status <> 'cancelled') cn ON true
	WHERE o.company_id = $1 AND o.doc_date >= $2 AND o.doc_date <= $3 AND o.status NOT IN ('draft', 'cancelled')
	  AND ($4::uuid IS NULL OR o.warehouse_id = $4) AND ($5::uuid IS NULL OR o.customer_id = $5) AND ($6::uuid[] IS NULL OR o.warehouse_id = ANY($6))`

const fulfillmentSQL = `
	SELECT o.doc_date, o.id, o.doc_no, o.status, p.name, w.name, o.created_at, pk.n, pk.done_at, cn.n, cn.packed_at, cn.shipped_at, cn.delivered_at` +
	fulfillmentFrom + `
	  AND (NOT $7 OR (o.doc_date, o.id) > ($8, $9))
	ORDER BY o.doc_date, o.id
	LIMIT $10`

// hoursAvg is the average of b − a in hours, to two places, over the rows that have both.
func hoursAvg(a, b string) string {
	return `round(avg(extract(epoch FROM (` + b + ` - ` + a + `))) / 3600, 2)`
}

var fulfillmentTotalsSQL = `
	SELECT count(*), count(pk.done_at), count(cn.packed_at), count(cn.shipped_at), count(cn.delivered_at), ` +
	hoursAvg("o.created_at", "pk.done_at") + `, ` + hoursAvg("pk.done_at", "cn.packed_at") + `, ` + hoursAvg("cn.packed_at", "cn.shipped_at") + `, ` +
	hoursAvg("cn.shipped_at", "cn.delivered_at") + `, ` + hoursAvg("o.created_at", "cn.shipped_at") + fulfillmentFrom

// hoursBetween is b − a in hours to two places, nil when either is missing.
func hoursBetween(a, b *time.Time) *dec.Decimal {
	if a == nil || b == nil {
		return nil
	}
	secs := dec.I(int64(b.Sub(*a) / time.Second))
	v := dec.Div(secs, dec.I(3600)).Round(2)
	return &v
}

// FulfillmentTime lists the sales orders of the range with the time each warehouse step took.
func (s *Service) FulfillmentTime(ctx context.Context, f FulfillmentFilter, pg PageReq) (Page[FulfillmentRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[FulfillmentRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[FulfillmentRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[FulfillmentRow]{}, err
	}
	base := []any{co, rg.From, rg.To, nullUUID(f.WarehouseID), nullUUID(f.CustomerID), scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, fulfillmentSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (FulfillmentRow, error) {
			var x FulfillmentRow
			err := r.Scan(&x.date, &x.OrderID, &x.DocNo, &x.Status, &x.CustomerName, &x.Warehouse, &x.OrderedAt, &x.PickTasks, &x.PickedAt, &x.Packages,
				&x.PackedAt, &x.ShippedAt, &x.DeliveredAt)
			x.Date = ymd(x.date)
			x.PickHours = hoursBetween(&x.OrderedAt, x.PickedAt)
			x.PackHours = hoursBetween(x.PickedAt, x.PackedAt)
			x.ShipHours = hoursBetween(x.PackedAt, x.ShippedAt)
			x.DeliverHours = hoursBetween(x.ShippedAt, x.DeliveredAt)
			x.TotalHours = hoursBetween(&x.OrderedAt, x.ShippedAt)
			return x, err
		},
		func(x FulfillmentRow) any { return dateCursor{D: x.date, ID: x.OrderID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t FulfillmentTotals
			err := tx.QueryRow(ctx, fulfillmentTotalsSQL, base...).Scan(&t.Orders, &t.Picked, &t.Packed, &t.Shipped, &t.Delivered,
				&t.AvgPickHours, &t.AvgPackHours, &t.AvgShipHours, &t.AvgDeliverHours, &t.AvgTotalHours)
			return t, err
		})
}

func init() {
	register(listReport{ID: "wms.fulfillment_time", Title: "Fulfilment time", Permission: PermWMS,
		Header: []string{"Date", "Order", "Status", "Customer", "Warehouse", "Ordered at", "Pick tasks", "Picked at", "Cartons", "Packed at", "Shipped at",
			"Delivered at", "Pick hours", "Pack hours", "Ship hours", "Deliver hours", "Order to ship hours"}},
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[FulfillmentRow], error) {
			var f FulfillmentFilter
			var err error
			if f.Range, err = p.rangeOf(); err != nil {
				return Page[FulfillmentRow]{}, err
			}
			if err = p.uuids([]string{"warehouse_id", "customer_id"}, &f.WarehouseID, &f.CustomerID); err != nil {
				return Page[FulfillmentRow]{}, err
			}
			return s.FulfillmentTime(ctx, f, pg)
		},
		func(x FulfillmentRow) []string {
			return []string{x.Date, x.DocNo, x.Status, x.CustomerName, x.Warehouse, tstr(&x.OrderedAt), i64(x.PickTasks), tstr(x.PickedAt), i64(x.Packages),
				tstr(x.PackedAt), tstr(x.ShippedAt), tstr(x.DeliveredAt), dp(x.PickHours), dp(x.PackHours), dp(x.ShipHours), dp(x.DeliverHours),
				dp(x.TotalHours)}
		})
	describe("wms.fulfillment_time", toDoc("sales.sales_order", "order_id"), "range", "from", "to", "warehouse_id", "customer_id")
}
