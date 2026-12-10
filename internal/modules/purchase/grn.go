package purchase

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// ReceiveLine is what arrived for one purchase order line.
type ReceiveLine struct {
	OrderLineID uuid.UUID `json:"po_line_id"`
	// Qty is in the unit of the order line unless UomID or Uom names another.
	Qty        dec.Decimal `json:"entered_qty"`
	UomID      uuid.UUID   `json:"entered_uom_id"`
	Uom        string      `json:"uom"`
	LotNo      string      `json:"lot_no"`
	ExpiryDate *time.Time  `json:"-"`
	Capture
}

// ReceiveInput is a goods receipt against a purchase order. With no lines, everything still
// outstanding on the order is received.
type ReceiveInput struct {
	CompanyID uuid.UUID     `json:"company_id"`
	OrderID   uuid.UUID     `json:"purchase_order_id"`
	Date      time.Time     `json:"-"`
	VendorRef string        `json:"vendor_ref"`
	Notes     string        `json:"notes"`
	Lines     []ReceiveLine `json:"lines"`
}

// GRNLine is a posted goods receipt line.
type GRNLine struct {
	ID          uuid.UUID   `json:"id"`
	OrderLineID uuid.UUID   `json:"po_line_id"`
	ItemID      uuid.UUID   `json:"item_id"`
	LotID       uuid.UUID   `json:"lot_id"`
	EnteredQty  dec.Decimal `json:"entered_qty"`
	Qty         dec.Decimal `json:"qty"`
	Qty2        dec.Decimal `json:"qty2"`
	UnitCost    dec.Decimal `json:"unit_cost"`
	Value       dec.Decimal `json:"value"`
	QtyBilled   dec.Decimal `json:"qty_billed"`
}

