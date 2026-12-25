package wms

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

var hundred = dec.I(100)

// ---------- ASN ----------

// ASNLineInput is one expected line of an advance shipping notice.
type ASNLineInput struct {
	ItemID       uuid.UUID   `json:"item_id"`
	LotNo        string      `json:"lot_no"`
	SourceLineID uuid.UUID   `json:"source_line_id"` // purchase order line
	Qty          dec.Decimal `json:"qty"`
}

// ASNInput announces a delivery.
type ASNInput struct {
	CompanyID    uuid.UUID      `json:"-"`
	WarehouseID  uuid.UUID      `json:"warehouse_id"`
	Date         time.Time      `json:"date"`
	VendorID     uuid.UUID      `json:"vendor_id"`
	SourceType   string         `json:"source_type"` // e.g. purchase.order
	SourceID     uuid.UUID      `json:"source_id"`
	ExpectedDate time.Time      `json:"expected_date"`
	OverPct      dec.Decimal    `json:"over_pct"`  // receiving more than expected by up to this percentage is accepted
	UnderPct     dec.Decimal    `json:"under_pct"` // a line within this percentage below expected counts as complete
	Notes        string         `json:"notes"`
	Lines        []ASNLineInput `json:"lines"`
}

// ASN is a created advance shipping notice.
type ASN struct {
	ID      uuid.UUID   `json:"id"`
	DocNo   string      `json:"doc_no"`
	Status  string      `json:"status"`
	LineIDs []uuid.UUID `json:"line_ids"`
}

// CreateASN records an expected delivery.
func (s *Service) CreateASN(ctx context.Context, in ASNInput) (ASN, error) {
	var out ASN
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if len(in.Lines) == 0 {
			return apperr.Validation("no_lines", "an ASN needs at least one line")
		}
		if in.OverPct.IsNegative() || in.UnderPct.IsNegative() {
			return apperr.Validation("bad_tolerance", "tolerances cannot be negative")
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "wms.asn", "ASN")
		if err != nil {
			return err
		}
		out = ASN{ID: ids.New(), DocNo: docNo, Status: "expected"}
		var expected *time.Time
		if !in.ExpectedDate.IsZero() {
			expected = &in.ExpectedDate
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO wms.asns (id, tenant_id, company_id, warehouse_id, doc_no, doc_date, vendor_id, source_type, source_id, expected_date, over_pct, under_pct, notes, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)`,
			out.ID, id.TenantID, in.CompanyID, in.WarehouseID, docNo, in.Date, nullUUID(in.VendorID), nullStr(in.SourceType), nullUUID(in.SourceID),
			expected, in.OverPct, in.UnderPct, nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
			return err
		}
		for i, l := range in.Lines {
			if !l.Qty.IsPositive() {
				return apperr.Validation("bad_qty", "line %d: quantity must be greater than zero", i+1)
			}
			lineID := ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO wms.asn_lines (id, tenant_id, asn_id, line_no, item_id, lot_no, source_line_id, qty_expected)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				lineID, id.TenantID, out.ID, i+1, l.ItemID, nullStr(l.LotNo), nullUUID(l.SourceLineID), l.Qty); err != nil {
				return err
			}
			out.LineIDs = append(out.LineIDs, lineID)
		}
		return record(ctx, tx, "wms.asn", out.ID, audit.ActionCreate, map[string]any{"asn": out, "input": in}, EventASNCreated)
	})
	return out, err
}

// ---------- gate entry ----------

// GateInput registers a vehicle at the gate.
type GateInput struct {
	CompanyID   uuid.UUID `json:"-"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	ASNID       uuid.UUID `json:"asn_id"` // optional
	VehicleNo   string    `json:"vehicle_no"`
	DriverName  string    `json:"driver_name"`
	DriverPhone string    `json:"driver_phone"`
	Notes       string    `json:"notes"`
}

// GateEntry is a registered vehicle.
type GateEntry struct {
	ID    uuid.UUID `json:"id"`
	DocNo string    `json:"doc_no"`
}

// GateIn registers a vehicle arriving. An ASN it belongs to becomes "arrived".
func (s *Service) GateIn(ctx context.Context, in GateInput) (GateEntry, error) {
	var out GateEntry
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if in.VehicleNo == "" {
			return apperr.Validation("vehicle_required", "the vehicle number is required")
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "wms.gate_entry", "GE")
		if err != nil {
			return err
		}
		out = GateEntry{ID: ids.New(), DocNo: docNo}
		if in.ASNID != uuid.Nil {
			tag, err := tx.Exec(ctx, `
				UPDATE wms.asns SET status = CASE WHEN status = 'expected' THEN 'arrived' ELSE status END, updated_at = now(), version = version + 1
				WHERE id = $1 AND warehouse_id = $2 AND status IN ('expected','arrived','receiving')`, in.ASNID, in.WarehouseID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return apperr.Conflict("asn_not_open", "this ASN is not open for this warehouse")
			}
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO wms.gate_entries (id, tenant_id, company_id, warehouse_id, asn_id, doc_no, vehicle_no, driver_name, driver_phone, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			out.ID, id.TenantID, in.CompanyID, in.WarehouseID, nullUUID(in.ASNID), docNo, in.VehicleNo, nullStr(in.DriverName), nullStr(in.DriverPhone),
			nullStr(in.Notes), nullUUID(id.UserID))
		if err != nil {
			return err
		}
		return record(ctx, tx, "wms.gate_entry", out.ID, audit.ActionCreate, map[string]any{"doc_no": docNo, "input": in}, "")
	})
	return out, err
}

