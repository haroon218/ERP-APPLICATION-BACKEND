package mfg

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Kinds of transformation document.
const (
	KindAssemble    = "assemble"
	KindDisassemble = "disassemble"
	KindBreakBulk   = "break_bulk"
	KindMix         = "mix"
	KindRepack      = "repack"
	KindWorkOrder   = "work_order"
	KindSubcontract = "subcontract"
)

// Ways to split the cost of a transformation over its outputs.
const (
	AllocQty        = "qty"         // by quantity (count) in the base unit
	AllocWeight     = "weight"      // by weight
	AllocSalesValue = "sales_value" // by quantity × selling price
	AllocManual     = "manual"      // by the percentages given on the lines
)

var docPrefix = map[string]string{
	KindAssemble: "ASM", KindDisassemble: "UNP", KindBreakBulk: "BRK", KindMix: "MIX",
	KindRepack: "RPK", KindWorkOrder: "PRD", KindSubcontract: "SUB",
}

// InputLine is stock consumed by a transformation.
type InputLine struct {
	ItemID uuid.UUID `json:"item_id"`
	// LotID picks the lot. Empty on a lot-tracked item = earliest expiry first, then oldest lot.
	LotID uuid.UUID   `json:"lot_id"`
	Qty   dec.Decimal `json:"qty"`
	// Uom is a unit code: base unit (default), an alternate unit, or the secondary unit of a dual-unit item.
	Uom   string `json:"uom"`
	State string `json:"-"` // default available
}

// OutputLine is stock produced by a transformation, or waste.
type OutputLine struct {
	// ItemID may be empty on a waste line that is only a quantity (e.g. 0.4 kg broken).
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"` // an existing lot to add to
	LotNo  string      `json:"lot_no"` // or a lot number to create (generated when empty)
	Qty    dec.Decimal `json:"qty"`
	Uom    string      `json:"uom"`
	// Qty2 is the actual secondary quantity of a dual-unit output (e.g. pieces counted). Zero = standard.
	Qty2    dec.Decimal `json:"qty2"`
	IsWaste bool        `json:"is_waste"`
	// WasteAbsorbsCost books a share of the cost to a loss account instead of the good output.
	WasteAbsorbsCost bool `json:"waste_absorbs_cost"`
	// AllocBasis is the selling price (sales_value), the percentage (manual) or the weight in kg
	// when the unit is not a weight (weight).
	AllocBasis dec.Decimal `json:"alloc_basis"`
	ReasonCode string      `json:"reason_code"`
	ExpiryDate *time.Time  `json:"expiry_date"`
	// FixedCost gives a stock output a fixed value (a by-product of a disassembly recipe). It is
	// taken from the total first, never more than what is left; the other outputs share the rest.
	FixedCost *dec.Decimal `json:"-"`
}

// ChargeLine is a cost added by the transformation: labor, packing fee, overhead.
type ChargeLine struct {
	Type              string      `json:"type"` // labor (default), packing, overhead, other
	Description       string      `json:"description"`
	Amount            dec.Decimal `json:"amount"`
	CreditRole        string      `json:"credit_role"` // default wages_payable
	CreditAccountCode string      `json:"credit_account_code"`
	PartyID           uuid.UUID   `json:"party_id"` // required when the credit is Accounts Payable
	// ToLoss expenses the charge instead of adding it to the cost of the outputs.
	ToLoss   bool   `json:"to_loss"`
	LossRole string `json:"loss_role"`
}

// TransformInput is one transformation document: inputs consumed, charges added, outputs produced.
type TransformInput struct {
	CompanyID   uuid.UUID    `json:"-"`
	WarehouseID uuid.UUID    `json:"warehouse_id"`
	Date        time.Time    `json:"date"`
	Kind        string       `json:"kind"`
	AllocMethod string       `json:"alloc_method"`
	Inputs      []InputLine  `json:"inputs"`
	Outputs     []OutputLine `json:"outputs"`
	Charges     []ChargeLine `json:"charges"`
	Notes       string       `json:"notes"`

	BomID               uuid.UUID `json:"-"`
	WorkOrderID         uuid.UUID `json:"-"`
	RefTransformationID uuid.UUID `json:"-"`
	// LossBasis is an extra allocation weight whose share of the cost is expensed to LossRole
	// (the labor of a kit that is unpacked).
	LossBasis dec.Decimal `json:"-"`
	LossRole  string      `json:"-"`
	// QCItemID receives the stock outputs of this item into stock state "qc" instead of available
	// (work-order output that needs inspection). uuid.Nil: every output is available.
	QCItemID uuid.UUID `json:"-"`
	// Standard values the stock outputs of one item at a standard cost instead of their share of
	// the actual cost (standard costing of a work order). Nil: actual costing.
	Standard *StandardCosting `json:"-"`
}

