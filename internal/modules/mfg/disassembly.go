package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// DisassembleInput takes a quantity of an item apart with its disassembly recipe (one in, many
// out: a carcass into cuts, a log into planks, a bale into grades).
type DisassembleInput struct {
	CompanyID   uuid.UUID    `json:"-"`
	WarehouseID uuid.UUID    `json:"warehouse_id"`
	Date        time.Time    `json:"date"`
	ItemID      uuid.UUID    `json:"item_id"`
	LotID       uuid.UUID    `json:"lot_id"`
	BomID       uuid.UUID    `json:"bom_id"` // the disassembly recipe valid on the date when empty
	Qty         dec.Decimal  `json:"qty"`
	Charges     []ChargeLine `json:"charges"`
	Notes       string       `json:"notes"`
}

// Disassemble posts a disassembly in one transaction.
func (s *Service) Disassemble(ctx context.Context, in DisassembleInput) (Result, error) {
	var out Result
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = DisassembleTx(ctx, tx, in)
		return err
	})
	return out, err
}

// DisassembleTx consumes the item and produces the outputs of its disassembly recipe, scaled to the
// quantity. The cost (the item's cost plus the recipe's and the extra charges) is split
// (ADR-0015):
//
//   - by-products first, by the recipe's byproduct_method: none (they take no cost),
//     net_realisable (quantity × their sale price) or manual (quantity × the fixed value on the
//     line), never more than the cost there is;
//   - the main outputs share the rest by relative sales value (quantity × sale price), or by
//     quantity when none of them has a sale price.
func DisassembleTx(ctx context.Context, tx pgx.Tx, in DisassembleInput) (Result, error) {
	if !in.Qty.IsPositive() {
		return Result{}, apperr.Validation("bad_qty", "the quantity to take apart must be greater than zero")
	}
	date := dateOrToday(in.Date)
	var bom Bom
	var err error
	if in.BomID != uuid.Nil {
		bom, err = loadBom(ctx, tx, in.BomID)
	} else {
		bom, err = bomOn(ctx, tx, in.CompanyID, in.ItemID, date, true)
	}
	if err != nil {
		return Result{}, err
	}
	if in.ItemID == uuid.Nil {
		in.ItemID = bom.ItemID
	}
	if bom.ItemID != in.ItemID || bom.Kind != "disassembly" {
		return Result{}, apperr.Validation("bom_mismatch", "the recipe is not a disassembly recipe of this item")
	}
	ratio := dec.Div(in.Qty, bom.OutputQty)
	t := TransformInput{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Date: date, Kind: KindDisassemble, BomID: bom.ID,
		AllocMethod: AllocSalesValue, Notes: in.Notes,
		Inputs: []InputLine{{ItemID: in.ItemID, LotID: in.LotID, Qty: in.Qty}}}
	priced := false
	for _, l := range bom.Lines {
		item, err := inventory.GetItem(ctx, tx, l.ItemID)
		if err != nil {
			return Result{}, err
		}
		q := dec.Qty(l.Qty.Mul(ratio))
		o := OutputLine{ItemID: l.ItemID, Qty: q, Uom: l.UomCode}
		if l.IsByproduct {
			v := dec.Zero
			switch bom.ByproductMethod {
			case ByproductNRV:
				conv, err := inventory.ToBase(ctx, tx, item, item.StdQty2PerQty, q, l.UomID)
				if err != nil {
					return Result{}, err
				}
				v = dec.Money(conv.Qty.Mul(item.SalePrice))
			case ByproductManual:
				v = dec.Money(q.Mul(l.ByproductValue))
			}
			o.FixedCost = &v
		} else if item.SalePrice.IsPositive() {
			priced = true
		}
		t.Outputs = append(t.Outputs, o)
	}
	if !priced {
		t.AllocMethod = AllocQty
	}
	for _, c := range bom.Charges {
		t.Charges = append(t.Charges, ChargeLine{Type: c.Type, Description: c.Description, Amount: dec.Money(c.AmountPerUnit.Mul(in.Qty)), CreditRole: c.CreditRole})
	}
	t.Charges = append(t.Charges, in.Charges...)
	return TransformTx(ctx, tx, t)
}