// GateOut records the vehicle leaving.
func (s *Service) GateOut(ctx context.Context, gateEntryID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE wms.gate_entries SET time_out = now() WHERE id = $1 AND time_out IS NULL`, gateEntryID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("already_out", "this vehicle has already left or does not exist")
		}
		return record(ctx, tx, "wms.gate_entry", gateEntryID, audit.ActionUpdate, map[string]any{"time_out": "now"}, "")
	})
}

// ---------- receiving ----------

// ReceivingLine is one line of the list a receiver works from.
type ReceivingLine struct {
	LineID        uuid.UUID   `json:"line_id"`
	ItemID        uuid.UUID   `json:"item_id"`
	ItemCode      string      `json:"item_code"`
	ItemName      string      `json:"item_name"`
	LotNo         string      `json:"lot_no"`
	SourceLineID  uuid.UUID   `json:"source_line_id"`
	Expected      dec.Decimal `json:"qty_expected"`
	Received      dec.Decimal `json:"qty_received"`
	Remaining     dec.Decimal `json:"qty_remaining"`      // expected - received, never negative
	MaxReceivable dec.Decimal `json:"qty_max_receivable"` // up to the over-receipt tolerance
	Complete      bool        `json:"complete"`           // received at least expected less the under tolerance
}

// ReceivingList returns the lines of an ASN with what is still to come.
func ReceivingList(ctx context.Context, tx pgx.Tx, asnID uuid.UUID) ([]ReceivingLine, error) {
	var over, under dec.Decimal
	if err := tx.QueryRow(ctx, `SELECT over_pct, under_pct FROM wms.asns WHERE id = $1`, asnID).Scan(&over, &under); err != nil {
		if err == pgx.ErrNoRows {
			return nil, apperr.NotFound("ASN")
		}
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT l.id, l.item_id, i.code, i.name, coalesce(l.lot_no, ''), coalesce(l.source_line_id, `+zeroUUID+`), l.qty_expected, l.qty_received
		FROM wms.asn_lines l JOIN inventory.items i ON i.id = l.item_id WHERE l.asn_id = $1 ORDER BY l.line_no`, asnID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReceivingLine
	for rows.Next() {
		var l ReceivingLine
		if err := rows.Scan(&l.LineID, &l.ItemID, &l.ItemCode, &l.ItemName, &l.LotNo, &l.SourceLineID, &l.Expected, &l.Received); err != nil {
			return nil, err
		}
		if l.Remaining = l.Expected.Sub(l.Received); l.Remaining.IsNegative() {
			l.Remaining = dec.Zero
		}
		ceiling := dec.Qty(l.Expected.Mul(hundred.Add(over)).Div(hundred))
		if l.MaxReceivable = ceiling.Sub(l.Received); l.MaxReceivable.IsNegative() {
			l.MaxReceivable = dec.Zero
		}
		l.Complete = l.Received.GreaterThanOrEqual(dec.Qty(l.Expected.Mul(hundred.Sub(under)).Div(hundred)))
		out = append(out, l)
	}
	return out, rows.Err()
}

// ReceivingList is the service form of ReceivingList.
func (s *Service) ReceivingList(ctx context.Context, asnID uuid.UUID) ([]ReceivingLine, error) {
	var out []ReceivingLine
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = ReceivingList(ctx, tx, asnID)
		return err
	})
	return out, err
}

// ReceiptLine is a quantity received against one ASN line.
type ReceiptLine struct {
	LineID uuid.UUID   `json:"line_id"`
	Qty    dec.Decimal `json:"qty"`
}

// ReceiptInput records quantities received against an ASN.
type ReceiptInput struct {
	ASNID uuid.UUID     `json:"-"`
	Lines []ReceiptLine `json:"lines"`
	// Close ends receiving even though lines are short (the vendor will not deliver the rest).
	Close bool `json:"close"`
}

