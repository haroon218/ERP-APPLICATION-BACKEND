package purchase

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Permissions checked inside use cases (the HTTP routes check the rest with auth.Require).
const (
	PermApproveOrder  = "purchase.order.approve"       // approve a purchase order
	PermOverrideMatch = "purchase.bill.override_match" // post a bill outside the 3-way match tolerance
)

// OrderLineInput is one line of a purchase order.
type OrderLineInput struct {
	ItemID    uuid.UUID   `json:"item_id"`
	Qty       dec.Decimal `json:"entered_qty"`
	UomID     uuid.UUID   `json:"entered_uom_id"`
	Uom       string      `json:"uom"`
	UnitPrice dec.Decimal `json:"unit_price"`
	// TaxGroupID sets the tax of the line. Nil resolves it (item, category, vendor, company
	// default); the zero uuid means no tax. Receipts and the bill carry it on.
	TaxGroupID *uuid.UUID `json:"tax_group_id"`
}

// OrderInput creates or replaces a draft purchase order.
type OrderInput struct {
	CompanyID    uuid.UUID        `json:"company_id"`
	VendorID     uuid.UUID        `json:"vendor_id"`
	WarehouseID  uuid.UUID        `json:"warehouse_id"`
	Date         time.Time        `json:"-"`
	ExpectedDate *time.Time       `json:"-"`
	QuotationID  uuid.UUID        `json:"quotation_id"`
	Notes        string           `json:"notes"`
	Lines        []OrderLineInput `json:"lines"`
	// PricesIncludeTax says the prices include tax; nil uses the company setting.
	PricesIncludeTax *bool `json:"prices_include_tax"`
}

// Order is a purchase order.
type Order struct {
	ID               uuid.UUID   `json:"id"`
	CompanyID        uuid.UUID   `json:"company_id"`
	DocNo            string      `json:"doc_no"`
	Date             time.Time   `json:"doc_date"`
	VendorID         uuid.UUID   `json:"vendor_id"`
	VendorName       string      `json:"vendor_name"`
	WarehouseID      uuid.UUID   `json:"warehouse_id"`
	ExpectedDate     *time.Time  `json:"expected_date,omitempty"`
	Subtotal         dec.Decimal `json:"subtotal"` // lines without tax
	TaxTotal         dec.Decimal `json:"tax_total"`
	Total            dec.Decimal `json:"total"` // with tax
	PricesIncludeTax bool        `json:"prices_include_tax"`
	Status           string      `json:"status"`
	Notes            string      `json:"notes,omitempty"`
	Version          int         `json:"version"`
	Lines            []OrderLine `json:"lines,omitempty"`
}

// OrderLine is a purchase order line with how much of it was received and billed (base unit).
type OrderLine struct {
	ID          uuid.UUID   `json:"id"`
	LineNo      int         `json:"line_no"`
	ItemID      uuid.UUID   `json:"item_id"`
	ItemName    string      `json:"item_name"`
	EnteredQty  dec.Decimal `json:"entered_qty"`
	EnteredUom  uuid.UUID   `json:"entered_uom_id"`
	Factor      dec.Decimal `json:"uom_factor"`
	Qty         dec.Decimal `json:"qty"`
	UnitPrice   dec.Decimal `json:"unit_price"` // without tax
	LineTotal   dec.Decimal `json:"line_total"` // without tax
	TaxGroupID  uuid.UUID   `json:"tax_group_id"`
	TaxAmount   dec.Decimal `json:"tax_amount"`
	QtyReceived dec.Decimal `json:"qty_received"`
	QtyBilled   dec.Decimal `json:"qty_billed"`
}