// GRN is a goods receipt note.
type GRN struct {
	ID          uuid.UUID   `json:"id"`
	DocNo       string      `json:"doc_no"`
	Date        time.Time   `json:"doc_date"`
	OrderID     uuid.UUID   `json:"purchase_order_id"`
	VendorID    uuid.UUID   `json:"vendor_id"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	TotalValue  dec.Decimal `json:"total_value"`
	Status      string      `json:"status"`
	JournalID   uuid.UUID   `json:"journal_id"`
	OrderStatus string      `json:"order_status,omitempty"`
	Lines       []GRNLine   `json:"lines"`
}

// ReceiveGoods posts a goods receipt against an approved purchase order. Goods come into stock at
// the order price; the payable waits for the vendor's bill:
//
//	Dr Inventory / Cr Goods Received Not Invoiced
//
// A line may be received in parts. Receiving more than ordered is allowed up to the company's
// tolerance (settings: purchase.receipt_over_pct, default 0).
func (s *Service) ReceiveGoods(ctx context.Context, in ReceiveInput) (GRN, error) {
	var out GRN
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = ReceiveGoodsTx(ctx, tx, in)
		return err
	})
	return out, err
}

// ReceiveGoodsTx is ReceiveGoods inside the caller's transaction.
func ReceiveGoodsTx(ctx context.Context, tx pgx.Tx, in ReceiveInput) (GRN, error) {
	var out GRN
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return out, err
	}
	o, err := loadOrder(ctx, tx, companyID, in.OrderID, true)
	if err != nil {
		return out, err
	}
	if o.Status != "approved" && o.Status != "partially_received" {
		return out, apperr.Conflict("wrong_status", "order %s is %s: goods can only be received on an approved order", o.DocNo, o.Status)
	}
	settings, err := loadPurchaseSettings(ctx, tx, companyID)
	if err != nil {
		return out, err
	}
	date := orToday(in.Date)
	byID := map[uuid.UUID]*OrderLine{}
	for i := range o.Lines {
		byID[o.Lines[i].ID] = &o.Lines[i]
	}
	lines := in.Lines
	if len(lines) == 0 {
		for _, ol := range o.Lines {
			if left := ol.Qty.Sub(ol.QtyReceived); left.IsPositive() {
				// Outstanding quantity in the order's own unit.
				lines = append(lines, ReceiveLine{OrderLineID: ol.ID, Qty: dec.Qty(dec.Div(left, ol.Factor)), UomID: ol.EnteredUom})
			}
		}
		if len(lines) == 0 {
			return out, apperr.Conflict("nothing_to_receive", "everything on order %s was already received", o.DocNo)
		}
	}

	grnID := ids.New()
	docNo, err := numbering.Next(ctx, tx, companyID, "purchase.grn", "GRN")
	if err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO purchase.grns (id, tenant_id, company_id, doc_no, doc_date, purchase_order_id, vendor_id, warehouse_id, vendor_ref, status, notes, posted_at, posted_by, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'posted', $10, now(), $11, $11)`,
		grnID, id.TenantID, companyID, docNo, date, o.ID, o.VendorID, o.WarehouseID, nullStr(in.VendorRef), nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
		return out, err
	}

	var moves []inventory.Move
	var jl []acct.Line
	total := dec.Zero
	for i, l := range lines {
		ol, ok := byID[l.OrderLineID]
		if !ok {
			return out, apperr.Validation("bad_line", "line %d is not a line of order %s", i+1, o.DocNo)
		}
		item, err := inventory.GetItem(ctx, tx, ol.ItemID)
		if err != nil {
			return out, err
		}
		uomID := l.UomID
		if uomID == uuid.Nil && l.Uom == "" {
			uomID = ol.EnteredUom
		}
		r, err := receive(ctx, tx, item, l.Qty, uomID, l.Uom, l.Capture)
		if err != nil {
			return out, err
		}
		// Tolerance: total received may not exceed ordered × (1 + over%).
		limit := dec.Qty(ol.Qty.Mul(dec.I(100).Add(settings.ReceiptOverPct)).Div(dec.I(100)))
		after := ol.QtyReceived.Add(r.Qty)
		if after.GreaterThan(limit) {
			return out, apperr.Conflict("over_receipt", "%s: %s ordered, %s already received; receiving %s more is over the allowed %s%%",
				item.Name, ol.Qty, ol.QtyReceived, r.Qty, settings.ReceiptOverPct)
		}
		// Value at the order price. The part that completes the line takes the exact remainder.
		before := dec.Money(ol.LineTotal.Mul(ol.QtyReceived).Div(ol.Qty))
		value := dec.Money(ol.LineTotal.Mul(after).Div(ol.Qty)).Sub(before)
		if err := ensureLot(ctx, tx, companyID, o.VendorID, SrcGRN, grnID, &r, l.LotNo, l.ExpiryDate); err != nil {
			return out, err
		}
		lineID := ids.New()
		var sq, sw *dec.Decimal
		if r.Method == "sample" {
			sq, sw = &l.SampleQty, &l.SampleWeight
		}
		unitCost := dec.Cost(dec.Div(value, r.Qty))
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.grn_lines (id, tenant_id, grn_id, line_no, po_line_id, item_id, lot_id, warehouse_id, entered_qty, entered_uom_id, uom_factor,
				qty, qty2, unit_cost, value, count_method, sample_qty, sample_weight)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)`,
			lineID, id.TenantID, grnID, i+1, ol.ID, item.ID, r.LotID, o.WarehouseID, dec.Qty(l.Qty), r.UomID, dec.Cost(r.Factor),
			r.Qty, r.Qty2, unitCost, value, nullStr(r.Method), sq, sw); err != nil {
			return out, err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase.purchase_order_lines SET qty_received = qty_received + $2 WHERE id = $1`, ol.ID, r.Qty); err != nil {
			return out, err
		}
		ol.QtyReceived = after
		val := value
		moves = append(moves, inventory.Move{
			Date: date, ItemID: item.ID, LotID: r.LotID, WarehouseID: o.WarehouseID, Qty: r.Qty, Qty2: r.Qty2, Value: &val,
			MoveType: "purchase", SourceType: SrcGRN, SourceID: grnID, SourceLineID: lineID, PartyID: o.VendorID,
		})
		jl = append(jl, acct.Dr(acct.RoleInventory, value).WithItem(item.ID, item.CategoryID))
		total = total.Add(value)
		out.Lines = append(out.Lines, GRNLine{ID: lineID, OrderLineID: ol.ID, ItemID: item.ID, LotID: r.LotID, EnteredQty: l.Qty, Qty: r.Qty, Qty2: r.Qty2, UnitCost: unitCost, Value: value})
	}
	if _, err := inventory.Post(ctx, tx, companyID, moves); err != nil {
		return out, err
	}
	jl = append(jl, acct.Cr(acct.RoleGRNI, total).WithParty(o.VendorID))
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: companyID, Date: date, SourceType: SrcGRN, SourceID: grnID, Memo: "Goods received " + docNo + " for " + o.DocNo, Lines: jl,
	})
	if err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase.grns SET total_value = $2, journal_id = $3 WHERE id = $1`, grnID, total, nullUUID(journalID)); err != nil {
		return out, err
	}
	if err := refreshOrderStatus(ctx, tx, o.ID); err != nil {
		return out, err
	}
	if err := link(ctx, tx, companyID, SrcPurchaseOrder, o.ID, SrcGRN, grnID, "received"); err != nil {
		return out, err
	}
	out.ID, out.DocNo, out.Date, out.OrderID, out.VendorID, out.WarehouseID = grnID, docNo, date, o.ID, o.VendorID, o.WarehouseID
	out.TotalValue, out.Status, out.JournalID = total, "posted", journalID
	if err := tx.QueryRow(ctx, `SELECT status FROM purchase.purchase_orders WHERE id = $1`, o.ID).Scan(&out.OrderStatus); err != nil {
		return out, err
	}
	return out, record(ctx, tx, SrcGRN, grnID, audit.ActionPost, EventGRNPosted, nil, out)
}

func loadGRN(ctx context.Context, tx pgx.Tx, companyID, grnID uuid.UUID, lock bool) (GRN, error) {
	var g GRN
	q := `SELECT id, doc_no, doc_date, purchase_order_id, vendor_id, warehouse_id, total_value, status, coalesce(journal_id, '00000000-0000-0000-0000-000000000000'::uuid)
	      FROM purchase.grns WHERE id = $1 AND company_id = $2`
	if lock {
		q += ` FOR UPDATE`
	}
	err := tx.QueryRow(ctx, q, grnID, companyID).Scan(&g.ID, &g.DocNo, &g.Date, &g.OrderID, &g.VendorID, &g.WarehouseID, &g.TotalValue, &g.Status, &g.JournalID)
	if err == pgx.ErrNoRows {
		return g, apperr.NotFound("goods receipt")
	}
	if err != nil {
		return g, err
	}
	rows, err := tx.Query(ctx, `SELECT id, po_line_id, item_id, lot_id, entered_qty, qty, qty2, unit_cost, value, qty_billed FROM purchase.grn_lines WHERE grn_id = $1 ORDER BY line_no`, grnID)
	if err != nil {
		return g, err
	}
	defer rows.Close()
	for rows.Next() {
		var l GRNLine
		if err := rows.Scan(&l.ID, &l.OrderLineID, &l.ItemID, &l.LotID, &l.EnteredQty, &l.Qty, &l.Qty2, &l.UnitCost, &l.Value, &l.QtyBilled); err != nil {
			return g, err
		}
		g.Lines = append(g.Lines, l)
	}
	return g, rows.Err()
}

// GetGRN returns a goods receipt with its lines.
func (s *Service) GetGRN(ctx context.Context, grnID uuid.UUID) (GRN, error) {
	var out GRN
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		out, err = loadGRN(ctx, tx, companyID, grnID, false)
		return err
	})
	return out, err
}

// BillGRNLine bills part of a goods receipt line.
type BillGRNLine struct {
	GRNLineID uuid.UUID `json:"grn_line_id"`
	// Qty is in the unit the receipt line was entered in. Zero bills everything not yet billed.
	Qty dec.Decimal `json:"entered_qty"`
	// UnitPrice per entered unit. Nil bills at the order price.
	UnitPrice *dec.Decimal `json:"unit_price"`
}

// BillGRNInput is the vendor's bill for a goods receipt. With no lines the whole receipt is billed
// at the order price.
type BillGRNInput struct {
	CompanyID uuid.UUID     `json:"company_id"`
	GRNID     uuid.UUID     `json:"grn_id"`
	Date      time.Time     `json:"-"`
	DueDate   *time.Time    `json:"-"`
	VendorRef string        `json:"vendor_ref"`
	Notes     string        `json:"notes"`
	Lines     []BillGRNLine `json:"lines"`
	// AcceptVariance posts the bill although its prices differ from the order by more than the
	// company's tolerance (settings: purchase.price_tolerance_pct, default 0).
	AcceptVariance bool          `json:"accept_variance"`
	Payment        *PaymentInput `json:"payment"`
}

// BillGRN posts the vendor bill for a goods receipt after a 3-way match of order, receipt and bill.
// Quantity: a line cannot be billed for more than was received. Price: a difference from the order
// price beyond the tolerance needs AcceptVariance, else the bill is refused (match_out_of_tolerance).
//
//	Dr GRNI (receipt value) / Cr AP (bill amount)
//	difference: Dr/Cr Inventory for units still in stock (revalue move) · Dr/Cr Purchase Price Variance for units already issued
func (s *Service) BillGRN(ctx context.Context, in BillGRNInput) (PurchaseResult, error) {
	var out PurchaseResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = BillGRNTx(ctx, tx, in)
		return err
	})
	return out, err
}

// BillGRNTx is BillGRN inside the caller's transaction.
func BillGRNTx(ctx context.Context, tx pgx.Tx, in BillGRNInput) (PurchaseResult, error) {
	var out PurchaseResult
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return out, err
	}
	g, err := loadGRN(ctx, tx, companyID, in.GRNID, true)
	if err != nil {
		return out, err
	}
	if g.Status != "posted" {
		return out, apperr.Conflict("wrong_status", "receipt %s is %s: only a posted, unbilled receipt can be billed", g.DocNo, g.Status)
	}
	v, err := loadVendor(ctx, tx, companyID, g.VendorID)
	if err != nil {
		return out, err
	}
	settings, err := loadPurchaseSettings(ctx, tx, companyID)
	if err != nil {
		return out, err
	}
	date := orToday(in.Date)
	due := date.AddDate(0, 0, v.CreditDays)
	if in.DueDate != nil {
		due = dateOnly(*in.DueDate)
	}
	byID := map[uuid.UUID]GRNLine{}
	for _, l := range g.Lines {
		byID[l.ID] = l
	}
	lines := in.Lines
	if len(lines) == 0 {
		for _, l := range g.Lines {
			if l.Qty.GreaterThan(l.QtyBilled) {
				lines = append(lines, BillGRNLine{GRNLineID: l.ID})
			}
		}
	}
	if len(lines) == 0 {
		return out, apperr.Conflict("nothing_to_bill", "receipt %s is already fully billed", g.DocNo)
	}
	billID := ids.New()
	docNo, err := numbering.Next(ctx, tx, companyID, "purchase.vendor_bill", "BILL")
	if err != nil {
		return out, err
	}

	type billed struct {
		lineID    uuid.UUID
		grn       GRNLine
		item      inventory.Item
		entered   dec.Decimal
		uomID     uuid.UUID
		factor    dec.Decimal
		qty, qty2 dec.Decimal
		unitPrice dec.Decimal
		amount    dec.Decimal // what the vendor bills
		grnValue  dec.Decimal // what the receipt booked for these units
		stockDiff dec.Decimal
		ppv       dec.Decimal
	}
	pools := newPoolTracker(companyID)
	var bl []billed
	subtotal := dec.Zero
	outOfTolerance := ""
	for i, l := range lines {
		gl, ok := byID[l.GRNLineID]
		if !ok {
			return out, apperr.Validation("bad_line", "line %d is not a line of receipt %s", i+1, g.DocNo)
		}
		b := billed{lineID: ids.New(), grn: gl}
		if b.item, err = inventory.GetItem(ctx, tx, gl.ItemID); err != nil {
			return out, err
		}
		var orderPrice dec.Decimal
		if err := tx.QueryRow(ctx, `
			SELECT gl.entered_uom_id, gl.uom_factor, pl.unit_price * gl.uom_factor / pl.uom_factor
			FROM purchase.grn_lines gl JOIN purchase.purchase_order_lines pl ON pl.id = gl.po_line_id WHERE gl.id = $1`, gl.ID).
			Scan(&b.uomID, &b.factor, &orderPrice); err != nil {
			return out, err
		}
		unbilled := gl.Qty.Sub(gl.QtyBilled)
		b.entered, b.qty = dec.Qty(l.Qty), dec.Qty(l.Qty.Mul(b.factor))
		if !l.Qty.IsPositive() {
			b.qty = unbilled
			b.entered = dec.Qty(dec.Div(unbilled, b.factor))
		}
		if b.qty.GreaterThan(unbilled) {
			return out, apperr.Validation("over_billed", "%s: %s received and not yet billed, the bill is for %s", b.item.Name, unbilled, b.qty)
		}
		if !b.qty.IsPositive() {
			return out, apperr.Validation("bad_qty", "%s: nothing left to bill", b.item.Name)
		}
		b.qty2 = dec.Qty(gl.Qty2.Mul(b.qty).Div(gl.Qty))
		b.unitPrice = dec.Cost(orderPrice)
		if l.UnitPrice != nil {
			if l.UnitPrice.IsNegative() {
				return out, apperr.Validation("bad_price", "%s: price cannot be negative", b.item.Name)
			}
			b.unitPrice = dec.Cost(*l.UnitPrice)
		}
		b.amount = dec.Money(b.entered.Mul(b.unitPrice))
		// Receipt value of these units: the part that completes the line takes the exact remainder.
		before := dec.Money(gl.Value.Mul(gl.QtyBilled).Div(gl.Qty))
		b.grnValue = dec.Money(gl.Value.Mul(gl.QtyBilled.Add(b.qty)).Div(gl.Qty)).Sub(before)
		if l.UnitPrice == nil {
			b.amount = b.grnValue // billed as ordered: no difference by construction
		}
		diff := b.amount.Sub(b.grnValue)
		if !diff.IsZero() {
			pct := dec.I(100)
			if b.grnValue.IsPositive() {
				pct = diff.Abs().Mul(dec.I(100)).Div(b.grnValue)
			}
			if pct.GreaterThan(settings.PriceTolerancePct) && outOfTolerance == "" {
				outOfTolerance = b.item.Name + ": billed " + b.amount.String() + " against " + b.grnValue.String() + " received (" + pct.Round(2).String() + "% off)"
			}
			if b.stockDiff, b.ppv, err = pools.split(ctx, tx, b.item, gl.LotID, b.qty, diff); err != nil {
				return out, err
			}
		}
		subtotal = subtotal.Add(b.amount)
		bl = append(bl, b)
	}
	if outOfTolerance != "" {
		if !in.AcceptVariance {
			return out, apperr.Conflict("match_out_of_tolerance", "the bill does not match the order within %s%%: %s. Check the bill, or accept the variance", settings.PriceTolerancePct, outOfTolerance)
		}
		if err := auth.Check(ctx, PermOverrideMatch); err != nil {
			return out, err
		}
	}

	if err := insertBill(ctx, tx, id, billHeader{
		ID: billID, CompanyID: companyID, DocNo: docNo, Date: date, Kind: "standard", VendorID: v.ID, WarehouseID: g.WarehouseID, GRNID: g.ID,
		VendorRef: in.VendorRef, DueDate: due, Subtotal: subtotal, Total: subtotal, Notes: in.Notes,
	}); err != nil {
		return out, err
	}
	var moves []inventory.Move
	var jl []acct.Line
	for i, b := range bl {
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.vendor_bill_lines (id, tenant_id, company_id, vendor_bill_id, line_no, grn_line_id, item_id, lot_id, entered_qty, entered_uom_id,
				uom_factor, qty, qty2, unit_price, line_total, grn_value)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
			b.lineID, id.TenantID, companyID, billID, i+1, b.grn.ID, b.item.ID, b.grn.LotID, b.entered, b.uomID, b.factor, b.qty, b.qty2, b.unitPrice, b.amount, b.grnValue); err != nil {
			return out, err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase.grn_lines SET qty_billed = qty_billed + $2 WHERE id = $1`, b.grn.ID, b.qty); err != nil {
			return out, err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase.purchase_order_lines SET qty_billed = qty_billed + $2 WHERE id = $1`, b.grn.OrderLineID, b.qty); err != nil {
			return out, err
		}
		jl = append(jl, acct.Dr(acct.RoleGRNI, b.grnValue).WithParty(v.ID).WithItem(b.item.ID, b.item.CategoryID))
		if !b.stockDiff.IsZero() {
			val := b.stockDiff
			moves = append(moves, inventory.Move{
				Date: date, ItemID: b.item.ID, LotID: b.grn.LotID, WarehouseID: g.WarehouseID, Value: &val,
				MoveType: "revalue", SourceType: SrcVendorBill, SourceID: billID, SourceLineID: b.lineID, PartyID: v.ID,
			})
			jl = append(jl, acct.Dr(acct.RoleInventory, b.stockDiff).WithItem(b.item.ID, b.item.CategoryID).WithMemo("Bill price differs from order"))
		}
		if !b.ppv.IsZero() {
			jl = append(jl, acct.Dr(RolePurchasePriceVariance, b.ppv).WithItem(b.item.ID, b.item.CategoryID).WithMemo("Price difference on goods already issued"))
		}
		out.Lines = append(out.Lines, PurchasedLine{
			ID: b.lineID, ItemID: b.item.ID, LotID: b.grn.LotID, Qty: b.qty, Qty2: b.qty2, UnitPrice: b.unitPrice, LineTotal: b.amount,
			UnitCost: dec.Cost(dec.Div(b.amount, b.qty)),
		})
	}
	if _, err := inventory.Post(ctx, tx, companyID, moves); err != nil {
		return out, err
	}
	jl = append(jl, acct.Cr(acct.RoleAP, subtotal).WithParty(v.ID))
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: companyID, Date: date, SourceType: SrcVendorBill, SourceID: billID, Memo: "Bill " + docNo + " for " + g.DocNo, Lines: jl,
	})
	if err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE purchase.grns g SET updated_at = now(), version = version + 1,
			status = CASE WHEN EXISTS (SELECT 1 FROM purchase.grn_lines l WHERE l.grn_id = g.id AND l.qty_billed < l.qty) THEN 'posted' ELSE 'billed' END
		WHERE g.id = $1`, g.ID); err != nil {
		return out, err
	}
	st, err := settleBill(ctx, tx, companyID, v, billID, docNo, date, due, subtotal, journalID, in.Payment)
	if err != nil {
		return out, err
	}
	if err := finishBill(ctx, tx, billID, journalID, st, in.Payment); err != nil {
		return out, err
	}
	if err := link(ctx, tx, companyID, SrcGRN, g.ID, SrcVendorBill, billID, "billed"); err != nil {
		return out, err
	}
	bal, err := acct.PartyBalance(ctx, tx, companyID, v.ID, acct.SideAP)
	if err != nil {
		return out, err
	}
	out.BillID, out.DocNo, out.JournalID, out.OpenItemID, out.DueDate = billID, docNo, journalID, st.OpenItemID, due
	out.Subtotal, out.Total = subtotal, subtotal
	out.AdvanceApplied, out.Paid, out.Open, out.PaymentID, out.VendorBalance = st.Advance, st.Paid, st.Open, st.PaymentID, bal.Neg()
	action := audit.ActionPost
	if outOfTolerance != "" {
		action = audit.ActionOverride // posted although the 3-way match was out of tolerance
	}
	return out, record(ctx, tx, SrcVendorBill, billID, action, EventBillPosted, nil, out)
}