// RecordReceiptTx checks received quantities against the ASN tolerances and updates the ASN. It
// does not post stock: the goods received note of the purchase module does, in this same
// transaction, and then calls ReceiveIntoBin for the receiving bin. It returns the new ASN status:
// receiving, received (every line within the under tolerance) or short_closed.
func RecordReceiptTx(ctx context.Context, tx pgx.Tx, in ReceiptInput) (string, error) {
	var status string
	var over, under dec.Decimal
	if err := tx.QueryRow(ctx, `SELECT status, over_pct, under_pct FROM wms.asns WHERE id = $1 FOR UPDATE`, in.ASNID).Scan(&status, &over, &under); err != nil {
		if err == pgx.ErrNoRows {
			return "", apperr.NotFound("ASN")
		}
		return "", err
	}
	if status != "expected" && status != "arrived" && status != "receiving" {
		return "", apperr.Conflict("asn_not_open", "this ASN is %s", status)
	}
	for _, l := range in.Lines {
		if !l.Qty.IsPositive() {
			return "", apperr.Validation("bad_qty", "received quantity must be greater than zero")
		}
		var expected, received dec.Decimal
		if err := tx.QueryRow(ctx, `SELECT qty_expected, qty_received FROM wms.asn_lines WHERE id = $1 AND asn_id = $2 FOR UPDATE`, l.LineID, in.ASNID).Scan(&expected, &received); err != nil {
			if err == pgx.ErrNoRows {
				return "", apperr.NotFound("ASN line")
			}
			return "", err
		}
		ceiling := dec.Qty(expected.Mul(hundred.Add(over)).Div(hundred))
		if received.Add(l.Qty).GreaterThan(ceiling) {
			return "", apperr.Validation("over_receipt", "receiving %s would exceed the expected %s by more than the %s%% allowed (at most %s more)",
				l.Qty.String(), expected.String(), over.String(), ceiling.Sub(received).String())
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.asn_lines SET qty_received = qty_received + $2 WHERE id = $1`, l.LineID, l.Qty); err != nil {
			return "", err
		}
	}
	var short int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM wms.asn_lines WHERE asn_id = $1 AND qty_received < round(qty_expected * (100 - $2::numeric) / 100, 6)`, in.ASNID, under).Scan(&short); err != nil {
		return "", err
	}
	switch {
	case short == 0:
		status = "received"
	case in.Close:
		status = "short_closed"
	default:
		status = "receiving"
	}
	if _, err := tx.Exec(ctx, `UPDATE wms.asns SET status = $2, updated_at = now(), version = version + 1 WHERE id = $1`, in.ASNID, status); err != nil {
		return "", err
	}
	event := ""
	if status != "receiving" {
		event = EventASNReceived
	}
	return status, record(ctx, tx, "wms.asn", in.ASNID, audit.ActionUpdate, map[string]any{"status": status, "receipt": in}, event)
}

// RecordReceipt is RecordReceiptTx in its own transaction.
func (s *Service) RecordReceipt(ctx context.Context, in ReceiptInput) (string, error) {
	var status string
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		status, err = RecordReceiptTx(ctx, tx, in)
		return err
	})
	return status, err
}

// ---------- state changes and QC ----------

// StateChange moves stock from one state to another in the same warehouse (and, when BinID is
// set, in the same bin or on to ToBinID).
type StateChange struct {
	CompanyID   uuid.UUID
	WarehouseID uuid.UUID
	Date        time.Time
	ItemID      uuid.UUID
	LotID       uuid.UUID
	BinID       uuid.UUID // where the stock is; uuid.Nil = not in a bin
	ToBinID     uuid.UUID // where it goes; uuid.Nil = stays in BinID
	From, To    string
	Qty, Qty2   dec.Decimal
	SourceType  string
	SourceID    uuid.UUID
}

// ChangeState posts a cost-neutral pair of stock moves (out of one state, into the other) and
// moves the bin stock with it.
func ChangeState(ctx context.Context, tx pgx.Tx, c StateChange) error {
	if !c.Qty.IsPositive() {
		return apperr.Validation("bad_qty", "quantity must be greater than zero")
	}
	if c.From == c.To && c.ToBinID == uuid.Nil {
		return nil
	}
	var from Bin
	if c.BinID != uuid.Nil {
		var err error
		if from, err = stockBin(ctx, tx, c.BinID); err != nil {
			return err
		}
	}
	// The ledger first, then the bins: every writer takes the cost-pool lock before bin rows, so
	// a WMS command and a sale of the same item cannot deadlock.
	if c.From != c.To {
		if _, err := inventory.Post(ctx, tx, c.CompanyID, []inventory.Move{
			{Date: c.Date, ItemID: c.ItemID, LotID: c.LotID, WarehouseID: c.WarehouseID, State: c.From, Qty: c.Qty.Neg(), Qty2: c.Qty2.Neg(),
				MoveType: "state_change", SourceType: c.SourceType, SourceID: c.SourceID, PoolNeutral: true, BinsHandled: true},
			{Date: c.Date, ItemID: c.ItemID, LotID: c.LotID, WarehouseID: c.WarehouseID, State: c.To, Qty: c.Qty, Qty2: c.Qty2,
				MoveType: "state_change", SourceType: c.SourceType, SourceID: c.SourceID, PoolNeutral: true, BinsHandled: true},
		}); err != nil {
			return err
		}
	}
	if c.BinID != uuid.Nil {
		if err := binAdd(ctx, tx, c.CompanyID, from, c.ItemID, c.LotID, c.From, c.Qty.Neg(), c.Qty2.Neg()); err != nil {
			return err
		}
	}
	dest := c.ToBinID
	if dest == uuid.Nil {
		dest = c.BinID
	}
	if dest != uuid.Nil {
		b, err := stockBin(ctx, tx, dest)
		if err != nil {
			return err
		}
		if b.WarehouseID != c.WarehouseID {
			return apperr.Validation("wrong_bin", "bin %s is in another warehouse", b.Code)
		}
		if err := binAdd(ctx, tx, c.CompanyID, b, c.ItemID, c.LotID, c.To, c.Qty, c.Qty2); err != nil {
			return err
		}
	}
	// The source state lost ledger stock: what is left in bins there must still be covered.
	if err := assertBinned(ctx, tx, c.CompanyID, c.WarehouseID, c.ItemID, c.LotID, c.From); err != nil {
		return err
	}
	return assertBinned(ctx, tx, c.CompanyID, c.WarehouseID, c.ItemID, c.LotID, c.To)
}

