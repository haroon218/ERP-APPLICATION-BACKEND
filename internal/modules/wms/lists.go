package wms

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Lists are keyset-paginated, newest first: ids are UUIDv7, so id DESC is creation order. A page
// asks for the rows with an id below After (the last id of the previous page).

// Page sizes.
const (
	DefaultPageSize = 50
	MaxPageSize     = 200
)

// ListFilter selects one page of a list. Fields that do not apply to a list are ignored.
type ListFilter struct {
	CompanyID   uuid.UUID
	WarehouseID uuid.UUID // optional; for transfers, either end
	Status      string    // optional
	Type        string    // tasks: task_type
	AssignedTo  uuid.UUID // tasks
	After       uuid.UUID // keyset position: uuid.Nil = first page
	Limit       int       // default DefaultPageSize, at most MaxPageSize
}

// ASNRow is one line of the ASN list.
type ASNRow struct {
	ID           uuid.UUID  `json:"id"`
	DocNo        string     `json:"doc_no"`
	DocDate      time.Time  `json:"doc_date"`
	WarehouseID  uuid.UUID  `json:"warehouse_id"`
	VendorID     *uuid.UUID `json:"vendor_id"`
	ExpectedDate *time.Time `json:"expected_date"`
	Status       string     `json:"status"`
	SourceType   string     `json:"source_type"`
	SourceID     *uuid.UUID `json:"source_id"`
}

// ShipmentRow is one line of the shipment list.
type ShipmentRow struct {
	ID           uuid.UUID  `json:"id"`
	DocNo        string     `json:"doc_no"`
	DocDate      time.Time  `json:"doc_date"`
	WarehouseID  uuid.UUID  `json:"warehouse_id"`
	Status       string     `json:"status"`
	SourceType   string     `json:"source_type"`
	SourceID     *uuid.UUID `json:"source_id"`
	Carrier      string     `json:"carrier"`
	TrackingNo   string     `json:"tracking_no"`
	DispatchedAt time.Time  `json:"dispatched_at"`
	DeliveredAt  *time.Time `json:"delivered_at"`
}

// CountRow is one line of the count list.
type CountRow struct {
	ID            uuid.UUID  `json:"id"`
	DocNo         string     `json:"doc_no"`
	DocDate       time.Time  `json:"doc_date"`
	WarehouseID   uuid.UUID  `json:"warehouse_id"`
	Kind          string     `json:"kind"`
	Status        string     `json:"status"`
	Frozen        bool       `json:"frozen"`
	ScheduledDate *time.Time `json:"scheduled_date"`
	Lines         int        `json:"lines"`
}

// TransferRow is one line of the transfer list.
type TransferRow struct {
	ID              uuid.UUID  `json:"id"`
	DocNo           string     `json:"doc_no"`
	DocDate         time.Time  `json:"doc_date"`
	FromWarehouseID uuid.UUID  `json:"from_warehouse_id"`
	ToWarehouseID   uuid.UUID  `json:"to_warehouse_id"`
	Status          string     `json:"status"`
	ShippedAt       *time.Time `json:"shipped_at"`
	ReceivedAt      *time.Time `json:"received_at"`
}

// listQuery builds "SELECT cols FROM from WHERE ... ORDER BY alias.id DESC LIMIT n".
type listQuery struct {
	cols, from, alias string
	where             []string
	args              []any
}

// add appends a condition; every ? in it is the new argument.
func (q *listQuery) add(cond string, v any) {
	q.args = append(q.args, v)
	q.where = append(q.where, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(q.args))))
}

func newListQuery(alias, cols, from string, f ListFilter) *listQuery {
	q := &listQuery{cols: cols, from: from, alias: alias}
	q.add(alias+".company_id = ?", f.CompanyID)
	if f.Status != "" {
		q.add(alias+".status = ?", f.Status)
	}
	return q
}

