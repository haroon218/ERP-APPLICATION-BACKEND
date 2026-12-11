package sales

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// The advanced selling chain: quotation → sales order → delivery → invoice.
//
//	quotation     nothing is posted
//	sales order   reserves stock, checks the customer's credit
//	delivery      stock out at cost: Dr COGS / Cr Inventory
//	invoice       Dr AR / Cr Sales for what was delivered (no stock moves of its own)

// OrderLine is a line of a quotation or a sales order.
type OrderLine struct {
	ItemID    uuid.UUID    `json:"item_id"`
	Qty       dec.Decimal  `json:"qty"`
	UomID     uuid.UUID    `json:"uom_id"`
	Uom       string       `json:"uom"`
	UnitPrice *dec.Decimal `json:"unit_price"` // per entered unit; nil = price list / item price
	Discount  dec.Decimal  `json:"discount"`
}

type pricedLine struct {
	item      inventory.Item
	uomID     uuid.UUID
	entered   dec.Decimal
	factor    dec.Decimal
	qty       dec.Decimal
	price     dec.Decimal
	discount  dec.Decimal
	lineTotal dec.Decimal
}

func priceOrderLines(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, lines []OrderLine, priceListID uuid.UUID, date time.Time) ([]pricedLine, dec.Decimal, error) {
	if len(lines) == 0 {
		return nil, dec.Zero, apperr.Validation("no_lines", "add at least one item")
	}
	itemIDs := make([]uuid.UUID, 0, len(lines))
	for _, l := range lines {
		itemIDs = append(itemIDs, l.ItemID)
	}
	items, err := inventory.GetItems(ctx, tx, itemIDs)
	if err != nil {
		return nil, dec.Zero, err
	}
	out := make([]pricedLine, 0, len(lines))
	total := dec.Zero
	for i, l := range lines {
		it, found := items[l.ItemID]
		if !found || it.CompanyID != companyID {
			return nil, dec.Zero, apperr.Validation("item_not_found", "line %d: the item does not exist", i+1)
		}
		if it.ItemType == "combo" {
			return nil, dec.Zero, apperr.Validation("combo_not_allowed", "line %d: sell the combo %s through a Quick Sale or the POS", i+1, it.Name)
		}
		if !l.Qty.IsPositive() || l.Discount.IsNegative() {
			return nil, dec.Zero, apperr.Validation("bad_line", "line %d: quantity must be greater than zero and the discount cannot be negative", i+1)
		}
		uomID, err := resolveUom(ctx, tx, it, l.UomID, l.Uom)
		if err != nil {
			return nil, dec.Zero, err
		}
		conv, err := inventory.ToBase(ctx, tx, it, it.StdQty2PerQty, l.Qty, uomID)
		if err != nil {
			return nil, dec.Zero, err
		}
		var price dec.Decimal
		if l.UnitPrice != nil {
			price = *l.UnitPrice
		} else if price, err = defaultPrice(ctx, tx, it, uomID, conv.Factor, l.Qty, priceListID, date); err != nil {
			return nil, dec.Zero, err
		}
		if price.IsNegative() {
			return nil, dec.Zero, apperr.Validation("bad_price", "line %d: the price cannot be negative", i+1)
		}
		gross := money2(l.Qty.Mul(price))
		disc := dec.Money(l.Discount)
		if disc.GreaterThan(gross) {
			return nil, dec.Zero, apperr.Validation("bad_discount", "line %d: the discount is more than the line amount", i+1)
		}
		p := pricedLine{item: it, uomID: uomID, entered: l.Qty, factor: dec.Cost(dec.Div(conv.Qty, l.Qty)), qty: conv.Qty, price: price, discount: disc, lineTotal: gross.Sub(disc)}
		out = append(out, p)
		total = total.Add(p.lineTotal)
	}
	return out, total, nil
}

// QuotationInput is a price offer to a customer. Nothing is posted.
type QuotationInput struct {
	CompanyID     uuid.UUID   `json:"company_id"`
	CustomerID    uuid.UUID   `json:"customer_id"`
	Date          time.Time   `json:"-"`
	DocDate       string      `json:"date"`
	ValidUntil    time.Time   `json:"-"`
	ValidUntilStr string      `json:"valid_until"`
	Lines         []OrderLine `json:"lines"`
	Notes         string      `json:"notes"`
}

// DocResult identifies a created document.
type DocResult struct {
	ID       uuid.UUID   `json:"id"`
	DocNo    string      `json:"doc_no"`
	Status   string      `json:"status"`
	Total    dec.Decimal `json:"total"`
	Warnings []string    `json:"warnings"`
}

