package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
)

// Sales reports of doc 13 §3.5 beyond the sales-by-dimension family: pending orders, deliveries
// waiting for an invoice, returns, discounts given and commissions per salesperson. Every one is a
// keyset-paged single statement inside the report transaction.

// SalesDocFilter selects the sales document reports.
type SalesDocFilter struct {
	CompanyID   uuid.UUID
	Range       Range     // returns, discounts, commissions
	AsOf        time.Time // pending orders and deliveries: the day lateness and waiting are counted on (default today)
	CustomerID  uuid.UUID
	ItemID      uuid.UUID
	WarehouseID uuid.UUID
	UserID      uuid.UUID // discounts: who posted the invoice
	SalesPerson uuid.UUID // commissions
	Status      string    // returns: posted or cancelled (default both)
}

func salesDocFilterFrom(p Params) (SalesDocFilter, error) {
	var f SalesDocFilter
	var err error
	if f.Range, err = p.rangeOf(); err != nil {
		return f, err
	}
	if f.AsOf, err = p.date("as_of"); err != nil {
		return f, err
	}
	if err = p.uuids([]string{"customer_id", "item_id", "warehouse_id", "user_id", "salesperson_id"},
		&f.CustomerID, &f.ItemID, &f.WarehouseID, &f.UserID, &f.SalesPerson); err != nil {
		return f, err
	}
	f.Status = p.str("status")
	return f, nil
}

func asOfOrToday(t time.Time) time.Time {
	if t.IsZero() {
		return today()
	}
	return day(t)
}

// daysBetween is the whole days from a to b (negative when b is before a).
func daysBetween(a, b time.Time) int { return int(day(b).Sub(day(a)).Hours() / 24) }

// ---------------------------------------------------------------------------------------------
// Pending orders: order lines not fully delivered

// PendingOrderRow is one open sales order line with quantity still to deliver.
type PendingOrderRow struct {
	Date         string      `json:"date"`
	OrderID      uuid.UUID   `json:"order_id"`
	DocNo        string      `json:"doc_no"`
	Status       string      `json:"status"`
	CustomerID   uuid.UUID   `json:"customer_id"`
	CustomerName string      `json:"customer_name"`
	ExpectedDate *string     `json:"expected_date"`
	DaysLate     *int        `json:"days_late"` // past the promised date on as_of
	LineNo       int         `json:"line_no"`
	ItemID       uuid.UUID   `json:"item_id"`
	ItemCode     string      `json:"item_code"`
	ItemName     string      `json:"item_name"`
	Uom          string      `json:"uom"`
	Ordered      dec.Decimal `json:"ordered"`
	Delivered    dec.Decimal `json:"delivered"`
	Pending      dec.Decimal `json:"pending"`
	PendingValue dec.Decimal `json:"pending_value"` // line total (without tax) for the pending quantity

	date time.Time
}

// PendingOrderTotals sum the open lines.
type PendingOrderTotals struct {
	Orders       int64       `json:"orders"`
	Lines        int64       `json:"lines"`
	PendingValue dec.Decimal `json:"pending_value"`
}

const pendingOrderWhere = `
	WHERE o.company_id = $1 AND o.status IN ('confirmed', 'picking', 'partially_delivered', 'on_hold') AND l.qty > l.qty_delivered
	  AND ($2::uuid IS NULL OR o.customer_id = $2) AND ($3::uuid IS NULL OR l.item_id = $3)
	  AND ($4::uuid IS NULL OR o.warehouse_id = $4) AND ($5::uuid[] IS NULL OR o.warehouse_id = ANY($5))`

const pendingOrderValue = `CASE WHEN l.qty > 0 THEN round(l.line_total * (l.qty - l.qty_delivered) / l.qty, 4) ELSE 0 END`

const pendingOrdersSQL = `
	SELECT o.doc_date, o.id, o.doc_no, o.status, o.customer_id, p.name, o.expected_date, l.line_no, i.id, i.code, i.name, u.code,
	       l.qty, l.qty_delivered, l.qty - l.qty_delivered, ` + pendingOrderValue + `
	FROM sales.sales_orders o
	JOIN sales.sales_order_lines l ON l.sales_order_id = o.id
	JOIN core.parties p ON p.id = o.customer_id
	JOIN inventory.items i ON i.id = l.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id` + pendingOrderWhere + `
	  AND (NOT $6 OR (o.doc_date, o.id, l.line_no) > ($7, $8, $9))
	ORDER BY o.doc_date, o.id, l.line_no
	LIMIT $10`