func pageSize(n int) int {
	switch {
	case n <= 0:
		return DefaultPageSize
	case n > MaxPageSize:
		return MaxPageSize
	}
	return n
}

// runList fetches one page. next is the id to pass as After for the following page, or uuid.Nil
// on the last page.
func runList[T any](ctx context.Context, s *Service, q *listQuery, f ListFilter, scan func(pgx.Rows) (T, uuid.UUID, error)) (items []T, next uuid.UUID, err error) {
	if f.After != uuid.Nil {
		q.add(q.alias+".id < ?", f.After)
	}
	limit := pageSize(f.Limit)
	q.args = append(q.args, limit+1)
	sql := fmt.Sprintf(`SELECT %s FROM %s WHERE %s ORDER BY %s.id DESC LIMIT $%d`, q.cols, q.from, strings.Join(q.where, " AND "), q.alias, len(q.args))
	items = []T{}
	err = s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, q.args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids []uuid.UUID
		for rows.Next() {
			it, id, err := scan(rows)
			if err != nil {
				return err
			}
			items, ids = append(items, it), append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(items) > limit {
			items, next = items[:limit], ids[limit-1]
		}
		return nil
	})
	return items, next, err
}

// ListASNs lists expected deliveries.
func (s *Service) ListASNs(ctx context.Context, f ListFilter) ([]ASNRow, uuid.UUID, error) {
	q := newListQuery("a", `a.id, a.doc_no, a.doc_date, a.warehouse_id, a.vendor_id, a.expected_date, a.status, coalesce(a.source_type, ''), a.source_id`,
		`wms.asns a`, f)
	if f.WarehouseID != uuid.Nil {
		q.add("a.warehouse_id = ?", f.WarehouseID)
	}
	return runList(ctx, s, q, f, func(rows pgx.Rows) (ASNRow, uuid.UUID, error) {
		var r ASNRow
		err := rows.Scan(&r.ID, &r.DocNo, &r.DocDate, &r.WarehouseID, &r.VendorID, &r.ExpectedDate, &r.Status, &r.SourceType, &r.SourceID)
		return r, r.ID, err
	})
}

// ListTasks lists warehouse tasks, filtered by warehouse, status, type and assignee.
func (s *Service) ListTasks(ctx context.Context, f ListFilter) ([]Task, uuid.UUID, error) {
	q := newListQuery("t", taskCols, `wms.tasks t`, f)
	if f.WarehouseID != uuid.Nil {
		q.add("t.warehouse_id = ?", f.WarehouseID)
	}
	if f.Type != "" {
		q.add("t.task_type = ?", f.Type)
	}
	if f.AssignedTo != uuid.Nil {
		q.add("t.assigned_to = ?", f.AssignedTo)
	}
	return runList(ctx, s, q, f, func(rows pgx.Rows) (Task, uuid.UUID, error) {
		t, err := scanTask(rows)
		return t, t.ID, err
	})
}

// ListShipments lists dispatched consignments.
func (s *Service) ListShipments(ctx context.Context, f ListFilter) ([]ShipmentRow, uuid.UUID, error) {
	q := newListQuery("s", `s.id, s.doc_no, s.doc_date, s.warehouse_id, s.status, coalesce(s.source_type, ''), s.source_id,
		coalesce(s.carrier, ''), coalesce(s.tracking_no, ''), s.dispatched_at, s.delivered_at`, `wms.shipments s`, f)
	if f.WarehouseID != uuid.Nil {
		q.add("s.warehouse_id = ?", f.WarehouseID)
	}
	return runList(ctx, s, q, f, func(rows pgx.Rows) (ShipmentRow, uuid.UUID, error) {
		var r ShipmentRow
		err := rows.Scan(&r.ID, &r.DocNo, &r.DocDate, &r.WarehouseID, &r.Status, &r.SourceType, &r.SourceID, &r.Carrier, &r.TrackingNo, &r.DispatchedAt, &r.DeliveredAt)
		return r, r.ID, err
	})
}

