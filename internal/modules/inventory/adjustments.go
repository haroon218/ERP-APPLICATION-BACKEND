package inventory

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// SourceAdjustment is the source_type of stock moves and journals written by adjustment documents.
const SourceAdjustment = "inventory.adjustment"

// Adjustment kinds.
const (
	KindAdjust   = "adjust"
	KindWriteOff = "write_off"
	KindOpening  = "opening"
)

// ApprovalCheck is the approval hook. When it is set and returns true, a document that is asked to
// post stays "submitted" until ApproveAdjustment is called. nil means no approval is needed.
// The approvals engine sets it at start-up.
var ApprovalCheck func(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, docType string, docID uuid.UUID, amount dec.Decimal) (bool, error)

// AdjustLine is one line of an adjustment, write-off or opening stock document.
type AdjustLine struct {
	ItemID uuid.UUID `json:"item_id"`
	// Qty in the entered unit. Adjust: positive adds stock, negative removes it.
	// WriteOff and OpeningStock: always positive.
	Qty   dec.Decimal `json:"qty"`
	UomID uuid.UUID   `json:"uom_id"` // entered unit; uuid.Nil = base unit
	Uom   string      `json:"uom"`    // unit code, used when UomID is not set
	// Lot: for stock going out, leave both empty to take lots first-expiring-first (FEFO).
	// For stock coming in to a lot-tracked item, LotNo names the lot (generated when empty).
	LotID      uuid.UUID  `json:"lot_id"`
	LotNo      string     `json:"lot_no"`
	ExpiryDate *time.Time `json:"expiry_date"`
	// UnitCost per base unit for stock coming in; nil = the current average cost.
	UnitCost *dec.Decimal `json:"unit_cost"`
	// Qty2 overrides the secondary quantity of a dual-unit item (default: quantity × the lot average).
	Qty2       *dec.Decimal `json:"qty2"`
	ReasonCode string       `json:"reason_code"` // overrides the document's reason for this line
	Note       string       `json:"note"`
}

// AdjustInput creates an adjustment document.
type AdjustInput struct {
	CompanyID   uuid.UUID    `json:"-"`
	WarehouseID uuid.UUID    `json:"warehouse_id"`
	Date        time.Time    `json:"date"`
	ReasonCode  string       `json:"reason_code"`
	Notes       string       `json:"notes"`
	Draft       bool         `json:"draft"` // true: save without posting
	Lines       []AdjustLine `json:"lines"`
}

// AdjustmentLine is a stored line. After posting each line names one lot and carries its value.
type AdjustmentLine struct {
	ID         uuid.UUID    `json:"id"`
	LineNo     int          `json:"line_no"`
	ItemID     uuid.UUID    `json:"item_id"`
	LotID      uuid.UUID    `json:"lot_id"`
	QtyDelta   dec.Decimal  `json:"qty_delta"` // base unit, signed
	Qty2Delta  dec.Decimal  `json:"qty2_delta"`
	UnitCost   *dec.Decimal `json:"unit_cost"`
	Value      dec.Decimal  `json:"value"`
	ReasonCode *uuid.UUID   `json:"reason_code_id"`
	Note       *string      `json:"note"`
}

// Adjustment is a stock adjustment, write-off or opening stock document.
type Adjustment struct {
	ID          uuid.UUID        `json:"id"`
	CompanyID   uuid.UUID        `json:"company_id"`
	DocNo       string           `json:"doc_no"`
	Date        time.Time        `json:"doc_date"`
	Kind        string           `json:"kind"`
	WarehouseID uuid.UUID        `json:"warehouse_id"`
	ReasonCode  *uuid.UUID       `json:"reason_code_id"`
	Status      string           `json:"status"`
	TotalValue  dec.Decimal      `json:"total_value"`
	Notes       *string          `json:"notes"`
	JournalID   *uuid.UUID       `json:"journal_id"`
	Version     int              `json:"version"`
	Lines       []AdjustmentLine `json:"lines,omitempty"`
}

// Adjust corrects stock up or down (found, correction, theft, ...).
//
//	out: adjust_out move costed from the pool; Dr <reason account> / Cr Inventory
//	in:  adjust_in move at the given unit cost or the current average; Dr Inventory / Cr Inventory Gain
func (s *Service) Adjust(ctx context.Context, in AdjustInput) (Adjustment, error) {
	return s.createAdjustment(ctx, KindAdjust, in)
}

// DishParts gives what one unit of a dish made to order takes from stock. The mfg module, which owns
// recipes, sets it; nil or an empty answer means the item has no such recipe.
var DishParts func(ctx context.Context, tx pgx.Tx, itemID uuid.UUID, date time.Time) (map[uuid.UUID]dec.Decimal, error)

