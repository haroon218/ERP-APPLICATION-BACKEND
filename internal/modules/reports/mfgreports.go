package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Manufacturing reports of doc 13 §3.7: work order status, consumption against the BOM, yield,
// scrap, actual against standard cost, work in progress (with its ledger check), MRP shortages and
// assembly cost. The costing card is the mfg module's own (GET /mfg/items/{id}/costing-card).
//
// Cost and value columns need inventory.cost.view; without it they are null.

// MfgFilter selects documents dated in Range. ItemID is the item made (work orders) or the main
// output (transformations). Status is a work order status, or "open" (planned, released, in
// progress). Kind is a transformation kind.
type MfgFilter struct {
	CompanyID   uuid.UUID
	Range       Range
	ItemID      uuid.UUID
	WarehouseID uuid.UUID
	Status      string
	Kind        string
}

// lineCursor is the keyset (date, document id, line id) of document-line reports whose lines have
// no line number.
type lineCursor struct {
	D  time.Time `json:"d"`
	ID uuid.UUID `json:"i"`
	L  uuid.UUID `json:"l"`
}

var woStatuses = map[string]bool{"": true, "open": true, "planned": true, "released": true, "in_progress": true, "done": true, "closed": true, "cancelled": true}

func (f *MfgFilter) prepare(ctx context.Context) (uuid.UUID, error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return co, err
	}
	if !woStatuses[f.Status] {
		return co, apperr.Validation("invalid_query", "Unknown work order status %q.", f.Status)
	}
	f.Range, err = defaultRange(f.Range)
	return co, err
}

// warehouses is the warehouse filter: the one asked for (when in scope) or the caller's scope.
func (f MfgFilter) warehouses(ctx context.Context) []uuid.UUID {
	sc := scopeWarehouses(ctx)
	if f.WarehouseID == uuid.Nil {
		return sc
	}
	if sc != nil {
		for _, w := range sc {
			if w == f.WarehouseID {
				return []uuid.UUID{w}
			}
		}
		return []uuid.UUID{}
	}
	return []uuid.UUID{f.WarehouseID}
}

// ---------------------------------------------------------------------------------------------
// Work order status

// WOStatusRow is one work order with what was made against the plan.
type WOStatusRow struct {
	Date         string       `json:"date"`
	WorkOrderID  uuid.UUID    `json:"work_order_id"`
	DocNo        string       `json:"doc_no"`
	ItemID       uuid.UUID    `json:"item_id"`
	ItemCode     string       `json:"item_code"`
	ItemName     string       `json:"item_name"`
	Uom          string       `json:"uom"`
	Planned      dec.Decimal  `json:"qty_planned"`
	Done         dec.Decimal  `json:"qty_done"`
	Scrap        dec.Decimal  `json:"qty_scrap"`
	Remaining    dec.Decimal  `json:"qty_remaining"`
	DonePct      *dec.Decimal `json:"done_pct"`
	Status       string       `json:"status"`
	PlannedStart *string      `json:"planned_start"`
	PlannedEnd   *string      `json:"planned_end"`
	Late         bool         `json:"late"` // still open after its planned end

	date time.Time
}

// WOStatusTotals count the orders.
type WOStatusTotals struct {
	Orders int64 `json:"orders"`
	Open   int64 `json:"open"`
	Done   int64 `json:"done"`
	Late   int64 `json:"late"`
}

const woWhere = `
	WHERE w.company_id = $1 AND w.doc_date >= $2 AND w.doc_date <= $3
	  AND ($4::uuid IS NULL OR w.item_id = $4)
	  AND ($5::text = '' OR w.status = $5 OR ($5 = 'open' AND w.status IN ('planned', 'released', 'in_progress')))
	  AND ($6::uuid[] IS NULL OR w.warehouse_id = ANY($6))`

const woStatusSQL = `
	SELECT w.doc_date, w.id, w.doc_no, w.item_id, i.code, i.name, u.code, w.qty_planned, w.qty_done, w.qty_scrap, w.status,
	       w.planned_start, w.planned_end, coalesce(w.status IN ('planned', 'released', 'in_progress') AND w.planned_end < $7::date, false)
	FROM mfg.work_orders w
	JOIN inventory.items i ON i.id = w.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id` + woWhere + `
	  AND (NOT $8 OR (w.doc_date, w.id) > ($9, $10))
	ORDER BY w.doc_date, w.id
	LIMIT $11`

