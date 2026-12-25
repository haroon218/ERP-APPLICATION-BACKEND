package purchase

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/tax"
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
	// QCRequired holds the goods in stock state "qc" (not available for sale or use) until DecideQC
	// accepts or rejects them.
	QCRequired bool `json:"qc_required"`
	// TaxGroupID changes the tax the bill will charge on the line. Nil keeps the order line's.
	TaxGroupID *uuid.UUID `json:"tax_group_id"`
	// Serials are the serial numbers / IMEIs of a serial-tracked item, one per base unit (as on a
	// Quick Purchase).
	Serials []string `json:"serials,omitempty"`
	Capture
}

// ReceiveInput is a goods receipt against a purchase order. With no lines, everything still
// outstanding on the order is received.
type ReceiveInput struct {
	CompanyID uuid.UUID `json:"company_id"`
	OrderID   uuid.UUID `json:"purchase_order_id"`
	Date      time.Time `json:"-"`
	VendorRef string    `json:"vendor_ref"`
	Notes     string    `json:"notes"`
	// QCRequired sends every line of the receipt to QC (see ReceiveLine.QCRequired).
	QCRequired bool          `json:"qc_required"`
	Lines      []ReceiveLine `json:"lines"`
}

// GRNLine is a goods receipt line. Quantities are in the item's base unit:
// Qty = QtyPending (in QC) + QtyRejected (returned to the vendor) + QtyAccepted (in available stock),
// and the vendor can bill QtyAccepted − QtyBilled.
type GRNLine struct {
	ID          uuid.UUID   `json:"id"`
	OrderLineID uuid.UUID   `json:"po_line_id"`
	ItemID      uuid.UUID   `json:"item_id"`
	ItemName    string      `json:"item_name"`
	LotID       uuid.UUID   `json:"lot_id"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	EnteredQty  dec.Decimal `json:"entered_qty"`
	Qty         dec.Decimal `json:"qty"`
	Qty2        dec.Decimal `json:"qty2"`
	UnitCost    dec.Decimal `json:"unit_cost"`
	Value       dec.Decimal `json:"value"`
	QCRequired  bool        `json:"qc_required"`
	QCStatus    string      `json:"qc_status"` // pending, accepted, rejected, partial
	QtyPending  dec.Decimal `json:"qty_pending"`
	QtyRejected dec.Decimal `json:"qty_rejected"`
	QtyAccepted dec.Decimal `json:"qty_accepted"`
	QtyBilled   dec.Decimal `json:"qty_billed"`
	TaxGroupID  uuid.UUID   `json:"tax_group_id"` // the tax the bill charges (uuid.Nil: resolved when billed)
	Serials     []string    `json:"serials,omitempty"`
}

// billable is what the vendor can still bill on the line.
func (l GRNLine) billable() dec.Decimal { return l.QtyAccepted.Sub(l.QtyBilled) }

// GRN is a goods receipt note. Status: qc_pending (goods waiting for QC), posted (accepted goods
// not yet billed), billed (every accepted unit billed), closed (everything rejected), cancelled.
type GRN struct {
	ID          uuid.UUID   `json:"id"`
	DocNo       string      `json:"doc_no"`
	Date        time.Time   `json:"doc_date"`
	OrderID     uuid.UUID   `json:"purchase_order_id"`
	OrderNo     string      `json:"purchase_order_no"`
	VendorID    uuid.UUID   `json:"vendor_id"`
	VendorName  string      `json:"vendor_name"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	VendorRef   string      `json:"vendor_ref,omitempty"`
	TotalValue  dec.Decimal `json:"total_value"`
	Status      string      `json:"status"`
	JournalID   uuid.UUID   `json:"journal_id"`
	OrderStatus string      `json:"order_status,omitempty"`
	Lines       []GRNLine   `json:"lines,omitempty"`
}