// WriteOff removes damaged, expired or lost stock. A reason code is required: it decides the loss
// account (Dr Loss–Damage / Loss–Expiry / ... , Cr Inventory at cost). A dish made to order (burnt,
// dropped, a staff meal) takes out its ingredients.
func (s *Service) WriteOff(ctx context.Context, in AdjustInput) (Adjustment, error) {
	if err := auth.Check(ctx, PermWriteOff); err != nil {
		return Adjustment{}, err
	}
	var out Adjustment
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = WriteOffTx(ctx, tx, in)
		return err
	})
	return out, err
}

// WriteOffTx is WriteOff inside the caller's transaction; the caller checks the permission.
func WriteOffTx(ctx context.Context, tx pgx.Tx, in AdjustInput) (Adjustment, error) {
	lines := make([]AdjustLine, 0, len(in.Lines))
	for i, l := range in.Lines {
		if !l.Qty.IsPositive() {
			return Adjustment{}, apperr.Validation("bad_qty", "line %d: the quantity to write off must be more than zero", i+1)
		}
		it, err := GetItem(ctx, tx, l.ItemID)
		if err != nil {
			return Adjustment{}, err
		}
		if it.ItemType != "combo" || DishParts == nil {
			l.Qty = l.Qty.Neg()
			lines = append(lines, l)
			continue
		}
		parts, err := DishParts(ctx, tx, it.ID, in.Date)
		if err != nil {
			return Adjustment{}, err
		}
		if len(parts) == 0 {
			return Adjustment{}, apperr.Validation("combo_no_recipe", "line %d: %s has no recipe, so it takes nothing out of stock", i+1, it.Name)
		}
		note := strings.TrimSpace(it.Name + " × " + l.Qty.String() + " " + l.Note)
		order := slices.SortedFunc(maps.Keys(parts), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		for _, id := range order {
			lines = append(lines, AdjustLine{ItemID: id, Qty: dec.Qty(parts[id].Mul(l.Qty)).Neg(), ReasonCode: l.ReasonCode, Note: note})
		}
	}
	in.Lines = lines
	return createAdjustmentTx(ctx, tx, KindWriteOff, in)
}

// OpeningStock brings in the stock a company starts with: Dr Inventory / Cr Opening Balance Equity.
// Every line needs a unit cost.
func (s *Service) OpeningStock(ctx context.Context, in AdjustInput) (Adjustment, error) {
	var out Adjustment
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = OpeningStockTx(ctx, tx, in)
		return err
	})
	return out, err
}

// OpeningStockTx is OpeningStock inside the caller's transaction.
func OpeningStockTx(ctx context.Context, tx pgx.Tx, in AdjustInput) (Adjustment, error) {
	if err := auth.Check(ctx, PermOpeningPost); err != nil {
		return Adjustment{}, err
	}
	for i, l := range in.Lines {
		if !l.Qty.IsPositive() {
			return Adjustment{}, apperr.Validation("bad_qty", "line %d: opening quantity must be more than zero", i+1)
		}
		if l.UnitCost == nil || l.UnitCost.IsNegative() {
			return Adjustment{}, apperr.Validation("cost_required", "line %d: opening stock needs a unit cost", i+1)
		}
	}
	return createAdjustmentTx(ctx, tx, KindOpening, in)
}

func (s *Service) createAdjustment(ctx context.Context, kind string, in AdjustInput) (Adjustment, error) {
	var out Adjustment
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = createAdjustmentTx(ctx, tx, kind, in)
		return err
	})
	return out, err
}