// WorkOrderStatus lists work orders with planned, made and scrapped quantities.
func (s *Service) WorkOrderStatus(ctx context.Context, f MfgFilter, pg PageReq) (Page[WOStatusRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[WOStatusRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[WOStatusRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.ItemID), f.Status, f.warehouses(ctx), today()}
	return listQuery(ctx, s, pg, woStatusSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (WOStatusRow, error) {
			var x WOStatusRow
			var ps, pe *time.Time
			if err := r.Scan(&x.date, &x.WorkOrderID, &x.DocNo, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Uom, &x.Planned, &x.Done, &x.Scrap,
				&x.Status, &ps, &pe, &x.Late); err != nil {
				return x, err
			}
			x.Date, x.PlannedStart, x.PlannedEnd = ymd(x.date), ymdp(ps), ymdp(pe)
			x.Remaining = x.Planned.Sub(x.Done).Sub(x.Scrap)
			if x.Remaining.IsNegative() || x.Status == "done" || x.Status == "closed" || x.Status == "cancelled" {
				x.Remaining = dec.Zero
			}
			x.DonePct = pctOf(x.Done, x.Planned)
			return x, nil
		},
		func(x WOStatusRow) any { return dateCursor{D: x.date, ID: x.WorkOrderID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t WOStatusTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*),
				       count(*) FILTER (WHERE w.status IN ('planned', 'released', 'in_progress')),
				       count(*) FILTER (WHERE w.status IN ('done', 'closed')),
				       count(*) FILTER (WHERE w.status IN ('planned', 'released', 'in_progress') AND w.planned_end < $7::date)
				FROM mfg.work_orders w`+woWhere, base...).Scan(&t.Orders, &t.Open, &t.Done, &t.Late)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Consumption against the BOM

// ConsumptionRow is one material of a work order: what the BOM asks for the quantity made
// (Standard = required × (done + scrap) ÷ planned) against what was issued.
type ConsumptionRow struct {
	Date          string       `json:"date"`
	WorkOrderID   uuid.UUID    `json:"work_order_id"`
	DocNo         string       `json:"doc_no"`
	Status        string       `json:"status"`
	ItemID        uuid.UUID    `json:"component_id"`
	ItemCode      string       `json:"component_code"`
	ItemName      string       `json:"component_name"`
	Uom           string       `json:"uom"`
	Required      dec.Decimal  `json:"required"` // for the planned quantity
	Standard      dec.Decimal  `json:"standard"` // for the quantity made
	Issued        dec.Decimal  `json:"issued"`
	VarianceQty   dec.Decimal  `json:"variance_qty"` // issued − standard: positive is over-use
	VariancePct   *dec.Decimal `json:"variance_pct"`
	UnitCost      *dec.Decimal `json:"unit_cost"`
	VarianceValue *dec.Decimal `json:"variance_value"`

	date  time.Time
	lineK uuid.UUID
}

// ConsumptionTotals sum the variance value (null without inventory.cost.view).
type ConsumptionTotals struct {
	Lines         int64        `json:"lines"`
	OverUsed      int64        `json:"over_used"`
	UnderUsed     int64        `json:"under_used"`
	VarianceValue *dec.Decimal `json:"variance_value"`
}

// consumptionFrom computes standard, variance and unit cost for each material. The unit cost is
// what the issued quantity cost: issues by hand (cost_issued) plus backflushed inputs of the work
// order's posted transformations.
const consumptionFrom = `
	FROM mfg.work_orders w
	JOIN mfg.work_order_materials m ON m.work_order_id = w.id
	JOIN inventory.items i ON i.id = m.item_id
	JOIN inventory.uoms u ON u.id = m.uom_id
	CROSS JOIN LATERAL (
		SELECT round(m.qty_required * (w.qty_done + w.qty_scrap) / w.qty_planned, 6) AS std,
		       (m.cost_issued + coalesce((
		           SELECT sum(ti.cost_total) FROM mfg.transformations t
		           JOIN mfg.transformation_inputs ti ON ti.transformation_id = t.id
		           WHERE t.work_order_id = w.id AND t.status = 'posted' AND ti.item_id = m.item_id), 0)) AS cost) c
	CROSS JOIN LATERAL (
		SELECT m.qty_issued - c.std AS var_qty,
		       CASE WHEN m.qty_issued > 0 THEN c.cost / m.qty_issued END AS unit_cost) v` + woWhere + `
	  AND w.status <> 'cancelled'`

const consumptionSQL = `
	SELECT w.doc_date, w.id, w.doc_no, w.status, m.id, m.item_id, i.code, i.name, u.code, m.qty_required, c.std, m.qty_issued,
	       v.var_qty, round(v.unit_cost, 10), round(v.var_qty * coalesce(v.unit_cost, 0), 4)` + consumptionFrom + `
	  AND (NOT $7 OR (w.doc_date, w.id, m.id) > ($8, $9, $10))
	ORDER BY w.doc_date, w.id, m.id
	LIMIT $11`

// ConsumptionVsBOM lists work order materials with the over- or under-use against the BOM.
func (s *Service) ConsumptionVsBOM(ctx context.Context, f MfgFilter, pg PageReq) (Page[ConsumptionRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[ConsumptionRow]{}, err
	}
	var cur lineCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[ConsumptionRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.ItemID), f.Status, f.warehouses(ctx)}
	return listQuery(ctx, s, pg, consumptionSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.L),
		func(r pgx.CollectableRow) (ConsumptionRow, error) {
			var x ConsumptionRow
			var unit *dec.Decimal
			var value dec.Decimal
			if err := r.Scan(&x.date, &x.WorkOrderID, &x.DocNo, &x.Status, &x.lineK, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Uom,
				&x.Required, &x.Standard, &x.Issued, &x.VarianceQty, &unit, &value); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			x.VariancePct = pctOf(x.VarianceQty, x.Standard)
			if unit != nil && can(ctx, PermCostView) {
				x.UnitCost = unit
			}
			x.VarianceValue = costOnly(ctx, value)
			return x, nil
		},
		func(x ConsumptionRow) any { return lineCursor{D: x.date, ID: x.WorkOrderID, L: x.lineK} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t ConsumptionTotals
			var value dec.Decimal
			err := tx.QueryRow(ctx, `
				SELECT count(*), count(*) FILTER (WHERE v.var_qty > 0), count(*) FILTER (WHERE v.var_qty < 0),
				       coalesce(sum(round(v.var_qty * coalesce(v.unit_cost, 0), 4)), 0)`+consumptionFrom, base...).
				Scan(&t.Lines, &t.OverUsed, &t.UnderUsed, &value)
			t.VarianceValue = costOnly(ctx, value)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Transformations: yield, scrap and assembly cost

// transformationWhere selects posted transformations. $5 is the kind (” for any, except for
// assembly cost, which defaults it). The item filter is on the main output (mo).
const transformationWhere = `
	WHERE t.company_id = $1 AND t.doc_date >= $2 AND t.doc_date <= $3 AND t.status = 'posted'
	  AND ($4::uuid IS NULL OR mo.item_id = $4)
	  AND ($5::text = '' OR t.kind = $5)
	  AND ($6::uuid[] IS NULL OR t.warehouse_id = ANY($6))`

// mainOutput is the first good output of a transformation: the item a yield or cost is quoted for.
const mainOutput = `
	LEFT JOIN LATERAL (
		SELECT o.item_id, o.qty, o.qty2, o.cost_total FROM mfg.transformation_outputs o
		WHERE o.transformation_id = t.id AND NOT o.is_waste ORDER BY o.line_no LIMIT 1) mo ON true`

var transformationKinds = map[string]bool{"": true, "assemble": true, "disassemble": true, "break_bulk": true, "mix": true, "repack": true,
	"work_order": true, "subcontract": true}

func (f *MfgFilter) prepareKind(ctx context.Context) (uuid.UUID, error) {
	if !transformationKinds[f.Kind] {
		return uuid.Nil, apperr.Validation("invalid_query", "Unknown transformation kind %q.", f.Kind)
	}
	f.Status = ""
	return f.prepare(ctx)
}

// YieldRow is one transformation: what went in, what came out good and what was waste.
// Quantities are in base units and added across items, as the yield of the document is.
type YieldRow struct {
	Date       string       `json:"date"`
	DocID      uuid.UUID    `json:"transformation_id"`
	DocNo      string       `json:"doc_no"`
	Kind       string       `json:"kind"`
	ItemID     *uuid.UUID   `json:"item_id"`
	ItemCode   *string      `json:"item_code"`
	ItemName   *string      `json:"item_name"`
	InputQty   dec.Decimal  `json:"input_qty"`
	GoodQty    dec.Decimal  `json:"good_qty"`
	WasteQty   dec.Decimal  `json:"waste_qty"`
	YieldPct   dec.Decimal  `json:"yield_pct"`
	InputCost  *dec.Decimal `json:"input_cost"`
	WasteValue *dec.Decimal `json:"waste_value"` // waste and loss cost

	date time.Time
}

// YieldTotals sum the documents; YieldPct is good ÷ input over all of them.
type YieldTotals struct {
	Documents int64        `json:"documents"`
	InputQty  dec.Decimal  `json:"input_qty"`
	GoodQty   dec.Decimal  `json:"good_qty"`
	WasteQty  dec.Decimal  `json:"waste_qty"`
	YieldPct  *dec.Decimal `json:"yield_pct"`
}

const yieldFrom = `
	FROM mfg.transformations t` + mainOutput + `
	LEFT JOIN inventory.items i ON i.id = mo.item_id
	CROSS JOIN LATERAL (SELECT coalesce(sum(ti.qty), 0) AS qty FROM mfg.transformation_inputs ti WHERE ti.transformation_id = t.id) inp
	CROSS JOIN LATERAL (
		SELECT coalesce(sum(o.qty) FILTER (WHERE NOT o.is_waste), 0) AS good, coalesce(sum(o.qty) FILTER (WHERE o.is_waste), 0) AS waste
		FROM mfg.transformation_outputs o WHERE o.transformation_id = t.id) outp` + transformationWhere

const yieldSQL = `
	SELECT t.doc_date, t.id, t.doc_no, t.kind, mo.item_id, i.code, i.name, inp.qty, outp.good, outp.waste, t.yield_pct,
	       t.input_cost, t.waste_cost + t.loss_cost` + yieldFrom + `
	  AND (NOT $7 OR (t.doc_date, t.id) > ($8, $9))
	ORDER BY t.doc_date, t.id
	LIMIT $10`

// Yield lists posted transformations with input, good output, waste and yield %.
func (s *Service) Yield(ctx context.Context, f MfgFilter, pg PageReq) (Page[YieldRow], error) {
	co, err := f.prepareKind(ctx)
	if err != nil {
		return Page[YieldRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[YieldRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.ItemID), f.Kind, f.warehouses(ctx)}
	return listQuery(ctx, s, pg, yieldSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (YieldRow, error) {
			var x YieldRow
			var in, waste dec.Decimal
			if err := r.Scan(&x.date, &x.DocID, &x.DocNo, &x.Kind, &x.ItemID, &x.ItemCode, &x.ItemName, &x.InputQty, &x.GoodQty, &x.WasteQty,
				&x.YieldPct, &in, &waste); err != nil {
				return x, err
			}
			x.Date, x.InputCost, x.WasteValue = ymd(x.date), costOnly(ctx, in), costOnly(ctx, waste)
			return x, nil
		},
		func(x YieldRow) any { return dateCursor{D: x.date, ID: x.DocID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t YieldTotals
			err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(inp.qty), 0), coalesce(sum(outp.good), 0), coalesce(sum(outp.waste), 0)`+yieldFrom, base...).
				Scan(&t.Documents, &t.InputQty, &t.GoodQty, &t.WasteQty)
			t.YieldPct = pctOf(t.GoodQty, t.InputQty)
			return t, err
		})
}