// CreateQuotation stores a quotation.
func (s *Service) CreateQuotation(ctx context.Context, in QuotationInput) (DocResult, error) {
	var out DocResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	if in.ValidUntil.IsZero() && in.ValidUntilStr != "" {
		if in.ValidUntil, err = parseDate(in.ValidUntilStr); err != nil {
			return out, err
		}
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, err := tenantID(ctx)
		if err != nil {
			return err
		}
		cust, err := loadCustomer(ctx, tx, in.CompanyID, in.CustomerID)
		if err != nil {
			return err
		}
		lines, total, err := priceOrderLines(ctx, tx, in.CompanyID, in.Lines, cust.PriceListID, date)
		if err != nil {
			return err
		}
		out = DocResult{ID: ids.New(), Status: "sent", Total: total}
		if out.DocNo, err = numbering.Next(ctx, tx, in.CompanyID, SrcQuotation, "QT"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.quotations (id, tenant_id, company_id, doc_no, doc_date, valid_until, customer_id, status, total, notes, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'sent', $8, $9, $10, $10)`,
			out.ID, tid, in.CompanyID, out.DocNo, date, nullDate(in.ValidUntil), in.CustomerID, total, nullStr(in.Notes), userID(ctx)); err != nil {
			return err
		}
		for i, l := range lines {
			if _, err := tx.Exec(ctx, `
				INSERT INTO sales.quotation_lines (id, tenant_id, quotation_id, line_no, item_id, entered_qty, entered_uom_id, unit_price, discount, line_total)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				ids.New(), tid, out.ID, i+1, l.item.ID, l.entered, l.uomID, dec.Cost(l.price), l.discount, l.lineTotal); err != nil {
				return err
			}
		}
		return s.emit(ctx, tx, "sales.quotation.created", map[string]any{"quotation_id": out.ID, "company_id": in.CompanyID, "customer_id": in.CustomerID, "total": total.String()})
	})
	return out, err
}

// OrderInput is a sales order: the customer's confirmed order, before delivery.
type OrderInput struct {
	CompanyID       uuid.UUID   `json:"company_id"`
	CustomerID      uuid.UUID   `json:"customer_id"`
	WarehouseID     uuid.UUID   `json:"warehouse_id"`
	Date            time.Time   `json:"-"`
	DocDate         string      `json:"date"`
	ExpectedDate    time.Time   `json:"-"`
	ExpectedDateStr string      `json:"expected_date"`
	Lines           []OrderLine `json:"lines"`
	Notes           string      `json:"notes"`
	// OverrideCredit lets an order through that the customer's credit policy would block.
	OverrideCredit bool `json:"override_credit"`
	// AllowBackorder accepts the order when stock is short and reserves what there is.
	AllowBackorder bool `json:"allow_backorder"`
	// QuotationID converts a quotation: its lines are used when Lines is empty.
	QuotationID uuid.UUID `json:"quotation_id"`
}

// OrderLineResult is a line of a sales order (quantities in the base unit).
type OrderLineResult struct {
	ID           uuid.UUID   `json:"id"`
	ItemID       uuid.UUID   `json:"item_id"`
	Qty          dec.Decimal `json:"qty"`
	QtyDelivered dec.Decimal `json:"qty_delivered"`
	QtyInvoiced  dec.Decimal `json:"qty_invoiced"`
	Reserved     dec.Decimal `json:"reserved"`
	UnitPrice    dec.Decimal `json:"unit_price"`
	LineTotal    dec.Decimal `json:"line_total"`
}

// OrderResult is a sales order.
type OrderResult struct {
	ID       uuid.UUID         `json:"id"`
	DocNo    string            `json:"doc_no"`
	Status   string            `json:"status"`
	Total    dec.Decimal       `json:"total"`
	Warnings []string          `json:"warnings"`
	Lines    []OrderLineResult `json:"lines"`
}

// freeStock is what is on hand and available minus what open orders have reserved.
func freeStock(ctx context.Context, tx pgx.Tx, companyID, itemID, warehouseID uuid.UUID) (dec.Decimal, error) {
	onHand, err := inventory.OnHand(ctx, tx, companyID, itemID, warehouseID, inventory.StateAvailable)
	if err != nil {
		return dec.Zero, err
	}
	var reserved dec.Decimal
	err = tx.QueryRow(ctx, `
		SELECT coalesce(sum(qty), 0) FROM inventory.stock_reservations
		WHERE company_id = $1 AND item_id = $2 AND warehouse_id = $3 AND released_at IS NULL AND (expires_at IS NULL OR expires_at > now())`,
		companyID, itemID, warehouseID).Scan(&reserved)
	return onHand.Sub(reserved), err
}

