package mfg

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// lineTake is what one recipe line takes from stock, in the item's base unit.
type lineTake struct {
	line BomLine
	qty  dec.Decimal
}

// withSubstitutes splits the need of a primary recipe line over the primary item and its
// substitutes (ADR-0015). need is in the line's unit, already scaled to the quantity made (ratio
// and scrap). When the primary has no substitutes or enough available stock in the warehouse, the
// second result is false and the caller takes the line as it always did.
//
// Otherwise the primary gives what it has; the shortfall is covered by the substitutes in line
// order, each at its own quantity for the share of the primary it replaces, and taken at its own
// cost (its cost pool). What the substitutes cannot cover falls back on the primary, so the
// posting reports the shortage as before.
func withSubstitutes(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID, b Bom, l BomLine, need dec.Decimal) ([]lineTake, bool, error) {
	subs := b.substitutesOf(l.ID)
	if len(subs) == 0 || !need.IsPositive() {
		return nil, false, nil
	}
	comp, err := inventory.GetItem(ctx, tx, l.ItemID)
	if err != nil {
		return nil, false, err
	}
	conv, err := inventory.ToBase(ctx, tx, comp, comp.StdQty2PerQty, need, l.UomID)
	if err != nil {
		return nil, false, err
	}
	needBase := conv.Qty
	have, err := inventory.OnHand(ctx, tx, companyID, l.ItemID, warehouseID, inventory.StateAvailable)
	if err != nil {
		return nil, false, err
	}
	if !have.LessThan(needBase) {
		return nil, false, nil
	}
	if have.IsNegative() {
		have = dec.Zero
	}
	short := needBase.Sub(have)
	// runs is how many times the recipe line is used: need = l.Qty × runs × (100 + scrap) / 100.
	runs := dec.Div(need.Mul(hundred), l.Qty.Mul(hundred.Add(l.ScrapPct)))
	var out []lineTake
	for _, s := range subs {
		if !short.IsPositive() {
			break
		}
		frac := dec.Div(short, needBase) // share of the primary still missing
		sneed := s.Qty.Mul(runs).Mul(hundred.Add(s.ScrapPct)).Div(hundred).Mul(frac)
		sItem, err := inventory.GetItem(ctx, tx, s.ItemID)
		if err != nil {
			return nil, false, err
		}
		sconv, err := inventory.ToBase(ctx, tx, sItem, sItem.StdQty2PerQty, dec.Qty(sneed), s.UomID)
		if err != nil {
			return nil, false, err
		}
		if !sconv.Qty.IsPositive() {
			continue
		}
		shave, err := inventory.OnHand(ctx, tx, companyID, s.ItemID, warehouseID, inventory.StateAvailable)
		if err != nil {
			return nil, false, err
		}
		if !shave.IsPositive() {
			continue
		}
		take := minDec(shave, sconv.Qty)
		out = append(out, lineTake{line: s, qty: take})
		if take.Equal(sconv.Qty) {
			short = dec.Zero
		} else {
			short = short.Sub(dec.Qty(dec.Div(short.Mul(take), sconv.Qty)))
		}
	}
	primary := dec.Qty(have.Add(short))
	if primary.IsPositive() {
		out = append([]lineTake{{line: l, qty: primary}}, out...)
	}
	return out, true, nil
}

// backflushSubstitutes backflushes one work-order material through withSubstitutes. take is in the
// material's (the recipe line's) unit. When it substitutes, the inputs are added to t, the
// requirement of the primary counts as issued, and each substitute's material row (created with
// no requirement when missing) records what it gave, in its base unit.
func backflushSubstitutes(ctx context.Context, tx pgx.Tx, w WorkOrder, b Bom, m WorkOrderMaterial, take dec.Decimal, t *TransformInput) (bool, error) {
	var primary *BomLine
	for i := range b.Lines {
		if b.Lines[i].ItemID == m.ItemID && b.Lines[i].UomCode == m.Uom {
			primary = &b.Lines[i]
			break
		}
	}
	if primary == nil {
		return false, nil
	}
	takes, substituted, err := withSubstitutes(ctx, tx, w.CompanyID, w.WarehouseID, b, *primary, take)
	if err != nil || !substituted {
		return false, err
	}
	// The caller marks the primary's requirement issued, as for any backflushed material.
	id, _ := tenancy.From(ctx)
	for _, lt := range takes {
		t.Inputs = append(t.Inputs, InputLine{ItemID: lt.line.ItemID, Qty: lt.qty})
		if lt.line.ID == primary.ID {
			continue
		}
		item, err := inventory.GetItem(ctx, tx, lt.line.ItemID)
		if err != nil {
			return false, err
		}
		tag, err := tx.Exec(ctx, `UPDATE mfg.work_order_materials SET qty_issued = qty_issued + $3 WHERE work_order_id = $1 AND item_id = $2 AND uom_id = $4`,
			w.ID, item.ID, lt.qty, item.BaseUomID)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() == 0 {
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.work_order_materials (id, tenant_id, work_order_id, item_id, uom_id, qty_required, qty_issued) VALUES ($1, $2, $3, $4, $5, 0, $6)`,
				ids.New(), id.TenantID, w.ID, item.ID, item.BaseUomID, lt.qty); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}