func loadOrder(ctx context.Context, tx pgx.Tx, companyID, orderID uuid.UUID, lock bool) (Order, error) {
	var o Order
	q := `SELECT o.id, o.company_id, o.doc_no, o.doc_date, o.vendor_id, p.name, o.warehouse_id, o.expected_date, o.total, o.tax_total, o.prices_include_tax, o.status, coalesce(o.notes, ''), o.version
	      FROM purchase.purchase_orders o JOIN core.parties p ON p.id = o.vendor_id WHERE o.id = $1 AND o.company_id = $2`
	if lock {
		q += ` FOR UPDATE OF o`
	}
	err := tx.QueryRow(ctx, q, orderID, companyID).Scan(&o.ID, &o.CompanyID, &o.DocNo, &o.Date, &o.VendorID, &o.VendorName, &o.WarehouseID,
		&o.ExpectedDate, &o.Total, &o.TaxTotal, &o.PricesIncludeTax, &o.Status, &o.Notes, &o.Version)
	o.Subtotal = o.Total.Sub(o.TaxTotal)
	if err == pgx.ErrNoRows {
		return o, apperr.NotFound("purchase order")
	}
	if err != nil {
		return o, err
	}
	rows, err := tx.Query(ctx, `
		SELECT l.id, l.line_no, l.item_id, i.name, l.entered_qty, l.entered_uom_id, l.uom_factor, l.qty, l.unit_price, l.line_total,
			coalesce(l.tax_group_id, '00000000-0000-0000-0000-000000000000'::uuid), l.tax_amount, l.qty_received, l.qty_billed
		FROM purchase.purchase_order_lines l JOIN inventory.items i ON i.id = l.item_id WHERE l.purchase_order_id = $1 ORDER BY l.line_no`, orderID)
	if err != nil {
		return o, err
	}
	defer rows.Close()
	for rows.Next() {
		var l OrderLine
		if err := rows.Scan(&l.ID, &l.LineNo, &l.ItemID, &l.ItemName, &l.EnteredQty, &l.EnteredUom, &l.Factor, &l.Qty, &l.UnitPrice, &l.LineTotal, &l.TaxGroupID, &l.TaxAmount, &l.QtyReceived, &l.QtyBilled); err != nil {
			return o, err
		}
		o.Lines = append(o.Lines, l)
	}
	return o, rows.Err()
}

// orderTotals are the amounts of an order written by writeOrderLines.
type orderTotals struct {
	Net, Tax  dec.Decimal
	Inclusive bool
}

