package wms

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// ReplenishRuleInput keeps a pick face stocked: when the bin holds less than Min, it is filled up
// to Max from bulk or reserve bins.
type ReplenishRuleInput struct {
	CompanyID   uuid.UUID   `json:"-"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	ItemID      uuid.UUID   `json:"item_id"`
	PickBinID   uuid.UUID   `json:"pick_bin_id"`
	Min         dec.Decimal `json:"min_qty"`
	Max         dec.Decimal `json:"max_qty"`
}

// SetReplenishmentRule creates or updates the min/max of an item in a pick bin.
func (s *Service) SetReplenishmentRule(ctx context.Context, in ReplenishRuleInput) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if in.Min.IsNegative() || !in.Max.GreaterThan(in.Min) {
			return apperr.Validation("bad_min_max", "max must be greater than min, and min cannot be negative")
		}
		b, err := GetBin(ctx, tx, in.PickBinID)
		if err != nil {
			return err
		}
		if b.Level != "bin" || b.BinType != BinPick || b.WarehouseID != in.WarehouseID {
			return apperr.Validation("not_a_pick_bin", "%s is not a pick bin of this warehouse", b.Code)
		}
		if b.CapacityQty != nil && in.Max.GreaterThan(*b.CapacityQty) {
			return apperr.Validation("max_over_capacity", "max %s is more than bin %s can hold (%s)", in.Max.String(), b.Code, b.CapacityQty.String())
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO wms.replenishment_rules (id, tenant_id, company_id, warehouse_id, item_id, pick_bin_id, min_qty, max_qty)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (tenant_id, item_id, pick_bin_id)
			DO UPDATE SET min_qty = EXCLUDED.min_qty, max_qty = EXCLUDED.max_qty, is_active = true, updated_at = now(), version = wms.replenishment_rules.version + 1`,
			ids.New(), id.TenantID, in.CompanyID, in.WarehouseID, in.ItemID, in.PickBinID, in.Min, in.Max)
		if err != nil {
			return err
		}
		return record(ctx, tx, "wms.replenishment_rule", in.PickBinID, audit.ActionUpdate, in, "")
	})
}

// RunReplenishment creates a replenishment task for every pick face that is below its minimum
// (counting what open replenishment tasks will still bring). A pick face never has more than one
// open replenishment task, so running this again changes nothing until the task is done.
func (s *Service) RunReplenishment(ctx context.Context, companyID, warehouseID uuid.UUID) ([]Task, error) {
	var out []Task
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = RunReplenishmentTx(ctx, tx, companyID, warehouseID)
		return err
	})
	return out, err
}