// PendingOrders lists the lines of open sales orders that still have quantity to deliver, oldest
// order first.
func (s *Service) PendingOrders(ctx context.Context, f SalesDocFilter, pg PageReq) (Page[PendingOrderRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[PendingOrderRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PendingOrderRow]{}, err
	}
	asOf := asOfOrToday(f.AsOf)
	base := []any{co, nullUUID(f.CustomerID), nullUUID(f.ItemID), nullUUID(f.WarehouseID), scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, pendingOrdersSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (PendingOrderRow, error) {
			var x PendingOrderRow
			var expected *time.Time
			err := r.Scan(&x.date, &x.OrderID, &x.DocNo, &x.Status, &x.CustomerID, &x.CustomerName, &expected, &x.LineNo, &x.ItemID, &x.ItemCode,
				&x.ItemName, &x.Uom, &x.Ordered, &x.Delivered, &x.Pending, &x.PendingValue)
			x.Date, x.ExpectedDate = ymd(x.date), ymdp(expected)
			if expected != nil && asOf.After(*expected) {
				n := daysBetween(*expected, asOf)
				x.DaysLate = &n
			}
			return x, err
		},
		func(x PendingOrderRow) any { return dateCursor{x.date, x.OrderID, x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t PendingOrderTotals
			err := tx.QueryRow(ctx, `
				SELECT count(DISTINCT o.id), count(*), coalesce(sum(`+pendingOrderValue+`), 0)
				FROM sales.sales_orders o JOIN sales.sales_order_lines l ON l.sales_order_id = o.id`+pendingOrderWhere, base...).
				Scan(&t.Orders, &t.Lines, &t.PendingValue)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Pending deliveries: delivered, not yet invoiced

// PendingDeliveryRow is one line of a delivery that has no invoice yet.
type PendingDeliveryRow struct {
	Date           string      `json:"date"`
	DeliveryID     uuid.UUID   `json:"delivery_id"`
	DocNo          string      `json:"doc_no"`
	CustomerID     uuid.UUID   `json:"customer_id"`
	CustomerName   string      `json:"customer_name"`
	OrderID        *uuid.UUID  `json:"order_id"`
	OrderNo        *string     `json:"order_no"`
	DaysWaiting    int         `json:"days_waiting"` // since the delivery, on as_of
	LineNo         int         `json:"line_no"`
	ItemID         uuid.UUID   `json:"item_id"`
	ItemCode       string      `json:"item_code"`
	ItemName       string      `json:"item_name"`
	Uom            string      `json:"uom"`
	Delivered      dec.Decimal `json:"delivered"`       // on this delivery line
	OrderDelivered dec.Decimal `json:"order_delivered"` // on the order line, all deliveries
	OrderInvoiced  dec.Decimal `json:"order_invoiced"`  // on the order line, all invoices
	Value          dec.Decimal `json:"value"`           // the order line's price for the delivered quantity, without tax

	date time.Time
}

// PendingDeliveryTotals sum the lines waiting for an invoice.
type PendingDeliveryTotals struct {
	Deliveries int64       `json:"deliveries"`
	Lines      int64       `json:"lines"`
	Value      dec.Decimal `json:"value"`
}

const pendingDeliveryWhere = `
	WHERE d.company_id = $1 AND d.status = 'delivered' AND d.invoice_id IS NULL
	  AND ($2::uuid IS NULL OR d.customer_id = $2) AND ($3::uuid IS NULL OR dl.item_id = $3)
	  AND ($4::uuid IS NULL OR d.warehouse_id = $4) AND ($5::uuid[] IS NULL OR d.warehouse_id = ANY($5))`

const pendingDeliveryValue = `CASE WHEN sol.qty > 0 THEN round(sol.line_total * dl.qty / sol.qty, 4) ELSE 0 END`

const pendingDeliveriesSQL = `
	SELECT d.doc_date, d.id, d.doc_no, d.customer_id, p.name, o.id, o.doc_no, dl.line_no, i.id, i.code, i.name, u.code, dl.qty,
	       coalesce(sol.qty_delivered, dl.qty), coalesce(sol.qty_invoiced, 0), coalesce(` + pendingDeliveryValue + `, 0)
	FROM sales.deliveries d
	JOIN sales.delivery_lines dl ON dl.delivery_id = d.id
	JOIN core.parties p ON p.id = d.customer_id
	JOIN inventory.items i ON i.id = dl.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN sales.sales_order_lines sol ON sol.id = dl.sales_order_line_id
	LEFT JOIN sales.sales_orders o ON o.id = d.sales_order_id` + pendingDeliveryWhere + `
	  AND (NOT $6 OR (d.doc_date, d.id, dl.line_no) > ($7, $8, $9))
	ORDER BY d.doc_date, d.id, dl.line_no
	LIMIT $10`

// PendingDeliveries lists the lines of posted deliveries no invoice has taken yet, oldest first.
func (s *Service) PendingDeliveries(ctx context.Context, f SalesDocFilter, pg PageReq) (Page[PendingDeliveryRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[PendingDeliveryRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PendingDeliveryRow]{}, err
	}
	asOf := asOfOrToday(f.AsOf)
	base := []any{co, nullUUID(f.CustomerID), nullUUID(f.ItemID), nullUUID(f.WarehouseID), scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, pendingDeliveriesSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (PendingDeliveryRow, error) {
			var x PendingDeliveryRow
			err := r.Scan(&x.date, &x.DeliveryID, &x.DocNo, &x.CustomerID, &x.CustomerName, &x.OrderID, &x.OrderNo, &x.LineNo, &x.ItemID, &x.ItemCode,
				&x.ItemName, &x.Uom, &x.Delivered, &x.OrderDelivered, &x.OrderInvoiced, &x.Value)
			x.Date, x.DaysWaiting = ymd(x.date), max(daysBetween(x.date, asOf), 0)
			return x, err
		},
		func(x PendingDeliveryRow) any { return dateCursor{x.date, x.DeliveryID, x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t PendingDeliveryTotals
			err := tx.QueryRow(ctx, `
				SELECT count(DISTINCT d.id), count(*), coalesce(sum(`+pendingDeliveryValue+`), 0)
				FROM sales.deliveries d JOIN sales.delivery_lines dl ON dl.delivery_id = d.id
				LEFT JOIN sales.sales_order_lines sol ON sol.id = dl.sales_order_line_id`+pendingDeliveryWhere, base...).
				Scan(&t.Deliveries, &t.Lines, &t.Value)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Sales returns (credit notes)

// SalesReturnRow is one line of a sales return.
type SalesReturnRow struct {
	Date         string       `json:"date"`
	ReturnID     uuid.UUID    `json:"return_id"`
	DocNo        string       `json:"doc_no"`
	Status       string       `json:"status"`
	CustomerID   *uuid.UUID   `json:"customer_id"`
	CustomerName string       `json:"customer_name"`
	InvoiceID    *uuid.UUID   `json:"invoice_id"`
	InvoiceNo    *string      `json:"invoice_no"` // nil for a return without an invoice
	LineNo       int          `json:"line_no"`
	ItemID       uuid.UUID    `json:"item_id"`
	ItemCode     string       `json:"item_code"`
	ItemName     string       `json:"item_name"`
	LotNo        *string      `json:"lot_no"`
	Qty          dec.Decimal  `json:"qty"`
	Uom          string       `json:"uom"`
	UnitPrice    dec.Decimal  `json:"unit_price"`
	Amount       dec.Decimal  `json:"amount"` // credited, without tax
	Cost         *dec.Decimal `json:"cost"`   // back into stock (inventory.cost.view)
	RefundMethod string       `json:"refund_method"`
	Reason       *string      `json:"reason"`

	date time.Time
}

// SalesReturnTotals sum the posted lines.
type SalesReturnTotals struct {
	Returns int64        `json:"returns"`
	Lines   int64        `json:"lines"`
	Amount  dec.Decimal  `json:"amount"`
	Cost    *dec.Decimal `json:"cost"`
}

const salesReturnWhere = `
	WHERE r.company_id = $1 AND r.doc_date >= $2 AND r.doc_date <= $3
	  AND ($4::uuid IS NULL OR r.customer_id = $4) AND ($5::uuid IS NULL OR rl.item_id = $5)
	  AND (($6 = '' AND r.status IN ('posted', 'cancelled')) OR r.status = $6)
	  AND ($7::uuid IS NULL OR r.warehouse_id = $7) AND ($8::uuid[] IS NULL OR r.warehouse_id = ANY($8))`

const salesReturnsSQL = `
	SELECT r.doc_date, r.id, r.doc_no, r.status, r.customer_id, coalesce(p.name, 'Walk-in'), r.invoice_id, k.doc_no, rl.line_no, i.id, i.code, i.name,
	       CASE WHEN rl.lot_id <> ` + nilLot + ` THEN lt.lot_no END, rl.qty, u.code, rl.unit_price, rl.line_total, rl.cost_total, r.refund_method, r.reason
	FROM sales.sales_returns r
	JOIN sales.sales_return_lines rl ON rl.sales_return_id = r.id
	JOIN inventory.items i ON i.id = rl.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN core.parties p ON p.id = r.customer_id
	LEFT JOIN sales.invoice_keys k ON k.id = r.invoice_id
	LEFT JOIN inventory.lots lt ON lt.id = rl.lot_id` + salesReturnWhere + `
	  AND (NOT $9 OR (r.doc_date, r.id, rl.line_no) > ($10, $11, $12))
	ORDER BY r.doc_date, r.id, rl.line_no
	LIMIT $13`

// SalesReturns lists the lines of sales returns (credit notes) dated in the range.
func (s *Service) SalesReturns(ctx context.Context, f SalesDocFilter, pg PageReq) (Page[SalesReturnRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[SalesReturnRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[SalesReturnRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[SalesReturnRow]{}, err
	}
	base := []any{co, rg.From, rg.To, nullUUID(f.CustomerID), nullUUID(f.ItemID), f.Status, nullUUID(f.WarehouseID), scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, salesReturnsSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (SalesReturnRow, error) {
			var x SalesReturnRow
			var cost dec.Decimal
			err := r.Scan(&x.date, &x.ReturnID, &x.DocNo, &x.Status, &x.CustomerID, &x.CustomerName, &x.InvoiceID, &x.InvoiceNo, &x.LineNo, &x.ItemID,
				&x.ItemCode, &x.ItemName, &x.LotNo, &x.Qty, &x.Uom, &x.UnitPrice, &x.Amount, &cost, &x.RefundMethod, &x.Reason)
			x.Date, x.Cost = ymd(x.date), costOnly(ctx, cost)
			return x, err
		},
		func(x SalesReturnRow) any { return dateCursor{x.date, x.ReturnID, x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t SalesReturnTotals
			var cost dec.Decimal
			err := tx.QueryRow(ctx, `
				SELECT count(DISTINCT r.id), count(*), coalesce(sum(rl.line_total) FILTER (WHERE r.status = 'posted'), 0),
				       coalesce(sum(rl.cost_total) FILTER (WHERE r.status = 'posted'), 0)
				FROM sales.sales_returns r JOIN sales.sales_return_lines rl ON rl.sales_return_id = r.id`+salesReturnWhere, base...).
				Scan(&t.Returns, &t.Lines, &t.Amount, &cost)
			t.Cost = costOnly(ctx, cost)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Discounts given

// DiscountRow is one invoice line sold with a discount or free.
type DiscountRow struct {
	Date         string      `json:"date"`
	InvoiceID    uuid.UUID   `json:"invoice_id"`
	DocNo        string      `json:"doc_no"`
	Kind         string      `json:"kind"` // invoice, quick, pos
	CustomerName string      `json:"customer_name"`
	LineNo       int         `json:"line_no"`
	ItemID       uuid.UUID   `json:"item_id"`
	ItemCode     string      `json:"item_code"`
	ItemName     string      `json:"item_name"`
	Qty          dec.Decimal `json:"qty"` // base unit
	Uom          string      `json:"uom"`
	ListPrice    dec.Decimal `json:"list_price"` // the item's sale price per base unit (today)
	UnitPrice    dec.Decimal `json:"unit_price"` // charged, per entered unit
	Discount     dec.Decimal `json:"discount"`   // line discount
	Free         bool        `json:"free"`
	FreeValue    dec.Decimal `json:"free_value"` // a free line at the list price
	Given        dec.Decimal `json:"given"`      // discount + free value
	LineTotal    dec.Decimal `json:"line_total"`
	UserID       *uuid.UUID  `json:"user_id"`
	UserName     *string     `json:"user_name"` // who posted the invoice

	date time.Time
}

// DiscountTotals sum the discounts of the range.
type DiscountTotals struct {
	Lines     int64       `json:"lines"`
	Discount  dec.Decimal `json:"discount"`
	FreeValue dec.Decimal `json:"free_value"`
	Given     dec.Decimal `json:"given"`
}

// The invoice tables are partitioned by doc_date: both sides carry the date bounds.
const discountWhere = `
	WHERE v.company_id = $1 AND l.company_id = $1 AND v.status = 'posted'
	  AND v.doc_date >= $2 AND v.doc_date <= $3 AND l.doc_date >= $2 AND l.doc_date <= $3
	  AND (l.discount <> 0 OR l.is_free)
	  AND ($4::uuid IS NULL OR v.customer_id = $4) AND ($5::uuid IS NULL OR l.item_id = $5) AND ($6::uuid IS NULL OR v.created_by = $6)
	  AND ($7::uuid IS NULL OR v.warehouse_id = $7) AND ($8::uuid[] IS NULL OR v.warehouse_id = ANY($8))`

const discountFreeValue = `CASE WHEN l.is_free THEN round(i.sale_price * l.qty, 2) ELSE 0 END`

const discountsSQL = `
	SELECT l.doc_date, v.id, v.doc_no, v.kind, coalesce(p.name, 'Walk-in'), l.line_no, i.id, i.code, i.name, l.qty, u.code, i.sale_price,
	       l.unit_price, l.discount, l.is_free, ` + discountFreeValue + `, l.line_total, v.created_by, us.full_name
	FROM sales.invoice_lines l
	JOIN sales.invoices v ON v.id = l.invoice_id AND v.doc_date = l.doc_date
	JOIN inventory.items i ON i.id = l.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN core.parties p ON p.id = v.customer_id
	LEFT JOIN core.users us ON us.id = v.created_by` + discountWhere + `
	  AND (NOT $9 OR (l.doc_date, l.invoice_id, l.line_no) > ($10, $11, $12))
	ORDER BY l.doc_date, l.invoice_id, l.line_no
	LIMIT $13`

// Discounts lists the invoice lines sold with a discount or given free, with who posted them.
func (s *Service) Discounts(ctx context.Context, f SalesDocFilter, pg PageReq) (Page[DiscountRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[DiscountRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[DiscountRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[DiscountRow]{}, err
	}
	base := []any{co, rg.From, rg.To, nullUUID(f.CustomerID), nullUUID(f.ItemID), nullUUID(f.UserID), nullUUID(f.WarehouseID), scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, discountsSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (DiscountRow, error) {
			var x DiscountRow
			err := r.Scan(&x.date, &x.InvoiceID, &x.DocNo, &x.Kind, &x.CustomerName, &x.LineNo, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Qty, &x.Uom,
				&x.ListPrice, &x.UnitPrice, &x.Discount, &x.Free, &x.FreeValue, &x.LineTotal, &x.UserID, &x.UserName)
			x.Date, x.Given = ymd(x.date), x.Discount.Add(x.FreeValue)
			return x, err
		},
		func(x DiscountRow) any { return dateCursor{x.date, x.InvoiceID, x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t DiscountTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(l.discount), 0), coalesce(sum(`+discountFreeValue+`), 0)
				FROM sales.invoice_lines l
				JOIN sales.invoices v ON v.id = l.invoice_id AND v.doc_date = l.doc_date
				JOIN inventory.items i ON i.id = l.item_id`+discountWhere, base...).Scan(&t.Lines, &t.Discount, &t.FreeValue)
			t.Given = t.Discount.Add(t.FreeValue)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Commissions per salesperson

// CommissionRow is one salesperson's commission in the range (sales.commissions, net of returns
// and cancellations).
type CommissionRow struct {
	SalespersonID   uuid.UUID    `json:"salesperson_id"`
	SalespersonName string       `json:"salesperson_name"`
	Invoices        int64        `json:"invoices"`    // invoices that accrued commission
	Sales           dec.Decimal  `json:"sales"`       // commissionable revenue, net of returns
	ProfitBase      dec.Decimal  `json:"profit_base"` // profit of profit-based lines, net of returns
	Accrued         dec.Decimal  `json:"accrued"`     // on invoices
	Reversed        dec.Decimal  `json:"reversed"`    // by returns and cancellations (negative)
	Commission      dec.Decimal  `json:"commission"`  // accrued + reversed
	RatePct         *dec.Decimal `json:"rate_pct"`    // commission ÷ (sales + profit base) × 100
}

// CommissionTotals sum the salespeople.
type CommissionTotals struct {
	Salespeople int64       `json:"salespeople"`
	Sales       dec.Decimal `json:"sales"`
	Accrued     dec.Decimal `json:"accrued"`
	Reversed    dec.Decimal `json:"reversed"`
	Commission  dec.Decimal `json:"commission"`
}

const commissionAgg = `
	SELECT c.salesperson_id, coalesce(us.full_name, 'Unknown') AS name,
	       count(DISTINCT c.invoice_id) FILTER (WHERE c.source_type = $5) AS invoices,
	       coalesce(sum(c.base_amount) FILTER (WHERE c.basis = 'revenue'), 0) AS sales,
	       coalesce(sum(c.base_amount) FILTER (WHERE c.basis = 'profit'), 0) AS profit_base,
	       coalesce(sum(c.amount) FILTER (WHERE c.source_type = $5), 0) AS accrued,
	       coalesce(sum(c.amount) FILTER (WHERE c.source_type <> $5), 0) AS reversed,
	       sum(c.amount) AS commission
	FROM sales.commissions c
	LEFT JOIN core.users us ON us.id = c.salesperson_id
	WHERE c.company_id = $1 AND c.doc_date >= $2 AND c.doc_date <= $3 AND ($4::uuid IS NULL OR c.salesperson_id = $4)
	GROUP BY c.salesperson_id, us.full_name`

const commissionsSQL = `
	SELECT x.salesperson_id, x.name, x.invoices, x.sales, x.profit_base, x.accrued, x.reversed, x.commission
	FROM (` + commissionAgg + `) x
	WHERE (NOT $6 OR (x.name, x.salesperson_id) > ($7, $8))
	ORDER BY x.name, x.salesperson_id
	LIMIT $9`

// Commissions lists the commission of every salesperson in the range, by name.
func (s *Service) Commissions(ctx context.Context, f SalesDocFilter, pg PageReq) (Page[CommissionRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[CommissionRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[CommissionRow]{}, err
	}
	var cur groupCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[CommissionRow]{}, err
	}
	base := []any{co, rg.From, rg.To, nullUUID(f.SalesPerson), sales.SrcInvoice}
	return listQuery(ctx, s, pg, commissionsSQL, append(append([]any{}, base...), after, cur.N, cur.ID),
		func(r pgx.CollectableRow) (CommissionRow, error) {
			var x CommissionRow
			err := r.Scan(&x.SalespersonID, &x.SalespersonName, &x.Invoices, &x.Sales, &x.ProfitBase, &x.Accrued, &x.Reversed, &x.Commission)
			x.RatePct = pctOf(x.Commission, x.Sales.Add(x.ProfitBase))
			return x, err
		},
		func(x CommissionRow) any { return groupCursor{N: x.SalespersonName, ID: x.SalespersonID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t CommissionTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(x.sales), 0), coalesce(sum(x.accrued), 0), coalesce(sum(x.reversed), 0), coalesce(sum(x.commission), 0)
				FROM (`+commissionAgg+`) x`, base...).Scan(&t.Salespeople, &t.Sales, &t.Accrued, &t.Reversed, &t.Commission)
			return t, err
		})
}

// ---- catalog ----

func init() {
	salesDoc := func(id, title string, header []string) listReport {
		return listReport{ID: id, Title: title, Permission: PermSales, Header: header}
	}
	register(salesDoc("sales.pending_orders", "Pending sales orders", []string{"Date", "Order", "Status", "Customer", "Promised", "Days late",
		"Line", "Item code", "Item", "Unit", "Ordered", "Delivered", "Pending", "Pending value"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PendingOrderRow], error) {
			f, err := salesDocFilterFrom(p)
			if err != nil {
				return Page[PendingOrderRow]{}, err
			}
			return s.PendingOrders(ctx, f, pg)
		},
		func(x PendingOrderRow) []string {
			return []string{x.Date, x.DocNo, x.Status, x.CustomerName, sp(x.ExpectedDate), ip(x.DaysLate), ii(x.LineNo), x.ItemCode, x.ItemName, x.Uom,
				ds(x.Ordered), ds(x.Delivered), ds(x.Pending), ds(x.PendingValue)}
		})
	register(salesDoc("sales.pending_deliveries", "Deliveries not invoiced", []string{"Date", "Delivery", "Order", "Customer", "Days waiting",
		"Line", "Item code", "Item", "Unit", "Delivered", "Order delivered", "Order invoiced", "Value"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[PendingDeliveryRow], error) {
			f, err := salesDocFilterFrom(p)
			if err != nil {
				return Page[PendingDeliveryRow]{}, err
			}
			return s.PendingDeliveries(ctx, f, pg)
		},
		func(x PendingDeliveryRow) []string {
			return []string{x.Date, x.DocNo, sp(x.OrderNo), x.CustomerName, ii(x.DaysWaiting), ii(x.LineNo), x.ItemCode, x.ItemName, x.Uom,
				ds(x.Delivered), ds(x.OrderDelivered), ds(x.OrderInvoiced), ds(x.Value)}
		})
	register(salesDoc("sales.returns", "Sales returns", []string{"Date", "Credit note", "Status", "Customer", "Invoice", "Line", "Item code", "Item",
		"Lot", "Qty", "Unit", "Unit price", "Amount", "Cost", "Refund", "Reason"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[SalesReturnRow], error) {
			f, err := salesDocFilterFrom(p)
			if err != nil {
				return Page[SalesReturnRow]{}, err
			}
			return s.SalesReturns(ctx, f, pg)
		},
		func(x SalesReturnRow) []string {
			return []string{x.Date, x.DocNo, x.Status, x.CustomerName, sp(x.InvoiceNo), ii(x.LineNo), x.ItemCode, x.ItemName, sp(x.LotNo), ds(x.Qty),
				x.Uom, ds(x.UnitPrice), ds(x.Amount), dp(x.Cost), x.RefundMethod, sp(x.Reason)}
		})
	register(salesDoc("sales.discounts", "Discounts given", []string{"Date", "Invoice", "Kind", "Customer", "Line", "Item code", "Item", "Qty", "Unit",
		"List price", "Unit price", "Discount", "Free", "Free value", "Given", "Line total", "User"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[DiscountRow], error) {
			f, err := salesDocFilterFrom(p)
			if err != nil {
				return Page[DiscountRow]{}, err
			}
			return s.Discounts(ctx, f, pg)
		},
		func(x DiscountRow) []string {
			return []string{x.Date, x.DocNo, x.Kind, x.CustomerName, ii(x.LineNo), x.ItemCode, x.ItemName, ds(x.Qty), x.Uom, ds(x.ListPrice),
				ds(x.UnitPrice), ds(x.Discount), bs(x.Free), ds(x.FreeValue), ds(x.Given), ds(x.LineTotal), sp(x.UserName)}
		})
	register(salesDoc("sales.commissions", "Commissions", []string{"Salesperson", "Invoices", "Sales", "Profit base", "Accrued", "Reversed",
		"Commission", "Rate %"}),
		func(ctx context.Context, s *Service, p Params, pg PageReq) (Page[CommissionRow], error) {
			f, err := salesDocFilterFrom(p)
			if err != nil {
				return Page[CommissionRow]{}, err
			}
			return s.Commissions(ctx, f, pg)
		},
		func(x CommissionRow) []string {
			return []string{x.SalespersonName, i64(x.Invoices), ds(x.Sales), ds(x.ProfitBase), ds(x.Accrued), ds(x.Reversed), ds(x.Commission),
				dp(x.RatePct)}
		})

	statusOpts := "status(posted|cancelled)"
	describe("sales.pending_orders", toDoc("sales.sales_order", "order_id"), "as_of", "customer_id", "item_id", "warehouse_id")
	describe("sales.pending_deliveries", toDoc("sales.delivery", "delivery_id"), "as_of", "customer_id", "item_id", "warehouse_id")
	describe("sales.returns", toDoc("sales.sales_return", "return_id"), "range", "from", "to", "customer_id", "item_id", "warehouse_id", statusOpts)
	describe("sales.discounts", toDoc("sales.invoice", "invoice_id"), "range", "from", "to", "user_id", "item_id", "customer_id", "warehouse_id")
	describe("sales.commissions", toReport("profit.by_salesperson", "salesperson_id", "salesperson_id"), "range", "from", "to", "salesperson_id")
}