// QCLine is the verdict on one item and lot held in the qc state.
type QCLine struct {
	// GRNLineID is the goods receipt line the stock came in on, for goods received from a vendor.
	// The purchase module then owns the decision (ADR-0009): accepted stock becomes available and
	// rejected stock goes back to the vendor on a purchase return; this module moves the bins only.
	// uuid.Nil for qc stock that did not come from a vendor (customer returns, transfers, counts).
	GRNLineID   uuid.UUID   `json:"grn_line_id"`
	ItemID      uuid.UUID   `json:"item_id"` // may be left empty on a GRN line
	LotID       uuid.UUID   `json:"lot_id"`
	BinID       uuid.UUID   `json:"bin_id"`        // QC bin holding the stock; uuid.Nil when it is in no bin
	Accepted    dec.Decimal `json:"accepted"`      // qc -> available
	Rejected    dec.Decimal `json:"rejected"`      // qc -> damaged; on a GRN line: returned to the vendor
	Quarantined dec.Decimal `json:"quarantined"`   // stays in qc; the lot is put on quarantine
	Qty2PerQty  dec.Decimal `json:"qty2_per_qty"`  // secondary quantity per unit, for dual-unit items (not on a GRN line)
	RejectBinID uuid.UUID   `json:"reject_bin_id"` // optional: rejected stock is moved to this bin (not on a GRN line)
	// RejectedSerials are the serial numbers of the rejected units of a serial item, on a GRN line.
	RejectedSerials []string `json:"rejected_serials,omitempty"`
	Reason          string   `json:"reason"`
}

