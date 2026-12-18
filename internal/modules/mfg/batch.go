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

// Process batches (ADR-0055). A formula is a making recipe that may also list by-products (what else comes out)
// and the strength an ingredient's quantity is quoted at. A batch is an assembly of it: the ingredients are issued
// for the batch size, what was really made is recorded (yield = made ÷ batch size), the by-products come into
// stock, and an ingredient with a strength is taken by the strength of the lot used.

// byproductValue is the fixed value of q of a by-product line, by the recipe's method.
func byproductValue(ctx context.Context, tx pgx.Tx, bom Bom, l BomLine, item inventory.Item, q dec.Decimal) (dec.Decimal, error) {
	switch bom.ByproductMethod {
	case ByproductNRV:
		conv, err := inventory.ToBase(ctx, tx, item, item.StdQty2PerQty, q, l.UomID)
		if err != nil {
			return dec.Zero, err
		}
		return dec.Money(conv.Qty.Mul(item.SalePrice)), nil
	case ByproductManual:
		return dec.Money(q.Mul(l.ByproductValue)), nil
	}
	return dec.Zero, nil
}

// batchOutputs are the by-product outputs of a batch of a making recipe, and how the batch cost is split: by
// quantity (the product takes what the by-products' fixed values leave), or by sales value when the recipe's
// by-products are co-products (method share).
func batchOutputs(ctx context.Context, tx pgx.Tx, bom Bom, ratio dec.Decimal, given []ByproductQty) ([]OutputLine, string, error) {
	actual := map[uuid.UUID]dec.Decimal{}
	for _, g := range given {
		if g.Qty.IsNegative() {
			return nil, "", apperr.Validation("bad_qty", "a by-product quantity cannot be negative")
		}
		actual[g.ItemID] = g.Qty
	}
	alloc := AllocQty
	var out []OutputLine
	for _, l := range bom.Byproducts {
		q := dec.Qty(l.Qty.Mul(ratio))
		if a, ok := actual[l.ItemID]; ok {
			q = a
		}
		if !q.IsPositive() {
			continue
		}
		item, err := inventory.GetItem(ctx, tx, l.ItemID)
		if err != nil {
			return nil, "", err
		}
		o := OutputLine{ItemID: l.ItemID, Qty: q, Uom: l.UomCode}
		if bom.ByproductMethod == ByproductShare {
			if !item.SalePrice.IsPositive() {
				return nil, "", apperr.Validation("no_sale_price", "%s shares the batch cost by sales value: give it a sale price", item.Name)
			}
			alloc = AllocSalesValue
		} else {
			v, err := byproductValue(ctx, tx, bom, l, item, q)
			if err != nil {
				return nil, "", err
			}
			o.FixedCost = &v
		}
		out = append(out, o)
	}
	if alloc == AllocSalesValue {
		main, err := inventory.GetItem(ctx, tx, bom.ItemID)
		if err != nil {
			return nil, "", err
		}
		if !main.SalePrice.IsPositive() {
			return nil, "", apperr.Validation("no_sale_price", "%s shares the batch cost by sales value: give it a sale price", main.Name)
		}
	}
	return out, alloc, nil
}

// potency is how much of an ingredient with a strength a batch takes, and from which lot.
type potency struct {
	Need       dec.Decimal
	LotID      uuid.UUID
	LotNo      string
	LotPotency dec.Decimal
}

// potencyNeed turns the need at the recipe's strength into the need at the strength of the lot used: the lot
// picked for the ingredient, or the first one to expire that has stock. A lot with no strength recorded is taken
// at the recipe's strength.
// ponytail: one lot's strength per ingredient per batch; when a batch spans lots of different strengths, split it
// (or pick lots with quantities and adjust by hand). Per-lot adjustment needs the allocation to run here.
func potencyNeed(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID, l BomLine, need dec.Decimal, given []ComponentLot) (potency, error) {
	p := potency{Need: need}
	var err error
	if len(given) > 0 {
		p.LotID = given[0].LotID
		err = tx.QueryRow(ctx, `SELECT lot_no, coalesce((attributes->>'potency_pct')::numeric, 0) FROM inventory.lots WHERE id = $1 AND item_id = $2`,
			p.LotID, l.ItemID).Scan(&p.LotNo, &p.LotPotency)
	} else {
		err = tx.QueryRow(ctx, `
			SELECT lt.id, lt.lot_no, coalesce((lt.attributes->>'potency_pct')::numeric, 0)
			FROM inventory.stock_balances b JOIN inventory.lots lt ON lt.id = b.lot_id
			WHERE b.company_id = $1 AND b.item_id = $2 AND b.warehouse_id = $3 AND b.state = 'available' AND b.qty > 0 AND lt.status = 'ok'
			ORDER BY lt.expiry_date NULLS LAST, lt.created_at, lt.id LIMIT 1`, companyID, l.ItemID, warehouseID).Scan(&p.LotID, &p.LotNo, &p.LotPotency)
	}
	if err == pgx.ErrNoRows {
		return potency{Need: need}, nil // no lot to go by: the ordinary allocation reports what is missing
	}
	if err != nil {
		return p, err
	}
	if p.LotPotency.IsPositive() {
		p.Need = dec.Qty(dec.Div(need.Mul(l.PotencyPct), p.LotPotency))
	}
	return p, nil
}