func createAdjustmentTx(ctx context.Context, tx pgx.Tx, kind string, in AdjustInput) (Adjustment, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return Adjustment{}, tenancy.ErrNoIdentity
	}
	if in.WarehouseID == uuid.Nil {
		return Adjustment{}, apperr.Validation("warehouse_required", "choose a warehouse")
	}
	if in.Date.IsZero() {
		return Adjustment{}, apperr.Validation("date_required", "the document date is required")
	}
	if len(in.Lines) == 0 {
		return Adjustment{}, apperr.Validation("lines_required", "add at least one line")
	}
	var reasonID *uuid.UUID
	if in.ReasonCode != "" {
		r, err := reasonByCode(ctx, tx, in.CompanyID, in.ReasonCode)
		if err != nil {
			return Adjustment{}, err
		}
		reasonID = &r.ID
	}
	prefix := map[string]string{KindAdjust: "ADJ", KindWriteOff: "WO", KindOpening: "OPN"}[kind]
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, "inventory."+kind, prefix)
	if err != nil {
		return Adjustment{}, err
	}
	docID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory.adjustments (id, tenant_id, company_id, doc_no, doc_date, kind, warehouse_id, reason_code_id, notes, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)`,
		docID, id.TenantID, in.CompanyID, docNo, in.Date, kind, in.WarehouseID, reasonID, nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
		return Adjustment{}, mapDBError(err, "adjustment")
	}
	for i, l := range in.Lines {
		it, err := GetItem(ctx, tx, l.ItemID)
		if err != nil {
			return Adjustment{}, err
		}
		if !it.Stocked() {
			return Adjustment{}, apperr.Validation("not_stocked", "line %d: item %s does not hold stock", i+1, it.Name)
		}
		if l.Qty.IsZero() {
			return Adjustment{}, apperr.Validation("bad_qty", "line %d: quantity cannot be zero", i+1)
		}
		if kind == KindWriteOff && l.ReasonCode == "" && reasonID == nil {
			return Adjustment{}, apperr.Validation("reason_required", "line %d: a write-off needs a reason", i+1)
		}
		if l.UnitCost != nil && l.UnitCost.IsNegative() {
			return Adjustment{}, apperr.Validation("bad_cost", "line %d: unit cost cannot be negative", i+1)
		}
		uomID := l.UomID
		if uomID == uuid.Nil && l.Uom != "" {
			if uomID, err = UomID(ctx, tx, l.Uom); err != nil {
				return Adjustment{}, err
			}
		}
		lotID := l.LotID
		if it.Tracking == "lot" {
			switch {
			case lotID != uuid.Nil:
				var n int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.lots WHERE id = $1 AND item_id = $2`, lotID, it.ID).Scan(&n); err != nil {
					return Adjustment{}, err
				}
				if n == 0 {
					return Adjustment{}, apperr.Validation("lot_not_found", "line %d: the lot does not belong to item %s", i+1, it.Name)
				}
			case l.Qty.IsPositive():
				if lotID, err = EnsureLot(ctx, tx, LotInput{CompanyID: in.CompanyID, ItemID: it.ID, LotNo: l.LotNo, SourceType: SourceAdjustment, SourceID: docID, ExpiryDate: l.ExpiryDate}); err != nil {
					return Adjustment{}, err
				}
			case l.LotNo != "":
				err := tx.QueryRow(ctx, `SELECT id FROM inventory.lots WHERE company_id = $1 AND item_id = $2 AND lot_no = $3`, in.CompanyID, it.ID, l.LotNo).Scan(&lotID)
				if err == pgx.ErrNoRows {
					return Adjustment{}, apperr.Validation("lot_not_found", "line %d: item %s has no lot %s", i+1, it.Name, l.LotNo)
				}
				if err != nil {
					return Adjustment{}, err
				}
			}
		} else {
			lotID = uuid.Nil
		}
		avg, err := LotAvg(ctx, tx, it, lotID)
		if err != nil {
			return Adjustment{}, err
		}
		conv, err := ToBase(ctx, tx, it, avg, l.Qty, uomID)
		if err != nil {
			return Adjustment{}, err
		}
		if conv.Qty.IsZero() {
			return Adjustment{}, apperr.Validation("bad_qty", "line %d: the quantity is too small for the unit of %s", i+1, it.Name)
		}
		qty2 := conv.Qty2
		if l.Qty2 != nil && it.Dual() {
			qty2 = l.Qty2.Abs()
			if conv.Qty.IsNegative() {
				qty2 = qty2.Neg()
			}
		}
		var lineReason *uuid.UUID
		if l.ReasonCode != "" {
			r, err := reasonByCode(ctx, tx, in.CompanyID, l.ReasonCode)
			if err != nil {
				return Adjustment{}, err
			}
			lineReason = &r.ID
		}
		var unitCost *dec.Decimal
		if l.UnitCost != nil {
			c := dec.Cost(*l.UnitCost)
			unitCost = &c
		}
		// qty2_explicit is kept in the sign of qty2_delta: when the user gave no override the
		// secondary quantity is recomputed at posting from the balance (see postAdjustmentTx).
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.adjustment_lines (id, tenant_id, adjustment_id, line_no, item_id, lot_id, qty_delta, qty2_delta, unit_cost,
				reason_code_id, note, entered_qty, entered_uom_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			ids.New(), id.TenantID, docID, i+1, it.ID, lotID, conv.Qty, qty2, unitCost, lineReason, nullStr(l.Note), l.Qty, nullUUID(uomID)); err != nil {
			return Adjustment{}, mapDBError(err, "adjustment line")
		}
	}
	if err := trail(ctx, tx, "inventory.adjustment", docID, audit.ActionCreate, nil, map[string]any{"doc_no": docNo, "kind": kind, "lines": len(in.Lines)}, "", nil); err != nil {
		return Adjustment{}, err
	}
	if !in.Draft {
		if err := postAdjustmentTx(ctx, tx, docID, false); err != nil {
			return Adjustment{}, err
		}
	}
	return GetAdjustmentTx(ctx, tx, docID)
}

