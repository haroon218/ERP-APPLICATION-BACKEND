package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// DocCursor is the keyset position of a document list ordered by (doc_date, id) DESC.
type DocCursor struct {
	Date string    `json:"d"` // YYYY-MM-DD
	ID   uuid.UUID `json:"i"`
}

func (c *DocCursor) args() (*time.Time, *uuid.UUID, error) {
	if c == nil {
		return nil, nil, nil
	}
	d, err := time.Parse("2006-01-02", c.Date)
	if err != nil || c.ID == uuid.Nil {
		return nil, nil, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
	}
	return &d, &c.ID, nil
}

func docCursor(date time.Time, id uuid.UUID) string {
	return httpx.EncodeCursor(DocCursor{Date: date.Format("2006-01-02"), ID: id})
}

func clampLimit(n int) int {
	switch {
	case n <= 0:
		return 50
	case n > 200:
		return 200
	}
	return n
}

func oneOf(field, v string, allowed ...string) error {
	if v == "" {
		return nil
	}
	for _, a := range allowed {
		if v == a {
			return nil
		}
	}
	e := apperr.Validation("invalid_query", "%q is not a valid %s.", v, field)
	e.Fields = map[string]string{field: "unknown value"}
	return e
}

// ---------- transformations ----------

// TransformationFilter selects transformations. Empty fields do not filter.
type TransformationFilter struct {
	CompanyID uuid.UUID
	Kind      string
	Status    string    // posted or cancelled
	ItemID    uuid.UUID // the item is an input or an output
	From, To  *time.Time
	Limit     int
	After     *DocCursor
}

// TransformationSummary is one row of the transformation list. The main item is the product made,
// or the kit taken apart for an unpack.
type TransformationSummary struct {
	ID           uuid.UUID   `json:"id"`
	DocNo        string      `json:"doc_no"`
	Date         time.Time   `json:"date"`
	Kind         string      `json:"kind"`
	Status       string      `json:"status"`
	WarehouseID  uuid.UUID   `json:"warehouse_id"`
	AllocMethod  string      `json:"alloc_method"`
	InputCost    dec.Decimal `json:"input_cost"`
	ChargeCost   dec.Decimal `json:"charge_cost"`
	OutputCost   dec.Decimal `json:"output_cost"`
	WasteCost    dec.Decimal `json:"waste_cost"`
	LossCost     dec.Decimal `json:"loss_cost"`
	YieldPct     dec.Decimal `json:"yield_pct"`
	BomID        uuid.UUID   `json:"bom_id"`
	WorkOrderID  uuid.UUID   `json:"work_order_id"`
	MainItemID   uuid.UUID   `json:"item_id"`
	MainItemCode string      `json:"item_code"`
	MainItemName string      `json:"item_name"`
	MainQty      dec.Decimal `json:"qty"`
	Notes        string      `json:"notes"`
	CancelledAt  *time.Time  `json:"cancelled_at,omitempty"`
}

const transformationSelect = `
	SELECT t.id, t.doc_no, t.doc_date, t.kind, t.status, t.warehouse_id, t.alloc_method, t.input_cost, t.charge_cost, t.output_cost,
		t.waste_cost, t.loss_cost, t.yield_pct, coalesce(t.bom_id, '00000000-0000-0000-0000-000000000000'::uuid),
		coalesce(t.work_order_id, '00000000-0000-0000-0000-000000000000'::uuid),
		coalesce(m.item_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(i.code, ''), coalesce(i.name, ''), coalesce(m.qty, 0),
		coalesce(t.notes, ''), t.cancelled_at
	FROM mfg.transformations t
	LEFT JOIN LATERAL (
		SELECT x.item_id, x.qty FROM (
			SELECT item_id, qty, 0 AS pri, line_no FROM mfg.transformation_inputs WHERE transformation_id = t.id AND t.kind = 'disassemble'
			UNION ALL
			SELECT item_id, qty, 1, line_no FROM mfg.transformation_outputs WHERE transformation_id = t.id AND NOT is_waste
		) x ORDER BY x.pri, x.line_no LIMIT 1
	) m ON true
	LEFT JOIN inventory.items i ON i.id = m.item_id`

func scanTransformation(row pgx.Row) (TransformationSummary, error) {
	var t TransformationSummary
	err := row.Scan(&t.ID, &t.DocNo, &t.Date, &t.Kind, &t.Status, &t.WarehouseID, &t.AllocMethod, &t.InputCost, &t.ChargeCost, &t.OutputCost,
		&t.WasteCost, &t.LossCost, &t.YieldPct, &t.BomID, &t.WorkOrderID, &t.MainItemID, &t.MainItemCode, &t.MainItemName, &t.MainQty,
		&t.Notes, &t.CancelledAt)
	return t, err
}

