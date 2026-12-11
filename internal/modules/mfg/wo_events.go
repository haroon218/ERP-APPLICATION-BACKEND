package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/dec"
)

// MaterialPick is a material a released work order still needs, in the material's base unit: what
// the warehouse picks and brings to production.
type MaterialPick struct {
	ItemID   uuid.UUID   `json:"item_id"`
	ItemName string      `json:"item_name"`
	Tracking string      `json:"tracking"` // none, lot or serial: a lot item is picked by lot (FEFO)
	Qty      dec.Decimal `json:"qty"`      // required minus issued, in the base unit
	Uom      string      `json:"uom"`      // base unit code
	// Reserved is how much of Qty the work order holds in the warehouse (ADR-0014); less than Qty
	// when the warehouse is short.
	Reserved dec.Decimal `json:"reserved"`
}

// WorkOrderReleased is the payload of mfg.work_order.released: the work order as it is now, plus
// the materials to pick from WarehouseID. With Backflush the materials are consumed when output is
// reported, so the warehouse only stages them; without it they are issued by hand (IssueMaterials).
type WorkOrderReleased struct {
	WorkOrder
	Picks []MaterialPick `json:"picks"`
}

// CompletedOutput is one line that went into stock on an output report, in the item's base unit.
type CompletedOutput struct {
	ItemID      uuid.UUID   `json:"item_id"`
	LotID       uuid.UUID   `json:"lot_id"` // uuid.Nil when the item has no lots
	Qty         dec.Decimal `json:"qty"`
	Qty2        dec.Decimal `json:"qty2"`
	Uom         string      `json:"uom"`
	UnitCost    dec.Decimal `json:"unit_cost"`
	IsByProduct bool        `json:"is_by_product"`
	// State is the stock state the line came into: "qc" when the work order needs inspection.
	State string `json:"state"`
}

// WorkOrderCompleted is the payload of mfg.work_order.completed, sent on every output report (a
// partial one too): what came into stock in WarehouseID, for putaway. Scrap is not in Outputs.
type WorkOrderCompleted struct {
	WorkOrderID      uuid.UUID         `json:"work_order_id"`
	CompanyID        uuid.UUID         `json:"company_id"`
	WarehouseID      uuid.UUID         `json:"warehouse_id"`
	DocNo            string            `json:"doc_no"`
	ItemID           uuid.UUID         `json:"item_id"`
	TransformationID uuid.UUID         `json:"transformation_id"`
	TransformationNo string            `json:"transformation_no"`
	Date             time.Time         `json:"date"`
	QtyGood          dec.Decimal       `json:"qty_good"`
	QtyScrap         dec.Decimal       `json:"qty_scrap"`
	Final            bool              `json:"final"` // production of the work order is finished
	Status           string            `json:"status"`
	Costing          string            `json:"costing"`
	Variance         dec.Decimal       `json:"variance"` // posted to Production Variance by this report
	Outputs          []CompletedOutput `json:"outputs"`
}

// releasePicks lists what a work order still needs, converted to base units. Materials already
// issued in full are left out.
func releasePicks(ctx context.Context, tx pgx.Tx, woID uuid.UUID) ([]MaterialPick, error) {
	rows, err := tx.Query(ctx, `
		SELECT m.item_id, m.uom_id, m.qty_required - m.qty_issued FROM mfg.work_order_materials m
		WHERE m.work_order_id = $1 AND m.qty_required > m.qty_issued ORDER BY m.id`, woID)
	if err != nil {
		return nil, err
	}
	type need struct {
		item, uom uuid.UUID
		qty       dec.Decimal
	}
	var needs []need
	for rows.Next() {
		var n need
		if err := rows.Scan(&n.item, &n.uom, &n.qty); err != nil {
			rows.Close()
			return nil, err
		}
		needs = append(needs, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	picks := make([]MaterialPick, 0, len(needs))
	for _, n := range needs {
		it, err := inventory.GetItem(ctx, tx, n.item)
		if err != nil {
			return nil, err
		}
		if !it.Stocked() {
			continue
		}
		conv, err := inventory.ToBase(ctx, tx, it, it.StdQty2PerQty, n.qty, n.uom)
		if err != nil {
			return nil, err
		}
		picks = append(picks, MaterialPick{ItemID: it.ID, ItemName: it.Name, Tracking: it.Tracking, Qty: dec.Qty(conv.Qty), Uom: it.BaseUomCode})
	}
	return picks, nil
}

// completedOutputs lists the stock outputs of an output report.
func completedOutputs(ctx context.Context, tx pgx.Tx, w WorkOrder, res Result) ([]CompletedOutput, error) {
	var out []CompletedOutput
	for _, o := range res.Outputs {
		if o.IsWaste || o.ItemID == uuid.Nil {
			continue
		}
		it, err := inventory.GetItem(ctx, tx, o.ItemID)
		if err != nil {
			return nil, err
		}
		out = append(out, CompletedOutput{ItemID: o.ItemID, LotID: o.LotID, Qty: o.Qty, Qty2: o.Qty2, Uom: it.BaseUomCode,
			UnitCost: o.UnitCost, IsByProduct: o.ItemID != w.ItemID, State: outputState(w, o.ItemID)})
	}
	return out, nil
}

// outputState is the stock state a work order's output of an item comes into.
func outputState(w WorkOrder, itemID uuid.UUID) string {
	if w.QCRequired && itemID == w.ItemID {
		return inventory.StateQC
	}
	return inventory.StateAvailable
}