// CreateSalesOrder confirms an order: it checks the customer's credit (balance plus this order
// against the limit, and overdue bills) and reserves the stock. Reservations hold stock against
// other sales orders; they are released on delivery or cancellation.
func (s *Service) CreateSalesOrder(ctx context.Context, in OrderInput) (OrderResult, error) {
	var out OrderResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	if in.ExpectedDate.IsZero() && in.ExpectedDateStr != "" {
		if in.ExpectedDate, err = parseDate(in.ExpectedDateStr); err != nil {
			return out, err
		}
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, err := tenantID(ctx)
		if err != nil {
			return err
		}
		if in.QuotationID != uuid.Nil {
			var qStatus string
			var qCustomer uuid.UUID
			err := tx.QueryRow(ctx, `SELECT status, customer_id FROM sales.quotations WHERE id = $1 AND company_id = $2 FOR UPDATE`, in.QuotationID, in.CompanyID).Scan(&qStatus, &qCustomer)
			if err == pgx.ErrNoRows {
				return apperr.NotFound("quotation")
			}
			if err != nil {
				return err
			}
			if qStatus == "converted" || qStatus == "cancelled" || qStatus == "rejected" {
				return apperr.Conflict("quotation_closed", "the quotation is already %s", qStatus)
			}
			if in.CustomerID == uuid.Nil {
				in.CustomerID = qCustomer
			}
			if len(in.Lines) == 0 {
				rows, err := tx.Query(ctx, `SELECT item_id, entered_qty, entered_uom_id, unit_price, discount FROM sales.quotation_lines WHERE quotation_id = $1 ORDER BY line_no`, in.QuotationID)
				if err != nil {
					return err
				}
				for rows.Next() {
					var l OrderLine
					var price dec.Decimal
					if err := rows.Scan(&l.ItemID, &l.Qty, &l.UomID, &price, &l.Discount); err != nil {
						rows.Close()
						return err
					}
					l.UnitPrice = &price
					in.Lines = append(in.Lines, l)
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
			}
		}
		cust, err := loadCustomer(ctx, tx, in.CompanyID, in.CustomerID)
		if err != nil {
			return err
		}
		branchID, err := checkWarehouse(ctx, tx, in.CompanyID, in.WarehouseID)
		if err != nil {
			return err
		}
		lines, total, err := priceOrderLines(ctx, tx, in.CompanyID, in.Lines, cust.PriceListID, date)
		if err != nil {
			return err
		}
		warnings, err := checkCredit(ctx, tx, in.CompanyID, cust, date, uuid.Nil, total, in.OverrideCredit)
		if err != nil {
			return err
		}
		var lockIDs []uuid.UUID
		for _, l := range lines {
			lockIDs = append(lockIDs, l.item.ID)
		}
		if err := lockPools(ctx, tx, in.CompanyID, lockIDs); err != nil {
			return err
		}
		out = OrderResult{ID: ids.New(), Status: "confirmed", Total: total, Warnings: warnings}
		if out.DocNo, err = numbering.Next(ctx, tx, in.CompanyID, SrcSalesOrder, "SO"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.sales_orders (id, tenant_id, company_id, branch_id, doc_no, doc_date, customer_id, warehouse_id, quotation_id, status, total,
				expected_date, notes, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'confirmed', $10, $11, $12, $13, $13)`,
			out.ID, tid, in.CompanyID, nullUUID(branchID), out.DocNo, date, in.CustomerID, in.WarehouseID, nullUUID(in.QuotationID), total,
			nullDate(in.ExpectedDate), nullStr(in.Notes), userID(ctx)); err != nil {
			return err
		}
		short := false
		for i, l := range lines {
			lineID := ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO sales.sales_order_lines (id, tenant_id, sales_order_id, line_no, item_id, entered_qty, entered_uom_id, uom_factor, qty, unit_price, discount, line_total)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
				lineID, tid, out.ID, i+1, l.item.ID, l.entered, l.uomID, l.factor, l.qty, dec.Cost(l.price), l.discount, l.lineTotal); err != nil {
				return err
			}
			reserved := dec.Zero
			if l.item.Stocked() {
				free, err := freeStock(ctx, tx, in.CompanyID, l.item.ID, in.WarehouseID)
				if err != nil {
					return err
				}
				reserved = l.qty
				if free.LessThan(l.qty) {
					if !in.AllowBackorder {
						return &apperr.Error{Status: 409, Code: "insufficient_stock", Title: "Not enough stock",
							Detail: l.item.Name + ": " + free.String() + " " + l.item.BaseUomCode + " free, " + l.qty.String() + " ordered"}
					}
					short = true
					reserved = free
					if reserved.IsNegative() {
						reserved = dec.Zero
					}
				}
				if reserved.IsPositive() {
					if _, err := tx.Exec(ctx, `
						INSERT INTO inventory.stock_reservations (id, tenant_id, company_id, item_id, warehouse_id, qty, source_type, source_id, source_line_id)
						VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
						ids.New(), tid, in.CompanyID, l.item.ID, in.WarehouseID, reserved, SrcSalesOrder, out.ID, lineID); err != nil {
						return err
					}
				}
			}
			out.Lines = append(out.Lines, OrderLineResult{ID: lineID, ItemID: l.item.ID, Qty: l.qty, Reserved: reserved, UnitPrice: l.price, LineTotal: l.lineTotal})
		}
		if short {
			out.Warnings = append(out.Warnings, "stock_short")
		}
		if in.QuotationID != uuid.Nil {
			if _, err := tx.Exec(ctx, `UPDATE sales.quotations SET status = 'converted', updated_at = now(), version = version + 1 WHERE id = $1`, in.QuotationID); err != nil {
				return err
			}
			if err := link(ctx, tx, in.CompanyID, SrcQuotation, in.QuotationID, SrcSalesOrder, out.ID, "converted"); err != nil {
				return err
			}
		}
		return s.emit(ctx, tx, "sales.order.confirmed", map[string]any{"sales_order_id": out.ID, "company_id": in.CompanyID, "customer_id": in.CustomerID, "total": total.String()})
	})
	return out, err
}