// MatchRow compares order, receipt and bill for one bill line (the 3-way match), per base unit.
type MatchRow struct {
	BillLineID    uuid.UUID   `json:"bill_line_id"`
	ItemID        uuid.UUID   `json:"item_id"`
	ItemName      string      `json:"item_name"`
	OrderedQty    dec.Decimal `json:"ordered_qty"`
	ReceivedQty   dec.Decimal `json:"received_qty"` // on this receipt line
	BilledQty     dec.Decimal `json:"billed_qty"`   // on this bill line
	OrderPrice    dec.Decimal `json:"order_price"`
	BillPrice     dec.Decimal `json:"bill_price"`
	ReceivedValue dec.Decimal `json:"received_value"`
	BilledValue   dec.Decimal `json:"billed_value"`
	PriceVariance dec.Decimal `json:"price_variance"` // billed − received value
	VariancePct   dec.Decimal `json:"variance_pct"`
	Status        string      `json:"status"` // matched, within_tolerance, variance
}

// Match is the 3-way match of a vendor bill.
type Match struct {
	BillID       uuid.UUID   `json:"vendor_bill_id"`
	TolerancePct dec.Decimal `json:"tolerance_pct"`
	Matched      bool        `json:"matched"` // every line matched or within tolerance
	Rows         []MatchRow  `json:"rows"`
}

