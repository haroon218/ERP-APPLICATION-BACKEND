package reports

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/shared/dec"
)

// Purchase reports of doc 13 §3.4 beyond purchases by vendor/item and price history
// (purchasereports.go): order status, pending receipts, register, price variance, vendor
// performance, returns and pending bills (GRNI) with its ledger check.

// ---------------------------------------------------------------------------------------------
// Purchase order status

// POStatusFilter selects purchase orders dated in the range. Status "open" means approved or
// partially received; "" means every status but draft.
type POStatusFilter struct {
	CompanyID uuid.UUID
	Range     Range
	VendorID  uuid.UUID
	Status    string
}

// POStatusRow is one purchase order with how much of it was received and billed (by value).
type POStatusRow struct {
	Date          string       `json:"date"`
	OrderID       uuid.UUID    `json:"order_id"`
	DocNo         string       `json:"doc_no"`
	VendorID      uuid.UUID    `json:"vendor_id"`
	VendorName    string       `json:"vendor_name"`
	Status        string       `json:"status"`
	ExpectedDate  *string      `json:"expected_date"`
	Total         dec.Decimal  `json:"total"`
	LinesValue    dec.Decimal  `json:"lines_value"`
	ReceivedValue dec.Decimal  `json:"received_value"`
	BilledValue   dec.Decimal  `json:"billed_value"`
	ReceivedPct   *dec.Decimal `json:"received_pct"`
	BilledPct     *dec.Decimal `json:"billed_pct"`

	date time.Time
}

// POStatusTotals sum the orders.
type POStatusTotals struct {
	Orders        int64       `json:"orders"`
	Total         dec.Decimal `json:"total"`
	ReceivedValue dec.Decimal `json:"received_value"`
	BilledValue   dec.Decimal `json:"billed_value"`
}

const poStatusWhere = `
	WHERE o.company_id = $1 AND o.doc_date >= $2 AND o.doc_date <= $3
	  AND ($4::uuid IS NULL OR o.vendor_id = $4)
	  AND (($5 = '' AND o.status <> 'draft') OR o.status = $5 OR ($5 = 'open' AND o.status IN ('approved', 'partially_received')))
	  AND ($6::uuid[] IS NULL OR o.warehouse_id = ANY($6))`

// Received and billed value are the lines' value in proportion to the quantity received and billed.
const poStatusLines = `
	LEFT JOIN LATERAL (
		SELECT coalesce(sum(l.line_total), 0) AS lines,
		       coalesce(sum(round(l.line_total * least(l.qty_received, l.qty) / nullif(l.qty, 0), 4)), 0) AS received,
		       coalesce(sum(round(l.line_total * least(l.qty_billed, l.qty) / nullif(l.qty, 0), 4)), 0) AS billed
		FROM purchase.purchase_order_lines l WHERE l.purchase_order_id = o.id) v ON true`

const poStatusSQL = `
	SELECT o.doc_date, o.id, o.doc_no, o.vendor_id, p.name, o.status, o.expected_date, o.total, v.lines, v.received, v.billed
	FROM purchase.purchase_orders o
	JOIN core.parties p ON p.id = o.vendor_id` + poStatusLines + poStatusWhere + `
	  AND (NOT $7 OR (o.doc_date, o.id) > ($8, $9))
	ORDER BY o.doc_date, o.id
	LIMIT $10`