const adjustmentCols = `id, company_id, doc_no, doc_date, kind, warehouse_id, reason_code_id, status, total_value, notes, journal_id, version`

// GetAdjustmentTx loads an adjustment with its lines.
func GetAdjustmentTx(ctx context.Context, tx pgx.Tx, docID uuid.UUID) (Adjustment, error) {
	var a Adjustment
	err := tx.QueryRow(ctx, `SELECT `+adjustmentCols+` FROM inventory.adjustments WHERE id = $1`, docID).
		Scan(&a.ID, &a.CompanyID, &a.DocNo, &a.Date, &a.Kind, &a.WarehouseID, &a.ReasonCode, &a.Status, &a.TotalValue, &a.Notes, &a.JournalID, &a.Version)
	if err == pgx.ErrNoRows {
		return a, apperr.NotFound("adjustment")
	}
	if err != nil {
		return a, err
	}
	rows, err := tx.Query(ctx, `
		SELECT id, line_no, item_id, lot_id, qty_delta, qty2_delta, unit_cost, value, reason_code_id, note
		FROM inventory.adjustment_lines WHERE adjustment_id = $1 ORDER BY line_no, id`, docID)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	for rows.Next() {
		var l AdjustmentLine
		if err := rows.Scan(&l.ID, &l.LineNo, &l.ItemID, &l.LotID, &l.QtyDelta, &l.Qty2Delta, &l.UnitCost, &l.Value, &l.ReasonCode, &l.Note); err != nil {
			return a, err
		}
		a.Lines = append(a.Lines, l)
	}
	return a, rows.Err()
}

// GetAdjustment loads an adjustment with its lines.
func (s *Service) GetAdjustment(ctx context.Context, docID uuid.UUID) (Adjustment, error) {
	var a Adjustment
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		a, err = GetAdjustmentTx(ctx, tx, docID)
		return err
	})
	return a, err
}

// AdjustmentFilter narrows the adjustment list.
type AdjustmentFilter struct {
	CompanyID uuid.UUID
	Kind      string
	Status    string
	Limit     int
	Cursor    string
}

type adjCursor struct {
	Date time.Time `json:"d"`
	ID   uuid.UUID `json:"i"`
}

// ListAdjustments lists documents, newest first, with keyset pagination. Lines are not loaded.
func (s *Service) ListAdjustments(ctx context.Context, f AdjustmentFilter) (Page[Adjustment], error) {
	var page Page[Adjustment]
	var cur adjCursor
	if err := decodeCursor(f.Cursor, &cur); err != nil {
		return page, err
	}
	limit := clampLimit(f.Limit)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+adjustmentCols+` FROM inventory.adjustments
			WHERE company_id = $1 AND ($2 = '' OR kind = $2) AND ($3 = '' OR status = $3)
			  AND ($4::date IS NULL OR (doc_date, id) < ($4::date, $5))
			ORDER BY doc_date DESC, id DESC LIMIT $6`,
			f.CompanyID, f.Kind, f.Status, nullTime(cur.Date), cur.ID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a Adjustment
			if err := rows.Scan(&a.ID, &a.CompanyID, &a.DocNo, &a.Date, &a.Kind, &a.WarehouseID, &a.ReasonCode, &a.Status, &a.TotalValue, &a.Notes, &a.JournalID, &a.Version); err != nil {
				return err
			}
			page.Items = append(page.Items, a)
		}
		return rows.Err()
	})
	if err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = encodeCursor(adjCursor{last.Date, last.ID})
	}
	return page, nil
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// PostAdjustment posts a draft. When the approval hook asks for approval the document becomes
// "submitted" and waits for ApproveAdjustment.
func (s *Service) PostAdjustment(ctx context.Context, docID uuid.UUID) (Adjustment, error) {
	return s.runAdjustment(ctx, docID, func(ctx context.Context, tx pgx.Tx) error { return postAdjustmentTx(ctx, tx, docID, false) })
}

// ApproveAdjustment approves a submitted document and posts it.
func (s *Service) ApproveAdjustment(ctx context.Context, docID uuid.UUID) (Adjustment, error) {
	return s.runAdjustment(ctx, docID, func(ctx context.Context, tx pgx.Tx) error { return postAdjustmentTx(ctx, tx, docID, true) })
}