// ReceiveGoods posts a goods receipt against an approved purchase order. Goods come into stock at
// the order price; the payable waits for the vendor's bill:
//
//	Dr Inventory / Cr Goods Received Not Invoiced
//
// A line may be received in parts. Receiving more than ordered is allowed up to the company's
// tolerance (settings: purchase.receipt_over_pct, default 0). Lines received with QC come into
// stock state "qc": they are owned and valued (the same entry) but cannot be sold, used or billed
// until DecideQC accepts them.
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
	lines := slices.Clone(in.Lines) // QC flags are filled in below; the caller's lines stay as given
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
	status := "posted"
	for i := range lines {
		lines[i].QCRequired = lines[i].QCRequired || in.QCRequired
		if lines[i].QCRequired {
			status = "qc_pending"
		}
	}

	grnID := ids.New()
	docNo, err := numbering.Next(ctx, tx, companyID, "purchase.grn", "GRN")
	if err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO purchase.grns (id, tenant_id, company_id, doc_no, doc_date, purchase_order_id, vendor_id, warehouse_id, vendor_ref, status, notes, posted_at, posted_by, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now(), $12, $12)`,
		grnID, id.TenantID, companyID, docNo, date, o.ID, o.VendorID, o.WarehouseID, nullStr(in.VendorRef), status, nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
		return out, err
	}

	var rz *tax.Resolver // only to check a tax group given on receipt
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
		state, qcStatus, pending, accepted := inventory.StateAvailable, "accepted", dec.Zero, r.Qty
		if l.QCRequired {
			state, qcStatus, pending, accepted = inventory.StateQC, "pending", r.Qty, dec.Zero
		}
		group := ol.TaxGroupID
		if l.TaxGroupID != nil {
			if group = *l.TaxGroupID; group != uuid.Nil {
				if rz == nil {
					if rz, err = tax.NewResolver(ctx, tx, companyID, tax.Purchase, date); err != nil {
						return out, err
					}
				}
				if _, err := rz.Group(ctx, group); err != nil {
					return out, err
				}
			}
		}
		unitCost := dec.Cost(dec.Div(value, r.Qty))
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.grn_lines (id, tenant_id, grn_id, line_no, po_line_id, item_id, lot_id, warehouse_id, entered_qty, entered_uom_id, uom_factor,
				qty, qty2, unit_cost, value, count_method, sample_qty, sample_weight, qc_required, qc_status, qty_pending, tax_group_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)`,
			lineID, id.TenantID, grnID, i+1, ol.ID, item.ID, r.LotID, o.WarehouseID, dec.Qty(l.Qty), r.UomID, dec.Cost(r.Factor),
			r.Qty, r.Qty2, unitCost, value, nullStr(r.Method), sq, sw, l.QCRequired, qcStatus, pending, nullUUID(group)); err != nil {
			return out, err
		}
		if err := inventory.ReceiveSerials(ctx, tx, companyID, item, o.WarehouseID, r.Qty, l.Serials, unitCost,
			inventory.SerialReceipt{Date: date, SourceType: "goods_receipt", SourceID: grnID, SourceNo: docNo, PartyID: o.VendorID, LineID: lineID, QC: l.QCRequired}); err != nil {
			return out, err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase.purchase_order_lines SET qty_received = qty_received + $2 WHERE id = $1`, ol.ID, r.Qty); err != nil {
			return out, err
		}
		ol.QtyReceived = after
		val := value
		moves = append(moves, inventory.Move{
			Date: date, ItemID: item.ID, LotID: r.LotID, WarehouseID: o.WarehouseID, State: state, Qty: r.Qty, Qty2: r.Qty2, Value: &val,
			MoveType: "purchase", SourceType: SrcGRN, SourceID: grnID, SourceLineID: lineID, PartyID: o.VendorID,
		})
		jl = append(jl, acct.Dr(acct.RoleInventory, value).WithItem(item.ID, item.CategoryID))
		total = total.Add(value)
		out.Lines = append(out.Lines, GRNLine{
			ID: lineID, OrderLineID: ol.ID, ItemID: item.ID, ItemName: item.Name, LotID: r.LotID, WarehouseID: o.WarehouseID, EnteredQty: l.Qty,
			Qty: r.Qty, Qty2: r.Qty2, UnitCost: unitCost, Value: value, QCRequired: l.QCRequired, QCStatus: qcStatus,
			QtyPending: pending, QtyRejected: dec.Zero, QtyAccepted: accepted, QtyBilled: dec.Zero,
			TaxGroupID: group, Serials: l.Serials,
		})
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
	out.ID, out.DocNo, out.Date, out.OrderID, out.OrderNo, out.VendorID, out.VendorName, out.WarehouseID = grnID, docNo, date, o.ID, o.DocNo, o.VendorID, o.VendorName, o.WarehouseID
	out.VendorRef, out.TotalValue, out.Status, out.JournalID = in.VendorRef, total, status, journalID
	if err := tx.QueryRow(ctx, `SELECT status FROM purchase.purchase_orders WHERE id = $1`, o.ID).Scan(&out.OrderStatus); err != nil {
		return out, err
	}
	return out, record(ctx, tx, SrcGRN, grnID, audit.ActionPost, EventGRNPosted, nil, out)
}

func loadGRN(ctx context.Context, tx pgx.Tx, companyID, grnID uuid.UUID, lock bool) (GRN, error) {
	if lock {
		var n int
		err := tx.QueryRow(ctx, `SELECT 1 FROM purchase.grns WHERE id = $1 AND company_id = $2 FOR UPDATE`, grnID, companyID).Scan(&n)
		if err == pgx.ErrNoRows {
			return GRN{}, apperr.NotFound("goods receipt")
		}
		if err != nil {
			return GRN{}, err
		}
	}
	g, err := scanGRN(tx.QueryRow(ctx, `SELECT `+grnCols+grnFrom+` WHERE g.id = $1 AND g.company_id = $2`, grnID, companyID))
	if err == pgx.ErrNoRows {
		return g, apperr.NotFound("goods receipt")
	}
	if err != nil {
		return g, err
	}
	rows, err := tx.Query(ctx, `
		SELECT l.id, l.po_line_id, l.item_id, i.name, l.lot_id, l.warehouse_id, l.entered_qty, l.qty, l.qty2, l.unit_cost, l.value,
			l.qc_required, l.qc_status, l.qty_pending, l.qty_rejected, l.qty_billed,
			coalesce(l.tax_group_id, '00000000-0000-0000-0000-000000000000'::uuid),
			ARRAY(SELECT s.serial_no FROM inventory.serials s WHERE s.source_line_id = l.id ORDER BY s.serial_no)
		FROM purchase.grn_lines l JOIN inventory.items i ON i.id = l.item_id WHERE l.grn_id = $1 ORDER BY l.line_no`, grnID)
	if err != nil {
		return g, err
	}
	g.Lines, err = collect(rows, func(r pgx.Rows) (GRNLine, error) {
		var l GRNLine
		err := r.Scan(&l.ID, &l.OrderLineID, &l.ItemID, &l.ItemName, &l.LotID, &l.WarehouseID, &l.EnteredQty, &l.Qty, &l.Qty2, &l.UnitCost, &l.Value,
			&l.QCRequired, &l.QCStatus, &l.QtyPending, &l.QtyRejected, &l.QtyBilled, &l.TaxGroupID, &l.Serials)
		l.QtyAccepted = l.Qty.Sub(l.QtyPending).Sub(l.QtyRejected)
		return l, err
	})
	return g, err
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

// refreshGRNStatus sets a receipt's status from its lines: qc_pending while goods wait for QC,
// posted while accepted goods are not fully billed, billed once they are, closed when nothing was
// accepted (everything rejected).
func refreshGRNStatus(ctx context.Context, tx pgx.Tx, grnID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE purchase.grns g SET updated_at = now(), version = version + 1, status = CASE
			WHEN EXISTS (SELECT 1 FROM purchase.grn_lines l WHERE l.grn_id = g.id AND l.qty_pending > 0) THEN 'qc_pending'
			WHEN EXISTS (SELECT 1 FROM purchase.grn_lines l WHERE l.grn_id = g.id AND l.qty_billed < l.qty - l.qty_rejected) THEN 'posted'
			WHEN EXISTS (SELECT 1 FROM purchase.grn_lines l WHERE l.grn_id = g.id AND l.qty_billed > 0) THEN 'billed'
			ELSE 'closed' END
		WHERE g.id = $1 AND g.status IN ('qc_pending', 'posted', 'billed', 'closed')`, grnID)
	return err
}