// BatchPlanInput asks what a batch of an item takes.
type BatchPlanInput struct {
	CompanyID     uuid.UUID      `json:"-"`
	WarehouseID   uuid.UUID      `json:"warehouse_id"`
	Date          time.Time      `json:"date"`
	ItemID        uuid.UUID      `json:"item_id"`
	Qty           dec.Decimal    `json:"qty"`
	ComponentLots []ComponentLot `json:"component_lots"`
}

// BatchPlanLine is one ingredient of the batch.
type BatchPlanLine struct {
	ItemID uuid.UUID `json:"item_id"`
	Code   string    `json:"code"`
	Name   string    `json:"name"`
	Uom    string    `json:"uom"`
	// Standard is the need at the recipe's strength; Need is what the batch takes from the lot used.
	Standard   dec.Decimal `json:"standard"`
	Need       dec.Decimal `json:"need"`
	OnHand     dec.Decimal `json:"on_hand"`
	Short      dec.Decimal `json:"short"`
	PotencyPct dec.Decimal `json:"potency_pct"`
	LotID      *uuid.UUID  `json:"lot_id"`
	LotNo      string      `json:"lot_no"`
	LotPotency dec.Decimal `json:"lot_potency_pct"`
}

// BatchPlanByproduct is what also comes out, at the recipe's quantity.
type BatchPlanByproduct struct {
	ItemID uuid.UUID   `json:"item_id"`
	Code   string      `json:"code"`
	Name   string      `json:"name"`
	Uom    string      `json:"uom"`
	Qty    dec.Decimal `json:"qty"`
}

// BatchPlan is a batch before it is made.
type BatchPlan struct {
	ItemID          uuid.UUID            `json:"item_id"`
	BomID           uuid.UUID            `json:"bom_id"`
	Version         int                  `json:"version"`
	Qty             dec.Decimal          `json:"qty"`
	ByproductMethod string               `json:"byproduct_method"`
	Lines           []BatchPlanLine      `json:"lines"`
	Byproducts      []BatchPlanByproduct `json:"byproducts"`
	Short           bool                 `json:"short"`
}

// PlanBatch works out the ingredients of a batch (by the strength of the lots it would use) against stock, and
// its by-products. Nothing is posted; POST /mfg/assemblies with the same item and quantity makes the batch.
func (s *Service) PlanBatch(ctx context.Context, in BatchPlanInput) (BatchPlan, error) {
	var out BatchPlan
	if !in.Qty.IsPositive() {
		return out, apperr.Validation("bad_qty", "the batch size must be greater than zero")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		wh, err := bakeWarehouse(ctx, tx, in.CompanyID, in.WarehouseID)
		if err != nil {
			return err
		}
		bom, err := bomOn(ctx, tx, in.CompanyID, in.ItemID, dateOrToday(in.Date), false)
		if err != nil {
			return err
		}
		out = BatchPlan{ItemID: bom.ItemID, BomID: bom.ID, Version: bom.Version, Qty: in.Qty, ByproductMethod: bom.ByproductMethod,
			Lines: []BatchPlanLine{}, Byproducts: []BatchPlanByproduct{}}
		lots := map[uuid.UUID][]ComponentLot{}
		for _, c := range in.ComponentLots {
			lots[c.ItemID] = append(lots[c.ItemID], c)
		}
		ratio := dec.Div(in.Qty, bom.OutputQty)
		for _, l := range bom.Lines {
			std := dec.Qty(l.Qty.Mul(ratio).Mul(dec.I(100).Add(l.ScrapPct)).Div(dec.I(100)))
			row := BatchPlanLine{ItemID: l.ItemID, Code: l.ItemCode, Name: l.ItemName, Uom: l.UomCode, Standard: std, Need: std, PotencyPct: l.PotencyPct}
			if l.PotencyPct.IsPositive() {
				p, err := potencyNeed(ctx, tx, in.CompanyID, wh, l, std, lots[l.ItemID])
				if err != nil {
					return err
				}
				row.Need, row.LotNo, row.LotPotency = p.Need, p.LotNo, p.LotPotency
				if p.LotID != uuid.Nil {
					row.LotID = &p.LotID
				}
			}
			item, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return err
			}
			conv, err := inventory.ToBase(ctx, tx, item, item.StdQty2PerQty, row.Need, l.UomID)
			if err != nil {
				return err
			}
			onHand, err := inventory.OnHand(ctx, tx, in.CompanyID, l.ItemID, wh, inventory.StateAvailable)
			if err != nil {
				return err
			}
			// Stock is shown in the line's unit, like the need.
			row.OnHand = onHand
			if conv.Qty.IsPositive() {
				row.OnHand = dec.Qty(dec.Div(onHand.Mul(row.Need), conv.Qty))
			}
			if row.Need.GreaterThan(row.OnHand) {
				row.Short = dec.Qty(row.Need.Sub(row.OnHand))
				out.Short = true
			}
			out.Lines = append(out.Lines, row)
		}
		for _, l := range bom.Byproducts {
			out.Byproducts = append(out.Byproducts, BatchPlanByproduct{ItemID: l.ItemID, Code: l.ItemCode, Name: l.ItemName, Uom: l.UomCode, Qty: dec.Qty(l.Qty.Mul(ratio))})
		}
		return nil
	})
	return out, err
}
