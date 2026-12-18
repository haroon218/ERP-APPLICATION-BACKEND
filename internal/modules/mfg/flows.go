package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// ComponentLot picks a lot a component is taken from during an assembly. A component may be
// given several times, to take it from several lots:
//
//   - with Qty (in the component's base unit) the lot gives up to that much, in the order given,
//     until the recipe's need is met; picked quantities beyond the need are not consumed;
//   - without Qty the lot gives whatever the lots with a quantity do not cover (the old one-lot
//     form: one entry without Qty takes the whole need from that lot);
//   - what is still missing is taken first-expiring-first from the other lots.
type ComponentLot struct {
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"`
	Qty    dec.Decimal `json:"qty"`
}

// AssembleInput is the Quick Assembly screen: pick the product, enter the quantity.
type AssembleInput struct {
	CompanyID   uuid.UUID   `json:"-"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	Date        time.Time   `json:"date"`
	ItemID      uuid.UUID   `json:"item_id"`
	BomID       uuid.UUID   `json:"bom_id"` // default recipe of the item when empty
	Qty         dec.Decimal `json:"qty"`
	// Qty2 is the actual secondary quantity of a dual-unit product (e.g. the weighed total). Zero = standard.
	Qty2          dec.Decimal    `json:"qty2"`
	LotNo         string         `json:"lot_no"`
	ExpiryDate    *time.Time     `json:"expiry_date"`
	ComponentLots []ComponentLot `json:"component_lots"`
	ExtraCharges  []ChargeLine   `json:"extra_charges"`
	// AutoSubAssemble first assembles any component that is itself a kit and is short in stock.
	AutoSubAssemble bool   `json:"auto_sub_assemble"`
	Notes           string `json:"notes"`
	// ActualQty is what the batch really gave (process batches, ADR-0055). Zero = Qty. The ingredients and
	// the recipe charges are for Qty, the batch size; the yield is ActualQty ÷ Qty.
	ActualQty dec.Decimal `json:"actual_qty"`
	// Byproducts gives the weighed quantity of by-products, in the unit of their recipe line. One not listed
	// comes out at the recipe quantity; zero leaves it out.
	Byproducts []ByproductQty `json:"byproducts"`
}

// ByproductQty is the actual quantity of one by-product of a batch.
type ByproductQty struct {
	ItemID uuid.UUID   `json:"item_id"`
	Qty    dec.Decimal `json:"qty"`
}

// Assemble consumes the components of a recipe and produces the product. The cost of the product is
// the cost of the components plus the recipe's charges.
func (s *Service) Assemble(ctx context.Context, in AssembleInput) (Result, error) {
	var out Result
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = AssembleTx(ctx, tx, in)
		return err
	})
	return out, err
}

// AssembleTx is Assemble inside the caller's transaction.
func AssembleTx(ctx context.Context, tx pgx.Tx, in AssembleInput) (Result, error) {
	return assembleTx(ctx, tx, in, 0)
}

func assembleTx(ctx context.Context, tx pgx.Tx, in AssembleInput, depth int) (Result, error) {
	if !in.Qty.IsPositive() || in.ActualQty.IsNegative() {
		return Result{}, apperr.Validation("bad_qty", "the quantity to assemble must be greater than zero")
	}
	made := in.Qty
	if in.ActualQty.IsPositive() {
		made = in.ActualQty
	}
	if made.GreaterThan(in.Qty.Mul(dec.I(10))) {
		return Result{}, apperr.Validation("bad_qty", "what was made is more than ten times the batch size: check the quantities")
	}
	var bom Bom
	var err error
	if in.BomID != uuid.Nil {
		bom, err = loadBom(ctx, tx, in.BomID)
	} else {
		// The recipe version valid on the document date (ADR-0015).
		bom, err = bomOn(ctx, tx, in.CompanyID, in.ItemID, dateOrToday(in.Date), false)
	}
	if err != nil {
		return Result{}, err
	}
	if in.ItemID == uuid.Nil {
		in.ItemID = bom.ItemID
	}
	if bom.ItemID != in.ItemID {
		return Result{}, apperr.Validation("bom_mismatch", "the recipe belongs to another product")
	}
	if bom.Kind == "virtual" {
		return Result{}, apperr.Validation("virtual_combo", "a virtual combo holds no stock: its components are deducted when it is sold")
	}
	if bom.Kind == "disassembly" {
		return Result{}, apperr.Validation("bom_mismatch", "a disassembly recipe takes the item apart; it cannot assemble it")
	}
	ratio := dec.Div(in.Qty, bom.OutputQty)
	lots := map[uuid.UUID][]ComponentLot{}
	for _, c := range in.ComponentLots {
		if c.Qty.IsNegative() {
			return Result{}, apperr.Validation("bad_qty", "a component lot quantity cannot be negative")
		}
		lots[c.ItemID] = append(lots[c.ItemID], c)
	}
	inputs := make([]InputLine, 0, len(bom.Lines))
	for _, l := range bom.Lines {
		need := dec.Qty(l.Qty.Mul(ratio).Mul(dec.I(100).Add(l.ScrapPct)).Div(dec.I(100)))
		if in.AutoSubAssemble && depth < 5 {
			if err := subAssemble(ctx, tx, in, l, need, depth); err != nil {
				return Result{}, err
			}
		}
		if l.PotencyPct.IsPositive() {
			p, err := potencyNeed(ctx, tx, in.CompanyID, in.WarehouseID, l, need, lots[l.ItemID])
			if err != nil {
				return Result{}, err
			}
			need = p.Need
			if p.LotID != uuid.Nil && len(lots[l.ItemID]) == 0 {
				lots[l.ItemID] = []ComponentLot{{ItemID: l.ItemID, LotID: p.LotID}}
			}
		}
		// A short component with substitutes is completed from them, unless lots were picked for it.
		if len(lots[l.ItemID]) == 0 {
			takes, substituted, err := withSubstitutes(ctx, tx, in.CompanyID, in.WarehouseID, bom, l, need)
			if err != nil {
				return Result{}, err
			}
			if substituted {
				for _, t := range takes {
					inputs = append(inputs, InputLine{ItemID: t.line.ItemID, Qty: t.qty})
				}
				continue
			}
		}
		lines, err := componentInputs(ctx, tx, l, need, lots[l.ItemID])
		if err != nil {
			return Result{}, err
		}
		inputs = append(inputs, lines...)
	}
	charges := make([]ChargeLine, 0, len(bom.Charges)+len(in.ExtraCharges))
	for _, c := range bom.Charges {
		charges = append(charges, ChargeLine{Type: c.Type, Description: c.Description, Amount: dec.Money(c.AmountPerUnit.Mul(in.Qty)), CreditRole: c.CreditRole})
	}
	charges = append(charges, in.ExtraCharges...)
	outputs, alloc, err := batchOutputs(ctx, tx, bom, ratio, in.Byproducts)
	if err != nil {
		return Result{}, err
	}
	outputs = append([]OutputLine{{ItemID: in.ItemID, LotNo: in.LotNo, Qty: made, Qty2: in.Qty2, ExpiryDate: in.ExpiryDate}}, outputs...)
	res, err := TransformTx(ctx, tx, TransformInput{
		CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Date: in.Date, Kind: KindAssemble, BomID: bom.ID, AllocMethod: alloc,
		Inputs: inputs, Charges: charges, Notes: in.Notes, Outputs: outputs,
	})
	if err != nil {
		return res, err
	}
	// The batch size, and the yield against it when the actual output was given (ADR-0055).
	if in.ActualQty.IsPositive() {
		res.YieldPct = dec.Div(made, in.Qty).Mul(dec.I(100)).Round(4)
	}
	_, err = tx.Exec(ctx, `UPDATE mfg.transformations SET planned_qty = $2, yield_pct = $3 WHERE id = $1`, res.ID, in.Qty, res.YieldPct)
	return res, err
}

// componentInputs turns the need of one recipe line into input lines, taking the lots given for the
// component (see ComponentLot).
func componentInputs(ctx context.Context, tx pgx.Tx, l BomLine, need dec.Decimal, given []ComponentLot) ([]InputLine, error) {
	rest := uuid.Nil // the lot without a quantity: it covers what the others do not
	restGiven := false
	var withQty []ComponentLot
	for _, c := range given {
		switch {
		case c.Qty.IsPositive():
			withQty = append(withQty, c)
		case !restGiven:
			rest, restGiven = c.LotID, true
		}
	}
	if len(withQty) == 0 {
		return []InputLine{{ItemID: l.ItemID, LotID: rest, Qty: need, Uom: l.UomCode}}, nil
	}
	// Lot quantities are in the component's base unit: convert the recipe's need to it.
	comp, err := inventory.GetItem(ctx, tx, l.ItemID)
	if err != nil {
		return nil, err
	}
	conv, err := inventory.ToBase(ctx, tx, comp, comp.StdQty2PerQty, need, l.UomID)
	if err != nil {
		return nil, err
	}
	left := conv.Qty
	var out []InputLine
	for _, c := range withQty {
		if !left.IsPositive() {
			break
		}
		take := c.Qty
		if left.LessThan(take) {
			take = left
		}
		out = append(out, InputLine{ItemID: l.ItemID, LotID: c.LotID, Qty: take})
		left = left.Sub(take)
	}
	if left.IsPositive() {
		out = append(out, InputLine{ItemID: l.ItemID, LotID: rest, Qty: left})
	}
	return out, nil
}

// subAssemble makes the missing quantity of a component that has a recipe of its own.
func subAssemble(ctx context.Context, tx pgx.Tx, in AssembleInput, l BomLine, need dec.Decimal, depth int) error {
	var has bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM mfg.boms WHERE company_id = $1 AND item_id = $2 AND is_default AND is_active AND kind NOT IN ('virtual', 'disassembly'))`,
		in.CompanyID, l.ItemID).Scan(&has); err != nil || !has {
		return err
	}
	comp, err := inventory.GetItem(ctx, tx, l.ItemID)
	if err != nil {
		return err
	}
	conv, err := inventory.ToBase(ctx, tx, comp, comp.StdQty2PerQty, need, l.UomID)
	if err != nil {
		return err
	}
	have, err := inventory.OnHand(ctx, tx, in.CompanyID, l.ItemID, in.WarehouseID, inventory.StateAvailable)
	if err != nil {
		return err
	}
	if !have.LessThan(conv.Qty) {
		return nil
	}
	_, err = assembleTx(ctx, tx, AssembleInput{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Date: in.Date, ItemID: l.ItemID,
		Qty: conv.Qty.Sub(have), AutoSubAssemble: true, Notes: "Sub-assembly"}, depth+1)
	return err
}