// ScrapRow is one waste output of a transformation (work order scrap is one too).
type ScrapRow struct {
	Date     string       `json:"date"`
	DocID    uuid.UUID    `json:"transformation_id"`
	DocNo    string       `json:"doc_no"`
	Kind     string       `json:"kind"`
	LineNo   int          `json:"line_no"`
	ItemID   *uuid.UUID   `json:"item_id"`
	ItemCode *string      `json:"item_code"`
	ItemName *string      `json:"item_name"`
	Qty      dec.Decimal  `json:"qty"`
	Uom      *string      `json:"uom"`
	Value    *dec.Decimal `json:"value"`
	Reason   *string      `json:"reason"`

	date time.Time
}

// ScrapTotals sum the waste lines.
type ScrapTotals struct {
	Lines int64        `json:"lines"`
	Value *dec.Decimal `json:"value"`
}

// scrapFrom filters on the waste line's item (not the main output) and its kind.
const scrapFrom = `
	FROM mfg.transformations t
	JOIN mfg.transformation_outputs o ON o.transformation_id = t.id AND o.is_waste
	LEFT JOIN inventory.items i ON i.id = o.item_id
	LEFT JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN inventory.reason_codes rc ON rc.id = o.reason_code_id
	WHERE t.company_id = $1 AND t.doc_date >= $2 AND t.doc_date <= $3 AND t.status = 'posted'
	  AND ($4::uuid IS NULL OR o.item_id = $4)
	  AND ($5::text = '' OR t.kind = $5)
	  AND ($6::uuid[] IS NULL OR t.warehouse_id = ANY($6))`