// writeOrderLines replaces the lines of a draft order, works out their tax and returns the totals.
// Lines are stored without tax: what the goods will cost in stock.
func writeOrderLines(ctx context.Context, tx pgx.Tx, id tenancy.Identity, companyID, orderID, vendorID uuid.UUID, date time.Time, pricesIncludeTax *bool, lines []OrderLineInput) (orderTotals, error) {
	var out orderTotals
	if len(lines) == 0 {
		return out, apperr.Validation("lines_required", "add at least one item")
	}
	if _, err := tx.Exec(ctx, `DELETE FROM purchase.purchase_order_lines WHERE purchase_order_id = $1`, orderID); err != nil {
		return out, err
	}
	rz, err := tax.NewResolver(ctx, tx, companyID, tax.Purchase, date)
	if err != nil {
		return out, err
	}
	out.Inclusive = rz.Inclusive(pricesIncludeTax)
	type row struct {
		item      inventory.Item
		uomID     uuid.UUID
		conv      inventory.Conv
		lineTotal dec.Decimal
		unitPrice dec.Decimal
		group     uuid.UUID
	}
	rows := make([]row, len(lines))
	inputs := make([]tax.LineInput, len(lines))
	for i, l := range lines {
		item, err := inventory.GetItem(ctx, tx, l.ItemID)
		if err != nil {
			return out, err
		}
		if item.CompanyID != companyID {
			return out, apperr.NotFound("item")
		}
		if !l.Qty.IsPositive() {
			return out, apperr.Validation("bad_qty", "item %s: quantity must be greater than zero", item.Name)
		}
		uomID, err := resolveUom(ctx, tx, item, l.UomID, l.Uom)
		if err != nil {
			return out, err
		}
		// An order is in the unit it was entered in; a dual-unit item is converted with its standard.
		conv, err := inventory.ToBase(ctx, tx, item, item.StdQty2PerQty, l.Qty, uomID)
		if err != nil {
			return out, err
		}
		lineTotal, unitPrice, err := price(item.Name, l.Qty, l.UnitPrice, dec.Zero)
		if err != nil {
			return out, err
		}
		rv, err := rz.Line(ctx, tax.LineRef{ItemID: item.ID, CategoryID: item.CategoryID, PartyID: vendorID, GroupID: l.TaxGroupID})
		if err != nil {
			return out, err
		}
		rows[i] = row{item: item, uomID: uomID, conv: conv, lineTotal: lineTotal, unitPrice: unitPrice, group: rv.GroupID}
		inputs[i] = rv.Input(lineTotal, out.Inclusive)
	}
	calc := tax.Calc(inputs, rz.Mode(out.Inclusive, nil))
	for i, r := range rows {
		lt := calc.Lines[i]
		if !lt.Net.Equal(r.lineTotal) { // the price included tax
			r.lineTotal, r.unitPrice = lt.Net, dec.Cost(dec.Div(lt.Net, lines[i].Qty))
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.purchase_order_lines (id, tenant_id, purchase_order_id, line_no, item_id, entered_qty, entered_uom_id, uom_factor, qty, unit_price, line_total,
				tax_group_id, tax_amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			ids.New(), id.TenantID, orderID, i+1, r.item.ID, dec.Qty(lines[i].Qty), r.uomID, dec.Cost(r.conv.Factor), r.conv.Qty, r.unitPrice, r.lineTotal,
			nullUUID(r.group), lt.Tax); err != nil {
			return out, err
		}
		out.Net = out.Net.Add(r.lineTotal)
	}
	out.Tax = calc.Tax
	return out, nil
}

// CreateOrder saves a draft purchase order. Nothing is posted until goods are received.
func (s *Service) CreateOrder(ctx context.Context, in OrderInput) (Order, error) {
	var out Order
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = CreateOrderTx(ctx, tx, in)
		return err
	})
	return out, err
}

// CreateOrderTx is CreateOrder inside the caller's transaction.
func CreateOrderTx(ctx context.Context, tx pgx.Tx, in OrderInput) (Order, error) {
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return Order{}, err
	}
	v, err := loadVendor(ctx, tx, companyID, in.VendorID)
	if err != nil {
		return Order{}, err
	}
	warehouseID, err := defaultWarehouse(ctx, tx, companyID, in.WarehouseID)
	if err != nil {
		return Order{}, err
	}
	docNo, err := numbering.Next(ctx, tx, companyID, "purchase.purchase_order", "PO")
	if err != nil {
		return Order{}, err
	}
	orderID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO purchase.purchase_orders (id, tenant_id, company_id, doc_no, doc_date, vendor_id, warehouse_id, expected_date, quotation_id, notes, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)`,
		orderID, id.TenantID, companyID, docNo, orToday(in.Date), v.ID, warehouseID, in.ExpectedDate, nullUUID(in.QuotationID), nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
		return Order{}, err
	}
	date := orToday(in.Date)
	totals, err := writeOrderLines(ctx, tx, id, companyID, orderID, v.ID, date, in.PricesIncludeTax, in.Lines)
	if err != nil {
		return Order{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase.purchase_orders SET total = $2, tax_total = $3, prices_include_tax = $4 WHERE id = $1`,
		orderID, totals.Net.Add(totals.Tax), totals.Tax, totals.Inclusive); err != nil {
		return Order{}, err
	}
	o, err := loadOrder(ctx, tx, companyID, orderID, false)
	if err != nil {
		return o, err
	}
	return o, record(ctx, tx, SrcPurchaseOrder, orderID, audit.ActionCreate, "", nil, o)
}

