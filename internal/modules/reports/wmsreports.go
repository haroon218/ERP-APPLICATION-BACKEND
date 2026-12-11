package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Warehouse reports of doc 13 §3.3. They read the WMS tables; quantities are in base units.

// WMSFilter is the common filter of the warehouse reports.
type WMSFilter struct {
	CompanyID   uuid.UUID
	Range       Range
	WarehouseID uuid.UUID
}

// ---------------------------------------------------------------------------------------------
// Inbound and outbound volume per day

// InOutRow is one day of receiving and dispatch.
type InOutRow struct {
	Date      string      `json:"date"`
	Receipts  int64       `json:"receipts"`
	LinesIn   int64       `json:"lines_in"`
	QtyIn     dec.Decimal `json:"qty_in"`
	Shipments int64       `json:"shipments"`
	LinesOut  int64       `json:"lines_out"`
	QtyOut    dec.Decimal `json:"qty_out"`

	date time.Time
}

// InOutTotals sum the range.
type InOutTotals struct {
	Receipts  int64       `json:"receipts"`
	LinesIn   int64       `json:"lines_in"`
	QtyIn     dec.Decimal `json:"qty_in"`
	Shipments int64       `json:"shipments"`
	LinesOut  int64       `json:"lines_out"`
	QtyOut    dec.Decimal `json:"qty_out"`
}

// Receipts are goods receipt notes that posted (not drafts or cancelled ones); dispatch is the
// shipments that left, with the lines of their packages.
const inOutSQL = `
	WITH inb AS (
		SELECT g.doc_date AS d, count(DISTINCT g.id) AS receipts, count(gl.id) AS lines, coalesce(sum(gl.qty), 0) AS qty
		FROM purchase.grns g JOIN purchase.grn_lines gl ON gl.grn_id = g.id
		WHERE g.company_id = $1 AND g.doc_date >= $2 AND g.doc_date <= $3 AND g.status NOT IN ('draft', 'cancelled')
		  AND ($4::uuid IS NULL OR g.warehouse_id = $4) AND ($5::uuid[] IS NULL OR g.warehouse_id = ANY($5))
		GROUP BY g.doc_date),
	outb AS (
		SELECT s.doc_date AS d, count(DISTINCT s.id) AS shipments, count(pl.item_id) AS lines, coalesce(sum(pl.qty), 0) AS qty
		FROM wms.shipments s
		LEFT JOIN wms.packages p ON p.shipment_id = s.id
		LEFT JOIN wms.package_lines pl ON pl.package_id = p.id
		WHERE s.company_id = $1 AND s.doc_date >= $2 AND s.doc_date <= $3 AND s.status <> 'cancelled'
		  AND ($4::uuid IS NULL OR s.warehouse_id = $4) AND ($5::uuid[] IS NULL OR s.warehouse_id = ANY($5))
		GROUP BY s.doc_date),
	x AS (
		SELECT coalesce(inb.d, outb.d) AS d, coalesce(inb.receipts, 0) AS receipts, coalesce(inb.lines, 0) AS lines_in,
		       coalesce(inb.qty, 0) AS qty_in, coalesce(outb.shipments, 0) AS shipments, coalesce(outb.lines, 0) AS lines_out,
		       coalesce(outb.qty, 0) AS qty_out
		FROM inb FULL JOIN outb ON outb.d = inb.d)
	SELECT d, receipts, lines_in, qty_in, shipments, lines_out, qty_out,
	       sum(receipts) OVER (), sum(lines_in) OVER (), sum(qty_in) OVER (), sum(shipments) OVER (), sum(lines_out) OVER (), sum(qty_out) OVER ()
	FROM x
	WHERE NOT $6 OR d > $7
	ORDER BY d
	LIMIT $8`