// StandardCosting values the good (non-waste) outputs of ItemID at UnitCost per base unit. The
// difference to their actual share of the cost is posted to Role (default production_variance)
// in the same journal: a debit when actual cost was higher than standard (unfavourable), a credit
// when it was lower. A UnitCost that is not positive leaves the outputs at actual cost.
type StandardCosting struct {
	ItemID   uuid.UUID
	UnitCost dec.Decimal
	Role     string
}

// ResultInput is one consumed line as posted.
type ResultInput struct {
	ItemID   uuid.UUID   `json:"item_id"`
	LotID    uuid.UUID   `json:"lot_id"`
	Qty      dec.Decimal `json:"qty"`
	Qty2     dec.Decimal `json:"qty2"`
	UnitCost dec.Decimal `json:"unit_cost"`
	Cost     dec.Decimal `json:"cost"`
}

// ResultOutput is one produced or waste line as posted.
type ResultOutput struct {
	ItemID   uuid.UUID   `json:"item_id"`
	LotID    uuid.UUID   `json:"lot_id"`
	Qty      dec.Decimal `json:"qty"`
	Qty2     dec.Decimal `json:"qty2"`
	IsWaste  bool        `json:"is_waste"`
	UnitCost dec.Decimal `json:"unit_cost"`
	Cost     dec.Decimal `json:"cost"`
}

// Result is a posted transformation.
type Result struct {
	ID         uuid.UUID   `json:"id"`
	DocNo      string      `json:"doc_no"`
	Kind       string      `json:"kind"`
	JournalID  uuid.UUID   `json:"journal_id"`
	InputCost  dec.Decimal `json:"input_cost"`
	ChargeCost dec.Decimal `json:"charge_cost"`
	OutputCost dec.Decimal `json:"output_cost"`
	WasteCost  dec.Decimal `json:"waste_cost"`
	LossCost   dec.Decimal `json:"loss_cost"`
	// Variance is actual minus standard cost of outputs valued at standard (TransformInput.Standard),
	// posted to production variance: positive is unfavourable. Zero under actual costing.
	Variance dec.Decimal    `json:"variance"`
	YieldPct dec.Decimal    `json:"yield_pct"`
	Inputs   []ResultInput  `json:"inputs"`
	Outputs  []ResultOutput `json:"outputs"`
}

// Transform posts a transformation document in one transaction.
func (s *Service) Transform(ctx context.Context, in TransformInput) (Result, error) {
	var out Result
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = TransformTx(ctx, tx, in)
		return err
	})
	return out, err
}

type uomInfo struct {
	category string
	factor   dec.Decimal
}

// uomCache remembers unit categories for one command.
type uomCache map[uuid.UUID]uomInfo

func (c uomCache) get(ctx context.Context, tx pgx.Tx, uomID uuid.UUID) (uomInfo, error) {
	if u, ok := c[uomID]; ok {
		return u, nil
	}
	var u uomInfo
	err := tx.QueryRow(ctx, `SELECT c.code, u.factor_to_ref FROM inventory.uoms u JOIN inventory.uom_categories c ON c.id = u.category_id WHERE u.id = $1`, uomID).
		Scan(&u.category, &u.factor)
	if err == pgx.ErrNoRows {
		return u, apperr.Validation("uom_not_found", "unit does not exist")
	}
	if err != nil {
		return u, err
	}
	c[uomID] = u
	return u, nil
}

// weightKg returns the weight of a quantity of an item in kg, from its base unit or, for a
// dual-unit item, its secondary unit. Zero when the item is not measured by weight.
func (c uomCache) weightKg(ctx context.Context, tx pgx.Tx, item inventory.Item, qty, qty2 dec.Decimal) (dec.Decimal, error) {
	b, err := c.get(ctx, tx, item.BaseUomID)
	if err != nil {
		return dec.Zero, err
	}
	if b.category == "weight" {
		return qty.Mul(b.factor), nil
	}
	if item.SecondaryUomID != uuid.Nil {
		s, err := c.get(ctx, tx, item.SecondaryUomID)
		if err != nil {
			return dec.Zero, err
		}
		if s.category == "weight" {
			return qty2.Mul(s.factor), nil
		}
	}
	return dec.Zero, nil
}

type resolvedInput struct {
	rowID      uuid.UUID
	item       inventory.Item
	lotID      uuid.UUID
	state      string
	enteredQty dec.Decimal
	enteredUom uuid.UUID
	qty, qty2  dec.Decimal
	cost       dec.Decimal
	unitCost   dec.Decimal
}

func shortage(item inventory.Item, short dec.Decimal, unit string) error {
	return &apperr.Error{Status: 409, Code: "insufficient_stock", Title: "Not enough stock",
		Detail: fmt.Sprintf("%s: %s %s short", item.Name, short.String(), unit)}
}