// ListCounts lists cycle counts and stock takes.
func (s *Service) ListCounts(ctx context.Context, f ListFilter) ([]CountRow, uuid.UUID, error) {
	q := newListQuery("c", `c.id, c.doc_no, c.doc_date, c.warehouse_id, c.kind, c.status, c.frozen, c.scheduled_date,
		(SELECT count(*) FROM wms.count_lines l WHERE l.count_id = c.id)`, `wms.counts c`, f)
	if f.WarehouseID != uuid.Nil {
		q.add("c.warehouse_id = ?", f.WarehouseID)
	}
	return runList(ctx, s, q, f, func(rows pgx.Rows) (CountRow, uuid.UUID, error) {
		var r CountRow
		err := rows.Scan(&r.ID, &r.DocNo, &r.DocDate, &r.WarehouseID, &r.Kind, &r.Status, &r.Frozen, &r.ScheduledDate, &r.Lines)
		return r, r.ID, err
	})
}

// ListTransfers lists warehouse-to-warehouse transfers; a warehouse filter matches either end.
func (s *Service) ListTransfers(ctx context.Context, f ListFilter) ([]TransferRow, uuid.UUID, error) {
	q := newListQuery("t", `t.id, t.doc_no, t.doc_date, t.from_warehouse_id, t.to_warehouse_id, t.status, t.shipped_at, t.received_at`,
		`inventory.transfers t`, f)
	if f.WarehouseID != uuid.Nil {
		q.add("(t.from_warehouse_id = ? OR t.to_warehouse_id = ?)", f.WarehouseID)
	}
	return runList(ctx, s, q, f, func(rows pgx.Rows) (TransferRow, uuid.UUID, error) {
		var r TransferRow
		err := rows.Scan(&r.ID, &r.DocNo, &r.DocDate, &r.FromWarehouseID, &r.ToWarehouseID, &r.Status, &r.ShippedAt, &r.ReceivedAt)
		return r, r.ID, err
	})
}

// GateRow is a vehicle in the gate register.
type GateRow struct {
	ID          uuid.UUID  `json:"id"`
	DocNo       string     `json:"doc_no"`
	WarehouseID uuid.UUID  `json:"warehouse_id"`
	VehicleNo   string     `json:"vehicle_no"`
	DriverName  string     `json:"driver_name"`
	DriverPhone string     `json:"driver_phone"`
	Notes       string     `json:"notes"`
	ASNID       *uuid.UUID `json:"asn_id"`
	ASNNo       string     `json:"asn_no"`
	TimeIn      time.Time  `json:"time_in"`
	TimeOut     *time.Time `json:"time_out"` // nil: still inside
}

// ListGateEntries lists the vehicles registered at the gate, newest first. Status "in" is the vehicles
// inside now, "out" the ones that left; empty is both.
func (s *Service) ListGateEntries(ctx context.Context, f ListFilter) ([]GateRow, uuid.UUID, error) {
	status := f.Status
	f.Status = ""
	q := newListQuery("g", `g.id, g.doc_no, g.warehouse_id, g.vehicle_no, coalesce(g.driver_name, ''), coalesce(g.driver_phone, ''), coalesce(g.notes, ''),
		g.asn_id, coalesce(a.doc_no, ''), g.time_in, g.time_out`, `wms.gate_entries g LEFT JOIN wms.asns a ON a.id = g.asn_id`, f)
	switch status {
	case "":
	case "in":
		q.where = append(q.where, "g.time_out IS NULL")
	case "out":
		q.where = append(q.where, "g.time_out IS NOT NULL")
	default:
		return nil, uuid.Nil, apperr.Validation("bad_status", "status must be in or out")
	}
	if f.WarehouseID != uuid.Nil {
		q.add("g.warehouse_id = ?", f.WarehouseID)
	}
	return runList(ctx, s, q, f, func(rows pgx.Rows) (GateRow, uuid.UUID, error) {
		var r GateRow
		err := rows.Scan(&r.ID, &r.DocNo, &r.WarehouseID, &r.VehicleNo, &r.DriverName, &r.DriverPhone, &r.Notes, &r.ASNID, &r.ASNNo, &r.TimeIn, &r.TimeOut)
		return r, r.ID, err
	})
}