// ListTransformations lists transformation documents, newest first (doc_date, id DESC).
func (s *Service) ListTransformations(ctx context.Context, f TransformationFilter) (httpx.Page[TransformationSummary], error) {
	page := httpx.Page[TransformationSummary]{Items: []TransformationSummary{}}
	if err := oneOf("kind", f.Kind, KindAssemble, KindDisassemble, KindBreakBulk, KindMix, KindRepack, KindWorkOrder, KindSubcontract); err != nil {
		return page, err
	}
	if err := oneOf("status", f.Status, "posted", "cancelled"); err != nil {
		return page, err
	}
	afterDate, afterID, err := f.After.args()
	if err != nil {
		return page, err
	}
	limit := clampLimit(f.Limit)
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, transformationSelect+`
			WHERE t.company_id = $1
			  AND ($2::text = '' OR t.kind = $2)
			  AND ($3::text = '' OR t.status = $3)
			  AND ($4::uuid IS NULL
			       OR EXISTS (SELECT 1 FROM mfg.transformation_inputs x WHERE x.transformation_id = t.id AND x.item_id = $4)
			       OR EXISTS (SELECT 1 FROM mfg.transformation_outputs x WHERE x.transformation_id = t.id AND x.item_id = $4))
			  AND ($5::date IS NULL OR t.doc_date >= $5)
			  AND ($6::date IS NULL OR t.doc_date <= $6)
			  AND ($7::date IS NULL OR (t.doc_date, t.id) < ($7::date, $8::uuid))
			ORDER BY t.doc_date DESC, t.id DESC LIMIT $9`,
			f.CompanyID, f.Kind, f.Status, nullUUID(f.ItemID), f.From, f.To, afterDate, afterID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, err := scanTransformation(rows)
			if err != nil {
				return err
			}
			page.Items = append(page.Items, t)
		}
		return rows.Err()
	})
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = docCursor(last.Date, last.ID)
	}
	return page, err
}

// DocInput is a consumed line of a transformation document.
type DocInput struct {
	LineNo     int         `json:"line_no"`
	ItemID     uuid.UUID   `json:"item_id"`
	ItemCode   string      `json:"item_code"`
	ItemName   string      `json:"item_name"`
	LotID      uuid.UUID   `json:"lot_id"`
	LotNo      string      `json:"lot_no"`
	EnteredQty dec.Decimal `json:"entered_qty"`
	EnteredUom string      `json:"entered_uom"`
	Qty        dec.Decimal `json:"qty"`
	Qty2       dec.Decimal `json:"qty2"`
	UnitCost   dec.Decimal `json:"unit_cost"`
	Cost       dec.Decimal `json:"cost"`
}

// DocOutput is a produced or waste line of a transformation document.
type DocOutput struct {
	LineNo           int         `json:"line_no"`
	ItemID           uuid.UUID   `json:"item_id"`
	ItemCode         string      `json:"item_code"`
	ItemName         string      `json:"item_name"`
	LotID            uuid.UUID   `json:"lot_id"`
	LotNo            string      `json:"lot_no"`
	EnteredQty       dec.Decimal `json:"entered_qty"`
	EnteredUom       string      `json:"entered_uom"`
	Qty              dec.Decimal `json:"qty"`
	Qty2             dec.Decimal `json:"qty2"`
	IsWaste          bool        `json:"is_waste"`
	WasteAbsorbsCost bool        `json:"waste_absorbs_cost"`
	AllocBasis       dec.Decimal `json:"alloc_basis"`
	UnitCost         dec.Decimal `json:"unit_cost"`
	Cost             dec.Decimal `json:"cost"`
	ReasonCode       string      `json:"reason_code"`
}

// DocCharge is a charge line of a transformation document.
type DocCharge struct {
	LineNo          int         `json:"line_no"`
	Type            string      `json:"type"`
	Description     string      `json:"description"`
	Amount          dec.Decimal `json:"amount"`
	CreditRole      string      `json:"credit_role"`
	CreditAccountID uuid.UUID   `json:"credit_account_id"`
	PartyID         uuid.UUID   `json:"party_id"`
	ToLoss          bool        `json:"to_loss"`
	LossRole        string      `json:"loss_role"`
}