func minDec(a, b dec.Decimal) dec.Decimal {
	if a.LessThan(b) {
		return a
	}
	return b
}

// resolveInput converts an input line to base units and chooses lots (FEFO) when none is given:
// only ok lots (not quarantined, on hold or expired) that have not passed their expiry date on the
// document date.
func resolveInput(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID, date time.Time, l InputLine) ([]resolvedInput, error) {
	if !l.Qty.IsPositive() {
		return nil, apperr.Validation("bad_qty", "quantities must be greater than zero")
	}
	item, err := inventory.GetItem(ctx, tx, l.ItemID)
	if err != nil {
		return nil, err
	}
	if !item.Stocked() {
		return nil, apperr.Validation("not_stocked", "item %s does not hold stock", item.Name)
	}
	state := l.State
	if state == "" {
		state = inventory.StateAvailable
	}
	uomID := item.BaseUomID
	if l.Uom != "" {
		if uomID, err = inventory.UomID(ctx, tx, l.Uom); err != nil {
			return nil, err
		}
	}
	// With an average of 1 the probe tells us which measure was entered and its amount.
	probe, err := inventory.ToBase(ctx, tx, item, dec.I(1), l.Qty, uomID)
	if err != nil {
		return nil, err
	}

	if item.Tracking != "lot" || l.LotID != uuid.Nil {
		r := resolvedInput{item: item, lotID: l.LotID, state: state, enteredQty: l.Qty, enteredUom: uomID, qty: probe.Qty}
		if item.Dual() {
			avg, err := inventory.LotAvg(ctx, tx, item, l.LotID)
			if err != nil {
				return nil, err
			}
			if !avg.IsPositive() {
				return nil, apperr.Validation("no_average", "item %s has no average to convert between its two units", item.Name)
			}
			var bq, bq2 dec.Decimal
			if err := tx.QueryRow(ctx, `
				SELECT coalesce(sum(qty), 0), coalesce(sum(qty2), 0) FROM inventory.stock_balances
				WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 AND warehouse_id = $4 AND bin_id = $5 AND state = $6`,
				companyID, item.ID, l.LotID, warehouseID, uuid.Nil, state).Scan(&bq, &bq2); err != nil {
				return nil, err
			}
			if probe.ViaSecondary {
				r.qty2 = probe.Qty2
				r.qty = dec.Qty(dec.Div(r.qty2, avg))
				if r.qty2.GreaterThan(bq2) && bq2.IsPositive() {
					return nil, shortage(item, r.qty2.Sub(bq2), "in its second unit")
				}
				if r.qty2.Equal(bq2) || r.qty.GreaterThan(bq) {
					r.qty = bq // the last pieces take whatever weight is left
				}
			} else {
				r.qty2 = dec.Qty(r.qty.Mul(avg))
				if r.qty.Equal(bq) || r.qty2.GreaterThan(bq2) {
					r.qty2 = bq2
				}
			}
		}
		if !r.qty.IsPositive() {
			return nil, shortage(item, l.Qty, l.Uom)
		}
		return []resolvedInput{r}, nil
	}

	rows, err := tx.Query(ctx, `
		SELECT b.lot_id, b.qty, b.qty2, coalesce(l.avg_qty2_per_qty, 0)
		FROM inventory.stock_balances b JOIN inventory.lots l ON l.id = b.lot_id
		WHERE b.company_id = $1 AND b.item_id = $2 AND b.warehouse_id = $3 AND b.bin_id = $4 AND b.state = $5 AND b.qty > 0
		  AND l.status = 'ok' AND (l.expiry_date IS NULL OR l.expiry_date >= $6::date)
		ORDER BY l.expiry_date NULLS LAST, l.created_at, l.id`, companyID, item.ID, warehouseID, uuid.Nil, state, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	need := probe.Qty
	if probe.ViaSecondary {
		need = probe.Qty2
	}
	var out []resolvedInput
	for rows.Next() {
		var lot uuid.UUID
		var bq, bq2, avg dec.Decimal
		if err := rows.Scan(&lot, &bq, &bq2, &avg); err != nil {
			return nil, err
		}
		if !need.IsPositive() {
			continue
		}
		if !avg.IsPositive() {
			avg = item.StdQty2PerQty
		}
		r := resolvedInput{item: item, lotID: lot, state: state, enteredUom: item.BaseUomID}
		if probe.ViaSecondary {
			have2 := bq2
			if !have2.IsPositive() {
				have2 = dec.Qty(bq.Mul(avg))
			}
			if !have2.IsPositive() || !avg.IsPositive() {
				continue
			}
			r.qty2 = minDec(need, have2)
			r.qty = dec.Qty(dec.Div(r.qty2, avg))
			if r.qty2.Equal(have2) || r.qty.GreaterThan(bq) {
				r.qty = bq
			}
			need = need.Sub(r.qty2)
		} else {
			r.qty = minDec(need, bq)
			if item.Dual() {
				r.qty2 = dec.Qty(r.qty.Mul(avg))
				if r.qty.Equal(bq) || r.qty2.GreaterThan(bq2) {
					r.qty2 = bq2
				}
			}
			need = need.Sub(r.qty)
		}
		r.enteredQty = r.qty
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if need.IsPositive() {
		unit := item.BaseUomCode
		if probe.ViaSecondary {
			unit = "in its second unit"
		}
		return nil, shortage(item, need, unit)
	}
	if len(out) == 1 {
		out[0].enteredQty, out[0].enteredUom = l.Qty, uomID
	}
	return out, nil
}

type resolvedOutput struct {
	rowID      uuid.UUID
	line       OutputLine
	item       *inventory.Item
	uomID      uuid.UUID
	lotID      uuid.UUID
	qty, qty2  dec.Decimal
	weight     dec.Decimal // kg
	basis      dec.Decimal // allocation weight
	bears      bool        // takes a share of the cost
	share      dec.Decimal
	lossRole   string
	reasonCode *uuid.UUID
}

func (o resolvedOutput) stock() bool { return !o.line.IsWaste }

// TransformTx is the transformation engine. Everything that turns stock into other stock goes
// through it: assembly, unpack, break bulk, grading, mixing, repacking, work-order output and
// subcontract receipts.
//
//	total cost = cost of the inputs (from their cost pools) + capitalised charges
//
// The total is split over the outputs with the chosen allocation method using the largest-remainder
// method, so the shares always add up to the total exactly. Waste takes no cost unless the line says
// so. The journal is Dr Inventory per output, Dr loss accounts, Cr Inventory per input, Cr the
// account of each charge.
func TransformTx(ctx context.Context, tx pgx.Tx, in TransformInput) (Result, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return Result{}, tenancy.ErrNoIdentity
	}
	prefix, ok := docPrefix[in.Kind]
	if !ok {
		return Result{}, apperr.Validation("bad_kind", "unknown transformation kind %q", in.Kind)
	}
	if in.AllocMethod == "" {
		in.AllocMethod = AllocQty
	}
	switch in.AllocMethod {
	case AllocQty, AllocWeight, AllocSalesValue, AllocManual:
	default:
		return Result{}, apperr.Validation("bad_alloc_method", "unknown allocation method %q", in.AllocMethod)
	}
	if in.CompanyID == uuid.Nil || in.WarehouseID == uuid.Nil {
		return Result{}, apperr.Validation("warehouse_required", "a company and a warehouse are required")
	}
	if len(in.Outputs) == 0 {
		return Result{}, apperr.Validation("no_outputs", "a transformation needs at least one output")
	}
	date := dateOrToday(in.Date)
	uoms := uomCache{}

	var ins []resolvedInput
	for _, l := range in.Inputs {
		rs, err := resolveInput(ctx, tx, in.CompanyID, in.WarehouseID, date, l)
		if err != nil {
			return Result{}, err
		}
		ins = append(ins, rs...)
	}

	tid := ids.New()
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, "mfg.transformation."+in.Kind, prefix)
	if err != nil {
		return Result{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO mfg.transformations (id, tenant_id, company_id, doc_no, doc_date, kind, bom_id, warehouse_id, alloc_method, status,
			work_order_id, ref_transformation_id, notes, posted_at, posted_by, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'posted', $10, $11, $12, now(), $13, $13, $13)`,
		tid, id.TenantID, in.CompanyID, docNo, date, in.Kind, nullUUID(in.BomID), in.WarehouseID, in.AllocMethod,
		nullUUID(in.WorkOrderID), nullUUID(in.RefTransformationID), nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
		return Result{}, fmt.Errorf("mfg: insert transformation: %w", err)
	}

	// 1. Consume the inputs at their pool cost.
	moves := make([]inventory.Move, len(ins))
	for i := range ins {
		ins[i].rowID = ids.New()
		moves[i] = inventory.Move{Date: date, ItemID: ins[i].item.ID, LotID: ins[i].lotID, WarehouseID: in.WarehouseID, State: ins[i].state,
			Qty: ins[i].qty.Neg(), Qty2: ins[i].qty2.Neg(), MoveType: "consume", SourceType: SourceType, SourceID: tid, SourceLineID: ins[i].rowID}
	}
	posted, err := inventory.Post(ctx, tx, in.CompanyID, moves)
	if err != nil {
		return Result{}, err
	}
	inputCost, inputWeight := dec.Zero, dec.Zero
	for i := range ins {
		ins[i].cost, ins[i].unitCost = posted[i].Cost(), posted[i].UnitCost
		inputCost = inputCost.Add(ins[i].cost)
		w, err := uoms.weightKg(ctx, tx, ins[i].item, ins[i].qty, ins[i].qty2)
		if err != nil {
			return Result{}, err
		}
		inputWeight = inputWeight.Add(w)
		if _, err := tx.Exec(ctx, `
			INSERT INTO mfg.transformation_inputs (id, tenant_id, transformation_id, line_no, item_id, lot_id, entered_qty, entered_uom_id, qty, qty2, unit_cost, cost_total)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			ins[i].rowID, id.TenantID, tid, i+1, ins[i].item.ID, ins[i].lotID, ins[i].enteredQty, ins[i].enteredUom, ins[i].qty, ins[i].qty2, ins[i].unitCost, ins[i].cost); err != nil {
			return Result{}, fmt.Errorf("mfg: insert input: %w", err)
		}
	}

	// 2. Charges.
	capCharges, lossCharges := dec.Zero, dec.Zero
	charges := make([]ChargeLine, 0, len(in.Charges))
	for _, c := range in.Charges {
		c.Amount = dec.Money(c.Amount)
		if c.Amount.IsNegative() {
			return Result{}, apperr.Validation("bad_amount", "charges cannot be negative")
		}
		if c.Amount.IsZero() {
			continue
		}
		if c.Type == "" {
			c.Type = "labor"
		}
		if !chargeTypes[c.Type] {
			return Result{}, apperr.Validation("bad_charge_type", "unknown charge type %q", c.Type)
		}
		if c.CreditRole == "" && c.CreditAccountCode == "" {
			c.CreditRole = acct.RoleWagesPayable
		}
		if c.CreditRole == acct.RoleAP && c.PartyID == uuid.Nil {
			return Result{}, apperr.Validation("party_required", "a charge on credit needs the vendor it is owed to")
		}
		if c.ToLoss {
			if c.LossRole == "" {
				c.LossRole = acct.RoleLossWaste
			}
			lossCharges = lossCharges.Add(c.Amount)
		} else {
			capCharges = capCharges.Add(c.Amount)
		}
		charges = append(charges, c)
	}
	total := inputCost.Add(capCharges)

	// 3. Outputs: units, weights, allocation basis.
	outs := make([]resolvedOutput, len(in.Outputs))
	wasteWeight := dec.Zero
	var weights []dec.Decimal
	var bearing, fixed []int
	for i, l := range in.Outputs {
		o := resolvedOutput{rowID: ids.New(), line: l, lossRole: acct.RoleLossWaste}
		if !l.Qty.IsPositive() {
			return Result{}, apperr.Validation("bad_qty", "quantities must be greater than zero")
		}
		if l.ReasonCode != "" {
			var rid uuid.UUID
			err := tx.QueryRow(ctx, `SELECT id, account_role FROM inventory.reason_codes WHERE company_id = $1 AND code = $2`, in.CompanyID, l.ReasonCode).Scan(&rid, &o.lossRole)
			if err == pgx.ErrNoRows {
				return Result{}, apperr.Validation("reason_not_found", "reason %q does not exist", l.ReasonCode)
			}
			if err != nil {
				return Result{}, err
			}
			o.reasonCode = &rid
		}
		if l.ItemID == uuid.Nil {
			if !l.IsWaste {
				return Result{}, apperr.Validation("item_required", "an output needs an item unless it is waste")
			}
			if l.Uom == "" {
				return Result{}, apperr.Validation("uom_required", "waste without an item needs a unit")
			}
			if o.uomID, err = inventory.UomID(ctx, tx, l.Uom); err != nil {
				return Result{}, err
			}
			u, err := uoms.get(ctx, tx, o.uomID)
			if err != nil {
				return Result{}, err
			}
			o.qty = dec.Qty(l.Qty)
			if u.category == "weight" {
				o.weight = l.Qty.Mul(u.factor)
			}
		} else {
			item, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return Result{}, err
			}
			if !item.Stocked() {
				return Result{}, apperr.Validation("not_stocked", "item %s does not hold stock", item.Name)
			}
			o.item, o.uomID, o.lotID = &item, item.BaseUomID, l.LotID
			if l.Uom != "" {
				if o.uomID, err = inventory.UomID(ctx, tx, l.Uom); err != nil {
					return Result{}, err
				}
			}
			avg, err := inventory.LotAvg(ctx, tx, item, l.LotID)
			if err != nil {
				return Result{}, err
			}
			conv, err := inventory.ToBase(ctx, tx, item, avg, l.Qty, o.uomID)
			if err != nil {
				return Result{}, err
			}
			o.qty, o.qty2 = conv.Qty, conv.Qty2
			if item.Dual() && l.Qty2.IsPositive() {
				o.qty2 = dec.Qty(l.Qty2)
			}
			if !o.qty.IsPositive() {
				return Result{}, apperr.Validation("bad_qty", "quantities must be greater than zero")
			}
			if o.weight, err = uoms.weightKg(ctx, tx, item, o.qty, o.qty2); err != nil {
				return Result{}, err
			}
		}
		if l.IsWaste {
			wasteWeight = wasteWeight.Add(o.weight)
		}
		o.bears = !l.IsWaste || l.WasteAbsorbsCost
		if o.bears && l.FixedCost != nil && !l.IsWaste {
			if l.FixedCost.IsNegative() {
				return Result{}, apperr.Validation("bad_amount", "a fixed output value cannot be negative")
			}
			o.basis = dec.Money(*l.FixedCost)
			fixed = append(fixed, i)
		} else if o.bears {
			switch in.AllocMethod {
			case AllocQty:
				o.basis = o.qty
			case AllocWeight:
				o.basis = o.weight
				if !o.basis.IsPositive() {
					o.basis = l.AllocBasis
				}
			case AllocSalesValue:
				price := l.AllocBasis
				if !price.IsPositive() && o.item != nil {
					price = o.item.SalePrice
				}
				o.basis = o.qty.Mul(price)
			case AllocManual:
				o.basis = l.AllocBasis
			}
			if o.basis.IsNegative() {
				return Result{}, apperr.Validation("bad_alloc_basis", "the allocation basis cannot be negative")
			}
			weights = append(weights, o.basis)
			bearing = append(bearing, i)
		}
		outs[i] = o
	}
	sumW := dec.Zero
	for _, w := range weights {
		sumW = sumW.Add(w)
	}
	if len(bearing) > 0 && !sumW.IsPositive() && in.AllocMethod != AllocQty {
		return Result{}, apperr.Validation("alloc_basis_required", "allocation by %s needs a weight, price or percentage on the output lines", in.AllocMethod)
	}

	// 4. Split the total. An optional loss bucket (unpack labor) takes its share too.
	lossShare := dec.Zero
	lossRole := in.LossRole
	if lossRole == "" {
		lossRole = acct.RoleLossWaste
	}
	// Outputs with a fixed value (by-products) take it first, never more than what is left.
	rest := total
	for _, i := range fixed {
		v := outs[i].basis
		if v.GreaterThan(rest) {
			v = rest
		}
		outs[i].share = v
		rest = rest.Sub(v)
	}
	switch {
	case len(bearing) == 0:
		lossShare = rest // only waste (and fixed-value outputs) came out: the rest is a loss
	default:
		w := weights
		if in.LossBasis.IsPositive() {
			w = append(append([]dec.Decimal{}, weights...), in.LossBasis)
		}
		shares := dec.Allocate(rest, w)
		for k, i := range bearing {
			outs[i].share = shares[k]
		}
		if in.LossBasis.IsPositive() {
			lossShare = shares[len(shares)-1]
		}
	}

	// 4b. Standard costing: the good outputs of the standard item are valued at standard; what their
	// actual share was above (or below) that is the variance.
	variance := dec.Zero
	varianceRole := roleProductionVariance
	if sc := in.Standard; sc != nil && sc.UnitCost.IsPositive() {
		if sc.Role != "" {
			varianceRole = sc.Role
		}
		for i := range outs {
			o := &outs[i]
			if !o.stock() || o.item.ID != sc.ItemID {
				continue
			}
			std := dec.Money(sc.UnitCost.Mul(o.qty))
			variance = variance.Add(o.share.Sub(std))
			o.share = std
		}
	}

	// 5. Produce the outputs at their share.
	var prodMoves []inventory.Move
	outputCost, wasteCost := dec.Zero, dec.Zero
	for i := range outs {
		o := &outs[i]
		if !o.stock() {
			wasteCost = wasteCost.Add(o.share)
			continue
		}
		outputCost = outputCost.Add(o.share)
		if o.item.Tracking == "lot" && o.lotID == uuid.Nil {
			avg := dec.Zero
			if o.item.Dual() {
				avg = dec.Cost(dec.Div(o.qty2, o.qty))
			}
			expiry := o.line.ExpiryDate
			if expiry == nil {
				// Made today: the batch keeps for the item's shelf life (bakery, X4).
				if expiry, err = inventory.DefaultExpiry(ctx, tx, *o.item, in.Date); err != nil {
					return Result{}, err
				}
			}
			if o.lotID, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: in.CompanyID, ItemID: o.item.ID, LotNo: o.line.LotNo,
				SourceType: SourceType, SourceID: tid, ExpiryDate: expiry, AvgQty2PerQty: avg}); err != nil {
				return Result{}, err
			}
		}
		v := o.share
		state := inventory.StateAvailable
		if in.QCItemID != uuid.Nil && o.item.ID == in.QCItemID {
			state = inventory.StateQC
		}
		prodMoves = append(prodMoves, inventory.Move{Date: date, ItemID: o.item.ID, LotID: o.lotID, WarehouseID: in.WarehouseID, State: state,
			Qty: o.qty, Qty2: o.qty2, Value: &v, MoveType: "produce", SourceType: SourceType, SourceID: tid, SourceLineID: o.rowID})
	}
	if _, err := inventory.Post(ctx, tx, in.CompanyID, prodMoves); err != nil {
		return Result{}, err
	}
	for i, o := range outs {
		unit := dec.Zero
		if o.stock() {
			unit = dec.Cost(dec.Div(o.share, o.qty))
			if o.item.Dual() {
				if err := refreshLotAvg(ctx, tx, o.lotID); err != nil {
					return Result{}, err
				}
			}
		}
		var itemID *uuid.UUID
		if o.item != nil {
			itemID = &o.item.ID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO mfg.transformation_outputs (id, tenant_id, transformation_id, line_no, item_id, lot_id, entered_qty, entered_uom_id, qty, qty2,
				is_waste, waste_absorbs_cost, alloc_basis, unit_cost, cost_total, reason_code_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
			o.rowID, id.TenantID, tid, i+1, itemID, o.lotID, o.line.Qty, o.uomID, o.qty, o.qty2,
			o.line.IsWaste, o.line.WasteAbsorbsCost, dec.Qty(o.basis), unit, o.share, o.reasonCode); err != nil {
			return Result{}, fmt.Errorf("mfg: insert output: %w", err)
		}
	}

	// 6. Lot genealogy: which input went into which output, with the cost it carried.
	stockShares := dec.Zero
	for _, o := range outs {
		if o.stock() {
			stockShares = stockShares.Add(o.share)
		}
	}
	nStock := 0
	for _, o := range outs {
		if o.stock() {
			nStock++
		}
	}
	for _, o := range outs {
		if !o.stock() || len(ins) == 0 {
			continue
		}
		w := make([]dec.Decimal, 0, len(ins)+1)
		for _, r := range ins {
			w = append(w, r.cost)
		}
		w = append(w, capCharges)
		parts := dec.Allocate(o.share, w)
		frac := dec.Div(dec.I(1), dec.I(int64(nStock)))
		if stockShares.IsPositive() {
			frac = dec.Div(o.share, stockShares)
		}
		for k, r := range ins {
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.lot_genealogy (id, tenant_id, company_id, parent_lot_id, parent_item_id, child_lot_id, child_item_id, transformation_id, qty, qty2, cost)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
				ids.New(), id.TenantID, in.CompanyID, r.lotID, r.item.ID, o.lotID, o.item.ID, tid,
				dec.Qty(r.qty.Mul(frac)), dec.Qty(r.qty2.Mul(frac)), parts[k]); err != nil {
				return Result{}, fmt.Errorf("mfg: insert genealogy: %w", err)
			}
		}
	}

	// 7. Journal.
	var lines []acct.Line
	for _, o := range outs {
		switch {
		case o.stock():
			lines = append(lines, acct.Dr(acct.RoleInventory, o.share).WithItem(o.item.ID, o.item.CategoryID))
		case o.share.IsPositive():
			lines = append(lines, acct.Dr(o.lossRole, o.share).WithMemo("Waste"))
		}
	}
	lines = append(lines, acct.Dr(lossRole, lossShare))
	switch {
	case variance.IsPositive():
		lines = append(lines, acct.Dr(varianceRole, variance).WithMemo("Production variance (actual above standard)"))
	case variance.IsNegative():
		lines = append(lines, acct.Cr(varianceRole, variance.Neg()).WithMemo("Production variance (actual below standard)"))
	}
	for _, r := range ins {
		lines = append(lines, acct.Cr(acct.RoleInventory, r.cost).WithItem(r.item.ID, r.item.CategoryID))
	}
	for i, c := range charges {
		if c.ToLoss {
			lines = append(lines, acct.Dr(c.LossRole, c.Amount).WithMemo(c.Description))
		}
		cr := acct.Line{Role: c.CreditRole, AccountCode: c.CreditAccountCode, Credit: c.Amount, PartyID: c.PartyID, Memo: c.Description}
		if c.CreditAccountCode != "" {
			cr.Role = ""
		}
		lines = append(lines, cr)
		var accountID *uuid.UUID
		if c.CreditAccountCode != "" {
			aid, err := acct.AccountByCode(ctx, tx, in.CompanyID, c.CreditAccountCode)
			if err != nil {
				return Result{}, err
			}
			accountID = &aid
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO mfg.transformation_charges (id, tenant_id, transformation_id, line_no, charge_type, description, amount, credit_role, credit_account_id, party_id, to_loss, loss_role)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			ids.New(), id.TenantID, tid, i+1, c.Type, nullStr(c.Description), c.Amount, nullStr(c.CreditRole), accountID, nullUUID(c.PartyID), c.ToLoss, nullStr(c.LossRole)); err != nil {
			return Result{}, fmt.Errorf("mfg: insert charge: %w", err)
		}
	}
	journalID, err := acct.Post(ctx, tx, acct.Journal{CompanyID: in.CompanyID, Date: date, SourceType: SourceType, SourceID: tid,
		Memo: fmt.Sprintf("%s %s", kindLabel[in.Kind], docNo), Lines: lines})
	if err != nil {
		return Result{}, err
	}
	// A charge on credit (a subcontractor's fee) is also a bill in the vendor's ledger.
	for _, c := range charges {
		if c.CreditRole != acct.RoleAP {
			continue
		}
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{CompanyID: in.CompanyID, PartyID: c.PartyID, Side: acct.SideAP, Date: date,
			SourceType: SourceType, SourceID: tid, DocNo: docNo, Description: c.Description, Credit: c.Amount, JournalID: journalID}); err != nil {
			return Result{}, err
		}
		if _, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{CompanyID: in.CompanyID, PartyID: c.PartyID, Side: acct.SideAP,
			SourceType: SourceType, SourceID: tid, DocNo: docNo, Date: date, DueDate: date, Amount: c.Amount}); err != nil {
			return Result{}, err
		}
	}

	// 8. Totals and yield.
	yield := dec.I(100)
	if inputWeight.IsPositive() {
		yield = dec.Div(inputWeight.Sub(wasteWeight), inputWeight).Mul(dec.I(100)).Round(4)
	}
	lossCost := lossShare.Add(lossCharges)
	if _, err := tx.Exec(ctx, `
		UPDATE mfg.transformations SET input_cost = $2, charge_cost = $3, output_cost = $4, waste_cost = $5, loss_cost = $6, yield_pct = $7, journal_id = $8,
			variance = $9
		WHERE id = $1`, tid, inputCost, capCharges.Add(lossCharges), outputCost, wasteCost, lossCost, yield, nullUUID(journalID), variance); err != nil {
		return Result{}, err
	}

	res := Result{ID: tid, DocNo: docNo, Kind: in.Kind, JournalID: journalID, InputCost: inputCost, ChargeCost: capCharges.Add(lossCharges),
		OutputCost: outputCost, WasteCost: wasteCost, LossCost: lossCost, Variance: variance, YieldPct: yield}
	for _, r := range ins {
		res.Inputs = append(res.Inputs, ResultInput{ItemID: r.item.ID, LotID: r.lotID, Qty: r.qty, Qty2: r.qty2, UnitCost: r.unitCost, Cost: r.cost})
	}
	for _, o := range outs {
		ro := ResultOutput{LotID: o.lotID, Qty: o.qty, Qty2: o.qty2, IsWaste: o.line.IsWaste, Cost: o.share}
		if o.item != nil {
			ro.ItemID = o.item.ID
		}
		if o.stock() {
			ro.UnitCost = dec.Cost(dec.Div(o.share, o.qty))
		}
		res.Outputs = append(res.Outputs, ro)
	}
	if err := record(ctx, tx, "mfg.transformation", tid, audit.ActionPost, nil, res, "mfg.transformation.posted"); err != nil {
		return Result{}, err
	}
	return res, nil
}

// refreshLotAvg sets a dual-unit lot's average secondary quantity per base unit to what is actually
// in stock in it. Nothing changes for an empty lot or no lot.
func refreshLotAvg(ctx context.Context, tx pgx.Tx, lotID uuid.UUID) error {
	if lotID == uuid.Nil {
		return nil
	}
	_, err := tx.Exec(ctx, `
		UPDATE inventory.lots l SET avg_qty2_per_qty = coalesce((
			SELECT round(sum(b.qty2) / sum(b.qty), 10) FROM inventory.stock_balances b
			WHERE b.lot_id = l.id AND b.item_id = l.item_id HAVING sum(b.qty) > 0 AND sum(b.qty2) > 0), l.avg_qty2_per_qty)
		WHERE l.id = $1`, lotID)
	return err
}

var kindLabel = map[string]string{
	KindAssemble: "Assembly", KindDisassemble: "Unpack", KindBreakBulk: "Break bulk", KindMix: "Mix",
	KindRepack: "Repack", KindWorkOrder: "Production", KindSubcontract: "Subcontract receipt",
}