// DeliveryLine delivers part of an order line (base unit).
type DeliveryLine struct {
	OrderLineID uuid.UUID   `json:"order_line_id"`
	Qty         dec.Decimal `json:"qty"`
}

// DeliveryInput delivers goods of a sales order. Without Lines everything still open is delivered.
type DeliveryInput struct {
	CompanyID uuid.UUID      `json:"company_id"`
	OrderID   uuid.UUID      `json:"order_id"`
	Date      time.Time      `json:"-"`
	DocDate   string         `json:"date"`
	Lines     []DeliveryLine `json:"lines"`
	RouteID   uuid.UUID      `json:"route_id"`
	Notes     string         `json:"notes"`
}

// DeliveryResult is a posted delivery.
type DeliveryResult struct {
	ID          uuid.UUID   `json:"id"`
	DocNo       string      `json:"doc_no"`
	CostTotal   dec.Decimal `json:"cost_total"`
	JournalID   uuid.UUID   `json:"journal_id"`
	OrderStatus string      `json:"order_status"`
}

// DeliverOrder posts a delivery: stock leaves at cost (Dr COGS / Cr Inventory) and the order's
// reservations are released. Revenue is booked when the delivery is invoiced.
func (s *Service) DeliverOrder(ctx context.Context, in DeliveryInput) (DeliveryResult, error) {
	var out DeliveryResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, err := tenantID(ctx)
		if err != nil {
			return err
		}
		var orderNo, status string
		var customerID, warehouseID uuid.UUID
		var branchID *uuid.UUID
		err = tx.QueryRow(ctx, `SELECT doc_no, status, customer_id, warehouse_id, branch_id FROM sales.sales_orders WHERE id = $1 AND company_id = $2 FOR UPDATE`, in.OrderID, in.CompanyID).
			Scan(&orderNo, &status, &customerID, &warehouseID, &branchID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("sales order")
		}
		if err != nil {
			return err
		}
		if status != "confirmed" && status != "picking" && status != "partially_delivered" {
			return apperr.Validation("order_not_open", "sales order %s is %s and cannot be delivered", orderNo, status)
		}
		type ol struct {
			id, itemID     uuid.UUID
			qty, delivered dec.Decimal
			deliver        dec.Decimal
		}
		rows, err := tx.Query(ctx, `SELECT id, item_id, qty, qty_delivered FROM sales.sales_order_lines WHERE sales_order_id = $1 ORDER BY line_no FOR UPDATE`, in.OrderID)
		if err != nil {
			return err
		}
		var ols []*ol
		byID := map[uuid.UUID]*ol{}
		for rows.Next() {
			l := &ol{}
			if err := rows.Scan(&l.id, &l.itemID, &l.qty, &l.delivered); err != nil {
				rows.Close()
				return err
			}
			ols = append(ols, l)
			byID[l.id] = l
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(in.Lines) == 0 {
			for _, l := range ols {
				l.deliver = l.qty.Sub(l.delivered)
			}
		} else {
			for i, dl := range in.Lines {
				l := byID[dl.OrderLineID]
				if l == nil {
					return apperr.Validation("line_not_found", "line %d does not belong to sales order %s", i+1, orderNo)
				}
				q := dec.Qty(dl.Qty)
				if !q.IsPositive() || l.delivered.Add(l.deliver).Add(q).GreaterThan(l.qty) {
					return apperr.Validation("over_delivery", "line %d: only %s is left to deliver", i+1, l.qty.Sub(l.delivered).Sub(l.deliver).String())
				}
				l.deliver = l.deliver.Add(q)
			}
		}
		var itemIDs []uuid.UUID
		for _, l := range ols {
			if l.deliver.IsPositive() {
				itemIDs = append(itemIDs, l.itemID)
			}
		}
		if len(itemIDs) == 0 {
			return apperr.Validation("nothing_to_deliver", "sales order %s has nothing left to deliver", orderNo)
		}
		items, err := inventory.GetItems(ctx, tx, itemIDs)
		if err != nil {
			return err
		}
		if err := lockPools(ctx, tx, in.CompanyID, itemIDs); err != nil {
			return err
		}
		out.ID = ids.New()
		if out.DocNo, err = numbering.Next(ctx, tx, in.CompanyID, SrcDelivery, "DN"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.deliveries (id, tenant_id, company_id, branch_id, doc_no, doc_date, sales_order_id, customer_id, warehouse_id, route_id, status, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'delivered', $11, $12)`,
			out.ID, tid, in.CompanyID, branchID, out.DocNo, date, in.OrderID, customerID, warehouseID, nullUUID(in.RouteID), nullStr(in.Notes), userID(ctx)); err != nil {
			return err
		}
		env := saleEnv{tenantID: tid, companyID: in.CompanyID, warehouseID: warehouseID, partyID: customerID, date: date, srcType: SrcDelivery, srcID: out.ID}
		var jl []acct.Line
		lineNo := 0
		for _, l := range ols {
			if !l.deliver.IsPositive() {
				continue
			}
			lineNo++
			it := items[l.itemID]
			lineID := ids.New()
			cost, qty2 := dec.Zero, dec.Zero
			if it.Stocked() {
				moves, _, err := s.buildMoves(ctx, tx, env, it, uuid.Nil, inventory.StateAvailable, inventory.Conv{Qty: l.deliver, Factor: dec.I(1)}, nil, lineID)
				if err != nil {
					return err
				}
				posted, err := inventory.Post(ctx, tx, in.CompanyID, moves)
				if err != nil {
					return err
				}
				for _, pm := range posted {
					cost, qty2 = cost.Add(pm.Cost()), qty2.Add(pm.Move.Qty2.Neg())
				}
				jl = append(jl, acct.Dr(acct.RoleCOGS, cost).WithItem(it.ID, it.CategoryID), acct.Cr(acct.RoleInventory, cost).WithItem(it.ID, it.CategoryID))
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO sales.delivery_lines (id, tenant_id, delivery_id, line_no, sales_order_line_id, item_id, qty, qty2, unit_cost, cost_total)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				lineID, tid, out.ID, lineNo, l.id, l.itemID, l.deliver, qty2, dec.Cost(dec.Div(cost, l.deliver)), cost); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE sales.sales_order_lines SET qty_delivered = qty_delivered + $2 WHERE id = $1`, l.id, l.deliver); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE inventory.stock_reservations
				SET qty = greatest(qty - $2, 0), released_at = CASE WHEN qty - $2 <= 0 THEN now() ELSE released_at END
				WHERE source_type = $3 AND source_line_id = $1 AND released_at IS NULL`, l.id, l.deliver, SrcSalesOrder); err != nil {
				return err
			}
			out.CostTotal = out.CostTotal.Add(cost)
		}
		if out.JournalID, err = acct.Post(ctx, tx, acct.Journal{
			CompanyID: in.CompanyID, Date: date, SourceType: SrcDelivery, SourceID: out.ID, Memo: "Delivery " + out.DocNo + " for " + orderNo, Lines: jl,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sales.deliveries SET cost_total = $2, journal_id = $3 WHERE id = $1`, out.ID, out.CostTotal, nullUUID(out.JournalID)); err != nil {
			return err
		}
		if out.OrderStatus, err = refreshOrderStatus(ctx, tx, in.OrderID); err != nil {
			return err
		}
		if err := link(ctx, tx, in.CompanyID, SrcSalesOrder, in.OrderID, SrcDelivery, out.ID, "delivered"); err != nil {
			return err
		}
		return s.emit(ctx, tx, "sales.delivery.posted", map[string]any{"delivery_id": out.ID, "sales_order_id": in.OrderID, "company_id": in.CompanyID})
	})
	return out, err
}