// TransformationDoc is a transformation document with all its lines.
type TransformationDoc struct {
	TransformationSummary
	JournalID           uuid.UUID   `json:"journal_id"`
	ReversalJournalID   uuid.UUID   `json:"reversal_journal_id"`
	RefTransformationID uuid.UUID   `json:"ref_transformation_id"`
	CancelReason        string      `json:"cancel_reason"`
	Inputs              []DocInput  `json:"inputs"`
	Outputs             []DocOutput `json:"outputs"`
	Charges             []DocCharge `json:"charges"`
}

// GetTransformation returns a transformation document.
func (s *Service) GetTransformation(ctx context.Context, id uuid.UUID) (TransformationDoc, error) {
	var out TransformationDoc
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = loadTransformation(ctx, tx, id)
		return err
	})
	return out, err
}

func loadTransformation(ctx context.Context, tx pgx.Tx, id uuid.UUID) (TransformationDoc, error) {
	var d TransformationDoc
	var err error
	d.TransformationSummary, err = scanTransformation(tx.QueryRow(ctx, transformationSelect+` WHERE t.id = $1`, id))
	if err == pgx.ErrNoRows {
		return d, apperr.NotFound("transformation")
	}
	if err != nil {
		return d, err
	}
	var journal, reversal, ref *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT journal_id, reversal_journal_id, ref_transformation_id, coalesce(cancel_reason, '') FROM mfg.transformations WHERE id = $1`, id).
		Scan(&journal, &reversal, &ref, &d.CancelReason); err != nil {
		return d, err
	}
	for _, p := range []struct {
		src *uuid.UUID
		dst *uuid.UUID
	}{{journal, &d.JournalID}, {reversal, &d.ReversalJournalID}, {ref, &d.RefTransformationID}} {
		if p.src != nil {
			*p.dst = *p.src
		}
	}

	d.Inputs, d.Outputs, d.Charges = []DocInput{}, []DocOutput{}, []DocCharge{}
	rows, err := tx.Query(ctx, `
		SELECT x.line_no, x.item_id, i.code, i.name, x.lot_id, coalesce(l.lot_no, ''), x.entered_qty, coalesce(u.code, ''), x.qty, x.qty2, x.unit_cost, x.cost_total
		FROM mfg.transformation_inputs x JOIN inventory.items i ON i.id = x.item_id
		LEFT JOIN inventory.lots l ON l.id = x.lot_id LEFT JOIN inventory.uoms u ON u.id = x.entered_uom_id
		WHERE x.transformation_id = $1 ORDER BY x.line_no`, id)
	if err != nil {
		return d, err
	}
	for rows.Next() {
		var l DocInput
		if err := rows.Scan(&l.LineNo, &l.ItemID, &l.ItemCode, &l.ItemName, &l.LotID, &l.LotNo, &l.EnteredQty, &l.EnteredUom, &l.Qty, &l.Qty2, &l.UnitCost, &l.Cost); err != nil {
			rows.Close()
			return d, err
		}
		d.Inputs = append(d.Inputs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return d, err
	}
	rows, err = tx.Query(ctx, `
		SELECT x.line_no, coalesce(x.item_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(i.code, ''), coalesce(i.name, ''), x.lot_id,
			coalesce(l.lot_no, ''), x.entered_qty, coalesce(u.code, ''), x.qty, x.qty2, x.is_waste, x.waste_absorbs_cost, x.alloc_basis,
			x.unit_cost, x.cost_total, coalesce(r.code, '')
		FROM mfg.transformation_outputs x LEFT JOIN inventory.items i ON i.id = x.item_id
		LEFT JOIN inventory.lots l ON l.id = x.lot_id LEFT JOIN inventory.uoms u ON u.id = x.entered_uom_id
		LEFT JOIN inventory.reason_codes r ON r.id = x.reason_code_id
		WHERE x.transformation_id = $1 ORDER BY x.line_no`, id)
	if err != nil {
		return d, err
	}
	for rows.Next() {
		var l DocOutput
		if err := rows.Scan(&l.LineNo, &l.ItemID, &l.ItemCode, &l.ItemName, &l.LotID, &l.LotNo, &l.EnteredQty, &l.EnteredUom, &l.Qty, &l.Qty2,
			&l.IsWaste, &l.WasteAbsorbsCost, &l.AllocBasis, &l.UnitCost, &l.Cost, &l.ReasonCode); err != nil {
			rows.Close()
			return d, err
		}
		d.Outputs = append(d.Outputs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return d, err
	}
	rows, err = tx.Query(ctx, `
		SELECT line_no, charge_type, coalesce(description, ''), amount, coalesce(credit_role, ''),
			coalesce(credit_account_id, '00000000-0000-0000-0000-000000000000'::uuid), coalesce(party_id, '00000000-0000-0000-0000-000000000000'::uuid),
			to_loss, coalesce(loss_role, '')
		FROM mfg.transformation_charges WHERE transformation_id = $1 ORDER BY line_no`, id)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	for rows.Next() {
		var c DocCharge
		if err := rows.Scan(&c.LineNo, &c.Type, &c.Description, &c.Amount, &c.CreditRole, &c.CreditAccountID, &c.PartyID, &c.ToLoss, &c.LossRole); err != nil {
			return d, err
		}
		d.Charges = append(d.Charges, c)
	}
	return d, rows.Err()
}

// ---------- work orders ----------

var workOrderStatuses = []string{"planned", "released", "in_progress", "done", "closed", "cancelled"}

// WorkOrderFilter selects work orders. Empty fields do not filter.
type WorkOrderFilter struct {
	CompanyID uuid.UUID
	Status    string
	ItemID    uuid.UUID
	From, To  *time.Time
	Limit     int
	After     *DocCursor
}

// WorkOrderSummary is one row of the work order list.
type WorkOrderSummary struct {
	ID           uuid.UUID   `json:"id"`
	DocNo        string      `json:"doc_no"`
	Date         time.Time   `json:"date"`
	ItemID       uuid.UUID   `json:"item_id"`
	ItemCode     string      `json:"item_code"`
	ItemName     string      `json:"item_name"`
	WarehouseID  uuid.UUID   `json:"warehouse_id"`
	QtyPlanned   dec.Decimal `json:"qty_planned"`
	QtyDone      dec.Decimal `json:"qty_done"`
	QtyScrap     dec.Decimal `json:"qty_scrap"`
	Status       string      `json:"status"`
	Backflush    bool        `json:"backflush"`
	StandardCost dec.Decimal `json:"standard_cost"`
	ActualCost   dec.Decimal `json:"actual_cost"`
	Variance     dec.Decimal `json:"variance"`
}

// ListWorkOrders lists work orders, newest first (doc_date, id DESC).
func (s *Service) ListWorkOrders(ctx context.Context, f WorkOrderFilter) (httpx.Page[WorkOrderSummary], error) {
	page := httpx.Page[WorkOrderSummary]{Items: []WorkOrderSummary{}}
	if err := oneOf("status", f.Status, workOrderStatuses...); err != nil {
		return page, err
	}
	afterDate, afterID, err := f.After.args()
	if err != nil {
		return page, err
	}
	limit := clampLimit(f.Limit)
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT w.id, w.doc_no, w.doc_date, w.item_id, i.code, i.name, w.warehouse_id, w.qty_planned, w.qty_done, w.qty_scrap, w.status,
				w.backflush, w.standard_cost, w.actual_cost, w.variance
			FROM mfg.work_orders w JOIN inventory.items i ON i.id = w.item_id
			WHERE w.company_id = $1
			  AND ($2::text = '' OR w.status = $2)
			  AND ($3::uuid IS NULL OR w.item_id = $3)
			  AND ($4::date IS NULL OR w.doc_date >= $4)
			  AND ($5::date IS NULL OR w.doc_date <= $5)
			  AND ($6::date IS NULL OR (w.doc_date, w.id) < ($6::date, $7::uuid))
			ORDER BY w.doc_date DESC, w.id DESC LIMIT $8`,
			f.CompanyID, f.Status, nullUUID(f.ItemID), f.From, f.To, afterDate, afterID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var w WorkOrderSummary
			if err := rows.Scan(&w.ID, &w.DocNo, &w.Date, &w.ItemID, &w.ItemCode, &w.ItemName, &w.WarehouseID, &w.QtyPlanned, &w.QtyDone, &w.QtyScrap,
				&w.Status, &w.Backflush, &w.StandardCost, &w.ActualCost, &w.Variance); err != nil {
				return err
			}
			page.Items = append(page.Items, w)
		}
		return rows.Err()
	})
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = docCursor(last.Date, last.ID)
	}
	return page, err
}