// UnpackInput breaks a kit back into its components.
type UnpackInput struct {
	CompanyID   uuid.UUID   `json:"-"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	Date        time.Time   `json:"date"`
	ItemID      uuid.UUID   `json:"item_id"`
	LotID       uuid.UUID   `json:"lot_id"`
	Qty         dec.Decimal `json:"qty"`
	// LaborMode overrides the company setting unpack_labor: "loss" books the kit's labor share to
	// Loss on Unpack, "spread" adds it to the components.
	LaborMode string `json:"labor_mode"`
	Notes     string `json:"notes"`
}

// Unpack returns the components of a kit to stock. The proportions come from the assembly that made
// the kit; when there is none, from the recipe at the components' current cost.
func (s *Service) Unpack(ctx context.Context, in UnpackInput) (Result, error) {
	var out Result
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = UnpackTx(ctx, tx, in)
		return err
	})
	return out, err
}

// UnpackTx is Unpack inside the caller's transaction.
func UnpackTx(ctx context.Context, tx pgx.Tx, in UnpackInput) (Result, error) {
	if !in.Qty.IsPositive() {
		return Result{}, apperr.Validation("bad_qty", "the quantity to unpack must be greater than zero")
	}
	mode := in.LaborMode
	if mode == "" {
		settings, err := inventory.LoadSettings(ctx, tx, in.CompanyID)
		if err != nil {
			return Result{}, err
		}
		mode = settings.UnpackLabor
	}
	if mode != "loss" && mode != "spread" {
		return Result{}, apperr.Validation("bad_labor_mode", "labor mode must be loss or spread")
	}
	t := TransformInput{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Date: in.Date, Kind: KindDisassemble, AllocMethod: AllocManual,
		Inputs: []InputLine{{ItemID: in.ItemID, LotID: in.LotID, Qty: in.Qty}}, Notes: in.Notes, LossRole: acct.RoleLossUnpack}
	labor := dec.Zero

	var refID uuid.UUID
	var refQty, refCost, refTotal dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT t.id, o.qty, o.cost_total, t.output_cost
		FROM mfg.transformation_outputs o JOIN mfg.transformations t ON t.id = o.transformation_id
		WHERE t.company_id = $1 AND t.kind IN ('assemble', 'work_order') AND t.status = 'posted' AND o.item_id = $2 AND NOT o.is_waste
		  AND ($3 = '00000000-0000-0000-0000-000000000000'::uuid OR o.lot_id = $3)
		  AND EXISTS (SELECT 1 FROM mfg.transformation_inputs i WHERE i.transformation_id = t.id)
		  AND NOT EXISTS (SELECT 1 FROM mfg.transformation_charges c WHERE c.transformation_id = t.id AND c.credit_role = 'wip')
		ORDER BY t.doc_date DESC, t.id DESC LIMIT 1`, in.CompanyID, in.ItemID, in.LotID).Scan(&refID, &refQty, &refCost, &refTotal)
	switch {
	case err == nil:
		// Share of the assembly that belongs to this output, scaled to the quantity unpacked.
		f := dec.I(1)
		if refTotal.IsPositive() {
			f = dec.Div(refCost, refTotal)
		}
		scale := f.Mul(dec.Div(in.Qty, refQty))
		rows, err := tx.Query(ctx, `
			SELECT item_id, lot_id, sum(qty), sum(qty2), sum(cost_total) FROM mfg.transformation_inputs
			WHERE transformation_id = $1 GROUP BY item_id, lot_id ORDER BY min(line_no)`, refID)
		if err != nil {
			return Result{}, err
		}
		for rows.Next() {
			var o OutputLine
			var q, q2, cost dec.Decimal
			if err := rows.Scan(&o.ItemID, &o.LotID, &q, &q2, &cost); err != nil {
				rows.Close()
				return Result{}, err
			}
			o.Qty, o.Qty2, o.AllocBasis = dec.Qty(q.Mul(scale)), dec.Qty(q2.Mul(scale)), cost.Mul(f)
			t.Outputs = append(t.Outputs, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Result{}, err
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(amount), 0) FROM mfg.transformation_charges WHERE transformation_id = $1 AND NOT to_loss`, refID).Scan(&labor); err != nil {
			return Result{}, err
		}
		labor = labor.Mul(f)
		t.RefTransformationID = refID
	case err == pgx.ErrNoRows:
		bom, err := defaultBom(ctx, tx, in.CompanyID, in.ItemID)
		if err != nil {
			return Result{}, err
		}
		if bom.Kind == "virtual" {
			return Result{}, apperr.Validation("virtual_combo", "a virtual combo holds no stock, so there is nothing to unpack")
		}
		ratio := dec.Div(in.Qty, bom.OutputQty)
		for _, l := range bom.Lines {
			comp, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return Result{}, err
			}
			conv, err := inventory.ToBase(ctx, tx, comp, comp.StdQty2PerQty, l.Qty, l.UomID)
			if err != nil {
				return Result{}, err
			}
			cost, err := itemAvgCost(ctx, tx, in.CompanyID, l.ItemID)
			if err != nil {
				return Result{}, err
			}
			q := dec.Qty(conv.Qty.Mul(ratio))
			t.Outputs = append(t.Outputs, OutputLine{ItemID: l.ItemID, Qty: q, Qty2: dec.Qty(conv.Qty2.Mul(ratio)), AllocBasis: q.Mul(cost)})
		}
		for _, c := range bom.Charges {
			labor = labor.Add(c.AmountPerUnit.Mul(in.Qty))
		}
		t.BomID = bom.ID
	default:
		return Result{}, err
	}

	sum := dec.Zero
	for _, o := range t.Outputs {
		sum = sum.Add(o.AllocBasis)
	}
	if !sum.IsPositive() {
		t.AllocMethod = AllocQty // components without a known cost: split evenly by quantity
	} else if mode == "loss" {
		t.LossBasis = labor
	}
	return TransformTx(ctx, tx, t)
}

// BreakBulkInput sorts or breaks one bulk lot into several outputs plus waste.
type BreakBulkInput struct {
	CompanyID   uuid.UUID    `json:"-"`
	WarehouseID uuid.UUID    `json:"warehouse_id"`
	Date        time.Time    `json:"date"`
	Input       InputLine    `json:"input"`
	Outputs     []OutputLine `json:"outputs"`
	// AllocMethod: qty (count, default), weight, sales_value (grading) or manual.
	AllocMethod string       `json:"alloc_method"`
	Charges     []ChargeLine `json:"charges"`
	Notes       string       `json:"notes"`
}

// BreakBulk turns one input into many outputs. The full cost moves to the good outputs; waste is
// recorded with its quantity and shown in the yield.
func (s *Service) BreakBulk(ctx context.Context, in BreakBulkInput) (Result, error) {
	return s.Transform(ctx, TransformInput{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Date: in.Date, Kind: KindBreakBulk,
		AllocMethod: in.AllocMethod, Inputs: []InputLine{in.Input}, Outputs: in.Outputs, Charges: in.Charges, Notes: in.Notes})
}

// MixInput combines several inputs into one output.
type MixInput struct {
	CompanyID   uuid.UUID    `json:"-"`
	WarehouseID uuid.UUID    `json:"warehouse_id"`
	Date        time.Time    `json:"date"`
	Inputs      []InputLine  `json:"inputs"`
	Output      OutputLine   `json:"output"`
	Waste       []OutputLine `json:"waste"`
	Charges     []ChargeLine `json:"charges"`
	Notes       string       `json:"notes"`
}

// Mix blends several inputs into one output at their combined cost.
func (s *Service) Mix(ctx context.Context, in MixInput) (Result, error) {
	if len(in.Inputs) == 0 {
		return Result{}, apperr.Validation("no_inputs", "a mix needs at least one input")
	}
	outs := []OutputLine{in.Output}
	for _, w := range in.Waste {
		w.IsWaste = true
		outs = append(outs, w)
	}
	return s.Transform(ctx, TransformInput{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Date: in.Date, Kind: KindMix,
		AllocMethod: AllocQty, Inputs: in.Inputs, Outputs: outs, Charges: in.Charges, Notes: in.Notes})
}

// RepackInput packs stock into another form (30 kg of mix into 250 g packets).
type RepackInput struct {
	CompanyID   uuid.UUID    `json:"-"`
	WarehouseID uuid.UUID    `json:"warehouse_id"`
	Date        time.Time    `json:"date"`
	Inputs      []InputLine  `json:"inputs"`
	Outputs     []OutputLine `json:"outputs"`
	AllocMethod string       `json:"alloc_method"`
	Charges     []ChargeLine `json:"charges"`
	Notes       string       `json:"notes"`
}

// Repack consumes stock and packing material and produces packed stock.
func (s *Service) Repack(ctx context.Context, in RepackInput) (Result, error) {
	if len(in.Inputs) == 0 {
		return Result{}, apperr.Validation("no_inputs", "a repack needs at least one input")
	}
	return s.Transform(ctx, TransformInput{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Date: in.Date, Kind: KindRepack,
		AllocMethod: in.AllocMethod, Inputs: in.Inputs, Outputs: in.Outputs, Charges: in.Charges, Notes: in.Notes})
}