// refreshOrderStatus derives a sales order's status from its lines.
func refreshOrderStatus(ctx context.Context, tx pgx.Tx, orderID uuid.UUID) (string, error) {
	var qty, delivered, invoiced dec.Decimal
	if err := tx.QueryRow(ctx, `SELECT coalesce(sum(qty), 0), coalesce(sum(qty_delivered), 0), coalesce(sum(qty_invoiced), 0) FROM sales.sales_order_lines WHERE sales_order_id = $1`, orderID).
		Scan(&qty, &delivered, &invoiced); err != nil {
		return "", err
	}
	status := "confirmed"
	switch {
	case invoiced.GreaterThanOrEqual(qty):
		status = "closed"
	case delivered.GreaterThanOrEqual(qty):
		status = "delivered"
	case delivered.IsPositive():
		status = "partially_delivered"
	}
	_, err := tx.Exec(ctx, `UPDATE sales.sales_orders SET status = $2, updated_at = now(), version = version + 1 WHERE id = $1 AND status <> 'cancelled'`, orderID, status)
	return status, err
}

// OrderInvoiceInput invoices what has been delivered on a sales order and not yet invoiced.
type OrderInvoiceInput struct {
	CompanyID      uuid.UUID         `json:"company_id"`
	OrderID        uuid.UUID         `json:"order_id"`
	Date           time.Time         `json:"-"`
	DocDate        string            `json:"date"`
	Payments       []Tender          `json:"payments"`
	OverrideCredit bool              `json:"override_credit"`
	Installments   *InstallmentInput `json:"installments"`
}