// UpdateOrder replaces a draft purchase order. version is the version the caller last read; when
// somebody else changed the order in between, the update fails with version_conflict.
func (s *Service) UpdateOrder(ctx context.Context, orderID uuid.UUID, version int, in OrderInput) (Order, error) {
	var out Order
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, in.CompanyID)
		if err != nil {
			return err
		}
		o, err := loadOrder(ctx, tx, companyID, orderID, true)
		if err != nil {
			return err
		}
		if o.Status != "draft" {
			return apperr.Conflict("wrong_status", "order %s is %s: only a draft can be changed", o.DocNo, o.Status)
		}
		if o.Version != version {
			return apperr.Conflict("version_conflict", "order %s was changed by someone else: reload it and try again", o.DocNo)
		}
		v, err := loadVendor(ctx, tx, companyID, in.VendorID)
		if err != nil {
			return err
		}
		warehouseID, err := defaultWarehouse(ctx, tx, companyID, in.WarehouseID)
		if err != nil {
			return err
		}
		date := orToday(in.Date)
		totals, err := writeOrderLines(ctx, tx, id, companyID, orderID, v.ID, date, in.PricesIncludeTax, in.Lines)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE purchase.purchase_orders SET doc_date = $2, vendor_id = $3, warehouse_id = $4, expected_date = $5, notes = $6, total = $7,
				tax_total = $9, prices_include_tax = $10, version = version + 1, updated_at = now(), updated_by = $8 WHERE id = $1`,
			orderID, date, v.ID, warehouseID, in.ExpectedDate, nullStr(in.Notes), totals.Net.Add(totals.Tax), nullUUID(id.UserID), totals.Tax, totals.Inclusive); err != nil {
			return err
		}
		if out, err = loadOrder(ctx, tx, companyID, orderID, false); err != nil {
			return err
		}
		return record(ctx, tx, SrcPurchaseOrder, orderID, audit.ActionUpdate, "", o, out)
	})
	return out, err
}

// GetOrder returns a purchase order with its lines.
func (s *Service) GetOrder(ctx context.Context, orderID uuid.UUID) (Order, error) {
	var out Order
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		out, err = loadOrder(ctx, tx, companyID, orderID, false)
		return err
	})
	return out, err
}

// ListOrders returns purchase orders (without lines), newest first.
func (s *Service) ListOrders(ctx context.Context, f ListFilter) (List[Order], error) {
	var out List[Order]
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, f.CompanyID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT o.id, o.company_id, o.doc_no, o.doc_date, o.vendor_id, p.name, o.warehouse_id, o.expected_date, o.total, o.tax_total, o.prices_include_tax, o.status,
				coalesce(o.notes, ''), o.version
			FROM purchase.purchase_orders o JOIN core.parties p ON p.id = o.vendor_id`+
			docWhere("o", `$2::uuid IS NULL OR o.vendor_id = $2`, ""), f.args(companyID)...)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (Order, error) {
			var o Order
			err := r.Scan(&o.ID, &o.CompanyID, &o.DocNo, &o.Date, &o.VendorID, &o.VendorName, &o.WarehouseID, &o.ExpectedDate, &o.Total, &o.TaxTotal,
				&o.PricesIncludeTax, &o.Status, &o.Notes, &o.Version)
			o.Subtotal = o.Total.Sub(o.TaxTotal)
			return o, err
		})
		out = page(items, f.limit(), func(o Order) Cursor { return Cursor{o.Date, o.ID} })
		return err
	})
	return out, err
}

// Order actions for SetOrderStatus.
const (
	ActionSubmit  = "submit"  // draft → submitted
	ActionApprove = "approve" // draft or submitted → approved (needs PermApproveOrder)
	ActionCancel  = "cancel"  // draft, submitted or approved with nothing received → cancelled
	ActionClose   = "close"   // approved, partially received or received → closed (no more receipts)
	ActionReopen  = "reopen"  // submitted → draft (sent back for changes)
)