// clearing is what already left Goods Received Not Invoiced for a receipt line: the receipt value
// taken by posted bills and by QC rejections returned to the vendor.
type clearing struct {
	Value        dec.Decimal
	RejectedQty2 dec.Decimal // second quantity of the rejected units
}

func grniClearing(ctx context.Context, tx pgx.Tx, lineIDs []uuid.UUID) (map[uuid.UUID]clearing, error) {
	out := make(map[uuid.UUID]clearing, len(lineIDs))
	if len(lineIDs) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT gl.id,
			coalesce((SELECT sum(bl.grn_value) FROM purchase.vendor_bill_lines bl JOIN purchase.vendor_bills b ON b.id = bl.vendor_bill_id
				WHERE bl.grn_line_id = gl.id AND b.status = 'posted'), 0)
			+ coalesce((SELECT sum(rl.line_total) FROM purchase.purchase_return_lines rl JOIN purchase.purchase_returns r ON r.id = rl.purchase_return_id
				WHERE rl.grn_line_id = gl.id AND r.status = 'posted'), 0),
			coalesce((SELECT sum(rl.qty2) FROM purchase.purchase_return_lines rl JOIN purchase.purchase_returns r ON r.id = rl.purchase_return_id
				WHERE rl.grn_line_id = gl.id AND r.status = 'posted'), 0)
		FROM purchase.grn_lines gl WHERE gl.id = ANY($1)`, lineIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var lineID uuid.UUID
		var c clearing
		if err := rows.Scan(&lineID, &c.Value, &c.RejectedQty2); err != nil {
			return nil, err
		}
		out[lineID] = c
	}
	return out, rows.Err()
}

// grniSlice is the receipt value of q more units of a line leaving GRNI (billed or rejected). It is
// cumulative over everything cleared from the line so far, so the units that complete the line take
// the exact remainder and GRNI is left with nothing for it.
func grniSlice(l GRNLine, cleared dec.Decimal, q dec.Decimal) dec.Decimal {
	done := l.QtyBilled.Add(l.QtyRejected)
	return dec.Money(l.Value.Mul(done.Add(q)).Div(l.Qty)).Sub(cleared)
}

// BillGRNLine bills part of a goods receipt line.
type BillGRNLine struct {
	GRNLineID uuid.UUID `json:"grn_line_id"`
	// Qty is in the unit the receipt line was entered in. Zero bills everything accepted and not
	// yet billed on the line.
	Qty dec.Decimal `json:"entered_qty"`
	// UnitPrice per entered unit. Nil bills at the order price (without tax).
	UnitPrice *dec.Decimal `json:"unit_price"`
	// TaxGroupID sets the tax of the line. Nil uses the receipt line's (from the order), else
	// resolves it; the zero uuid means no tax.
	TaxGroupID *uuid.UUID `json:"tax_group_id"`
}

// BillGRNInput is the vendor's bill for one goods receipt. With no lines the whole receipt (what QC
// accepted and is not yet billed) is billed at the order price.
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
	// PricesIncludeTax says the unit prices given include tax; nil uses the company setting.
	// Lines billed at the order price never include tax.
	PricesIncludeTax *bool `json:"prices_include_tax"`
	// WithholdingCodeID sets the withholding deducted from the vendor. Nil uses the vendor's; the
	// zero uuid means none.
	WithholdingCodeID *uuid.UUID `json:"withholding_code_id"`
}

// BillReceiptsInput is one vendor bill covering one or more goods receipts of the same vendor (a
// bill for several deliveries). With no lines, everything accepted and not yet billed on the
// receipts is billed at the order price. With lines, GRNIDs may be left out: the receipts are those
// of the lines.
type BillReceiptsInput struct {
	CompanyID         uuid.UUID     `json:"company_id"`
	GRNIDs            []uuid.UUID   `json:"grn_ids"`
	Date              time.Time     `json:"-"`
	DueDate           *time.Time    `json:"-"`
	VendorRef         string        `json:"vendor_ref"`
	Notes             string        `json:"notes"`
	Lines             []BillGRNLine `json:"lines"`
	AcceptVariance    bool          `json:"accept_variance"` // see BillGRNInput.AcceptVariance
	Payment           *PaymentInput `json:"payment"`
	PricesIncludeTax  *bool         `json:"prices_include_tax"`  // see BillGRNInput.PricesIncludeTax
	WithholdingCodeID *uuid.UUID    `json:"withholding_code_id"` // see BillGRNInput.WithholdingCodeID
}

func (in BillGRNInput) receipts() BillReceiptsInput {
	return BillReceiptsInput{
		CompanyID: in.CompanyID, GRNIDs: []uuid.UUID{in.GRNID}, Date: in.Date, DueDate: in.DueDate, VendorRef: in.VendorRef, Notes: in.Notes,
		Lines: in.Lines, AcceptVariance: in.AcceptVariance, Payment: in.Payment, PricesIncludeTax: in.PricesIncludeTax, WithholdingCodeID: in.WithholdingCodeID,
	}
}

// BillGRN posts the vendor bill for one goods receipt; see BillReceipts.
func (s *Service) BillGRN(ctx context.Context, in BillGRNInput) (PurchaseResult, error) {
	return s.BillReceipts(ctx, in.receipts())
}

// BillGRNTx is BillGRN inside the caller's transaction.
func BillGRNTx(ctx context.Context, tx pgx.Tx, in BillGRNInput) (PurchaseResult, error) {
	return BillReceiptsTx(ctx, tx, in.receipts())
}

// BillReceipts posts a vendor bill for one or more goods receipts of one vendor after a 3-way match
// of order, receipt and bill on every line. Quantity: a line cannot be billed for more than QC
// accepted and was not billed yet. Price: a difference from the order price beyond the tolerance
// needs AcceptVariance, else the bill is refused (match_out_of_tolerance).
//
//	Dr GRNI (receipt value) · Dr Input Tax (recoverable tax) / Cr AP (bill amount with tax)
//	difference and tax not recoverable: Dr/Cr Inventory for units still in stock (revalue move) · Dr/Cr Purchase Price Variance for units already issued
//	withholding: Dr AP / Cr Withholding Tax Payable
//
// Each line takes the tax group given on the bill, else its receipt's (from the order), else the
// resolved one (item, category, vendor, company default).
func (s *Service) BillReceipts(ctx context.Context, in BillReceiptsInput) (PurchaseResult, error) {
	var out PurchaseResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = BillReceiptsTx(ctx, tx, in)
		return err
	})
	return out, err
}

// docList names documents in a message: "GRN-1, GRN-2".
func docList(grns []*GRN) string {
	names := make([]string, len(grns))
	for i, g := range grns {
		names[i] = g.DocNo
	}
	return strings.Join(names, ", ")
}

// BillReceiptsTx is BillReceipts inside the caller's transaction.
func BillReceiptsTx(ctx context.Context, tx pgx.Tx, in BillReceiptsInput) (PurchaseResult, error) {
	var out PurchaseResult
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return out, err
	}
	// The receipts, in the order given (or of the lines); locked in id order.
	var order []uuid.UUID
	seenGRN := map[uuid.UUID]bool{}
	add := func(g uuid.UUID) {
		if g != uuid.Nil && !seenGRN[g] {
			seenGRN[g] = true
			order = append(order, g)
		}
	}
	for _, g := range in.GRNIDs {
		add(g)
	}
	if len(order) == 0 && len(in.Lines) > 0 {
		lineIDs := make([]uuid.UUID, len(in.Lines))
		for i, l := range in.Lines {
			lineIDs[i] = l.GRNLineID
		}
		grnOfLine := map[uuid.UUID]uuid.UUID{}
		rows, err := tx.Query(ctx, `SELECT id, grn_id FROM purchase.grn_lines WHERE id = ANY($1)`, lineIDs)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var l, g uuid.UUID
			if err := rows.Scan(&l, &g); err != nil {
				rows.Close()
				return out, err
			}
			grnOfLine[l] = g
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
		for i, l := range in.Lines {
			g, ok := grnOfLine[l.GRNLineID]
			if !ok {
				return out, apperr.Validation("bad_line", "line %d is not a goods receipt line", i+1)
			}
			add(g)
		}
	}
	if len(order) == 0 {
		return out, apperr.Validation("grns_required", "choose the goods receipts to bill")
	}
	locking := slices.Clone(order)
	slices.SortFunc(locking, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	loaded := map[uuid.UUID]*GRN{}
	for _, gid := range locking {
		g, err := loadGRN(ctx, tx, companyID, gid, true)
		if err != nil {
			return out, err
		}
		if g.Status != "posted" && g.Status != "qc_pending" {
			return out, apperr.Conflict("wrong_status", "receipt %s is %s: only a receipt with accepted goods not yet billed can be billed", g.DocNo, g.Status)
		}
		loaded[gid] = &g
	}
	grns := make([]*GRN, len(order))
	for i, gid := range order {
		grns[i] = loaded[gid]
		if grns[i].VendorID != grns[0].VendorID {
			return out, apperr.Validation("vendor_mismatch", "receipts %s and %s are from different vendors: one bill covers one vendor", grns[0].DocNo, grns[i].DocNo)
		}
	}
	v, err := loadVendor(ctx, tx, companyID, grns[0].VendorID)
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
	lineByID := map[uuid.UUID]GRNLine{}
	grnOf := map[uuid.UUID]*GRN{}
	var allLines []uuid.UUID
	for _, g := range grns {
		for _, l := range g.Lines {
			lineByID[l.ID], grnOf[l.ID] = l, g
			allLines = append(allLines, l.ID)
		}
	}
	lines := in.Lines
	if len(lines) == 0 {
		for _, g := range grns {
			for _, l := range g.Lines {
				if l.billable().IsPositive() {
					lines = append(lines, BillGRNLine{GRNLineID: l.ID})
				}
			}
		}
		if len(lines) == 0 {
			return out, apperr.Conflict("nothing_to_bill", "nothing accepted on %s is left to bill", docList(grns))
		}
	}
	cleared, err := grniClearing(ctx, tx, allLines)
	if err != nil {
		return out, err
	}
	billID := ids.New()
	docNo, err := numbering.Next(ctx, tx, companyID, "purchase.vendor_bill", "BILL")
	if err != nil {
		return out, err
	}

	type billed struct {
		lineID    uuid.UUID
		grn       GRNLine
		doc       *GRN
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
		group     uuid.UUID
		res       tax.LineResult
	}
	rz, err := tax.NewResolver(ctx, tx, companyID, tax.Purchase, date)
	if err != nil {
		return out, err
	}
	inclusive := rz.Inclusive(in.PricesIncludeTax)
	wh, err := rz.Withholding(ctx, v.ID, in.WithholdingCodeID)
	if err != nil {
		return out, err
	}
	var inputs []tax.LineInput
	pools := newPoolTracker(companyID)
	var bl []billed
	var billedGRNs []*GRN
	onBill := map[uuid.UUID]bool{}
	seenLine := map[uuid.UUID]bool{}
	subtotal := dec.Zero
	outOfTolerance := ""
	for i, l := range lines {
		gl, ok := lineByID[l.GRNLineID]
		if !ok {
			return out, apperr.Validation("bad_line", "line %d is not a line of %s", i+1, docList(grns))
		}
		if seenLine[gl.ID] {
			return out, apperr.Validation("duplicate_line", "line %d bills a receipt line already on the bill", i+1)
		}
		seenLine[gl.ID] = true
		b := billed{lineID: ids.New(), grn: gl, doc: grnOf[gl.ID]}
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
		billable := gl.billable()
		b.entered, b.qty = dec.Qty(l.Qty), dec.Qty(l.Qty.Mul(b.factor))
		if !l.Qty.IsPositive() {
			b.qty = billable
			b.entered = dec.Qty(dec.Div(billable, b.factor))
		}
		if b.qty.GreaterThan(billable) {
			msg := ""
			if gl.QtyPending.IsPositive() {
				msg = " (" + gl.QtyPending.String() + " still waiting for QC)"
			}
			return out, apperr.Validation("over_billed", "%s: %s accepted and not yet billed%s, the bill is for %s", b.item.Name, billable, msg, b.qty)
		}
		if !b.qty.IsPositive() {
			if gl.QtyPending.IsPositive() {
				return out, apperr.Validation("bad_qty", "%s: nothing accepted to bill yet, %s waiting for QC", b.item.Name, gl.QtyPending)
			}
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
		b.grnValue = grniSlice(gl, cleared[gl.ID].Value, b.qty)
		if l.UnitPrice == nil {
			b.amount = b.grnValue // billed as ordered: no difference by construction
		}
		// Tax: the group given on the bill, else the receipt's (from the order), else resolved. A
		// price given on the bill may include tax; the order price never does.
		ref := tax.LineRef{ItemID: b.item.ID, CategoryID: b.item.CategoryID, PartyID: v.ID, GroupID: l.TaxGroupID}
		if ref.GroupID == nil && gl.TaxGroupID != uuid.Nil {
			g := gl.TaxGroupID
			ref.GroupID = &g
		}
		rv, err := rz.Line(ctx, ref)
		if err != nil {
			return out, err
		}
		b.group = rv.GroupID
		inputs = append(inputs, rv.Input(b.amount, inclusive && l.UnitPrice != nil))
		bl = append(bl, b)
		if !onBill[b.doc.ID] {
			onBill[b.doc.ID] = true
			billedGRNs = append(billedGRNs, b.doc)
		}
	}
	calc := tax.Calc(inputs, rz.Mode(false, wh))
	for i := range bl {
		b := &bl[i]
		b.res = calc.Lines[i]
		if !b.res.Net.Equal(b.amount) { // the price included tax
			b.amount, b.unitPrice = b.res.Net, dec.Cost(dec.Div(b.res.Net, b.entered))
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
		}
		// The price difference and the tax that cannot be claimed back change what the goods cost.
		if cost := diff.Add(b.res.NonRecoverable); !cost.IsZero() {
			if b.stockDiff, b.ppv, err = pools.split(ctx, tx, b.item, b.grn.LotID, b.qty, cost); err != nil {
				return out, err
			}
		}
		subtotal = subtotal.Add(b.amount)
	}
	if outOfTolerance != "" {
		if !in.AcceptVariance {
			return out, apperr.Conflict("match_out_of_tolerance", "the bill does not match the order within %s%%: %s. Check the bill, or accept the variance", settings.PriceTolerancePct, outOfTolerance)
		}
		if err := auth.Check(ctx, PermOverrideMatch); err != nil {
			return out, err
		}
	}

	total, wht := subtotal.Add(calc.Tax), calc.Withholding
	head := billHeader{
		ID: billID, CompanyID: companyID, DocNo: docNo, Date: date, Kind: "standard", VendorID: v.ID, WarehouseID: billedGRNs[0].WarehouseID,
		VendorRef: in.VendorRef, DueDate: due, Subtotal: subtotal, Tax: calc.Tax, WHT: wht, Total: total, Inclusive: inclusive, Notes: in.Notes,
	}
	if wh != nil {
		head.WHTCodeID = wh.CodeID
	}
	if len(billedGRNs) == 1 {
		head.GRNID = billedGRNs[0].ID // a bill for several receipts names them on its lines
	}
	if err := insertBill(ctx, tx, id, head); err != nil {
		return out, err
	}
	var moves []inventory.Move
	var jl []acct.Line
	billLineIDs := make([]uuid.UUID, len(bl))
	for i, b := range bl {
		billLineIDs[i] = b.lineID
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.vendor_bill_lines (id, tenant_id, company_id, vendor_bill_id, line_no, grn_line_id, item_id, lot_id, entered_qty, entered_uom_id,
				uom_factor, qty, qty2, unit_price, line_total, grn_value, tax_group_id, tax_amount, tax_recoverable, wht_amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)`,
			b.lineID, id.TenantID, companyID, billID, i+1, b.grn.ID, b.item.ID, b.grn.LotID, b.entered, b.uomID, b.factor, b.qty, b.qty2, b.unitPrice, b.amount, b.grnValue,
			nullUUID(b.group), b.res.Tax, b.res.Recoverable, b.res.Withholding); err != nil {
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
				Date: date, ItemID: b.item.ID, LotID: b.grn.LotID, WarehouseID: b.grn.WarehouseID, Value: &val,
				MoveType: "revalue", SourceType: SrcVendorBill, SourceID: billID, SourceLineID: b.lineID, PartyID: v.ID,
			})
			jl = append(jl, acct.Dr(acct.RoleInventory, b.stockDiff).WithItem(b.item.ID, b.item.CategoryID).WithMemo("Bill price or tax differs from order"))
		}
		if !b.ppv.IsZero() {
			jl = append(jl, acct.Dr(RolePurchasePriceVariance, b.ppv).WithItem(b.item.ID, b.item.CategoryID).WithMemo("Price difference on goods already issued"))
		}
		out.Lines = append(out.Lines, PurchasedLine{
			ID: b.lineID, ItemID: b.item.ID, LotID: b.grn.LotID, Qty: b.qty, Qty2: b.qty2, UnitPrice: b.unitPrice, LineTotal: b.amount,
			UnitCost: dec.Cost(dec.Div(b.amount.Add(b.res.NonRecoverable), b.qty)), TaxGroupID: b.group, TaxAmount: b.res.Tax, Withholding: b.res.Withholding,
		})
	}
	if _, err := inventory.Post(ctx, tx, companyID, moves); err != nil {
		return out, err
	}
	entries := calc.Entries(tax.DirectionInput, billLineIDs)
	jl = append(jl, tax.PostingLines(entries)...)
	jl = append(jl, acct.Cr(acct.RoleAP, total).WithParty(v.ID))
	if wht.IsPositive() {
		jl = append(jl, acct.Dr(acct.RoleAP, wht).WithParty(v.ID).WithMemo("Withholding tax"))
	}
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: companyID, Date: date, SourceType: SrcVendorBill, SourceID: billID, Memo: "Bill " + docNo + " for " + docList(billedGRNs), Lines: jl,
	})
	if err != nil {
		return out, err
	}
	if err := tax.Record(ctx, tx, tax.Doc{
		CompanyID: companyID, Date: date, SourceType: SrcVendorBill, SourceID: billID, DocNo: docNo, PartyID: v.ID, JournalID: journalID,
	}, entries); err != nil {
		return out, err
	}
	for _, g := range billedGRNs {
		if err := refreshGRNStatus(ctx, tx, g.ID); err != nil {
			return out, err
		}
		if err := link(ctx, tx, companyID, SrcGRN, g.ID, SrcVendorBill, billID, "billed"); err != nil {
			return out, err
		}
		out.GRNIDs = append(out.GRNIDs, g.ID)
	}
	st, err := settleBill(ctx, tx, companyID, v, billID, docNo, date, due, total, wht, journalID, in.Payment)
	if err != nil {
		return out, err
	}
	if err := finishBill(ctx, tx, billID, journalID, st, in.Payment); err != nil {
		return out, err
	}
	bal, err := acct.PartyBalance(ctx, tx, companyID, v.ID, acct.SideAP)
	if err != nil {
		return out, err
	}
	out.BillID, out.DocNo, out.JournalID, out.OpenItemID, out.DueDate = billID, docNo, journalID, st.OpenItemID, due
	out.Subtotal, out.Tax, out.Total, out.Withholding, out.Payable, out.Taxes = subtotal, calc.Tax, total, wht, total.Sub(wht), calc.Taxes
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
	GRNID         uuid.UUID   `json:"grn_id"`
	GRNNo         string      `json:"grn_no"`
	ItemID        uuid.UUID   `json:"item_id"`
	ItemName      string      `json:"item_name"`
	OrderedQty    dec.Decimal `json:"ordered_qty"`
	ReceivedQty   dec.Decimal `json:"received_qty"` // on this receipt line
	AcceptedQty   dec.Decimal `json:"accepted_qty"` // of it, accepted by QC
	BilledQty     dec.Decimal `json:"billed_qty"`   // on this bill line
	OrderPrice    dec.Decimal `json:"order_price"`
	BillPrice     dec.Decimal `json:"bill_price"`
	ReceivedValue dec.Decimal `json:"received_value"` // receipt value of the billed units (what the bill took off GRNI)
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