// QCInput is a quality inspection.
type QCInput struct {
	CompanyID   uuid.UUID `json:"-"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	Date        time.Time `json:"date"`
	SourceType  string    `json:"source_type"` // e.g. purchase.grn
	SourceID    uuid.UUID `json:"source_id"`
	Notes       string    `json:"notes"`
	Lines       []QCLine  `json:"lines"`
}

// QCResult is a posted inspection.
type QCResult struct {
	ID    uuid.UUID `json:"id"`
	DocNo string    `json:"doc_no"`
	// PurchaseReturns are the returns to the vendor the purchase module made for rejected GRN lines.
	PurchaseReturns []uuid.UUID `json:"purchase_returns"`
}

// grnQC is the part of an inspection that the purchase module decides, for one goods receipt.
type grnQC struct {
	grnID   uuid.UUID
	lines   []purchase.QCLine
	reasons []string
	keys    []stockKey // to check after the decision posts
}

// grnLineForQC loads a goods receipt line and checks it against the inspection line. It returns
// the receipt and the secondary quantities purchase.DecideQCTx will post for the accepted and the
// rejected units (the same cumulative split, so bin stock and ledger agree on them).
func grnLineForQC(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID, n int, l *QCLine) (grnID uuid.UUID, acc2, rej2 dec.Decimal, err error) {
	var company, wh, item, lot uuid.UUID
	var qty, qty2, pending dec.Decimal
	err = tx.QueryRow(ctx, `
		SELECT g.id, g.company_id, l.warehouse_id, l.item_id, l.lot_id, l.qty, l.qty2, l.qty_pending
		FROM purchase.grn_lines l JOIN purchase.grns g ON g.id = l.grn_id WHERE l.id = $1`, l.GRNLineID).
		Scan(&grnID, &company, &wh, &item, &lot, &qty, &qty2, &pending)
	if err == pgx.ErrNoRows || (err == nil && company != companyID) {
		return grnID, acc2, rej2, apperr.NotFound("goods receipt line")
	}
	if err != nil {
		return grnID, acc2, rej2, err
	}
	if wh != warehouseID {
		return grnID, acc2, rej2, apperr.Validation("wrong_warehouse", "line %d: the goods were received into another warehouse", n)
	}
	if (l.ItemID != uuid.Nil && l.ItemID != item) || (l.LotID != uuid.Nil && l.LotID != lot) {
		return grnID, acc2, rej2, apperr.Validation("wrong_item", "line %d: the item or lot is not the one on the receipt line", n)
	}
	if l.RejectBinID != uuid.Nil {
		return grnID, acc2, rej2, apperr.Validation("reject_bin_not_allowed", "line %d: goods rejected from a vendor receipt go back to the vendor", n)
	}
	l.ItemID, l.LotID = item, lot
	if qty.IsPositive() {
		q2 := func(x dec.Decimal) dec.Decimal { return dec.Qty(qty2.Mul(x).Div(qty)) }
		done := qty.Sub(pending)
		acc2 = q2(done.Add(l.Accepted)).Sub(q2(done))
		rej2 = q2(done.Add(l.Accepted).Add(l.Rejected)).Sub(q2(done.Add(l.Accepted)))
	}
	return grnID, acc2, rej2, nil
}

// Inspect posts a quality inspection: accepted stock becomes available, rejected stock becomes
// damaged, quarantined stock stays in qc and its lot is blocked from sale.
func (s *Service) Inspect(ctx context.Context, in QCInput) (QCResult, error) {
	var out QCResult
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = InspectTx(ctx, tx, in)
		return err
	})
	return out, err
}

// InspectTx is Inspect inside the caller's transaction.
func InspectTx(ctx context.Context, tx pgx.Tx, in QCInput) (QCResult, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return QCResult{}, tenancy.ErrNoIdentity
	}
	if len(in.Lines) == 0 {
		return QCResult{}, apperr.Validation("no_lines", "an inspection needs at least one line")
	}
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, "wms.qc", "QC")
	if err != nil {
		return QCResult{}, err
	}
	out := QCResult{ID: ids.New(), DocNo: docNo}
	if _, err := tx.Exec(ctx, `
		INSERT INTO wms.qc_inspections (id, tenant_id, company_id, warehouse_id, doc_no, doc_date, source_type, source_id, inspector_id, notes, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $9)`,
		out.ID, id.TenantID, in.CompanyID, in.WarehouseID, docNo, in.Date, nullStr(in.SourceType), nullUUID(in.SourceID), nullUUID(id.UserID), nullStr(in.Notes)); err != nil {
		return out, err
	}
	var grns []*grnQC
	byGRN := map[uuid.UUID]*grnQC{}
	for i, l := range in.Lines {
		if l.Accepted.IsNegative() || l.Rejected.IsNegative() || l.Quarantined.IsNegative() {
			return out, apperr.Validation("bad_qty", "line %d: quantities cannot be negative", i+1)
		}
		total := l.Accepted.Add(l.Rejected).Add(l.Quarantined)
		if !total.IsPositive() {
			return out, apperr.Validation("bad_qty", "line %d: nothing was inspected", i+1)
		}
		if l.Rejected.IsPositive() && l.Reason == "" {
			return out, apperr.Validation("reason_required", "line %d: a reason is required for rejected stock", i+1)
		}
		var grnID uuid.UUID
		var acc2, rej2 dec.Decimal
		if l.GRNLineID != uuid.Nil {
			if grnID, acc2, rej2, err = grnLineForQC(ctx, tx, in.CompanyID, in.WarehouseID, i+1, &l); err != nil {
				return out, err
			}
		}
		if l.GRNLineID == uuid.Nil {
			// Units with serial numbers are decided one by one on their receipt; here they would become stock that
			// no serial can be sold from.
			var waiting string
			err := tx.QueryRow(ctx, `SELECT i.name FROM inventory.serials s JOIN inventory.items i ON i.id = s.item_id
				WHERE s.company_id = $1 AND s.item_id = $2 AND s.status = 'qc' AND coalesce(s.warehouse_id, $3) = $3 LIMIT 1`, in.CompanyID, l.ItemID, in.WarehouseID).Scan(&waiting)
			if err == nil {
				return out, apperr.Validation("choose_receipt", "line %d: %s has serial numbers waiting on a goods receipt; choose that receipt", i+1, waiting)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return out, err
			}
		}
		// Everything on the line must be in the qc state (and in the QC bin, when one is given).
		onHand, err := inventory.OnHand(ctx, tx, in.CompanyID, l.ItemID, in.WarehouseID, inventory.StateQC)
		if err != nil {
			return out, err
		}
		if onHand.LessThan(total) {
			return out, apperr.Conflict("insufficient_stock", "line %d: only %s is waiting for inspection", i+1, onHand.String())
		}
		if l.BinID != uuid.Nil {
			inBin, err := binQty(ctx, tx, l.BinID, l.ItemID, l.LotID, inventory.StateQC)
			if err != nil {
				return out, err
			}
			if inBin.LessThan(total) {
				return out, apperr.Conflict("bin_stock_short", "line %d: the QC bin holds only %s", i+1, inBin.String())
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO wms.qc_inspection_lines (id, tenant_id, inspection_id, line_no, item_id, lot_id, bin_id, qty_accepted, qty_rejected, qty_quarantined, reason, grn_line_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			ids.New(), id.TenantID, out.ID, i+1, l.ItemID, l.LotID, nullUUID(l.BinID), l.Accepted, l.Rejected, l.Quarantined, nullStr(l.Reason), nullUUID(l.GRNLineID)); err != nil {
			return out, err
		}
		base := StateChange{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Date: in.Date, ItemID: l.ItemID, LotID: l.LotID, BinID: l.BinID,
			From: inventory.StateQC, SourceType: "wms.qc_inspection", SourceID: out.ID}
		if l.GRNLineID != uuid.Nil {
			// Vendor goods: move the bins now, before purchase posts the decision below, so that the
			// bin sync hook finds them already moved. Lock the ledger first (lock order).
			decided := l.Accepted.Add(l.Rejected)
			if l.BinID != uuid.Nil && decided.IsPositive() {
				if err := lockPools(ctx, tx, in.CompanyID, []uuid.UUID{l.ItemID}); err != nil {
					return out, err
				}
				qcBin, err := stockBin(ctx, tx, l.BinID)
				if err != nil {
					return out, err
				}
				if err := binAdd(ctx, tx, in.CompanyID, qcBin, l.ItemID, l.LotID, inventory.StateQC, decided.Neg(), acc2.Add(rej2).Neg()); err != nil {
					return out, err
				}
				if err := binAdd(ctx, tx, in.CompanyID, qcBin, l.ItemID, l.LotID, inventory.StateAvailable, l.Accepted, acc2); err != nil {
					return out, err
				}
			}
			g := byGRN[grnID]
			if g == nil {
				g = &grnQC{grnID: grnID}
				byGRN[grnID] = g
				grns = append(grns, g)
			}
			if decided.IsPositive() {
				g.lines = append(g.lines, purchase.QCLine{GRNLineID: l.GRNLineID, Accepted: l.Accepted, Rejected: l.Rejected, RejectedSerials: l.RejectedSerials})
			}
			if l.Rejected.IsPositive() && !slices.Contains(g.reasons, l.Reason) {
				g.reasons = append(g.reasons, l.Reason)
			}
			g.keys = append(g.keys, stockKey{in.WarehouseID, l.ItemID, l.LotID, inventory.StateQC}, stockKey{in.WarehouseID, l.ItemID, l.LotID, inventory.StateAvailable})
		}
		if l.GRNLineID == uuid.Nil && l.Accepted.IsPositive() {
			c := base
			c.To, c.Qty, c.Qty2 = inventory.StateAvailable, l.Accepted, dec.Qty(l.Accepted.Mul(l.Qty2PerQty))
			if err := ChangeState(ctx, tx, c); err != nil {
				return out, err
			}
		}
		if l.GRNLineID == uuid.Nil && l.Rejected.IsPositive() {
			c := base
			c.To, c.Qty, c.Qty2, c.ToBinID = inventory.StateDamaged, l.Rejected, dec.Qty(l.Rejected.Mul(l.Qty2PerQty)), l.RejectBinID
			if err := ChangeState(ctx, tx, c); err != nil {
				return out, err
			}
		}
		if l.LotID != uuid.Nil {
			switch {
			case l.Quarantined.IsPositive():
				if _, err := tx.Exec(ctx, `UPDATE inventory.lots SET status = 'quarantine' WHERE id = $1 AND status = 'ok'`, l.LotID); err != nil {
					return out, err
				}
			case l.Accepted.IsPositive():
				// A later inspection that clears the rest of a quarantined lot releases it.
				if _, err := tx.Exec(ctx, `
					UPDATE inventory.lots SET status = 'ok' WHERE id = $1 AND status = 'quarantine'
					  AND NOT EXISTS (SELECT 1 FROM inventory.stock_balances b WHERE b.lot_id = $1 AND b.state = 'qc' AND b.qty > 0)`, l.LotID); err != nil {
					return out, err
				}
			}
		}
	}
	// The purchase module decides vendor goods: accepted becomes available, rejected goes back to
	// the vendor on a purchase return (and the receipt can bill only what was accepted).
	for _, g := range grns {
		if len(g.lines) > 0 {
			res, err := purchase.DecideQCTx(ctx, tx, purchase.QCInput{CompanyID: in.CompanyID, GRNID: g.grnID, Date: in.Date,
				Reason: strings.Join(g.reasons, "; "), Lines: g.lines})
			if err != nil {
				return out, err
			}
			if res.Return != nil {
				out.PurchaseReturns = append(out.PurchaseReturns, res.Return.ID)
			}
		}
		for _, k := range g.keys {
			if err := assertBinned(ctx, tx, in.CompanyID, k.warehouse, k.item, k.lot, k.state); err != nil {
				return out, err
			}
		}
	}
	return out, record(ctx, tx, "wms.qc_inspection", out.ID, audit.ActionPost,
		map[string]any{"doc_no": out.DocNo, "input": in, "purchase_returns": out.PurchaseReturns}, EventQCPosted)
}

// ---------- putaway ----------

// Putaway strategies.
const (
	PutawayFixedBin     = "fixed_bin"
	PutawayConsolidate  = "consolidate"
	PutawayNearestEmpty = "nearest_empty"
	PutawayByCategory   = "by_category"
)

// PutawayRuleInput defines where received stock should go. Rules are tried by priority (lowest
// number first); a rule for an item beats a rule for a category, which beats a general rule.
type PutawayRuleInput struct {
	CompanyID   uuid.UUID `json:"-"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	Priority    int       `json:"priority"`
	ItemID      uuid.UUID `json:"item_id"`     // optional: only this item
	CategoryID  uuid.UUID `json:"category_id"` // optional: only this category
	Strategy    string    `json:"strategy"`
	// BinID: fixed_bin: the bin. by_category: the zone (any node of the tree) reserved for the
	// category. Not used by consolidate and nearest_empty.
	BinID   uuid.UUID `json:"bin_id"`
	Version int       `json:"version"` // required on update
}