// POStatus lists purchase orders with their received and billed percentages.
func (s *Service) POStatus(ctx context.Context, f POStatusFilter, pg PageReq) (Page[POStatusRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[POStatusRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[POStatusRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[POStatusRow]{}, err
	}
	base := []any{co, rg.From, rg.To, nullUUID(f.VendorID), f.Status, scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, poStatusSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (POStatusRow, error) {
			var x POStatusRow
			var exp *time.Time
			if err := r.Scan(&x.date, &x.OrderID, &x.DocNo, &x.VendorID, &x.VendorName, &x.Status, &exp, &x.Total, &x.LinesValue,
				&x.ReceivedValue, &x.BilledValue); err != nil {
				return x, err
			}
			x.Date, x.ExpectedDate = ymd(x.date), ymdp(exp)
			x.ReceivedPct, x.BilledPct = pctOf(x.ReceivedValue, x.LinesValue), pctOf(x.BilledValue, x.LinesValue)
			return x, nil
		},
		func(x POStatusRow) any { return dateCursor{D: x.date, ID: x.OrderID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t POStatusTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(o.total), 0), coalesce(sum(v.received), 0), coalesce(sum(v.billed), 0)
				FROM purchase.purchase_orders o`+poStatusLines+poStatusWhere, base...).Scan(&t.Orders, &t.Total, &t.ReceivedValue, &t.BilledValue)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Pending receipts (ordered, not received)

// PendingGRNFilter selects open order lines. AsOf is the date lateness is counted to (default today).
type PendingGRNFilter struct {
	CompanyID uuid.UUID
	VendorID  uuid.UUID
	ItemID    uuid.UUID
	AsOf      time.Time
}

// PendingGRNRow is one order line not fully received.
type PendingGRNRow struct {
	Date         string      `json:"date"`
	OrderID      uuid.UUID   `json:"order_id"`
	DocNo        string      `json:"doc_no"`
	VendorName   string      `json:"vendor_name"`
	LineNo       int         `json:"line_no"`
	ItemID       uuid.UUID   `json:"item_id"`
	ItemCode     string      `json:"item_code"`
	ItemName     string      `json:"item_name"`
	Uom          string      `json:"uom"`
	Ordered      dec.Decimal `json:"ordered"`
	Received     dec.Decimal `json:"received"`
	Pending      dec.Decimal `json:"pending"`
	PendingValue dec.Decimal `json:"pending_value"`
	ExpectedDate *string     `json:"expected_date"`
	DaysLate     *int        `json:"days_late"`

	date time.Time
}

// PendingGRNTotals sum what is still to come.
type PendingGRNTotals struct {
	Lines        int64       `json:"lines"`
	PendingValue dec.Decimal `json:"pending_value"`
	LateLines    int64       `json:"late_lines"`
}

const pendingGRNWhere = `
	WHERE o.company_id = $1 AND o.status IN ('approved', 'partially_received') AND l.qty > l.qty_received
	  AND ($2::uuid IS NULL OR o.vendor_id = $2) AND ($3::uuid IS NULL OR l.item_id = $3)
	  AND ($4::uuid[] IS NULL OR o.warehouse_id = ANY($4))`

const pendingGRNSQL = `
	SELECT o.doc_date, o.id, o.doc_no, p.name, l.line_no, i.id, i.code, i.name, u.code, l.qty, l.qty_received, l.qty - l.qty_received,
	       round(l.line_total * (l.qty - l.qty_received) / l.qty, 4), coalesce(l.expected_date, o.expected_date),
	       CASE WHEN coalesce(l.expected_date, o.expected_date) < $5 THEN $5 - coalesce(l.expected_date, o.expected_date) END
	FROM purchase.purchase_orders o
	JOIN purchase.purchase_order_lines l ON l.purchase_order_id = o.id
	JOIN core.parties p ON p.id = o.vendor_id
	JOIN inventory.items i ON i.id = l.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id` + pendingGRNWhere + `
	  AND (NOT $6 OR (o.doc_date, o.id, l.line_no) > ($7, $8, $9))
	ORDER BY o.doc_date, o.id, l.line_no
	LIMIT $10`

// PendingGRN lists order lines still to be received, with how late they are.
func (s *Service) PendingGRN(ctx context.Context, f PendingGRNFilter, pg PageReq) (Page[PendingGRNRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[PendingGRNRow]{}, err
	}
	asOf := day(f.AsOf)
	if f.AsOf.IsZero() {
		asOf = today()
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PendingGRNRow]{}, err
	}
	base := []any{co, nullUUID(f.VendorID), nullUUID(f.ItemID), scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, pendingGRNSQL, append(append([]any{}, base...), asOf, after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (PendingGRNRow, error) {
			var x PendingGRNRow
			var exp *time.Time
			if err := r.Scan(&x.date, &x.OrderID, &x.DocNo, &x.VendorName, &x.LineNo, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Uom,
				&x.Ordered, &x.Received, &x.Pending, &x.PendingValue, &exp, &x.DaysLate); err != nil {
				return x, err
			}
			x.Date, x.ExpectedDate = ymd(x.date), ymdp(exp)
			return x, nil
		},
		func(x PendingGRNRow) any { return dateCursor{x.date, x.OrderID, x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t PendingGRNTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(round(l.line_total * (l.qty - l.qty_received) / l.qty, 4)), 0),
				       count(*) FILTER (WHERE coalesce(l.expected_date, o.expected_date) < $5)
				FROM purchase.purchase_orders o JOIN purchase.purchase_order_lines l ON l.purchase_order_id = o.id`+pendingGRNWhere,
				append(append([]any{}, base...), asOf)...).Scan(&t.Lines, &t.PendingValue, &t.LateLines)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Purchase register

// RegisterFilter selects vendor bills. Status "" means posted and cancelled bills.
type RegisterFilter struct {
	CompanyID uuid.UUID
	Range     Range
	VendorID  uuid.UUID
	Kind      string
	Status    string
}

// RegisterRow is one vendor bill.
type RegisterRow struct {
	Date       string      `json:"date"`
	BillID     uuid.UUID   `json:"bill_id"`
	DocNo      string      `json:"doc_no"`
	Kind       string      `json:"kind"`
	Status     string      `json:"status"`
	VendorID   uuid.UUID   `json:"vendor_id"`
	VendorName string      `json:"vendor_name"`
	VendorRef  *string     `json:"vendor_ref"`
	Subtotal   dec.Decimal `json:"subtotal"`
	Tax        dec.Decimal `json:"tax"`
	Freight    dec.Decimal `json:"freight"`
	Total      dec.Decimal `json:"total"`
	Paid       dec.Decimal `json:"paid"`
	Due        dec.Decimal `json:"due"`
	DueDate    string      `json:"due_date"`

	date time.Time
}

// RegisterTotals sum the posted bills.
type RegisterTotals struct {
	Bills    int64       `json:"bills"`
	Subtotal dec.Decimal `json:"subtotal"`
	Tax      dec.Decimal `json:"tax"`
	Freight  dec.Decimal `json:"freight"`
	Total    dec.Decimal `json:"total"`
	Paid     dec.Decimal `json:"paid"`
	Due      dec.Decimal `json:"due"`
}

const registerWhere = `
	WHERE b.company_id = $1 AND b.doc_date >= $2 AND b.doc_date <= $3
	  AND ($4::uuid IS NULL OR b.vendor_id = $4) AND ($5 = '' OR b.kind = $5)
	  AND (($6 = '' AND b.status IN ('posted', 'cancelled')) OR b.status = $6)
	  AND ($7::uuid[] IS NULL OR b.warehouse_id = ANY($7))`

const registerSQL = `
	SELECT b.doc_date, b.id, b.doc_no, b.kind, b.status, b.vendor_id, p.name, b.vendor_ref, b.subtotal, b.tax_total, b.freight_total,
	       b.total, b.paid_amount, CASE WHEN b.status = 'posted' THEN b.total - b.paid_amount ELSE 0 END, b.due_date
	FROM purchase.vendor_bills b
	JOIN core.parties p ON p.id = b.vendor_id` + registerWhere + `
	  AND (NOT $8 OR (b.doc_date, b.id) > ($9, $10))
	ORDER BY b.doc_date, b.id
	LIMIT $11`

// Register lists vendor bills with tax, freight, paid and due amounts.
func (s *Service) Register(ctx context.Context, f RegisterFilter, pg PageReq) (Page[RegisterRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[RegisterRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[RegisterRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[RegisterRow]{}, err
	}
	base := []any{co, rg.From, rg.To, nullUUID(f.VendorID), f.Kind, f.Status, scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, registerSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (RegisterRow, error) {
			var x RegisterRow
			var due time.Time
			err := r.Scan(&x.date, &x.BillID, &x.DocNo, &x.Kind, &x.Status, &x.VendorID, &x.VendorName, &x.VendorRef, &x.Subtotal, &x.Tax,
				&x.Freight, &x.Total, &x.Paid, &x.Due, &due)
			x.Date, x.DueDate = ymd(x.date), ymd(due)
			return x, err
		},
		func(x RegisterRow) any { return dateCursor{D: x.date, ID: x.BillID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t RegisterTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*) FILTER (WHERE b.status = 'posted'),
				       coalesce(sum(b.subtotal) FILTER (WHERE b.status = 'posted'), 0), coalesce(sum(b.tax_total) FILTER (WHERE b.status = 'posted'), 0),
				       coalesce(sum(b.freight_total) FILTER (WHERE b.status = 'posted'), 0), coalesce(sum(b.total) FILTER (WHERE b.status = 'posted'), 0),
				       coalesce(sum(b.paid_amount) FILTER (WHERE b.status = 'posted'), 0)
				FROM purchase.vendor_bills b`+registerWhere, base...).Scan(&t.Bills, &t.Subtotal, &t.Tax, &t.Freight, &t.Total, &t.Paid)
			t.Due = t.Total.Sub(t.Paid)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Price variance

// PriceVarianceFilter selects bill lines in the range. ChangedOnly keeps lines whose price differs
// from the item's previous purchase.
type PriceVarianceFilter struct {
	CompanyID   uuid.UUID
	Range       Range
	ItemID      uuid.UUID
	VendorID    uuid.UUID
	ChangedOnly bool
}

// PriceVarianceRow is the price paid on one bill line against the item's previous purchase (from
// any vendor) and its standard cost, all per base unit.
type PriceVarianceRow struct {
	Date       string       `json:"date"`
	BillID     uuid.UUID    `json:"bill_id"`
	DocNo      string       `json:"doc_no"`
	LineNo     int          `json:"line_no"`
	VendorName string       `json:"vendor_name"`
	ItemID     uuid.UUID    `json:"item_id"`
	ItemCode   string       `json:"item_code"`
	ItemName   string       `json:"item_name"`
	Uom        string       `json:"uom"`
	Qty        dec.Decimal  `json:"qty"`
	Price      dec.Decimal  `json:"price"`
	PrevPrice  *dec.Decimal `json:"prev_price"`
	PrevDate   *string      `json:"prev_date"`
	PrevVendor *string      `json:"prev_vendor"`
	ChangePct  *dec.Decimal `json:"change_pct"`
	Standard   *dec.Decimal `json:"standard_cost"`
	VsStdPct   *dec.Decimal `json:"vs_standard_pct"`
	Variance   *dec.Decimal `json:"variance"` // (price − previous price) × quantity

	date time.Time
}

// The previous price comes from a window over the item's posted bill lines up to the end of the
// range (lag over date, bill and line), then the range is cut.
const priceVarianceSQL = `
	WITH h AS (
		SELECT b.doc_date, b.id AS bill_id, b.doc_no, b.vendor_id, l.line_no, l.item_id, l.qty,
		       round(l.unit_price / l.uom_factor, 4) AS price,
		       lag(round(l.unit_price / l.uom_factor, 4)) OVER w AS prev_price,
		       lag(b.doc_date) OVER w AS prev_date, lag(b.vendor_id) OVER w AS prev_vendor
		FROM purchase.vendor_bill_lines l JOIN purchase.vendor_bills b ON b.id = l.vendor_bill_id
		WHERE l.company_id = $1 AND b.company_id = $1 AND b.status = 'posted' AND b.doc_date <= $3
		  AND ($4::uuid IS NULL OR l.item_id = $4)
		WINDOW w AS (PARTITION BY l.item_id ORDER BY b.doc_date, b.id, l.line_no))
	SELECT h.doc_date, h.bill_id, h.doc_no, h.line_no, v.name, i.id, i.code, i.name, u.code, h.qty, h.price, h.prev_price, h.prev_date, pv.name,
	       nullif(i.standard_cost, 0)
	FROM h
	JOIN core.parties v ON v.id = h.vendor_id
	LEFT JOIN core.parties pv ON pv.id = h.prev_vendor
	JOIN inventory.items i ON i.id = h.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	WHERE h.doc_date >= $2 AND ($5::uuid IS NULL OR h.vendor_id = $5)
	  AND (NOT $6 OR (h.prev_price IS NOT NULL AND h.prev_price <> h.price))
	  AND (NOT $7 OR (h.doc_date, h.bill_id, h.line_no) > ($8, $9, $10))
	ORDER BY h.doc_date, h.bill_id, h.line_no
	LIMIT $11`

// PriceVariance compares each purchase price with the previous one and with the standard cost.
func (s *Service) PriceVariance(ctx context.Context, f PriceVarianceFilter, pg PageReq) (Page[PriceVarianceRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[PriceVarianceRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[PriceVarianceRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PriceVarianceRow]{}, err
	}
	showStd := costVisible(ctx)
	return listQuery(ctx, s, pg, priceVarianceSQL,
		[]any{co, rg.From, rg.To, nullUUID(f.ItemID), nullUUID(f.VendorID), f.ChangedOnly, after, cur.D, cur.ID, cur.N},
		func(r pgx.CollectableRow) (PriceVarianceRow, error) {
			var x PriceVarianceRow
			var prevDate *time.Time
			if err := r.Scan(&x.date, &x.BillID, &x.DocNo, &x.LineNo, &x.VendorName, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Uom, &x.Qty,
				&x.Price, &x.PrevPrice, &prevDate, &x.PrevVendor, &x.Standard); err != nil {
				return x, err
			}
			x.Date, x.PrevDate = ymd(x.date), ymdp(prevDate)
			if x.PrevPrice != nil {
				x.ChangePct = pctOf(x.Price.Sub(*x.PrevPrice), *x.PrevPrice)
				v := dec.Money(x.Price.Sub(*x.PrevPrice).Mul(x.Qty))
				x.Variance = &v
			}
			if x.Standard != nil {
				x.VsStdPct = pctOf(x.Price.Sub(*x.Standard), *x.Standard)
				if !showStd {
					x.Standard, x.VsStdPct = nil, nil
				}
			}
			return x, nil
		},
		func(x PriceVarianceRow) any { return dateCursor{x.date, x.BillID, x.LineNo} }, nil)
}

// ---------------------------------------------------------------------------------------------
// Vendor performance

// VendorPerformanceFilter selects the period: orders by order date, receipts by receipt date,
// bills by bill date.
type VendorPerformanceFilter struct {
	CompanyID uuid.UUID
	Range     Range
	VendorID  uuid.UUID
}

// VendorPerformanceRow is one vendor's delivery, quality and price record.
type VendorPerformanceRow struct {
	VendorID         uuid.UUID    `json:"vendor_id"`
	VendorName       string       `json:"vendor_name"`
	Orders           int64        `json:"orders"`
	Receipts         int64        `json:"receipts"`
	LinesReceived    int64        `json:"lines_received"`
	OnTimeLines      int64        `json:"on_time_lines"`
	OnTimePct        *dec.Decimal `json:"on_time_pct"`
	ReceivedQty      dec.Decimal  `json:"received_qty"`
	RejectedQty      dec.Decimal  `json:"rejected_qty"`
	RejectedPct      *dec.Decimal `json:"rejected_pct"`
	BilledValue      dec.Decimal  `json:"billed_value"`
	OrderPriceValue  dec.Decimal  `json:"order_price_value"`
	PriceVariancePct *dec.Decimal `json:"price_variance_pct"`
}

// A receipt line is on time when it arrived on or before the line's expected date (else the
// order's; lines with neither count as on time). Rejected quantity is what quality control turned
// down on the receipt. Price variance compares billed lines with the same quantity at the order price.
const vendorPerformanceSQL = `
	WITH po AS (
		SELECT o.vendor_id, count(*) AS orders FROM purchase.purchase_orders o
		WHERE o.company_id = $1 AND o.doc_date >= $2 AND o.doc_date <= $3 AND o.status NOT IN ('draft', 'cancelled')
		GROUP BY o.vendor_id),
	rc AS (
		SELECT g.vendor_id, count(DISTINCT g.id) AS receipts, count(gl.id) AS lines,
		       count(gl.id) FILTER (WHERE g.doc_date <= coalesce(ol.expected_date, o.expected_date, g.doc_date)) AS on_time,
		       coalesce(sum(gl.qty), 0) AS qty, coalesce(sum(gl.qty_rejected), 0) AS rejected
		FROM purchase.grns g
		JOIN purchase.grn_lines gl ON gl.grn_id = g.id
		LEFT JOIN purchase.purchase_order_lines ol ON ol.id = gl.po_line_id
		LEFT JOIN purchase.purchase_orders o ON o.id = g.purchase_order_id
		WHERE g.company_id = $1 AND g.doc_date >= $2 AND g.doc_date <= $3 AND g.status NOT IN ('draft', 'cancelled')
		GROUP BY g.vendor_id),
	pv AS (
		SELECT b.vendor_id, sum(bl.line_total) AS billed,
		       sum(round(bl.qty * ol.unit_price / ol.uom_factor, 4)) AS at_order
		FROM purchase.vendor_bills b
		JOIN purchase.vendor_bill_lines bl ON bl.vendor_bill_id = b.id
		JOIN purchase.grn_lines gl ON gl.id = bl.grn_line_id
		JOIN purchase.purchase_order_lines ol ON ol.id = gl.po_line_id
		WHERE b.company_id = $1 AND b.doc_date >= $2 AND b.doc_date <= $3 AND b.status = 'posted'
		GROUP BY b.vendor_id),
	v AS (
		SELECT coalesce(po.vendor_id, rc.vendor_id, pv.vendor_id) AS vendor_id, coalesce(po.orders, 0) AS orders,
		       coalesce(rc.receipts, 0) AS receipts, coalesce(rc.lines, 0) AS lines, coalesce(rc.on_time, 0) AS on_time,
		       coalesce(rc.qty, 0) AS qty, coalesce(rc.rejected, 0) AS rejected, coalesce(pv.billed, 0) AS billed,
		       coalesce(pv.at_order, 0) AS at_order
		FROM po FULL JOIN rc ON rc.vendor_id = po.vendor_id
		FULL JOIN pv ON pv.vendor_id = coalesce(po.vendor_id, rc.vendor_id))
	SELECT v.vendor_id, p.name, v.orders, v.receipts, v.lines, v.on_time, v.qty, v.rejected, v.billed, v.at_order
	FROM v JOIN core.parties p ON p.id = v.vendor_id
	WHERE ($4::uuid IS NULL OR v.vendor_id = $4)
	  AND (NOT $5 OR (p.name, v.vendor_id) > ($6, $7))
	ORDER BY p.name, v.vendor_id
	LIMIT $8`

// VendorPerformance scores vendors on delivery, quality and price in the period.
func (s *Service) VendorPerformance(ctx context.Context, f VendorPerformanceFilter, pg PageReq) (Page[VendorPerformanceRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[VendorPerformanceRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[VendorPerformanceRow]{}, err
	}
	var cur groupCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[VendorPerformanceRow]{}, err
	}
	return listQuery(ctx, s, pg, vendorPerformanceSQL, []any{co, rg.From, rg.To, nullUUID(f.VendorID), after, cur.N, cur.ID},
		func(r pgx.CollectableRow) (VendorPerformanceRow, error) {
			var x VendorPerformanceRow
			if err := r.Scan(&x.VendorID, &x.VendorName, &x.Orders, &x.Receipts, &x.LinesReceived, &x.OnTimeLines, &x.ReceivedQty,
				&x.RejectedQty, &x.BilledValue, &x.OrderPriceValue); err != nil {
				return x, err
			}
			x.OnTimePct = pctOf(dec.I(x.OnTimeLines), dec.I(x.LinesReceived))
			x.RejectedPct = pctOf(x.RejectedQty, x.ReceivedQty)
			x.PriceVariancePct = pctOf(x.BilledValue.Sub(x.OrderPriceValue), x.OrderPriceValue)
			return x, nil
		},
		func(x VendorPerformanceRow) any { return groupCursor{N: x.VendorName, ID: x.VendorID} }, nil)
}

// ---------------------------------------------------------------------------------------------
// Purchase returns

// PurchaseReturnFilter selects return lines. Status "" means posted and cancelled returns.
type PurchaseReturnFilter struct {
	CompanyID uuid.UUID
	Range     Range
	VendorID  uuid.UUID
	ItemID    uuid.UUID
	Status    string
}

// PurchaseReturnRow is one line of a return to a vendor (debit note).
type PurchaseReturnRow struct {
	Date       string      `json:"date"`
	ReturnID   uuid.UUID   `json:"return_id"`
	DocNo      string      `json:"doc_no"`
	Status     string      `json:"status"`
	VendorName string      `json:"vendor_name"`
	SourceNo   *string     `json:"source_no"` // the bill, or the receipt for a return before billing
	LineNo     int         `json:"line_no"`
	ItemID     uuid.UUID   `json:"item_id"`
	ItemCode   string      `json:"item_code"`
	ItemName   string      `json:"item_name"`
	LotNo      *string     `json:"lot_no"`
	Qty        dec.Decimal `json:"qty"`
	Uom        string      `json:"uom"`
	UnitPrice  dec.Decimal `json:"unit_price"`
	Amount     dec.Decimal `json:"amount"`
	Reason     *string     `json:"reason"`

	date time.Time
}

// PurchaseReturnTotals sum the posted lines.
type PurchaseReturnTotals struct {
	Lines  int64       `json:"lines"`
	Amount dec.Decimal `json:"amount"`
}

const purchaseReturnWhere = `
	WHERE r.company_id = $1 AND r.doc_date >= $2 AND r.doc_date <= $3
	  AND ($4::uuid IS NULL OR r.vendor_id = $4) AND ($5::uuid IS NULL OR rl.item_id = $5)
	  AND (($6 = '' AND r.status IN ('posted', 'cancelled')) OR r.status = $6)
	  AND ($7::uuid[] IS NULL OR r.warehouse_id = ANY($7))`

const purchaseReturnsSQL = `
	SELECT r.doc_date, r.id, r.doc_no, r.status, p.name, coalesce(b.doc_no, g.doc_no), rl.line_no, i.id, i.code, i.name,
	       CASE WHEN rl.lot_id <> ` + nilLot + ` THEN lt.lot_no END, rl.qty, u.code, rl.unit_price, rl.line_total, r.reason
	FROM purchase.purchase_returns r
	JOIN purchase.purchase_return_lines rl ON rl.purchase_return_id = r.id
	JOIN core.parties p ON p.id = r.vendor_id
	JOIN inventory.items i ON i.id = rl.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN inventory.lots lt ON lt.id = rl.lot_id
	LEFT JOIN purchase.vendor_bills b ON b.id = r.vendor_bill_id
	LEFT JOIN purchase.grns g ON g.id = r.grn_id` + purchaseReturnWhere + `
	  AND (NOT $8 OR (r.doc_date, r.id, rl.line_no) > ($9, $10, $11))
	ORDER BY r.doc_date, r.id, rl.line_no
	LIMIT $12`

// PurchaseReturns lists the lines of returns to vendors.
func (s *Service) PurchaseReturns(ctx context.Context, f PurchaseReturnFilter, pg PageReq) (Page[PurchaseReturnRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[PurchaseReturnRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[PurchaseReturnRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PurchaseReturnRow]{}, err
	}
	base := []any{co, rg.From, rg.To, nullUUID(f.VendorID), nullUUID(f.ItemID), f.Status, scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, purchaseReturnsSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (PurchaseReturnRow, error) {
			var x PurchaseReturnRow
			err := r.Scan(&x.date, &x.ReturnID, &x.DocNo, &x.Status, &x.VendorName, &x.SourceNo, &x.LineNo, &x.ItemID, &x.ItemCode, &x.ItemName,
				&x.LotNo, &x.Qty, &x.Uom, &x.UnitPrice, &x.Amount, &x.Reason)
			x.Date = ymd(x.date)
			return x, err
		},
		func(x PurchaseReturnRow) any { return dateCursor{x.date, x.ReturnID, x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t PurchaseReturnTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(rl.line_total) FILTER (WHERE r.status = 'posted'), 0)
				FROM purchase.purchase_returns r JOIN purchase.purchase_return_lines rl ON rl.purchase_return_id = r.id`+purchaseReturnWhere,
				base...).Scan(&t.Lines, &t.Amount)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Pending bills: goods received not invoiced (GRNI)

// PendingBillsFilter selects receipt lines not yet cleared by bills or returns.
type PendingBillsFilter struct {
	CompanyID uuid.UUID
	VendorID  uuid.UUID
}

// PendingBillRow is one receipt line with what is still held in GRNI.
type PendingBillRow struct {
	Date          string      `json:"date"`
	GRNID         uuid.UUID   `json:"grn_id"`
	DocNo         string      `json:"doc_no"`
	OrderNo       *string     `json:"order_no"`
	VendorName    string      `json:"vendor_name"`
	LineNo        int         `json:"line_no"`
	ItemID        uuid.UUID   `json:"item_id"`
	ItemCode      string      `json:"item_code"`
	ItemName      string      `json:"item_name"`
	Uom           string      `json:"uom"`
	Received      dec.Decimal `json:"received"`
	Billed        dec.Decimal `json:"billed"`
	Returned      dec.Decimal `json:"returned"`
	Pending       dec.Decimal `json:"pending"`
	ReceivedValue dec.Decimal `json:"received_value"`
	ClearedValue  dec.Decimal `json:"cleared_value"`
	PendingValue  dec.Decimal `json:"pending_value"`

	date time.Time
}

// PendingBillsTotals carry the GRNI check (doc 13 §4): the report's pending value must equal the
// credit balance of the accounts with the grni role. The check runs on the unfiltered report.
type PendingBillsTotals struct {
	Lines        int64        `json:"lines"`
	PendingValue dec.Decimal  `json:"pending_value"`
	GLGRNI       *dec.Decimal `json:"gl_grni,omitempty"`
	Checks       []Check      `json:"checks"`
}

// What clears a receipt line is the same as in the purchase module (grniClearing): the receipt
// value of posted bill lines (grn_value) and posted returns made against the receipt line.
const pendingBillsBase = `
	FROM purchase.grns g
	JOIN purchase.grn_lines gl ON gl.grn_id = g.id{{joins}}
	LEFT JOIN LATERAL (
		SELECT coalesce(sum(bl.grn_value), 0) AS value
		FROM purchase.vendor_bill_lines bl JOIN purchase.vendor_bills b ON b.id = bl.vendor_bill_id
		WHERE bl.grn_line_id = gl.id AND b.status = 'posted') bv ON true
	LEFT JOIN LATERAL (
		SELECT coalesce(sum(rl.qty), 0) AS qty, coalesce(sum(rl.line_total), 0) AS value
		FROM purchase.purchase_return_lines rl JOIN purchase.purchase_returns r ON r.id = rl.purchase_return_id
		WHERE rl.grn_line_id = gl.id AND r.status = 'posted') rv ON true
	WHERE g.company_id = $1 AND g.status NOT IN ('draft', 'cancelled')
	  AND ($2::uuid IS NULL OR g.vendor_id = $2)
	  AND (gl.value - bv.value - rv.value <> 0 OR gl.qty - gl.qty_billed - rv.qty > 0)`

var pendingBillsSQL = `
	SELECT g.doc_date, g.id, g.doc_no, o.doc_no, p.name, gl.line_no, i.id, i.code, i.name, u.code,
	       gl.qty, gl.qty_billed, rv.qty, greatest(gl.qty - gl.qty_billed - rv.qty, 0), gl.value, bv.value + rv.value,
	       gl.value - bv.value - rv.value
	` + pendingBillsDetail + `
	  AND (NOT $3 OR (g.doc_date, g.id, gl.line_no) > ($4, $5, $6))
	ORDER BY g.doc_date, g.id, gl.line_no
	LIMIT $7`

// PendingBills lists goods received and not billed, with the GRNI ledger check in the totals.
func (s *Service) PendingBills(ctx context.Context, f PendingBillsFilter, pg PageReq) (Page[PendingBillRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[PendingBillRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PendingBillRow]{}, err
	}
	base := []any{co, nullUUID(f.VendorID)}
	return listQuery(ctx, s, pg, pendingBillsSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (PendingBillRow, error) {
			var x PendingBillRow
			err := r.Scan(&x.date, &x.GRNID, &x.DocNo, &x.OrderNo, &x.VendorName, &x.LineNo, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Uom,
				&x.Received, &x.Billed, &x.Returned, &x.Pending, &x.ReceivedValue, &x.ClearedValue, &x.PendingValue)
			x.Date = ymd(x.date)
			return x, err
		},
		func(x PendingBillRow) any { return dateCursor{x.date, x.GRNID, x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			t := PendingBillsTotals{Checks: []Check{}}
			if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(gl.value - bv.value - rv.value), 0) `+pendingBillsCount, base...).
				Scan(&t.Lines, &t.PendingValue); err != nil {
				return t, err
			}
			if f.VendorID != uuid.Nil {
				return t, nil
			}
			bal, err := roleBalance(ctx, tx, co, acct.RoleGRNI)
			if err != nil {
				return t, err
			}
			gl := bal.Neg() // GRNI is a liability: its balance is a credit
			t.GLGRNI = &gl
			t.Checks = append(t.Checks, newCheck("grni_equals_gl", "Goods received not invoiced", t.PendingValue, gl))
			return t, nil
		})
}

var (
	pendingBillsDetail = strings.Replace(pendingBillsBase, "{{joins}}", `
	JOIN core.parties p ON p.id = g.vendor_id
	JOIN inventory.items i ON i.id = gl.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN purchase.purchase_orders o ON o.id = g.purchase_order_id`, 1)
	pendingBillsCount = strings.Replace(pendingBillsBase, "{{joins}}", "", 1)
)