// ---------- subcontract orders ----------

// SubcontractFilter selects subcontract orders. Empty fields do not filter.
type SubcontractFilter struct {
	CompanyID uuid.UUID
	Status    string
	VendorID  uuid.UUID
	ItemID    uuid.UUID
	Limit     int
	After     *DocCursor
}

// ListSubcontractOrders lists subcontract orders, newest first (doc_date, id DESC).
func (s *Service) ListSubcontractOrders(ctx context.Context, f SubcontractFilter) (httpx.Page[SubcontractOrder], error) {
	page := httpx.Page[SubcontractOrder]{Items: []SubcontractOrder{}}
	if err := oneOf("status", f.Status, "draft", "sent", "partially_received", "received", "cancelled"); err != nil {
		return page, err
	}
	afterDate, afterID, err := f.After.args()
	if err != nil {
		return page, err
	}
	limit := clampLimit(f.Limit)
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT o.id, o.doc_no, o.doc_date, o.status, o.vendor_id, p.name, o.item_id, i.code, i.name, o.warehouse_id,
				o.qty_ordered, o.qty_received, o.fee_per_unit, coalesce(o.shortage_action, ''), o.shortage_value, coalesce(o.debit_note_no, '')
			FROM mfg.subcontract_orders o JOIN inventory.items i ON i.id = o.item_id JOIN core.parties p ON p.id = o.vendor_id
			WHERE o.company_id = $1
			  AND ($2::text = '' OR o.status = $2)
			  AND ($3::uuid IS NULL OR o.vendor_id = $3)
			  AND ($4::uuid IS NULL OR o.item_id = $4)
			  AND ($5::date IS NULL OR (o.doc_date, o.id) < ($5::date, $6::uuid))
			ORDER BY o.doc_date DESC, o.id DESC LIMIT $7`,
			f.CompanyID, f.Status, nullUUID(f.VendorID), nullUUID(f.ItemID), afterDate, afterID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var o SubcontractOrder
			if err := rows.Scan(&o.ID, &o.DocNo, &o.Date, &o.Status, &o.VendorID, &o.VendorName, &o.ItemID, &o.ItemCode, &o.ItemName, &o.WarehouseID,
				&o.QtyOrdered, &o.QtyReceived, &o.FeePerUnit, &o.ShortageAction, &o.ShortageValue, &o.DebitNoteNo); err != nil {
				return err
			}
			page.Items = append(page.Items, o)
		}
		return rows.Err()
	})
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = docCursor(last.Date, last.ID)
	}
	return page, err
}

// ---------- recipes ----------

// BomCursor is the keyset position of the recipe list, ordered by product name, then id.
type BomCursor struct {
	Name string    `json:"n"`
	ID   uuid.UUID `json:"i"`
}

// BomFilter selects recipes.
type BomFilter struct {
	CompanyID uuid.UUID
	ItemID    uuid.UUID
	// Status: active = the current version of each recipe (the one assembly uses); inactive = older
	// versions and switched-off recipes; empty or all = every version.
	Status string
	Kind   string
	Limit  int
	After  *BomCursor
}

// ListBoms lists recipes with their lines (component code and name included) and charges, ordered
// by product name.
func (s *Service) ListBoms(ctx context.Context, f BomFilter) (httpx.Page[Bom], error) {
	page := httpx.Page[Bom]{Items: []Bom{}}
	if err := oneOf("status", f.Status, "active", "inactive", "all"); err != nil {
		return page, err
	}
	if err := oneOf("kind", f.Kind, "assembly", "virtual", "disassembly", "recipe"); err != nil {
		return page, err
	}
	var afterName *string
	var afterID *uuid.UUID
	if f.After != nil {
		if f.After.ID == uuid.Nil {
			return page, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
		}
		afterName, afterID = &f.After.Name, &f.After.ID
	}
	limit := clampLimit(f.Limit)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+bomCols+`
			FROM mfg.boms b JOIN inventory.items i ON i.id = b.item_id
			WHERE b.company_id = $1
			  AND ($2::uuid IS NULL OR b.item_id = $2)
			  AND ($3::text IN ('', 'all')
			       OR ($3 = 'active' AND b.is_active AND b.is_default)
			       OR ($3 = 'inactive' AND NOT (b.is_active AND b.is_default)))
			  AND ($4::text = '' OR b.kind = $4)
			  AND ($5::text IS NULL OR (i.name, b.id) > ($5::text, $6::uuid))
			ORDER BY i.name, b.id LIMIT $7`,
			f.CompanyID, nullUUID(f.ItemID), f.Status, f.Kind, afterName, afterID, limit+1)
		if err != nil {
			return err
		}
		for rows.Next() {
			b, err := scanBom(rows)
			if err != nil {
				rows.Close()
				return err
			}
			page.Items = append(page.Items, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(page.Items) > limit {
			page.Items = page.Items[:limit]
			last := page.Items[limit-1]
			page.NextCursor = httpx.EncodeCursor(BomCursor{Name: last.ItemName, ID: last.ID})
		}
		return fillBoms(ctx, tx, page.Items)
	})
	return page, err
}