// InboundOutbound lists receiving and dispatch volume per day.
func (s *Service) InboundOutbound(ctx context.Context, f WMSFilter, pg PageReq) (Page[InOutRow], error) {
	var out Page[InOutRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return out, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	var t InOutTotals
	var r1, l1, s1, l2 dec.Decimal
	out, err = listQuery(ctx, s, pg, inOutSQL, []any{co, rg.From, rg.To, nullUUID(f.WarehouseID), scopeWarehouses(ctx), after, cur.D},
		func(r pgx.CollectableRow) (InOutRow, error) {
			var x InOutRow
			err := r.Scan(&x.date, &x.Receipts, &x.LinesIn, &x.QtyIn, &x.Shipments, &x.LinesOut, &x.QtyOut, &r1, &l1, &t.QtyIn, &s1, &l2, &t.QtyOut)
			x.Date = ymd(x.date)
			return x, err
		},
		func(x InOutRow) any { return dateCursor{D: x.date} }, nil)
	if err != nil || after {
		return out, err
	}
	t.Receipts, t.LinesIn, t.Shipments, t.LinesOut = r1.IntPart(), l1.IntPart(), s1.IntPart(), l2.IntPart()
	out.Totals = t
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Productivity per worker

// ProductivityFilter selects tasks done in the range (by the time they were finished).
type ProductivityFilter struct {
	CompanyID   uuid.UUID
	Range       Range
	WarehouseID uuid.UUID
	WorkerID    uuid.UUID
	TaskType    string
}

// ProductivityRow is one worker's finished tasks of one type.
type ProductivityRow struct {
	WorkerID   uuid.UUID    `json:"worker_id"`
	WorkerName string       `json:"worker_name"`
	TaskType   string       `json:"task_type"`
	Tasks      int64        `json:"tasks"`
	Short      int64        `json:"short"`
	Qty        dec.Decimal  `json:"qty"`
	AvgMinutes *dec.Decimal `json:"avg_minutes"`
}

// A task's time runs from when it was started (or created, for tasks confirmed without a start)
// to when it was done.
const productivitySQL = `
	SELECT t.done_by, coalesce(u.full_name, ''), t.task_type, count(*), count(*) FILTER (WHERE t.status = 'short'),
	       coalesce(sum(t.qty_done), 0),
	       round(avg(extract(epoch FROM t.done_at - coalesce(t.started_at, t.created_at)) / 60)::numeric, 1)
	FROM wms.tasks t
	LEFT JOIN core.users u ON u.id = t.done_by
	WHERE t.company_id = $1 AND t.done_at >= $2 AND t.done_at < $3 AND t.done_by IS NOT NULL AND t.status IN ('done', 'short')
	  AND ($4::uuid IS NULL OR t.warehouse_id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5))
	  AND ($6::uuid IS NULL OR t.done_by = $6) AND ($7 = '' OR t.task_type = $7)
	GROUP BY t.done_by, u.full_name, t.task_type
	HAVING NOT $8 OR (coalesce(u.full_name, ''), t.done_by, t.task_type) > ($9, $10, $11)
	ORDER BY 2, 1, 3
	LIMIT $12`

// Productivity counts the tasks each worker finished, with quantity and average time.
func (s *Service) Productivity(ctx context.Context, f ProductivityFilter, pg PageReq) (Page[ProductivityRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[ProductivityRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[ProductivityRow]{}, err
	}
	var cur groupCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[ProductivityRow]{}, err
	}
	return listQuery(ctx, s, pg, productivitySQL,
		[]any{co, rg.From, endOfDay(rg.To), nullUUID(f.WarehouseID), scopeWarehouses(ctx), nullUUID(f.WorkerID), f.TaskType, after, cur.N, cur.ID, cur.K},
		func(r pgx.CollectableRow) (ProductivityRow, error) {
			var x ProductivityRow
			err := r.Scan(&x.WorkerID, &x.WorkerName, &x.TaskType, &x.Tasks, &x.Short, &x.Qty, &x.AvgMinutes)
			return x, err
		},
		func(x ProductivityRow) any { return groupCursor{x.WorkerName, x.WorkerID, x.TaskType} }, nil)
}

// ---------------------------------------------------------------------------------------------
// Putaway pending

// PutawayPendingFilter selects open putaway tasks.
type PutawayPendingFilter struct {
	CompanyID   uuid.UUID
	WarehouseID uuid.UUID
	ItemID      uuid.UUID
}

// PutawayPendingRow is received stock still waiting to be put away.
type PutawayPendingRow struct {
	TaskID        uuid.UUID   `json:"task_id"`
	CreatedAt     time.Time   `json:"created_at"`
	WaitingHours  dec.Decimal `json:"waiting_hours"`
	Status        string      `json:"status"`
	WarehouseCode string      `json:"warehouse_code"`
	ItemID        uuid.UUID   `json:"item_id"`
	ItemCode      string      `json:"item_code"`
	ItemName      string      `json:"item_name"`
	LotNo         *string     `json:"lot_no"`
	Qty           dec.Decimal `json:"qty"`
	Uom           string      `json:"uom"`
	FromBin       *string     `json:"from_bin"`
	SuggestedBin  *string     `json:"suggested_bin"`
	AssignedTo    *string     `json:"assigned_to"`
	SourceType    *string     `json:"source_type"`
	SourceID      *uuid.UUID  `json:"source_id"`
}

// PutawayPendingTotals count what waits.
type PutawayPendingTotals struct {
	Tasks           int64        `json:"tasks"`
	OldestWaitHours *dec.Decimal `json:"oldest_wait_hours"`
}

const putawayWhere = `
	WHERE t.company_id = $1 AND t.task_type = 'putaway' AND t.status IN ('open', 'assigned', 'in_progress')
	  AND ($2::uuid IS NULL OR t.warehouse_id = $2) AND ($3::uuid[] IS NULL OR t.warehouse_id = ANY($3))
	  AND ($4::uuid IS NULL OR t.item_id = $4)`

const putawayPendingSQL = `
	SELECT t.id, t.created_at, round((extract(epoch FROM now() - t.created_at) / 3600)::numeric, 1), t.status, w.code,
	       i.id, i.code, i.name, CASE WHEN t.lot_id <> ` + nilLot + ` THEN lt.lot_no END, t.qty - t.qty_done, u.code,
	       fb.code, sb.code, au.full_name, t.source_type, t.source_id
	FROM wms.tasks t
	JOIN core.warehouses w ON w.id = t.warehouse_id
	JOIN inventory.items i ON i.id = t.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN inventory.lots lt ON lt.id = t.lot_id
	LEFT JOIN wms.bins fb ON fb.id = t.from_bin_id
	LEFT JOIN wms.bins sb ON sb.id = coalesce(t.to_bin_id, t.suggested_bin_id)
	LEFT JOIN core.users au ON au.id = t.assigned_to` + putawayWhere + `
	  AND (NOT $5 OR (t.created_at, t.id) > ($6, $7))
	ORDER BY t.created_at, t.id
	LIMIT $8`

// PutawayPending lists received stock not yet put away, oldest first.
func (s *Service) PutawayPending(ctx context.Context, f PutawayPendingFilter, pg PageReq) (Page[PutawayPendingRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[PutawayPendingRow]{}, err
	}
	var cur eventCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PutawayPendingRow]{}, err
	}
	base := []any{co, nullUUID(f.WarehouseID), scopeWarehouses(ctx), nullUUID(f.ItemID)}
	return listQuery(ctx, s, pg, putawayPendingSQL, append(append([]any{}, base...), after, cur.T, cur.ID),
		func(r pgx.CollectableRow) (PutawayPendingRow, error) {
			var x PutawayPendingRow
			err := r.Scan(&x.TaskID, &x.CreatedAt, &x.WaitingHours, &x.Status, &x.WarehouseCode, &x.ItemID, &x.ItemCode, &x.ItemName, &x.LotNo,
				&x.Qty, &x.Uom, &x.FromBin, &x.SuggestedBin, &x.AssignedTo, &x.SourceType, &x.SourceID)
			return x, err
		},
		func(x PutawayPendingRow) any { return eventCursor{T: x.CreatedAt, ID: x.TaskID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t PutawayPendingTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), round((extract(epoch FROM now() - min(t.created_at)) / 3600)::numeric, 1)
				FROM wms.tasks t`+putawayWhere, base...).Scan(&t.Tasks, &t.OldestWaitHours)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Bin utilization

// BinUtilizationFilter selects bins: of a warehouse, under a zone (any node of the location tree)
// and of a bin type.
type BinUtilizationFilter struct {
	CompanyID   uuid.UUID
	WarehouseID uuid.UUID
	ZoneID      uuid.UUID
	BinType     string
}

// BinUtilizationRow is how full one bin is.
type BinUtilizationRow struct {
	BinID          uuid.UUID    `json:"bin_id"`
	WarehouseCode  string       `json:"warehouse_code"`
	Code           string       `json:"code"`
	Path           string       `json:"path"`
	BinType        string       `json:"bin_type"`
	Frozen         bool         `json:"frozen"`
	Items          int64        `json:"items"`
	CapacityQty    *dec.Decimal `json:"capacity_qty"`
	UsedQty        dec.Decimal  `json:"used_qty"`
	UsedQtyPct     *dec.Decimal `json:"used_qty_pct"`
	CapacityWeight *dec.Decimal `json:"capacity_weight"`
	UsedWeight     dec.Decimal  `json:"used_weight"`
	UsedWeightPct  *dec.Decimal `json:"used_weight_pct"`
}

// BinUtilizationTotals count bins in use.
type BinUtilizationTotals struct {
	Bins      int64 `json:"bins"`
	BinsInUse int64 `json:"bins_in_use"`
	Empty     int64 `json:"empty"`
	Full      int64 `json:"full"` // at or over a capacity
}

type binCursor struct {
	W  string    `json:"w"`
	P  string    `json:"p"`
	ID uuid.UUID `json:"i"`
}

// Used quantity is the bin stock in every state; used weight is that quantity times the item weight.
const binUtilizationSQL = `
	WITH b AS (
		SELECT b.id, w.code AS wcode, b.code, b.path, b.bin_type, b.frozen, b.capacity_qty, b.capacity_weight,
		       coalesce(s.items, 0) AS items, coalesce(s.qty, 0) AS qty, coalesce(s.weight, 0) AS weight
		FROM wms.bins b
		JOIN core.warehouses w ON w.id = b.warehouse_id
		LEFT JOIN LATERAL (
			SELECT count(DISTINCT bs.item_id) AS items, sum(bs.qty) AS qty, sum(bs.qty * coalesce(i.weight, 0)) AS weight
			FROM wms.bin_stock bs JOIN inventory.items i ON i.id = bs.item_id
			WHERE bs.bin_id = b.id AND bs.qty > 0) s ON true
		WHERE b.company_id = $1 AND b.level = 'bin' AND b.deleted_at IS NULL
		  AND ($2::uuid IS NULL OR b.warehouse_id = $2) AND ($3::uuid[] IS NULL OR b.warehouse_id = ANY($3))
		  AND ($4::uuid IS NULL OR b.path LIKE (SELECT z.path FROM wms.bins z WHERE z.id = $4 AND z.company_id = $1) || '%')
		  AND ($5 = '' OR b.bin_type = $5))
	SELECT id, wcode, code, path, bin_type, frozen, items, capacity_qty, qty, capacity_weight, weight,
	       count(*) OVER (), count(*) FILTER (WHERE qty > 0) OVER (),
	       count(*) FILTER (WHERE (capacity_qty IS NOT NULL AND qty >= capacity_qty) OR (capacity_weight IS NOT NULL AND weight >= capacity_weight)) OVER ()
	FROM b
	WHERE NOT $6 OR (wcode, path, id) > ($7, $8, $9)
	ORDER BY wcode, path, id
	LIMIT $10`

// BinUtilization shows the used quantity and weight of every bin against its capacity.
func (s *Service) BinUtilization(ctx context.Context, f BinUtilizationFilter, pg PageReq) (Page[BinUtilizationRow], error) {
	var out Page[BinUtilizationRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	var cur binCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	var t BinUtilizationTotals
	out, err = listQuery(ctx, s, pg, binUtilizationSQL,
		[]any{co, nullUUID(f.WarehouseID), scopeWarehouses(ctx), nullUUID(f.ZoneID), f.BinType, after, cur.W, cur.P, cur.ID},
		func(r pgx.CollectableRow) (BinUtilizationRow, error) {
			var x BinUtilizationRow
			if err := r.Scan(&x.BinID, &x.WarehouseCode, &x.Code, &x.Path, &x.BinType, &x.Frozen, &x.Items, &x.CapacityQty, &x.UsedQty,
				&x.CapacityWeight, &x.UsedWeight, &t.Bins, &t.BinsInUse, &t.Full); err != nil {
				return x, err
			}
			if x.CapacityQty != nil {
				x.UsedQtyPct = pctOf(x.UsedQty, *x.CapacityQty)
			}
			if x.CapacityWeight != nil {
				x.UsedWeightPct = pctOf(x.UsedWeight, *x.CapacityWeight)
			}
			return x, nil
		},
		func(x BinUtilizationRow) any { return binCursor{x.WarehouseCode, x.Path, x.BinID} }, nil)
	if err != nil || after {
		return out, err
	}
	t.Empty = t.Bins - t.BinsInUse
	out.Totals = t
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Count variance

// CountVarianceFilter selects count lines: of one count, or of the counts dated in the range.
type CountVarianceFilter struct {
	CompanyID    uuid.UUID
	CountID      uuid.UUID
	Range        Range
	WarehouseID  uuid.UUID
	OnlyVariance bool
}

// CountVarianceRow is one counted line.
type CountVarianceRow struct {
	Date          string       `json:"date"`
	CountID       uuid.UUID    `json:"count_id"`
	DocNo         string       `json:"doc_no"`
	CountStatus   string       `json:"count_status"`
	LineNo        int          `json:"line_no"`
	BinCode       *string      `json:"bin_code"`
	ItemID        uuid.UUID    `json:"item_id"`
	ItemCode      string       `json:"item_code"`
	ItemName      string       `json:"item_name"`
	LotNo         *string      `json:"lot_no"`
	SystemQty     dec.Decimal  `json:"system_qty"`
	CountedQty    *dec.Decimal `json:"counted_qty"` // the recount when there was one
	Variance      dec.Decimal  `json:"variance"`
	VarianceValue *dec.Decimal `json:"variance_value"`
	LineStatus    string       `json:"line_status"`

	date time.Time
}

// CountVarianceTotals sum the variances.
type CountVarianceTotals struct {
	Lines     int64        `json:"lines"`
	GainValue *dec.Decimal `json:"gain_value"`
	LossValue *dec.Decimal `json:"loss_value"`
}

const countVarianceWhere = `
	WHERE c.company_id = $1 AND (($2::uuid IS NULL AND c.doc_date >= $3 AND c.doc_date <= $4) OR c.id = $2)
	  AND ($5::uuid IS NULL OR c.warehouse_id = $5) AND ($6::uuid[] IS NULL OR c.warehouse_id = ANY($6))
	  AND c.status <> 'cancelled' AND (NOT $7 OR l.variance <> 0)`

const countVarianceSQL = `
	SELECT c.doc_date, c.id, c.doc_no, c.status, l.line_no, b.code, i.id, i.code, i.name,
	       CASE WHEN l.lot_id <> ` + nilLot + ` THEN lt.lot_no END, l.system_qty, coalesce(l.recount_qty, l.counted_qty),
	       coalesce(l.variance, 0), l.variance_value, l.status
	FROM wms.counts c
	JOIN wms.count_lines l ON l.count_id = c.id
	JOIN inventory.items i ON i.id = l.item_id
	LEFT JOIN wms.bins b ON b.id = l.bin_id
	LEFT JOIN inventory.lots lt ON lt.id = l.lot_id` + countVarianceWhere + `
	  AND (NOT $8 OR (c.doc_date, c.id, l.line_no) > ($9, $10, $11))
	ORDER BY c.doc_date, c.id, l.line_no
	LIMIT $12`

// CountVariance lists cycle count lines with the difference found and its value (set when the
// count is posted).
func (s *Service) CountVariance(ctx context.Context, f CountVarianceFilter, pg PageReq) (Page[CountVarianceRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[CountVarianceRow]{}, err
	}
	rg := f.Range
	if f.CountID == uuid.Nil {
		if rg, err = defaultRange(f.Range); err != nil {
			return Page[CountVarianceRow]{}, err
		}
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[CountVarianceRow]{}, err
	}
	showCost := costVisible(ctx)
	base := []any{co, nullUUID(f.CountID), rg.From, rg.To, nullUUID(f.WarehouseID), scopeWarehouses(ctx), f.OnlyVariance}
	return listQuery(ctx, s, pg, countVarianceSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (CountVarianceRow, error) {
			var x CountVarianceRow
			var value *dec.Decimal
			if err := r.Scan(&x.date, &x.CountID, &x.DocNo, &x.CountStatus, &x.LineNo, &x.BinCode, &x.ItemID, &x.ItemCode, &x.ItemName,
				&x.LotNo, &x.SystemQty, &x.CountedQty, &x.Variance, &value, &x.LineStatus); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			if showCost {
				x.VarianceValue = value
			}
			return x, nil
		},
		func(x CountVarianceRow) any { return dateCursor{x.date, x.CountID, x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t CountVarianceTotals
			var gain, loss dec.Decimal
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(l.variance_value) FILTER (WHERE l.variance_value > 0), 0),
				       coalesce(-sum(l.variance_value) FILTER (WHERE l.variance_value < 0), 0)
				FROM wms.counts c JOIN wms.count_lines l ON l.count_id = c.id`+countVarianceWhere, base...).Scan(&t.Lines, &gain, &loss)
			t.GainValue, t.LossValue = costOnly(ctx, gain), costOnly(ctx, loss)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Dispatch

// DispatchFilter selects shipments.
type DispatchFilter struct {
	CompanyID   uuid.UUID
	Range       Range
	WarehouseID uuid.UUID
	Carrier     string
	Status      string
}

// DispatchRow is one shipment.
type DispatchRow struct {
	Date         string       `json:"date"`
	ShipmentID   uuid.UUID    `json:"shipment_id"`
	DocNo        string       `json:"doc_no"`
	Status       string       `json:"status"`
	Carrier      *string      `json:"carrier"`
	VehicleNo    *string      `json:"vehicle_no"`
	TrackingNo   *string      `json:"tracking_no"`
	SourceType   *string      `json:"source_type"`
	SourceID     *uuid.UUID   `json:"source_id"`
	Packages     int64        `json:"packages"`
	Weight       *dec.Decimal `json:"weight"`
	DispatchedAt *time.Time   `json:"dispatched_at"`
	DeliveredAt  *time.Time   `json:"delivered_at"`
	PODRef       *string      `json:"pod_ref"`
	ReceivedBy   *string      `json:"received_by"`

	date time.Time
}

// DispatchTotals sum the shipments.
type DispatchTotals struct {
	Shipments int64       `json:"shipments"`
	Delivered int64       `json:"delivered"`
	Packages  int64       `json:"packages"`
	Weight    dec.Decimal `json:"weight"`
}

const dispatchWhere = `
	WHERE s.company_id = $1 AND s.doc_date >= $2 AND s.doc_date <= $3
	  AND ($4::uuid IS NULL OR s.warehouse_id = $4) AND ($5::uuid[] IS NULL OR s.warehouse_id = ANY($5))
	  AND ($6 = '' OR s.carrier ILIKE $6) AND ($7 = '' OR s.status = $7)`

const dispatchSQL = `
	SELECT s.doc_date, s.id, s.doc_no, s.status, s.carrier, s.vehicle_no, s.tracking_no, s.source_type, s.source_id,
	       coalesce(p.n, 0), p.weight, s.dispatched_at, s.delivered_at, s.pod_ref, s.received_by
	FROM wms.shipments s
	LEFT JOIN LATERAL (SELECT count(*) AS n, sum(weight) AS weight FROM wms.packages WHERE shipment_id = s.id) p ON true` + dispatchWhere + `
	  AND (NOT $8 OR (s.doc_date, s.id) > ($9, $10))
	ORDER BY s.doc_date, s.id
	LIMIT $11`

// Dispatch lists shipments with carrier, packages, weight and proof of delivery.
func (s *Service) Dispatch(ctx context.Context, f DispatchFilter, pg PageReq) (Page[DispatchRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[DispatchRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[DispatchRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[DispatchRow]{}, err
	}
	base := []any{co, rg.From, rg.To, nullUUID(f.WarehouseID), scopeWarehouses(ctx), escapeLike(f.Carrier), f.Status}
	return listQuery(ctx, s, pg, dispatchSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (DispatchRow, error) {
			var x DispatchRow
			err := r.Scan(&x.date, &x.ShipmentID, &x.DocNo, &x.Status, &x.Carrier, &x.VehicleNo, &x.TrackingNo, &x.SourceType, &x.SourceID,
				&x.Packages, &x.Weight, &x.DispatchedAt, &x.DeliveredAt, &x.PODRef, &x.ReceivedBy)
			x.Date = ymd(x.date)
			return x, err
		},
		func(x DispatchRow) any { return dateCursor{D: x.date, ID: x.ShipmentID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t DispatchTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), count(*) FILTER (WHERE s.status = 'delivered'),
				       coalesce(sum((SELECT count(*) FROM wms.packages p WHERE p.shipment_id = s.id)), 0)::bigint,
				       coalesce(sum((SELECT sum(p.weight) FROM wms.packages p WHERE p.shipment_id = s.id)), 0)
				FROM wms.shipments s`+dispatchWhere, base...).Scan(&t.Shipments, &t.Delivered, &t.Packages, &t.Weight)
			return t, err
		})
}