// InvoiceOrder invoices every delivery of the order that has no invoice yet: Dr AR / Cr Sales.
// The cost of each line is the cost at which the delivery took it from stock, so the invoice shows
// the true profit.
func (s *Service) InvoiceOrder(ctx context.Context, in OrderInvoiceInput) (SaleResult, error) {
	var out SaleResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var orderNo, status string
		var customerID, warehouseID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT doc_no, status, customer_id, warehouse_id FROM sales.sales_orders WHERE id = $1 AND company_id = $2 FOR UPDATE`, in.OrderID, in.CompanyID).
			Scan(&orderNo, &status, &customerID, &warehouseID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("sales order")
		}
		if err != nil {
			return err
		}
		if status == "cancelled" {
			return apperr.Validation("order_not_open", "sales order %s is cancelled", orderNo)
		}
		rows, err := tx.Query(ctx, `
			SELECT dl.id, dl.delivery_id, dl.sales_order_line_id, dl.item_id, dl.qty, dl.qty2, dl.cost_total, sol.unit_price, sol.uom_factor, sol.discount, sol.qty
			FROM sales.delivery_lines dl
			JOIN sales.deliveries d ON d.id = dl.delivery_id
			JOIN sales.sales_order_lines sol ON sol.id = dl.sales_order_line_id
			WHERE d.sales_order_id = $1 AND d.invoice_id IS NULL AND d.status = 'delivered'
			ORDER BY d.doc_date, d.doc_no, dl.line_no`, in.OrderID)
		if err != nil {
			return err
		}
		sale := SaleInput{CompanyID: in.CompanyID, Kind: "invoice", CustomerID: customerID, WarehouseID: warehouseID, Date: date, Payments: in.Payments,
			OverrideCredit: in.OverrideCredit, Installments: in.Installments, salesOrderID: in.OrderID, Notes: "Sales order " + orderNo}
		deliveries := map[uuid.UUID]bool{}
		type inv struct {
			orderLine uuid.UUID
			qty       dec.Decimal
		}
		var invoiced []inv
		for rows.Next() {
			var dlID, deliveryID, solID, itemID uuid.UUID
			var qty, qty2, cost, price, factor, discount, orderQty dec.Decimal
			if err := rows.Scan(&dlID, &deliveryID, &solID, &itemID, &qty, &qty2, &cost, &price, &factor, &discount, &orderQty); err != nil {
				rows.Close()
				return err
			}
			basePrice := dec.Cost(dec.Div(price, factor))
			c := cost
			sale.Lines = append(sale.Lines, SaleLine{ItemID: itemID, Qty: qty, UnitPrice: &basePrice, Discount: money2(discount.Mul(qty).Div(orderQty)),
				preCost: &c, preQty2: qty2, deliveryLineID: dlID, trustedPrice: true})
			deliveries[deliveryID] = true
			invoiced = append(invoiced, inv{solID, qty})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(sale.Lines) == 0 {
			return apperr.Validation("nothing_to_invoice", "sales order %s has no delivery waiting for an invoice", orderNo)
		}
		if out, err = s.CreateSaleTx(ctx, tx, sale); err != nil {
			return err
		}
		ds := make([]uuid.UUID, 0, len(deliveries))
		for id := range deliveries {
			ds = append(ds, id)
		}
		if _, err := tx.Exec(ctx, `UPDATE sales.deliveries SET invoice_id = $2, updated_at = now(), version = version + 1 WHERE id = ANY($1)`, ds, out.ID); err != nil {
			return err
		}
		for _, d := range ds {
			if err := link(ctx, tx, in.CompanyID, SrcDelivery, d, SrcInvoice, out.ID, "invoiced"); err != nil {
				return err
			}
		}
		for _, i := range invoiced {
			if _, err := tx.Exec(ctx, `UPDATE sales.sales_order_lines SET qty_invoiced = qty_invoiced + $2 WHERE id = $1`, i.orderLine, i.qty); err != nil {
				return err
			}
		}
		_, err = refreshOrderStatus(ctx, tx, in.OrderID)
		return err
	})
	return out, err
}

// CancelOrder cancels a sales order that has not been delivered and releases its reservations.
func (s *Service) CancelOrder(ctx context.Context, companyID, orderID uuid.UUID, reason string) error {
	companyID = s.company(ctx, companyID)
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var orderNo, status string
		err := tx.QueryRow(ctx, `SELECT doc_no, status FROM sales.sales_orders WHERE id = $1 AND company_id = $2 FOR UPDATE`, orderID, companyID).Scan(&orderNo, &status)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("sales order")
		}
		if err != nil {
			return err
		}
		if status == "cancelled" {
			return nil
		}
		var delivered dec.Decimal
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(qty_delivered), 0) FROM sales.sales_order_lines WHERE sales_order_id = $1`, orderID).Scan(&delivered); err != nil {
			return err
		}
		if delivered.IsPositive() {
			return apperr.Conflict("order_delivered", "sales order %s has deliveries; return the goods with a sales return instead", orderNo)
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.stock_reservations SET released_at = now() WHERE source_type = $1 AND source_id = $2 AND released_at IS NULL`, SrcSalesOrder, orderID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sales.sales_orders SET status = 'cancelled', notes = coalesce(notes || E'\n', '') || $2, updated_at = now(), version = version + 1 WHERE id = $1`,
			orderID, "Cancelled: "+reason); err != nil {
			return err
		}
		return s.emit(ctx, tx, "sales.order.cancelled", map[string]any{"sales_order_id": orderID, "company_id": companyID})
	})
}