// CountDetail is a stock count with its lines. A blind count does not show the system quantities.
type CountDetail struct {
	CountRow
	Blind   bool             `json:"blind"`
	Notes   string           `json:"notes"`
	Entries []CountSheetLine `json:"entries"`
}

// GetCount returns a count of the company with its lines.
func (s *Service) GetCount(ctx context.Context, companyID, countID uuid.UUID) (CountDetail, error) {
	var d CountDetail
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT id, doc_no, doc_date, warehouse_id, kind, status, frozen, scheduled_date, is_blind, coalesce(notes, '')
			FROM wms.counts WHERE id = $1 AND company_id = $2`, countID, companyID).
			Scan(&d.ID, &d.DocNo, &d.DocDate, &d.WarehouseID, &d.Kind, &d.Status, &d.Frozen, &d.ScheduledDate, &d.Blind, &d.Notes)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("count")
		}
		return err
	})
	if err != nil {
		return d, err
	}
	if d.Entries, err = s.CountSheet(ctx, countID); err != nil {
		return d, err
	}
	if d.Entries == nil {
		d.Entries = []CountSheetLine{}
	}
	d.Lines = len(d.Entries)
	return d, nil
}

// TransferLine is one line of a transfer, with what the other side has received of it.
type TransferLine struct {
	LineID    uuid.UUID   `json:"line_id"`
	ItemID    uuid.UUID   `json:"item_id"`
	ItemCode  string      `json:"item_code"`
	ItemName  string      `json:"item_name"`
	LotID     uuid.UUID   `json:"lot_id"`
	LotNo     string      `json:"lot_no"`
	Qty       dec.Decimal `json:"qty"`
	Qty2      dec.Decimal `json:"qty2"`
	Received  dec.Decimal `json:"qty_received"`
	Remaining dec.Decimal `json:"qty_remaining"` // sent and not received yet
}

// TransferDetail is a transfer with its lines.
type TransferDetail struct {
	TransferRow
	Notes string         `json:"notes"`
	Lines []TransferLine `json:"lines"`
}

// GetTransfer returns a transfer of the company with its lines.
func (s *Service) GetTransfer(ctx context.Context, companyID, transferID uuid.UUID) (TransferDetail, error) {
	d := TransferDetail{Lines: []TransferLine{}}
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT id, doc_no, doc_date, from_warehouse_id, to_warehouse_id, status, shipped_at, received_at, coalesce(notes, '')
			FROM inventory.transfers WHERE id = $1 AND company_id = $2`, transferID, companyID).
			Scan(&d.ID, &d.DocNo, &d.DocDate, &d.FromWarehouseID, &d.ToWarehouseID, &d.Status, &d.ShippedAt, &d.ReceivedAt, &d.Notes)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("transfer")
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT l.id, l.item_id, i.code, i.name, l.lot_id, coalesce(t.lot_no, ''), l.qty, l.qty2, l.qty_received
			FROM inventory.transfer_lines l JOIN inventory.items i ON i.id = l.item_id LEFT JOIN inventory.lots t ON t.id = l.lot_id
			WHERE l.transfer_id = $1 ORDER BY l.line_no`, transferID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l TransferLine
			if err := rows.Scan(&l.LineID, &l.ItemID, &l.ItemCode, &l.ItemName, &l.LotID, &l.LotNo, &l.Qty, &l.Qty2, &l.Received); err != nil {
				return err
			}
			l.Remaining = l.Qty.Sub(l.Received)
			d.Lines = append(d.Lines, l)
		}
		return rows.Err()
	})
	return d, err
}