// SetOrderStatus moves a purchase order through its states. version 0 skips the optimistic lock.
// An order posts nothing, so cancelling it needs no reversal; it is kept with its reason.
func (s *Service) SetOrderStatus(ctx context.Context, orderID uuid.UUID, action string, version int, reason string) (Order, error) {
	var out Order
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		o, err := loadOrder(ctx, tx, companyID, orderID, true)
		if err != nil {
			return err
		}
		if version != 0 && o.Version != version {
			return apperr.Conflict("version_conflict", "order %s was changed by someone else: reload it and try again", o.DocNo)
		}
		is := func(states ...string) bool {
			for _, st := range states {
				if o.Status == st {
					return true
				}
			}
			return false
		}
		var next string
		switch action {
		case ActionSubmit:
			if is("draft") {
				next = "submitted"
			}
		case ActionReopen:
			if is("submitted") {
				next = "draft"
			}
		case ActionApprove:
			if !id.Can(PermApproveOrder) {
				return apperr.Forbidden("not_allowed", "you are not allowed to approve purchase orders")
			}
			if is("draft", "submitted") {
				next = "approved"
			}
		case ActionCancel:
			if is("draft", "submitted", "approved") {
				next = "cancelled"
			}
			if reason == "" {
				return apperr.Validation("reason_required", "give a reason for cancelling")
			}
		case ActionClose:
			if is("approved", "partially_received", "received") {
				next = "closed"
			}
		default:
			return apperr.Validation("bad_action", "unknown action %q", action)
		}
		if next == "" {
			return apperr.Conflict("wrong_status", "order %s is %s: it cannot be %s", o.DocNo, o.Status, pastTense(action))
		}
		if _, err := tx.Exec(ctx, `
			UPDATE purchase.purchase_orders SET status = $2, version = version + 1, updated_at = now(), updated_by = $3,
				approved_at = CASE WHEN $2 = 'approved' THEN now() ELSE approved_at END,
				approved_by = CASE WHEN $2 = 'approved' THEN $3 ELSE approved_by END,
				cancelled_at = CASE WHEN $2 = 'cancelled' THEN now() ELSE cancelled_at END,
				cancelled_by = CASE WHEN $2 = 'cancelled' THEN $3 ELSE cancelled_by END,
				cancel_reason = CASE WHEN $2 = 'cancelled' THEN $4 ELSE cancel_reason END
			WHERE id = $1`, orderID, next, nullUUID(id.UserID), nullStr(reason)); err != nil {
			return err
		}
		if out, err = loadOrder(ctx, tx, companyID, orderID, false); err != nil {
			return err
		}
		act := audit.ActionUpdate
		switch action {
		case ActionApprove:
			act = audit.ActionApprove
		case ActionCancel:
			act = audit.ActionCancel
		}
		return record(ctx, tx, SrcPurchaseOrder, orderID, act, EventOrderChanged,
			map[string]any{"status": o.Status, "version": o.Version},
			map[string]any{"status": out.Status, "version": out.Version, "action": action, "reason": reason, "doc_no": out.DocNo, "vendor_id": out.VendorID})
	})
	return out, err
}

func pastTense(action string) string {
	switch action {
	case ActionSubmit:
		return "submitted"
	case ActionApprove:
		return "approved"
	case ActionCancel:
		return "cancelled"
	case ActionClose:
		return "closed"
	case ActionReopen:
		return "reopened"
	}
	return action
}

// refreshOrderStatus sets a received order's status from its lines.
func refreshOrderStatus(ctx context.Context, tx pgx.Tx, orderID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE purchase.purchase_orders o SET updated_at = now(), version = version + 1, status = CASE
			WHEN NOT EXISTS (SELECT 1 FROM purchase.purchase_order_lines l WHERE l.purchase_order_id = o.id AND l.qty_received > 0) THEN 'approved'
			WHEN NOT EXISTS (SELECT 1 FROM purchase.purchase_order_lines l WHERE l.purchase_order_id = o.id AND l.qty_received < l.qty) THEN 'received'
			ELSE 'partially_received' END
		WHERE o.id = $1 AND o.status IN ('approved', 'partially_received', 'received')`, orderID)
	return err
}