// RunReplenishmentTx is RunReplenishment inside the caller's transaction.
func RunReplenishmentTx(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) ([]Task, error) {
	type need struct {
		item, bin uuid.UUID
		qty       dec.Decimal
	}
	rows, err := tx.Query(ctx, `
		SELECT r.item_id, r.pick_bin_id, r.max_qty - h.have
		FROM wms.replenishment_rules r
		JOIN wms.bins b ON b.id = r.pick_bin_id AND NOT b.frozen AND b.deleted_at IS NULL
		CROSS JOIN LATERAL (
			SELECT coalesce((SELECT sum(s.qty) FROM wms.bin_stock s WHERE s.bin_id = r.pick_bin_id AND s.item_id = r.item_id AND s.state = 'available'), 0)
			     + coalesce((SELECT sum(t.qty - t.qty_done) FROM wms.tasks t WHERE t.to_bin_id = r.pick_bin_id AND t.item_id = r.item_id
			                 AND t.task_type = 'replenish' AND t.status IN ('open','assigned','in_progress')), 0) AS have) h
		WHERE r.company_id = $1 AND r.warehouse_id = $2 AND r.is_active AND h.have < r.min_qty
		  AND NOT EXISTS (SELECT 1 FROM wms.tasks t WHERE t.to_bin_id = r.pick_bin_id AND t.item_id = r.item_id
		                  AND t.task_type = 'replenish' AND t.status IN ('open','assigned','in_progress'))
		ORDER BY b.pick_sequence, b.code, r.item_id`, companyID, warehouseID)
	if err != nil {
		return nil, err
	}
	var needs []need
	for rows.Next() {
		var n need
		if err := rows.Scan(&n.item, &n.bin, &n.qty); err != nil {
			rows.Close()
			return nil, err
		}
		needs = append(needs, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []Task
	taken := map[binLot]dec.Decimal{}
	for _, n := range needs {
		// One task per pick face: take from the first bulk or reserve bin that has stock (earliest expiry).
		allocs, _, err := allocate(ctx, tx, companyID, warehouseID, n.item, uuid.Nil, n.qty, []string{BinBulk, BinReserve}, taken)
		if err != nil {
			return nil, err
		}
		if len(allocs) == 0 {
			continue // nothing in reserve: purchasing has to act, not the warehouse
		}
		a := allocs[0]
		// Stock claimed from other bins for this need is given back for the next pick face.
		for _, rest := range allocs[1:] {
			k := binLot{rest.binID, n.item, rest.lotID}
			taken[k] = taken[k].Sub(rest.qty)
		}
		t := Task{CompanyID: companyID, WarehouseID: warehouseID, Type: TaskReplenish, Priority: 50, ItemID: n.item, LotID: a.lotID,
			FromBinID: a.binID, ToBinID: n.bin, SuggestedBinID: n.bin, Qty: a.qty, Qty2: a.qty2, SourceType: "wms.replenishment"}
		created, err := insertTask(ctx, tx, &t)
		if err != nil {
			return nil, err
		}
		if created { // false: another session created the task for this pick face a moment ago
			out = append(out, t)
		}
	}
	return out, emitTasksCreated(ctx, tx, out)
}

// ---------- cross-dock ----------

// CrossDockInput sends received stock straight to dispatch for a waiting order, skipping putaway.
type CrossDockInput struct {
	CompanyID    uuid.UUID   `json:"-"`
	WarehouseID  uuid.UUID   `json:"warehouse_id"`
	FromBinID    uuid.UUID   `json:"from_bin_id"`    // receiving bin holding the stock
	StagingBinID uuid.UUID   `json:"staging_bin_id"` // dispatch staging bin
	ItemID       uuid.UUID   `json:"item_id"`
	LotID        uuid.UUID   `json:"lot_id"`
	Qty          dec.Decimal `json:"qty"`
	Qty2         dec.Decimal `json:"qty2"`
	SourceType   string      `json:"source_type"` // the order waiting for the stock, e.g. sales.order
	SourceID     uuid.UUID   `json:"source_id"`
	SourceLineID uuid.UUID   `json:"source_line_id"`
}

// CrossDock creates a high-priority pick task from the receiving bin to the staging bin. The
// stock counts as picked for the order once the task is confirmed, so it can be packed and shipped.
func (s *Service) CrossDock(ctx context.Context, in CrossDockInput) (Task, error) {
	var out Task
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if !in.Qty.IsPositive() {
			return apperr.Validation("bad_qty", "quantity must be greater than zero")
		}
		from, err := stockBin(ctx, tx, in.FromBinID)
		if err != nil {
			return err
		}
		if from.BinType != BinReceiving {
			return apperr.Validation("not_a_receiving_bin", "cross-docking starts from a receiving bin, %s is a %s bin", from.Code, from.BinType)
		}
		to, err := stockBin(ctx, tx, in.StagingBinID)
		if err != nil {
			return err
		}
		if to.BinType != BinStaging || to.WarehouseID != from.WarehouseID {
			return apperr.Validation("not_a_staging_bin", "%s is not a staging bin of the same warehouse", to.Code)
		}
		have, err := binQty(ctx, tx, in.FromBinID, in.ItemID, in.LotID, "available")
		if err != nil {
			return err
		}
		var promised dec.Decimal
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(qty - qty_done), 0) FROM wms.tasks
			WHERE from_bin_id = $1 AND item_id = $2 AND lot_id = $3 AND status IN ('open','assigned','in_progress')`,
			in.FromBinID, in.ItemID, in.LotID).Scan(&promised); err != nil {
			return err
		}
		if have.Sub(promised).LessThan(in.Qty) {
			return apperr.Conflict("bin_stock_short", "bin %s has only %s free of this item", from.Code, have.Sub(promised).String())
		}
		out = Task{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Type: TaskPick, Priority: 10, ItemID: in.ItemID, LotID: in.LotID,
			FromBinID: in.FromBinID, ToBinID: in.StagingBinID, Qty: in.Qty, Qty2: in.Qty2, CrossDock: true,
			SourceType: in.SourceType, SourceID: in.SourceID, SourceLineID: in.SourceLineID}
		if _, err = insertTask(ctx, tx, &out); err != nil {
			return err
		}
		return record(ctx, tx, "wms.task", out.ID, audit.ActionCreate, map[string]any{"cross_dock": true, "input": in}, "")
	})
	return out, err
}

// ---------- kitting ----------

// KitComponent is a picked component of a kit.
type KitComponent struct {
	ItemID uuid.UUID
	LotID  uuid.UUID
	BinID  uuid.UUID // staging bin the component was dropped in (uuid.Nil = no bin)
	Qty    dec.Decimal
	Qty2   dec.Decimal
}

// KitOrder is what the kitting hook receives once every component is picked.
type KitOrder struct {
	CompanyID   uuid.UUID
	WarehouseID uuid.UUID
	KitID       uuid.UUID // the source id of the pick tasks
	KitItemID   uuid.UUID
	Qty         dec.Decimal
	Components  []KitComponent
}

// Kitter assembles a kit: it consumes the components and produces the kit item in the stock
// ledger. The manufacturing module provides it; the warehouse only picks and hands over.
type Kitter interface {
	AssembleKit(ctx context.Context, tx pgx.Tx, order KitOrder) error
}

// KitInput asks for the components of a kit to be picked.
type KitInput struct {
	CompanyID    uuid.UUID
	WarehouseID  uuid.UUID
	KitItemID    uuid.UUID
	Qty          dec.Decimal
	StagingBinID uuid.UUID
	Components   []PickLine // total quantity of each component for Qty kits
}

// SourceKit is the source type of the pick tasks of a kit.
const SourceKit = "wms.kit"

// CreateKitPicks creates pick tasks for the components of a kit and returns the kit id to pass to
// CompleteKit. A kit whose components are not all in stock is refused.
func (s *Service) CreateKitPicks(ctx context.Context, in KitInput) (uuid.UUID, PickPlan, error) {
	kitID := ids.New()
	var plan PickPlan
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if !in.Qty.IsPositive() || len(in.Components) == 0 {
			return apperr.Validation("bad_kit", "a kit needs a quantity and components")
		}
		var err error
		plan, err = CreatePicksTx(ctx, tx, PickRequest{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Strategy: PickSingle, StagingBinID: in.StagingBinID,
			Orders: []PickOrder{{SourceType: SourceKit, SourceID: kitID, Lines: in.Components}}})
		if err != nil {
			return err
		}
		if len(plan.Shortages) > 0 {
			return apperr.Conflict("kit_components_short", "%d component(s) of this kit are not in stock", len(plan.Shortages))
		}
		return nil
	})
	return kitID, plan, err
}

// CompleteKit hands the picked components of a kit to the kitting hook, in one transaction: the
// components leave their staging bin and the hook posts the consumption and the kit item.
func (s *Service) CompleteKit(ctx context.Context, kitter Kitter, companyID, kitID, kitItemID uuid.UUID, qty dec.Decimal) error {
	if kitter == nil {
		return apperr.Conflict("kitting_not_configured", "no kitting hook is registered")
	}
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tasks, err := tasksWhere(ctx, tx, `t.source_type IN ($1, 'wms.kit.done') AND t.source_id = $2 AND t.task_type = 'pick'`, SourceKit, kitID)
		if err != nil {
			return err
		}
		if len(tasks) == 0 {
			return apperr.NotFound("kit")
		}
		if tasks[0].SourceType != SourceKit {
			return apperr.Conflict("kit_done", "this kit was already completed")
		}
		order := KitOrder{CompanyID: companyID, WarehouseID: tasks[0].WarehouseID, KitID: kitID, KitItemID: kitItemID, Qty: qty}
		for _, t := range tasks {
			if t.Status != "done" {
				return apperr.Conflict("kit_not_picked", "the components of this kit are not all picked")
			}
			order.Components = append(order.Components, KitComponent{ItemID: t.ItemID, LotID: t.LotID, BinID: t.ToBinID, Qty: t.QtyDone, Qty2: t.Qty2})
			if t.ToBinID != uuid.Nil {
				if err := ReleaseFromBin(ctx, tx, PlaceInput{CompanyID: companyID, BinID: t.ToBinID, ItemID: t.ItemID, LotID: t.LotID, Qty: t.QtyDone, Qty2: t.Qty2}); err != nil {
					return err
				}
			}
		}
		// Mark the kit as handed over so it cannot be completed twice.
		tag, err := tx.Exec(ctx, `UPDATE wms.tasks SET source_type = 'wms.kit.done', updated_at = now() WHERE source_type = $1 AND source_id = $2`, SourceKit, kitID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("kit_done", "this kit was already completed")
		}
		if err := kitter.AssembleKit(ctx, tx, order); err != nil {
			return err
		}
		return record(ctx, tx, "wms.kit", kitID, audit.ActionPost, order, "")
	})
}