// check validates a putaway rule: the item, the category and the location must be the company's.
func (in *PutawayRuleInput) check(ctx context.Context, tx pgx.Tx) error {
	if in.ItemID != uuid.Nil {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.items WHERE id = $1 AND company_id = $2)`, in.ItemID, in.CompanyID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.NotFound("item")
		}
	}
	if in.CategoryID != uuid.Nil {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.item_categories WHERE id = $1 AND company_id = $2)`, in.CategoryID, in.CompanyID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.NotFound("category")
		}
	}
	switch in.Strategy {
	case PutawayFixedBin:
		b, err := GetBin(ctx, tx, in.BinID)
		if err != nil {
			return err
		}
		if b.Level != "bin" || b.WarehouseID != in.WarehouseID {
			return apperr.Validation("bad_rule", "a fixed-bin rule needs a bin of this warehouse")
		}
	case PutawayByCategory:
		if in.CategoryID == uuid.Nil || in.BinID == uuid.Nil {
			return apperr.Validation("bad_rule", "a by-category rule needs a category and a zone")
		}
		b, err := GetBin(ctx, tx, in.BinID)
		if err != nil {
			return err
		}
		if b.WarehouseID != in.WarehouseID {
			return apperr.Validation("bad_rule", "the zone of a by-category rule must be in this warehouse")
		}
	case PutawayConsolidate, PutawayNearestEmpty:
		in.BinID = uuid.Nil
	default:
		return apperr.Validation("bad_rule", "unknown putaway strategy %q", in.Strategy)
	}
	if in.Priority == 0 {
		in.Priority = 100
	}
	return nil
}