const scrapSQL = `
	SELECT t.doc_date, t.id, t.doc_no, t.kind, o.line_no, o.item_id, i.code, i.name, o.qty, u.code, o.cost_total, rc.name` + scrapFrom + `
	  AND (NOT $7 OR (t.doc_date, t.id, o.line_no) > ($8, $9, $10))
	ORDER BY t.doc_date, t.id, o.line_no
	LIMIT $11`

// Scrap lists waste outputs with their cost and reason.
func (s *Service) Scrap(ctx context.Context, f MfgFilter, pg PageReq) (Page[ScrapRow], error) {
	co, err := f.prepareKind(ctx)
	if err != nil {
		return Page[ScrapRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[ScrapRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.ItemID), f.Kind, f.warehouses(ctx)}
	return listQuery(ctx, s, pg, scrapSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (ScrapRow, error) {
			var x ScrapRow
			var value dec.Decimal
			if err := r.Scan(&x.date, &x.DocID, &x.DocNo, &x.Kind, &x.LineNo, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Qty, &x.Uom, &value, &x.Reason); err != nil {
				return x, err
			}
			x.Date, x.Value = ymd(x.date), costOnly(ctx, value)
			return x, nil
		},
		func(x ScrapRow) any { return dateCursor{D: x.date, ID: x.DocID, N: x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t ScrapTotals
			var value dec.Decimal
			err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(o.cost_total), 0)`+scrapFrom, base...).Scan(&t.Lines, &value)
			t.Value = costOnly(ctx, value)
			return t, err
		})
}

// AssemblyCostRow is the cost build-up of one transformation: components, packing (packing
// components of the BOM plus packing charges), labor, overhead and other charges, and the cost of
// its main output per unit and per kg.
type AssemblyCostRow struct {
	Date          string       `json:"date"`
	DocID         uuid.UUID    `json:"transformation_id"`
	DocNo         string       `json:"doc_no"`
	Kind          string       `json:"kind"`
	ItemID        *uuid.UUID   `json:"item_id"`
	ItemCode      *string      `json:"item_code"`
	ItemName      *string      `json:"item_name"`
	Uom           *string      `json:"uom"`
	Qty           dec.Decimal  `json:"qty"`
	ComponentCost *dec.Decimal `json:"component_cost"`
	Packing       *dec.Decimal `json:"packing"`
	Labor         *dec.Decimal `json:"labor"`
	Overhead      *dec.Decimal `json:"overhead"` // overhead and other charges
	Total         *dec.Decimal `json:"total"`    // everything that went in
	OutputCost    *dec.Decimal `json:"output_cost"`
	PerUnit       *dec.Decimal `json:"per_unit"`
	PerKg         *dec.Decimal `json:"per_kg"` // null when the weight is not known

	date time.Time
}

// AssemblyCostTotals sum the documents.
type AssemblyCostTotals struct {
	Documents     int64        `json:"documents"`
	ComponentCost *dec.Decimal `json:"component_cost"`
	Packing       *dec.Decimal `json:"packing"`
	Labor         *dec.Decimal `json:"labor"`
	Overhead      *dec.Decimal `json:"overhead"`
	Total         *dec.Decimal `json:"total"`
}

// kgOf is the weight in kg of the main output: its quantity when the base unit is a weight, its
// second quantity when the second unit is, else quantity × the item's weight per unit.
const kgOf = `
	CASE WHEN bc.code = 'weight' THEN mo.qty * bu.factor_to_ref
	     WHEN sc.code = 'weight' AND mo.qty2 > 0 THEN mo.qty2 * su.factor_to_ref
	     WHEN i.weight > 0 THEN mo.qty * i.weight END`

const assemblyFrom = `
	FROM mfg.transformations t` + mainOutput + `
	LEFT JOIN inventory.items i ON i.id = mo.item_id
	LEFT JOIN inventory.uoms bu ON bu.id = i.base_uom_id
	LEFT JOIN inventory.uom_categories bc ON bc.id = bu.category_id
	LEFT JOIN inventory.uoms su ON su.id = i.secondary_uom_id
	LEFT JOIN inventory.uom_categories sc ON sc.id = su.category_id` + costBuildUp + transformationWhere

// costBuildUp splits a transformation's cost (alias t): inputs into components and packing
// (packing lines of its BOM), and charges not written off into packing, labor and the rest.
const costBuildUp = `
	CROSS JOIN LATERAL (
		SELECT coalesce(sum(ti.cost_total) FILTER (WHERE NOT pk.packing), 0) AS comp,
		       coalesce(sum(ti.cost_total) FILTER (WHERE pk.packing), 0) AS pack
		FROM mfg.transformation_inputs ti
		CROSS JOIN LATERAL (SELECT EXISTS (SELECT 1 FROM mfg.bom_lines bl
		                                   WHERE bl.bom_id = t.bom_id AND bl.component_item_id = ti.item_id AND bl.is_packing AND NOT bl.is_byproduct) AS packing) pk
		WHERE ti.transformation_id = t.id) inp
	CROSS JOIN LATERAL (
		SELECT coalesce(sum(c.amount) FILTER (WHERE c.charge_type = 'packing' AND NOT c.to_loss), 0) AS pack,
		       coalesce(sum(c.amount) FILTER (WHERE c.charge_type = 'labor' AND NOT c.to_loss), 0) AS labor,
		       coalesce(sum(c.amount) FILTER (WHERE c.charge_type IN ('overhead', 'other') AND NOT c.to_loss), 0) AS other
		FROM mfg.transformation_charges c WHERE c.transformation_id = t.id) ch`

const assemblySQL = `
	SELECT t.doc_date, t.id, t.doc_no, t.kind, mo.item_id, i.code, i.name, bu.code, coalesce(mo.qty, 0),
	       inp.comp, inp.pack + ch.pack, ch.labor, ch.other, t.input_cost + t.charge_cost, coalesce(mo.cost_total, 0), ` + kgOf + `` + assemblyFrom + `
	  AND (NOT $7 OR (t.doc_date, t.id) > ($8, $9))
	ORDER BY t.doc_date, t.id
	LIMIT $10`

// AssemblyCost lists the cost build-up of assemblies (Kind defaults to assemble).
func (s *Service) AssemblyCost(ctx context.Context, f MfgFilter, pg PageReq) (Page[AssemblyCostRow], error) {
	if f.Kind == "" {
		f.Kind = "assemble"
	}
	co, err := f.prepareKind(ctx)
	if err != nil {
		return Page[AssemblyCostRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[AssemblyCostRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.ItemID), f.Kind, f.warehouses(ctx)}
	return listQuery(ctx, s, pg, assemblySQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (AssemblyCostRow, error) {
			var x AssemblyCostRow
			var comp, pack, labor, other, total, out dec.Decimal
			var kg *dec.Decimal
			if err := r.Scan(&x.date, &x.DocID, &x.DocNo, &x.Kind, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Uom, &x.Qty,
				&comp, &pack, &labor, &other, &total, &out, &kg); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			x.ComponentCost, x.Packing, x.Labor, x.Overhead = costOnly(ctx, comp), costOnly(ctx, pack), costOnly(ctx, labor), costOnly(ctx, other)
			x.Total, x.OutputCost = costOnly(ctx, total), costOnly(ctx, out)
			if can(ctx, PermCostView) {
				if x.Qty.IsPositive() {
					v := dec.Cost(dec.Div(out, x.Qty))
					x.PerUnit = &v
				}
				if kg != nil && kg.IsPositive() {
					v := dec.Cost(dec.Div(out, *kg))
					x.PerKg = &v
				}
			}
			return x, nil
		},
		func(x AssemblyCostRow) any { return dateCursor{D: x.date, ID: x.DocID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t AssemblyCostTotals
			var comp, pack, labor, other, total dec.Decimal
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(inp.comp), 0), coalesce(sum(inp.pack + ch.pack), 0), coalesce(sum(ch.labor), 0),
				       coalesce(sum(ch.other), 0), coalesce(sum(t.input_cost + t.charge_cost), 0)`+assemblyFrom, base...).
				Scan(&t.Documents, &comp, &pack, &labor, &other, &total)
			t.ComponentCost, t.Packing, t.Labor, t.Overhead, t.Total = costOnly(ctx, comp), costOnly(ctx, pack), costOnly(ctx, labor),
				costOnly(ctx, other), costOnly(ctx, total)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Actual against standard cost

// CostVsStandardRow is one work order that made something: its actual cost against the standard
// for the quantity made (standard_cost is for the planned quantity).
type CostVsStandardRow struct {
	Date         string       `json:"date"`
	WorkOrderID  uuid.UUID    `json:"work_order_id"`
	DocNo        string       `json:"doc_no"`
	Status       string       `json:"status"`
	ItemID       uuid.UUID    `json:"item_id"`
	ItemCode     string       `json:"item_code"`
	ItemName     string       `json:"item_name"`
	Qty          dec.Decimal  `json:"qty"`
	Actual       *dec.Decimal `json:"actual"`
	Standard     *dec.Decimal `json:"standard"`
	Variance     *dec.Decimal `json:"variance"` // actual − standard: positive is unfavourable
	VariancePct  *dec.Decimal `json:"variance_pct"`
	UnitActual   *dec.Decimal `json:"unit_actual"`
	UnitStandard *dec.Decimal `json:"unit_standard"`

	date time.Time
}

// CostVsStandardTotals sum the orders.
type CostVsStandardTotals struct {
	Orders   int64        `json:"orders"`
	Actual   *dec.Decimal `json:"actual"`
	Standard *dec.Decimal `json:"standard"`
	Variance *dec.Decimal `json:"variance"`
}

const costStdFrom = `
	FROM mfg.work_orders w
	JOIN inventory.items i ON i.id = w.item_id
	CROSS JOIN LATERAL (SELECT round(w.standard_cost * w.qty_done / w.qty_planned, 4) AS std) c` + woWhere + `
	  AND w.qty_done > 0 AND w.status <> 'cancelled'`

const costStdSQL = `
	SELECT w.doc_date, w.id, w.doc_no, w.status, w.item_id, i.code, i.name, w.qty_done, w.actual_cost, c.std, w.actual_cost - c.std` + costStdFrom + `
	  AND (NOT $7 OR (w.doc_date, w.id) > ($8, $9))
	ORDER BY w.doc_date, w.id
	LIMIT $10`

// CostVsStandard lists work orders with actual against standard cost.
func (s *Service) CostVsStandard(ctx context.Context, f MfgFilter, pg PageReq) (Page[CostVsStandardRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[CostVsStandardRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[CostVsStandardRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.ItemID), f.Status, f.warehouses(ctx)}
	return listQuery(ctx, s, pg, costStdSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (CostVsStandardRow, error) {
			var x CostVsStandardRow
			var actual, std, variance dec.Decimal
			if err := r.Scan(&x.date, &x.WorkOrderID, &x.DocNo, &x.Status, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Qty, &actual, &std, &variance); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			if can(ctx, PermCostView) {
				x.Actual, x.Standard, x.Variance = &actual, &std, &variance
				x.VariancePct = pctOf(variance, std)
				ua, us := dec.Cost(dec.Div(actual, x.Qty)), dec.Cost(dec.Div(std, x.Qty))
				x.UnitActual, x.UnitStandard = &ua, &us
			}
			return x, nil
		},
		func(x CostVsStandardRow) any { return dateCursor{D: x.date, ID: x.WorkOrderID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t CostVsStandardTotals
			var actual, std dec.Decimal
			err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(w.actual_cost), 0), coalesce(sum(c.std), 0)`+costStdFrom, base...).
				Scan(&t.Orders, &actual, &std)
			t.Actual, t.Standard, t.Variance = costOnly(ctx, actual), costOnly(ctx, std), costOnly(ctx, actual.Sub(std))
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Work in progress

// WIPRow is one work order holding work in progress: materials issued by hand wait in WIP until
// output relieves them. Labor, overhead and output are from its posted transformations.
type WIPRow struct {
	Date            string       `json:"date"`
	WorkOrderID     uuid.UUID    `json:"work_order_id"`
	DocNo           string       `json:"doc_no"`
	Status          string       `json:"status"`
	ItemID          uuid.UUID    `json:"item_id"`
	ItemCode        string       `json:"item_code"`
	ItemName        string       `json:"item_name"`
	Planned         dec.Decimal  `json:"qty_planned"`
	Done            dec.Decimal  `json:"qty_done"`
	MaterialsIssued *dec.Decimal `json:"materials_issued"`
	Labor           *dec.Decimal `json:"labor"`
	Overhead        *dec.Decimal `json:"overhead"`
	Output          *dec.Decimal `json:"output"`
	Relieved        *dec.Decimal `json:"relieved"`
	Balance         *dec.Decimal `json:"wip_balance"`

	date time.Time
}

// WIPTotals sum the work orders; Checks compares the WIP balance with the WIP account.
type WIPTotals struct {
	Orders          int64        `json:"orders"`
	MaterialsIssued *dec.Decimal `json:"materials_issued"`
	Balance         *dec.Decimal `json:"wip_balance"`
	Checks          []Check      `json:"checks,omitempty"`
}

// wipFrom lists open work orders and any order still holding WIP; it ignores the date range.
const wipFrom = `
	FROM mfg.work_orders w
	JOIN inventory.items i ON i.id = w.item_id` + wipWhere

const wipWhere = `
	WHERE w.company_id = $1
	  AND (w.status IN ('released', 'in_progress') OR w.wip_issued <> w.wip_relieved)
	  AND ($2::uuid IS NULL OR w.item_id = $2)
	  AND ($3::uuid[] IS NULL OR w.warehouse_id = ANY($3))`

const wipSQL = `
	SELECT w.doc_date, w.id, w.doc_no, w.status, w.item_id, i.code, i.name, w.qty_planned, w.qty_done, w.wip_issued,
	       coalesce(x.labor, 0), coalesce(x.overhead, 0), coalesce(x.output, 0), w.wip_relieved
	FROM mfg.work_orders w
	JOIN inventory.items i ON i.id = w.item_id` + wipCharges + wipWhere + `
	  AND (NOT $4 OR (w.doc_date, w.id) > ($5, $6))
	ORDER BY w.doc_date, w.id
	LIMIT $7`

// wipCharges adds the labor, overhead and output of each order's posted transformations.
const wipCharges = `
	LEFT JOIN LATERAL (
		SELECT sum(t.output_cost) AS output,
		       sum((SELECT coalesce(sum(c.amount), 0) FROM mfg.transformation_charges c WHERE c.transformation_id = t.id AND c.charge_type = 'labor')) AS labor,
		       sum((SELECT coalesce(sum(c.amount), 0) FROM mfg.transformation_charges c WHERE c.transformation_id = t.id AND c.charge_type = 'overhead')) AS overhead
		FROM mfg.transformations t WHERE t.work_order_id = w.id AND t.status = 'posted') x ON true`

// WIP lists open work orders and their work in progress. With every warehouse in scope the first
// page also checks the WIP balance against the WIP account.
func (s *Service) WIP(ctx context.Context, f MfgFilter, pg PageReq) (Page[WIPRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[WIPRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[WIPRow]{}, err
	}
	whs := f.warehouses(ctx)
	base := []any{co, nullUUID(f.ItemID), whs}
	return listQuery(ctx, s, pg, wipSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (WIPRow, error) {
			var x WIPRow
			var issued, labor, overhead, output, relieved dec.Decimal
			if err := r.Scan(&x.date, &x.WorkOrderID, &x.DocNo, &x.Status, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Planned, &x.Done,
				&issued, &labor, &overhead, &output, &relieved); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			x.MaterialsIssued, x.Labor, x.Overhead, x.Output, x.Relieved = costOnly(ctx, issued), costOnly(ctx, labor), costOnly(ctx, overhead),
				costOnly(ctx, output), costOnly(ctx, relieved)
			x.Balance = costOnly(ctx, issued.Sub(relieved))
			return x, nil
		},
		func(x WIPRow) any { return dateCursor{D: x.date, ID: x.WorkOrderID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t WIPTotals
			var issued, balance dec.Decimal
			if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(w.wip_issued), 0), coalesce(sum(w.wip_issued - w.wip_relieved), 0)`+wipFrom, base...).
				Scan(&t.Orders, &issued, &balance); err != nil {
				return t, err
			}
			t.MaterialsIssued, t.Balance = costOnly(ctx, issued), costOnly(ctx, balance)
			if whs == nil && f.ItemID == uuid.Nil && can(ctx, PermCostView) {
				gl, err := roleBalance(ctx, tx, co, acct.RoleWIP)
				if err != nil {
					return t, err
				}
				t.Checks = []Check{newCheck("wip_equals_gl", "Work in progress", balance, gl)}
			}
			return t, nil
		})
}

// ---------------------------------------------------------------------------------------------
// MRP shortages

// MRPShortageFilter selects one MRP run (default: the company's latest finished run).
type MRPShortageFilter struct {
	CompanyID uuid.UUID
	RunID     uuid.UUID
	Kind      string // purchase or produce; "" for both
	Status    string // open, accepted, dismissed; "" for all
}

// MRPShortageRow is one suggestion of the run: demand against what is on hand and coming, and the
// quantity to buy or make.
type MRPShortageRow struct {
	SuggestionID uuid.UUID   `json:"suggestion_id"`
	NeedDate     string      `json:"need_date"`
	ItemID       uuid.UUID   `json:"item_id"`
	ItemCode     string      `json:"item_code"`
	ItemName     string      `json:"item_name"`
	Uom          string      `json:"uom"`
	Demand       dec.Decimal `json:"required"`
	OnHand       dec.Decimal `json:"on_hand"`
	Incoming     dec.Decimal `json:"incoming"`
	Available    dec.Decimal `json:"available"`
	ReorderLevel dec.Decimal `json:"reorder_level"`
	Shortage     dec.Decimal `json:"shortage"`
	Suggestion   string      `json:"suggestion"` // purchase or produce
	Status       string      `json:"status"`

	date time.Time
}

// MRPShortageTotals describe the run.
type MRPShortageTotals struct {
	RunID       *uuid.UUID `json:"run_id"`
	RunDate     *string    `json:"run_date"`
	Suggestions int64      `json:"suggestions"`
	Purchase    int64      `json:"purchase"`
	Produce     int64      `json:"produce"`
}

const mrpWhere = `
	WHERE s.mrp_run_id = $1 AND s.company_id = $2
	  AND ($3::text = '' OR s.kind = $3) AND ($4::text = '' OR s.status = $4)`

const mrpSQL = `
	SELECT s.id, s.need_date, s.item_id, i.code, i.name, u.code,
	       coalesce((s.source->>'demand')::numeric, 0), coalesce((s.source->>'on_hand')::numeric, 0),
	       coalesce((s.source->>'incoming')::numeric, 0), coalesce((s.source->>'reorder_level')::numeric, 0),
	       s.qty, s.kind, s.status
	FROM mfg.mrp_suggestions s
	JOIN inventory.items i ON i.id = s.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id` + mrpWhere + `
	  AND (NOT $5 OR (s.need_date, s.id) > ($6, $7))
	ORDER BY s.need_date, s.id
	LIMIT $8`

// MRPShortage lists the suggestions of an MRP run.
func (s *Service) MRPShortage(ctx context.Context, f MRPShortageFilter, pg PageReq) (Page[MRPShortageRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[MRPShortageRow]{}, err
	}
	if f.Kind != "" && f.Kind != "purchase" && f.Kind != "produce" {
		return Page[MRPShortageRow]{}, apperr.Validation("invalid_query", "Kind must be purchase or produce.")
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[MRPShortageRow]{}, err
	}
	var runDate *time.Time
	if err := s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		var id uuid.UUID
		var d time.Time
		err := tx.QueryRow(ctx, `
			SELECT id, run_date FROM mfg.mrp_runs
			WHERE company_id = $1 AND ($2::uuid IS NULL OR id = $2) AND ($2::uuid IS NOT NULL OR status = 'done')
			ORDER BY run_date DESC, id DESC LIMIT 1`, co, nullUUID(f.RunID)).Scan(&id, &d)
		if err == pgx.ErrNoRows {
			if f.RunID != uuid.Nil {
				return apperr.NotFound("The MRP run")
			}
			return nil
		}
		f.RunID, runDate = id, &d
		return err
	}); err != nil {
		return Page[MRPShortageRow]{}, err
	}
	if runDate == nil { // no run yet
		return Page[MRPShortageRow]{Items: []MRPShortageRow{}, Totals: MRPShortageTotals{}}, nil
	}
	base := []any{f.RunID, co, f.Kind, f.Status}
	return listQuery(ctx, s, pg, mrpSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (MRPShortageRow, error) {
			var x MRPShortageRow
			if err := r.Scan(&x.SuggestionID, &x.date, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Uom, &x.Demand, &x.OnHand, &x.Incoming,
				&x.ReorderLevel, &x.Shortage, &x.Suggestion, &x.Status); err != nil {
				return x, err
			}
			x.NeedDate, x.Available = ymd(x.date), x.OnHand.Add(x.Incoming)
			return x, nil
		},
		func(x MRPShortageRow) any { return dateCursor{D: x.date, ID: x.SuggestionID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			t := MRPShortageTotals{RunID: &f.RunID, RunDate: ymdp(runDate)}
			err := tx.QueryRow(ctx, `
				SELECT count(*), count(*) FILTER (WHERE s.kind = 'purchase'), count(*) FILTER (WHERE s.kind = 'produce')
				FROM mfg.mrp_suggestions s`+mrpWhere, base...).Scan(&t.Suggestions, &t.Purchase, &t.Produce)
			return t, err
		})
}