// MatchBill returns the 3-way match of a bill that was posted against a goods receipt.
func (s *Service) MatchBill(ctx context.Context, billID uuid.UUID) (Match, error) {
	out := Match{BillID: billID, Matched: true}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		b, err := loadBill(ctx, tx, companyID, billID, false)
		if err != nil {
			return err
		}
		if b.GRNID == uuid.Nil {
			return apperr.Validation("no_receipt", "bill %s was not posted against a goods receipt", b.DocNo)
		}
		settings, err := loadPurchaseSettings(ctx, tx, companyID)
		if err != nil {
			return err
		}
		out.TolerancePct = settings.PriceTolerancePct
		rows, err := tx.Query(ctx, `
			SELECT bl.id, bl.item_id, i.name, pl.qty, gl.qty, bl.qty, pl.line_total / pl.qty, bl.line_total / bl.qty,
				round(gl.value * bl.qty / gl.qty, 4), bl.line_total
			FROM purchase.vendor_bill_lines bl
			JOIN purchase.grn_lines gl ON gl.id = bl.grn_line_id
			JOIN purchase.purchase_order_lines pl ON pl.id = gl.po_line_id
			JOIN inventory.items i ON i.id = bl.item_id
			WHERE bl.vendor_bill_id = $1 ORDER BY bl.line_no`, billID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r MatchRow
			if err := rows.Scan(&r.BillLineID, &r.ItemID, &r.ItemName, &r.OrderedQty, &r.ReceivedQty, &r.BilledQty, &r.OrderPrice, &r.BillPrice, &r.ReceivedValue, &r.BilledValue); err != nil {
				return err
			}
			r.OrderPrice, r.BillPrice = dec.Cost(r.OrderPrice), dec.Cost(r.BillPrice)
			r.PriceVariance = r.BilledValue.Sub(r.ReceivedValue)
			if r.ReceivedValue.IsPositive() {
				r.VariancePct = r.PriceVariance.Abs().Mul(dec.I(100)).Div(r.ReceivedValue).Round(2)
			}
			switch {
			case r.PriceVariance.IsZero():
				r.Status = "matched"
			case r.VariancePct.LessThanOrEqual(settings.PriceTolerancePct):
				r.Status = "within_tolerance"
			default:
				r.Status = "variance"
				out.Matched = false
			}
			out.Rows = append(out.Rows, r)
		}
		return rows.Err()
	})
	return out, err
}