// CancelInput cancels a posted invoice.
type CancelInput struct {
	CompanyID uuid.UUID `json:"company_id"`
	InvoiceID uuid.UUID `json:"invoice_id"`
	Date      time.Time `json:"-"`
	DocDate   string    `json:"date"`
	Reason    string    `json:"reason"`
}

// CancelInvoice reverses a sale that was posted by mistake: the stock comes back at the cost it left
// at, a reversal journal mirrors the original one (for a walk-in sale that includes the money), and
// the customer's khata is credited. Nothing is deleted. An invoice that has payments, credits,
// returns or an installment plan cannot be cancelled: use a sales return for those.
func (s *Service) CancelInvoice(ctx context.Context, in CancelInput) error {
	in.CompanyID = s.company(ctx, in.CompanyID)
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, ok := tenancy.From(ctx)
		if !ok {
			return tenancy.ErrNoIdentity
		}
		var docNo, status string
		var invDate time.Time
		var customerID, journalID, branchID, salespersonID, orderID *uuid.UUID
		var warehouseID uuid.UUID
		var total dec.Decimal
		invDate, err := invoiceDate(ctx, tx, in.InvoiceID)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `
			SELECT doc_no, doc_date, status, customer_id, journal_id, warehouse_id, total, branch_id, salesperson_id, sales_order_id
			FROM sales.invoices WHERE id = $1 AND company_id = $2 AND doc_date = $3 FOR UPDATE`, in.InvoiceID, in.CompanyID, invDate).
			Scan(&docNo, &invDate, &status, &customerID, &journalID, &warehouseID, &total, &branchID, &salespersonID, &orderID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("invoice")
		}
		if err != nil {
			return err
		}
		if status != "posted" {
			return apperr.Validation("invoice_not_posted", "invoice %s is already %s", docNo, status)
		}
		date := invDate
		if !in.Date.IsZero() || in.DocDate != "" {
			if date, err = inputDate(in.Date, in.DocDate); err != nil {
				return err
			}
		}
		if date.Before(invDate) {
			return apperr.Validation("bad_date", "a cancellation cannot be dated before the invoice")
		}
		var returned dec.Decimal
		var plans int
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(returned_qty), 0) FROM sales.invoice_lines WHERE invoice_id = $1 AND doc_date = $2`, in.InvoiceID, invDate).Scan(&returned); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM sales.installment_plans WHERE invoice_id = $1`, in.InvoiceID).Scan(&plans); err != nil {
			return err
		}
		if returned.IsPositive() || plans > 0 {
			return apperr.Conflict("invoice_settled", "invoice %s has returns or an installment plan and cannot be cancelled; use a sales return", docNo)
		}
		partyID := uuid.Nil
		if customerID != nil {
			partyID = *customerID
			var open dec.Decimal
			var openID *uuid.UUID
			if err := tx.QueryRow(ctx, `SELECT coalesce(sum(open_amount), 0), (array_agg(id))[1] FROM acct.open_items WHERE source_type = $1 AND source_id = $2 AND side = 'ar'`, SrcInvoice, in.InvoiceID).
				Scan(&open, &openID); err != nil {
				return err
			}
			if !open.Equal(total) {
				return apperr.Conflict("invoice_settled", "invoice %s has payments or credits applied and cannot be cancelled; use a sales return", docNo)
			}
			if openID != nil && total.IsPositive() {
				if err := acct.ReduceOpenItem(ctx, tx, *openID, total); err != nil {
					return err
				}
			}
		}

		// Stock back in, at the cost it left at.
		rows, err := tx.Query(ctx, `
			SELECT source_line_id, item_id, lot_id, sum(-qty), sum(-qty2), sum(-value)
			FROM inventory.stock_moves
			WHERE source_type = $1 AND source_id = $2 AND move_type = 'sale' AND NOT pool_neutral
			GROUP BY source_line_id, item_id, lot_id ORDER BY item_id, lot_id, source_line_id`, SrcInvoice, in.InvoiceID)
		if err != nil {
			return err
		}
		var moves []inventory.Move
		var lockIDs []uuid.UUID
		for rows.Next() {
			var lineID *uuid.UUID
			var itemID, lotID uuid.UUID
			var qty, qty2, value dec.Decimal
			if err := rows.Scan(&lineID, &itemID, &lotID, &qty, &qty2, &value); err != nil {
				rows.Close()
				return err
			}
			v := value
			m := inventory.Move{Date: date, ItemID: itemID, LotID: lotID, WarehouseID: warehouseID, State: inventory.StateAvailable,
				Qty: qty, Qty2: qty2, Value: &v, MoveType: "sale_return", SourceType: SrcInvoice, SourceID: in.InvoiceID, PartyID: partyID}
			if lineID != nil {
				m.SourceLineID = *lineID
			}
			moves = append(moves, m)
			lockIDs = append(lockIDs, itemID)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if err := lockPools(ctx, tx, in.CompanyID, lockIDs); err != nil {
			return err
		}
		if _, err := inventory.Post(ctx, tx, in.CompanyID, moves); err != nil {
			return err
		}

		// Reversal journal: the original lines with debit and credit swapped.
		reversalID := uuid.Nil
		if journalID != nil {
			jr, err := tx.Query(ctx, `SELECT account_id, debit, credit, party_id, item_id FROM acct.journal_lines WHERE journal_id = $1 ORDER BY line_no`, *journalID)
			if err != nil {
				return err
			}
			var lines []acct.Line
			for jr.Next() {
				var acc uuid.UUID
				var debit, credit dec.Decimal
				var party, item *uuid.UUID
				if err := jr.Scan(&acc, &debit, &credit, &party, &item); err != nil {
					jr.Close()
					return err
				}
				l := acct.Line{AccountID: acc, Debit: credit, Credit: debit}
				if party != nil {
					l.PartyID = *party
				}
				if item != nil {
					l.ItemID = *item
				}
				lines = append(lines, l)
			}
			jr.Close()
			if err := jr.Err(); err != nil {
				return err
			}
			if reversalID, err = acct.Post(ctx, tx, acct.Journal{
				CompanyID: in.CompanyID, Date: date, Kind: "reversal", SourceType: SrcInvoice, SourceID: in.InvoiceID,
				Memo: "Cancel sale " + docNo, Reverses: *journalID, Lines: lines,
			}); err != nil {
				return err
			}
		}
		if partyID != uuid.Nil && total.IsPositive() {
			if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
				CompanyID: in.CompanyID, PartyID: partyID, Side: acct.SideAR, Date: date, SourceType: SrcInvoice, SourceID: in.InvoiceID,
				DocNo: docNo, Description: "Sale cancelled", Credit: total, JournalID: reversalID,
			}); err != nil {
				return err
			}
		}
		// The commission accrued in the invoice journal is reversed with it; the commission rows follow.
		commissions, err := reverseInvoiceCommissions(ctx, tx, in.InvoiceID, invDate)
		if err != nil {
			return err
		}
		if err := writeCommissions(ctx, tx, who.TenantID, in.CompanyID, in.InvoiceID, invDate, date, SrcInvoiceCancel, in.InvoiceID, docNo, reversalID, commissions); err != nil {
			return err
		}

		// Daily summary and the order the invoice came from.
		type ln struct {
			itemID                 uuid.UUID
			qty, total, cost, prof dec.Decimal
			deliveryLine           *uuid.UUID
		}
		lr, err := tx.Query(ctx, `SELECT item_id, qty, line_total, cost_total, profit, delivery_line_id FROM sales.invoice_lines WHERE invoice_id = $1 AND doc_date = $2`, in.InvoiceID, invDate)
		if err != nil {
			return err
		}
		var lns []ln
		for lr.Next() {
			var l ln
			if err := lr.Scan(&l.itemID, &l.qty, &l.total, &l.cost, &l.prof, &l.deliveryLine); err != nil {
				lr.Close()
				return err
			}
			lns = append(lns, l)
		}
		lr.Close()
		if err := lr.Err(); err != nil {
			return err
		}
		sort.Slice(lns, func(a, b int) bool { return lns[a].itemID.String() < lns[b].itemID.String() })
		br, sp := uuid.Nil, uuid.Nil
		if branchID != nil {
			br = *branchID
		}
		if salespersonID != nil {
			sp = *salespersonID
		}
		for _, l := range lns {
			if err := addDailySummary(ctx, tx, who.TenantID, in.CompanyID, date, br, l.itemID, partyID, sp, l.qty.Neg(), l.total.Neg(), l.cost.Neg(), l.prof.Neg()); err != nil {
				return err
			}
			if l.deliveryLine != nil {
				if _, err := tx.Exec(ctx, `
					UPDATE sales.sales_order_lines sol SET qty_invoiced = greatest(sol.qty_invoiced - $2, 0)
					FROM sales.delivery_lines dl WHERE dl.id = $1 AND sol.id = dl.sales_order_line_id`, *l.deliveryLine, l.qty); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE sales.deliveries SET invoice_id = NULL, updated_at = now() WHERE invoice_id = $1`, in.InvoiceID); err != nil {
			return err
		}
		if orderID != nil {
			if _, err := refreshOrderStatus(ctx, tx, *orderID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE sales.invoices SET status = 'cancelled', cancelled_at = now(), cancelled_by = $2, cancel_reason = $3, credit_amount = 0,
				updated_at = now(), updated_by = $2, version = version + 1
			WHERE id = $1 AND doc_date = $4`, in.InvoiceID, userID(ctx), nullStr(in.Reason), invDate); err != nil {
			return err
		}
		return s.emit(ctx, tx, "sales.invoice.cancelled", map[string]any{"invoice_id": in.InvoiceID, "company_id": in.CompanyID, "doc_no": docNo})
	})
}