// CancelAdjustment cancels a document. A draft or submitted document is just marked cancelled; a
// posted one is reversed with opposite stock moves and a reversal journal, dated as the document.
func (s *Service) CancelAdjustment(ctx context.Context, docID uuid.UUID, reason string) (Adjustment, error) {
	return s.runAdjustment(ctx, docID, func(ctx context.Context, tx pgx.Tx) error { return cancelAdjustmentTx(ctx, tx, docID, reason) })
}

func (s *Service) runAdjustment(ctx context.Context, docID uuid.UUID, fn func(ctx context.Context, tx pgx.Tx) error) (Adjustment, error) {
	var a Adjustment
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := fn(ctx, tx); err != nil {
			return err
		}
		var err error
		a, err = GetAdjustmentTx(ctx, tx, docID)
		return err
	})
	return a, err
}

// lineRole is the account role on the other side of Inventory for a line.
func lineRole(kind string, incoming bool, reasonRole string) string {
	switch {
	case kind == KindOpening:
		return acct.RoleOpeningEquity
	case incoming:
		return acct.RoleInventoryGain
	case reasonRole != "" && reasonRole != acct.RoleInventoryGain:
		return reasonRole
	default:
		return acct.RoleLossShrinkage
	}
}

type adjLine struct {
	id         uuid.UUID
	lineNo     int
	item       uuid.UUID
	lot        uuid.UUID
	qty, qty2  dec.Decimal
	unitCost   *dec.Decimal
	reasonID   *uuid.UUID
	reasonRole string
	note       *string
	enteredQty *dec.Decimal
	enteredUom *uuid.UUID
}