// AddPutawayRule adds a putaway rule and returns its id.
func (s *Service) AddPutawayRule(ctx context.Context, in PutawayRuleInput) (uuid.UUID, error) {
	ruleID := ids.New()
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if err := in.check(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO wms.putaway_rules (id, tenant_id, company_id, warehouse_id, priority, item_id, category_id, strategy, bin_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			ruleID, id.TenantID, in.CompanyID, in.WarehouseID, in.Priority, nullUUID(in.ItemID), nullUUID(in.CategoryID), in.Strategy, nullUUID(in.BinID))
		if err != nil {
			return err
		}
		return record(ctx, tx, "wms.putaway_rule", ruleID, audit.ActionCreate, in, "")
	})
	return ruleID, err
}

// Suggestion is a bin proposed for putaway.
type Suggestion struct {
	Bin      Bin
	Qty      dec.Decimal // how much of the asked quantity fits there
	Strategy string      // the strategy that chose it
}

const storageBin = `b.level = 'bin' AND b.bin_type IN ('pick','bulk','reserve') AND NOT b.frozen AND b.is_active AND b.deleted_at IS NULL`

// candidates returns the bins a strategy proposes, best first.
func candidates(ctx context.Context, tx pgx.Tx, strategy string, warehouseID, ruleBin uuid.UUID, item inventory.Item, lotID uuid.UUID) ([]Bin, error) {
	cols := `b.id, b.warehouse_id, coalesce(b.parent_id, ` + zeroUUID + `), b.level, b.code, b.path, b.bin_type, b.capacity_qty, b.capacity_weight, b.pick_sequence, b.frozen, b.is_system, b.version`
	holding := `SELECT ` + cols + ` FROM wms.bins b
		JOIN (SELECT bin_id, sum(qty) AS qty, bool_or(same_lot) AS same_lot FROM (
		        SELECT bin_id, qty, lot_id = $3 AS same_lot FROM wms.bin_stock
		        WHERE item_id = $2 AND state = 'available' AND qty > 0
		        UNION ALL
		        -- Stock of the item already on its way to a bin counts too: otherwise a second batch
		        -- finds neither a holding bin nor an empty one (empty bins exclude pending putaways).
		        SELECT to_bin_id, qty - qty_done, lot_id = $3 FROM wms.tasks
		        WHERE item_id = $2 AND state = 'available' AND task_type IN ('putaway','replenish')
		          AND status IN ('open','assigned','in_progress') AND to_bin_id IS NOT NULL AND qty > qty_done) x
		      GROUP BY bin_id) s ON s.bin_id = b.id
		WHERE b.warehouse_id = $1 AND ` + storageBin
	empty := `SELECT ` + cols + ` FROM wms.bins b
		WHERE b.warehouse_id = $1 AND ` + storageBin + `
		  AND NOT EXISTS (SELECT 1 FROM wms.bin_stock s WHERE s.bin_id = b.id AND s.qty > 0)
		  AND NOT EXISTS (SELECT 1 FROM wms.tasks t WHERE t.to_bin_id = b.id AND t.task_type IN ('putaway','replenish') AND t.status IN ('open','assigned','in_progress'))`
	var q string
	var args []any
	switch strategy {
	case PutawayFixedBin:
		q, args = `SELECT `+cols+` FROM wms.bins b WHERE b.id = $1 AND b.warehouse_id = $2 AND b.level = 'bin' AND NOT b.frozen AND b.is_active AND b.deleted_at IS NULL`,
			[]any{ruleBin, warehouseID}
	case PutawayConsolidate:
		q, args = holding+` ORDER BY s.same_lot DESC, s.qty DESC, b.pick_sequence, b.code LIMIT 50`, []any{warehouseID, item.ID, lotID}
	case PutawayNearestEmpty:
		q, args = empty+` ORDER BY b.pick_sequence, b.code LIMIT 50`, []any{warehouseID}
	case PutawayByCategory:
		// Bins under the zone of the rule: those that already hold the item first, then by walking order.
		q = `SELECT ` + cols + ` FROM wms.bins b JOIN wms.bins z ON z.id = $2 AND left(b.path, length(z.path)) = z.path
			WHERE b.warehouse_id = $1 AND ` + storageBin + `
			ORDER BY EXISTS (SELECT 1 FROM wms.bin_stock s WHERE s.bin_id = b.id AND s.item_id = $3 AND s.qty > 0) DESC, b.pick_sequence, b.code LIMIT 50`
		args = []any{warehouseID, ruleBin, item.ID}
	default:
		return nil, nil
	}
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bin
	for rows.Next() {
		b, err := scanBin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SuggestBin proposes a bin for qty of an item. Rules are tried in order; with no rule (or when
// no rule finds room) stock is consolidated with the same item and otherwise goes to the nearest
// empty bin. Within a rule a bin that takes the whole quantity wins; failing that, its first bin
// with any room is returned with the part that fits.
func SuggestBin(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID, item inventory.Item, lotID uuid.UUID, qty dec.Decimal) (Suggestion, error) {
	type step struct {
		strategy string
		bin      uuid.UUID
	}
	var steps []step
	rows, err := tx.Query(ctx, `
		SELECT strategy, coalesce(bin_id, `+zeroUUID+`) FROM wms.putaway_rules
		WHERE warehouse_id = $1 AND is_active AND (item_id IS NULL OR item_id = $2) AND (category_id IS NULL OR category_id = $3)
		ORDER BY priority, (item_id IS NULL), (category_id IS NULL), created_at, id`, warehouseID, item.ID, item.CategoryID)
	if err != nil {
		return Suggestion{}, err
	}
	for rows.Next() {
		var st step
		if err := rows.Scan(&st.strategy, &st.bin); err != nil {
			rows.Close()
			return Suggestion{}, err
		}
		steps = append(steps, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Suggestion{}, err
	}
	steps = append(steps, step{strategy: PutawayConsolidate}, step{strategy: PutawayNearestEmpty})

	for _, st := range steps {
		bins, err := candidates(ctx, tx, st.strategy, warehouseID, st.bin, item, lotID)
		if err != nil {
			return Suggestion{}, err
		}
		// A rule whose bins have some room, but not enough, takes what fits; the caller asks again
		// for the rest. Only a rule with no room at all passes the stock on to the next rule.
		var partial *Suggestion
		for _, b := range bins {
			room, err := roomFor(ctx, tx, b, item.ID, uuid.Nil)
			if err != nil {
				return Suggestion{}, err
			}
			if room == nil || room.GreaterThanOrEqual(qty) {
				return Suggestion{Bin: b, Qty: qty, Strategy: st.strategy}, nil
			}
			if partial == nil && room.IsPositive() {
				partial = &Suggestion{Bin: b, Qty: *room, Strategy: st.strategy}
			}
		}
		if partial != nil {
			return *partial, nil
		}
	}
	return Suggestion{}, apperr.Conflict("no_bin_available", "no bin has room for %s", item.Name)
}

// PutawayLine is stock to put away.
type PutawayLine struct {
	LineID uuid.UUID   `json:"line_id"` // optional: the document line (GRN line, transfer line) stored on the task
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"`
	Qty    dec.Decimal `json:"qty"`
	Qty2   dec.Decimal `json:"qty2"`
}

// PutawayInput asks for putaway tasks for received stock.
type PutawayInput struct {
	CompanyID   uuid.UUID     `json:"-"`
	WarehouseID uuid.UUID     `json:"warehouse_id"`
	FromBinID   uuid.UUID     `json:"from_bin_id"` // receiving bin; uuid.Nil = the stock is in no bin yet
	SourceType  string        `json:"source_type"` // e.g. purchase.grn
	SourceID    uuid.UUID     `json:"source_id"`
	Lines       []PutawayLine `json:"lines"`
}

// CreatePutawayTasks creates one task per destination bin for each line, with the bin suggested
// by the putaway rules. A line that does not fit in one bin is split over several.
func (s *Service) CreatePutawayTasks(ctx context.Context, in PutawayInput) ([]Task, error) {
	var out []Task
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = CreatePutawayTasksTx(ctx, tx, in)
		return err
	})
	return out, err
}

// CreatePutawayTasksTx is CreatePutawayTasks inside the caller's transaction.
func CreatePutawayTasksTx(ctx context.Context, tx pgx.Tx, in PutawayInput) ([]Task, error) {
	var out []Task
	for i, l := range in.Lines {
		if !l.Qty.IsPositive() {
			return nil, apperr.Validation("bad_qty", "line %d: quantity must be greater than zero", i+1)
		}
		item, err := inventory.GetItem(ctx, tx, l.ItemID)
		if err != nil {
			return nil, err
		}
		// The stock must be there and not already promised to another putaway task.
		var have, promised dec.Decimal
		if in.FromBinID != uuid.Nil {
			if _, err := stockBin(ctx, tx, in.FromBinID); err != nil {
				return nil, err
			}
			if have, err = binQty(ctx, tx, in.FromBinID, l.ItemID, l.LotID, "available"); err != nil {
				return nil, err
			}
		} else if have, err = Unassigned(ctx, tx, in.CompanyID, in.WarehouseID, l.ItemID, l.LotID, "available"); err != nil {
			return nil, err
		}
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(qty - qty_done), 0) FROM wms.tasks
			WHERE warehouse_id = $1 AND item_id = $2 AND lot_id = $3 AND task_type = 'putaway' AND status IN ('open','assigned','in_progress')
			  AND from_bin_id IS NOT DISTINCT FROM $4`, in.WarehouseID, l.ItemID, l.LotID, nullUUID(in.FromBinID)).Scan(&promised); err != nil {
			return nil, err
		}
		if have.Sub(promised).LessThan(l.Qty) {
			return nil, apperr.Conflict("nothing_to_put_away", "line %d: only %s of %s is waiting to be put away", i+1, have.Sub(promised).String(), item.Name)
		}
		remaining, remaining2 := l.Qty, l.Qty2
		for n := 0; remaining.IsPositive(); n++ {
			if n > 100 {
				return nil, apperr.Conflict("no_bin_available", "line %d: could not find enough bins for %s", i+1, item.Name)
			}
			sg, err := SuggestBin(ctx, tx, in.WarehouseID, item, l.LotID, remaining)
			if err != nil {
				return nil, err
			}
			part2 := remaining2
			if sg.Qty.LessThan(remaining) {
				part2 = dec.Qty(l.Qty2.Mul(sg.Qty).Div(l.Qty))
			}
			t := Task{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Type: TaskPutaway, ItemID: l.ItemID, LotID: l.LotID,
				FromBinID: in.FromBinID, ToBinID: sg.Bin.ID, SuggestedBinID: sg.Bin.ID, Qty: sg.Qty, Qty2: part2,
				SourceType: in.SourceType, SourceID: in.SourceID, SourceLineID: l.LineID}
			if _, err := insertTask(ctx, tx, &t); err != nil {
				return nil, err
			}
			out = append(out, t)
			remaining, remaining2 = remaining.Sub(sg.Qty), remaining2.Sub(part2)
		}
	}
	return out, emitTasksCreated(ctx, tx, out)
}