// MatchBill returns the 3-way match of a bill posted against goods receipts (one row per bill line;
// a bill may cover several receipts).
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
		settings, err := loadPurchaseSettings(ctx, tx, companyID)
		if err != nil {
			return err
		}
		out.TolerancePct = settings.PriceTolerancePct
		rows, err := tx.Query(ctx, `
			SELECT bl.id, g.id, g.doc_no, bl.item_id, i.name, pl.qty, gl.qty, gl.qty - gl.qty_pending - gl.qty_rejected, bl.qty,
				pl.line_total / pl.qty, bl.line_total / bl.qty, bl.grn_value, bl.line_total
			FROM purchase.vendor_bill_lines bl
			JOIN purchase.grn_lines gl ON gl.id = bl.grn_line_id
			JOIN purchase.grns g ON g.id = gl.grn_id
			JOIN purchase.purchase_order_lines pl ON pl.id = gl.po_line_id
			JOIN inventory.items i ON i.id = bl.item_id
			WHERE bl.vendor_bill_id = $1 ORDER BY bl.line_no`, billID)
		if err != nil {
			return err
		}
		out.Rows, err = collect(rows, func(r pgx.Rows) (MatchRow, error) {
			var m MatchRow
			err := r.Scan(&m.BillLineID, &m.GRNID, &m.GRNNo, &m.ItemID, &m.ItemName, &m.OrderedQty, &m.ReceivedQty, &m.AcceptedQty, &m.BilledQty,
				&m.OrderPrice, &m.BillPrice, &m.ReceivedValue, &m.BilledValue)
			return m, err
		})
		if err != nil {
			return err
		}
		if len(out.Rows) == 0 {
			return apperr.Validation("no_receipt", "bill %s was not posted against a goods receipt", b.DocNo)
		}
		for i := range out.Rows {
			r := &out.Rows[i]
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
		}
		return nil
	})
	return out, err
}