func postAdjustmentTx(ctx context.Context, tx pgx.Tx, docID uuid.UUID, approved bool) error {
	id, _ := tenancy.From(ctx)
	var (
		companyID, warehouseID uuid.UUID
		kind, status, docNo    string
		date                   time.Time
		headRole               *string
	)
	err := tx.QueryRow(ctx, `
		SELECT a.company_id, a.warehouse_id, a.kind, a.status, a.doc_no, a.doc_date, r.account_role
		FROM inventory.adjustments a LEFT JOIN inventory.reason_codes r ON r.id = a.reason_code_id
		WHERE a.id = $1 FOR UPDATE OF a`, docID).Scan(&companyID, &warehouseID, &kind, &status, &docNo, &date, &headRole)
	if err == pgx.ErrNoRows {
		return apperr.NotFound("adjustment")
	}
	if err != nil {
		return err
	}
	switch {
	case status == "draft":
	case status == "submitted" && approved:
	case status == "submitted":
		return apperr.Conflict("awaiting_approval", "%s is waiting for approval", docNo)
	default:
		return apperr.Conflict("wrong_status", "%s is %s and cannot be posted", docNo, status)
	}

	rows, err := tx.Query(ctx, `
		SELECT l.id, l.line_no, l.item_id, l.lot_id, l.qty_delta, l.qty2_delta, l.unit_cost, l.reason_code_id, coalesce(r.account_role, ''), l.note,
		       l.entered_qty, l.entered_uom_id
		FROM inventory.adjustment_lines l LEFT JOIN inventory.reason_codes r ON r.id = l.reason_code_id
		WHERE l.adjustment_id = $1 ORDER BY l.line_no, l.id`, docID)
	if err != nil {
		return err
	}
	var lines []adjLine
	for rows.Next() {
		var l adjLine
		if err := rows.Scan(&l.id, &l.lineNo, &l.item, &l.lot, &l.qty, &l.qty2, &l.unitCost, &l.reasonID, &l.reasonRole, &l.note, &l.enteredQty, &l.enteredUom); err != nil {
			rows.Close()
			return err
		}
		if l.reasonRole == "" && headRole != nil {
			l.reasonRole = *headRole
		}
		lines = append(lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Approval: estimate the document value at current cost and ask the hook.
	if status == "draft" && ApprovalCheck != nil {
		estimate := dec.Zero
		for _, l := range lines {
			it, err := GetItem(ctx, tx, l.item)
			if err != nil {
				return err
			}
			cost, err := AvgCost(ctx, tx, companyID, it, l.lot)
			if err != nil {
				return err
			}
			if l.unitCost != nil {
				cost = *l.unitCost
			}
			estimate = estimate.Add(dec.Money(l.qty.Abs().Mul(cost)))
		}
		need, err := ApprovalCheck(ctx, tx, companyID, "inventory."+kind, docID, estimate)
		if err != nil {
			return err
		}
		if need {
			_, err := tx.Exec(ctx, `UPDATE inventory.adjustments SET status = 'submitted', total_value = $2, version = version + 1, updated_at = now() WHERE id = $1`, docID, estimate)
			if err != nil {
				return err
			}
			return audit.Write(ctx, tx, "inventory.adjustment", docID, audit.ActionUpdate, map[string]any{"status": "draft"}, map[string]any{"status": "submitted", "estimate": estimate})
		}
	}

	// Build the moves. A line going out without a lot is split over lots, first expiring first.
	type planned struct {
		line adjLine
		move Move
	}
	var plan []planned
	nextLineNo := len(lines)
	for _, l := range lines {
		it, err := GetItem(ctx, tx, l.item)
		if err != nil {
			return err
		}
		base := Move{Date: date, ItemID: it.ID, WarehouseID: warehouseID, State: StateAvailable, SourceType: SourceAdjustment, SourceID: docID}
		if l.qty.IsPositive() {
			cost := l.unitCost
			if cost == nil {
				c, err := AvgCost(ctx, tx, companyID, it, l.lot)
				if err != nil {
					return err
				}
				cost = &c
			}
			value := dec.Money(l.qty.Mul(*cost))
			m := base
			m.LotID, m.Qty, m.Qty2, m.Value, m.SourceLineID = l.lot, l.qty, l.qty2, &value, l.id
			m.MoveType = "adjust_in"
			if kind == KindOpening {
				m.MoveType = "opening"
			}
			l.unitCost = cost
			plan = append(plan, planned{l, m})
			if it.Dual() && l.lot != uuid.Nil && l.qty2.IsPositive() {
				// A new lot takes its average from this receipt.
				if _, err := tx.Exec(ctx, `UPDATE inventory.lots SET avg_qty2_per_qty = $2 WHERE id = $1 AND avg_qty2_per_qty IS NULL`, l.lot, dec.Cost(dec.Div(l.qty2, l.qty))); err != nil {
					return err
				}
			}
			continue
		}
		out := l.qty.Neg()
		allocs := []LotAlloc{{LotID: l.lot, Qty: out}}
		if it.Tracking == "lot" && l.lot == uuid.Nil {
			// Lots past their expiry date on the document date are left alone, except by an expiry
			// write-off, which is what removes them.
			pick := LotPick{AsOf: date, IncludeExpired: l.reasonRole == acct.RoleLossExpiry}
			if allocs, err = AllocateLotsWith(ctx, tx, companyID, it, warehouseID, StateAvailable, out, pick); err != nil {
				return err
			}
		}
		for n, a := range allocs {
			pl := l
			pl.lot, pl.qty = a.LotID, a.Qty.Neg()
			if !it.Dual() {
				pl.qty2 = dec.Zero
			} else if l.lot == uuid.Nil || l.qty2.IsZero() {
				// No lot was named: the secondary quantity follows the balance the stock leaves.
				q2, err := qty2ForIssue(ctx, tx, companyID, it, a.LotID, warehouseID, a.Qty)
				if err != nil {
					return err
				}
				pl.qty2 = q2.Neg()
			}
			if n > 0 {
				nextLineNo++
				pl.id, pl.lineNo = ids.New(), nextLineNo
				if _, err := tx.Exec(ctx, `
					INSERT INTO inventory.adjustment_lines (id, tenant_id, adjustment_id, line_no, item_id, lot_id, qty_delta, qty2_delta, reason_code_id, note, entered_uom_id)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
					pl.id, id.TenantID, docID, pl.lineNo, pl.item, pl.lot, pl.qty, pl.qty2, pl.reasonID, pl.note, pl.enteredUom); err != nil {
					return err
				}
			}
			m := base
			m.LotID, m.Qty, m.Qty2, m.SourceLineID, m.MoveType = pl.lot, pl.qty, pl.qty2, pl.id, "adjust_out"
			plan = append(plan, planned{pl, m})
		}
	}

	moves := make([]Move, len(plan))
	for i, p := range plan {
		moves[i] = p.move
	}
	posted, err := Post(ctx, tx, companyID, moves)
	if err != nil {
		return err
	}
	items, err := GetItems(ctx, tx, moveItems(moves))
	if err != nil {
		return err
	}
	var jl []acct.Line
	total := dec.Zero
	for i, p := range posted {
		l := plan[i].line
		it := items[l.item]
		cost := p.Cost()
		total = total.Add(cost)
		incoming := p.Move.Qty.IsPositive()
		role := lineRole(kind, incoming, l.reasonRole)
		if incoming {
			jl = append(jl, acct.Dr(acct.RoleInventory, cost).WithItem(it.ID, it.CategoryID), acct.Cr(role, cost).WithItem(it.ID, it.CategoryID))
		} else {
			jl = append(jl, acct.Dr(role, cost).WithItem(it.ID, it.CategoryID), acct.Cr(acct.RoleInventory, cost).WithItem(it.ID, it.CategoryID))
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.adjustment_lines SET lot_id = $2, qty_delta = $3, qty2_delta = $4, unit_cost = $5, value = $6 WHERE id = $1`,
			l.id, l.lot, l.qty, l.qty2, p.UnitCost, cost); err != nil {
			return err
		}
	}
	jKind := "auto"
	if kind == KindOpening {
		jKind = "opening"
	}
	journalID, err := acct.Post(ctx, tx, acct.Journal{CompanyID: companyID, Date: date, Kind: jKind, SourceType: SourceAdjustment, SourceID: docID,
		Memo: adjustmentMemo(kind) + " " + docNo, Lines: jl})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE inventory.adjustments SET status = 'posted', total_value = $2, journal_id = $3, posted_at = now(), posted_by = $4,
			version = version + 1, updated_at = now(), updated_by = $4 WHERE id = $1`,
		docID, total, nullUUID(journalID), nullUUID(id.UserID))
	if err != nil {
		return err
	}
	if approved {
		if err := audit.Write(ctx, tx, "inventory.adjustment", docID, audit.ActionApprove, nil, map[string]any{"doc_no": docNo}); err != nil {
			return err
		}
	}
	if err := trail(ctx, tx, "inventory.adjustment", docID, audit.ActionPost, map[string]any{"status": status},
		map[string]any{"status": "posted", "doc_no": docNo, "total_value": total, "journal_id": journalID},
		EventAdjustmentPosted, map[string]any{"adjustment_id": docID, "doc_no": docNo, "kind": kind, "total_value": total}); err != nil {
		return err
	}
	return stockChanged(ctx, tx, SourceAdjustment, docID, moveItems(moves))
}

func adjustmentMemo(kind string) string {
	switch kind {
	case KindWriteOff:
		return "Stock write-off"
	case KindOpening:
		return "Opening stock"
	}
	return "Stock adjustment"
}

func moveItems(moves []Move) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	var out []uuid.UUID
	for _, m := range moves {
		if !seen[m.ItemID] {
			seen[m.ItemID] = true
			out = append(out, m.ItemID)
		}
	}
	return out
}

// qty2ForIssue returns the secondary quantity that leaves with qty of a dual-unit item: everything
// that is left when the balance is emptied, otherwise quantity × the lot average.
func qty2ForIssue(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, it Item, lotID, warehouseID uuid.UUID, qty dec.Decimal) (dec.Decimal, error) {
	var balQty, balQty2 dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT qty, qty2 FROM inventory.stock_balances
		WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 AND warehouse_id = $4 AND bin_id = $5 AND state = 'available'`,
		companyID, it.ID, lotID, warehouseID, uuid.Nil).Scan(&balQty, &balQty2)
	if err != nil && err != pgx.ErrNoRows {
		return dec.Zero, err
	}
	found := err == nil
	if found && qty.GreaterThanOrEqual(balQty) {
		return balQty2, nil
	}
	avg, err := LotAvg(ctx, tx, it, lotID)
	if err != nil {
		return dec.Zero, err
	}
	q2 := dec.Qty(qty.Mul(avg))
	if found && q2.GreaterThan(balQty2) && balQty2.IsPositive() {
		q2 = balQty2
	}
	return q2, nil
}

func cancelAdjustmentTx(ctx context.Context, tx pgx.Tx, docID uuid.UUID, reason string) error {
	id, _ := tenancy.From(ctx)
	var (
		companyID           uuid.UUID
		kind, status, docNo string
		date                time.Time
		journalID           *uuid.UUID
		headRole            *string
	)
	err := tx.QueryRow(ctx, `
		SELECT a.company_id, a.kind, a.status, a.doc_no, a.doc_date, a.journal_id, r.account_role
		FROM inventory.adjustments a LEFT JOIN inventory.reason_codes r ON r.id = a.reason_code_id
		WHERE a.id = $1 FOR UPDATE OF a`, docID).Scan(&companyID, &kind, &status, &docNo, &date, &journalID, &headRole)
	if err == pgx.ErrNoRows {
		return apperr.NotFound("adjustment")
	}
	if err != nil {
		return err
	}
	mark := func() error {
		_, err := tx.Exec(ctx, `
			UPDATE inventory.adjustments SET status = 'cancelled', cancelled_at = now(), cancelled_by = $2, cancel_reason = $3,
				version = version + 1, updated_at = now(), updated_by = $2 WHERE id = $1`, docID, nullUUID(id.UserID), nullStr(reason))
		if err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.adjustment", docID, audit.ActionCancel, map[string]any{"status": status}, map[string]any{"status": "cancelled", "reason": reason},
			EventAdjustmentCanceled, map[string]any{"adjustment_id": docID, "doc_no": docNo, "was": status})
	}
	switch status {
	case "draft", "submitted":
		return mark()
	case "posted":
	default:
		return apperr.Conflict("wrong_status", "%s is already %s", docNo, status)
	}
	if reason == "" {
		return apperr.Validation("reason_required", "say why %s is cancelled", docNo)
	}

	type orig struct {
		item, lot, warehouse uuid.UUID
		state                string
		qty, qty2, value     dec.Decimal
		lineID               *uuid.UUID
		role                 string
	}
	rows, err := tx.Query(ctx, `
		SELECT m.item_id, m.lot_id, m.warehouse_id, m.state, m.qty, m.qty2, m.value, m.source_line_id, coalesce(r.account_role, '')
		FROM inventory.stock_moves m
		LEFT JOIN inventory.adjustment_lines l ON l.id = m.source_line_id
		LEFT JOIN inventory.reason_codes r ON r.id = l.reason_code_id
		WHERE m.source_type = $1 AND m.source_id = $2 ORDER BY m.seq DESC`, SourceAdjustment, docID)
	if err != nil {
		return err
	}
	var origs []orig
	for rows.Next() {
		var o orig
		if err := rows.Scan(&o.item, &o.lot, &o.warehouse, &o.state, &o.qty, &o.qty2, &o.value, &o.lineID, &o.role); err != nil {
			rows.Close()
			return err
		}
		if o.role == "" && headRole != nil {
			o.role = *headRole
		}
		origs = append(origs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	moves := make([]Move, 0, len(origs))
	for _, o := range origs {
		m := Move{Date: date, ItemID: o.item, LotID: o.lot, WarehouseID: o.warehouse, State: o.state, Qty: o.qty.Neg(), Qty2: o.qty2.Neg(),
			SourceType: SourceAdjustment, SourceID: docID}
		if o.lineID != nil {
			m.SourceLineID = *o.lineID
		}
		v := o.value.Abs()
		if o.qty.IsNegative() {
			// Stock that went out comes back at exactly the cost it left with.
			m.MoveType, m.Value = "adjust_in", &v
		} else {
			// Stock that came in goes out at its original value when the pool still holds it;
			// otherwise (it was mixed with other stock and partly used) at the pool's current cost.
			m.MoveType = "adjust_out"
			it, err := GetItem(ctx, tx, o.item)
			if err != nil {
				return err
			}
			k := keyFor(it, o.lot)
			var pq, pv dec.Decimal
			if err := tx.QueryRow(ctx, `SELECT qty, value FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2 AND lot_id = $3`, companyID, k.item, k.lot).Scan(&pq, &pv); err != nil && err != pgx.ErrNoRows {
				return err
			}
			leftQty, leftValue := pq.Sub(o.qty), pv.Sub(v)
			if !leftValue.IsNegative() && (leftQty.IsPositive() || leftValue.IsZero()) {
				m.Value = &v
			}
		}
		moves = append(moves, m)
	}
	posted, err := Post(ctx, tx, companyID, moves)
	if err != nil {
		return err
	}
	items, err := GetItems(ctx, tx, moveItems(moves))
	if err != nil {
		return err
	}
	var jl []acct.Line
	for i, p := range posted {
		o := origs[i]
		it := items[o.item]
		cost := p.Cost()
		role := lineRole(kind, o.qty.IsPositive(), o.role)
		if p.Move.Qty.IsPositive() {
			jl = append(jl, acct.Dr(acct.RoleInventory, cost).WithItem(it.ID, it.CategoryID), acct.Cr(role, cost).WithItem(it.ID, it.CategoryID))
		} else {
			jl = append(jl, acct.Dr(role, cost).WithItem(it.ID, it.CategoryID), acct.Cr(acct.RoleInventory, cost).WithItem(it.ID, it.CategoryID))
		}
	}
	j := acct.Journal{CompanyID: companyID, Date: date, Kind: "reversal", SourceType: SourceAdjustment, SourceID: docID,
		Memo: "Cancel " + docNo + ": " + reason, Lines: jl}
	if journalID != nil {
		j.Reverses = *journalID
	}
	if _, err := acct.Post(ctx, tx, j); err != nil {
		return err
	}
	if err := stockChanged(ctx, tx, SourceAdjustment, docID, moveItems(moves)); err != nil {
		return err
	}
	return mark()
}
