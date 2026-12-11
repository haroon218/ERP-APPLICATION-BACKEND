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

// syncReservations makes a work order's open stock reservations match what it still needs
// (ADR-0014). It releases every open reservation of the work order and, while the order is
// released or in progress, reserves again each material still to issue, in base units, up to what
// is free in the order's warehouse (on hand and available, minus what other documents reserved).
// A shortage does not block the order: the material is reserved in part and MRP reports the rest.
//
// The reservations are warehouse-level rows in inventory.stock_reservations, as sales orders make
// them, so a sales order and a work order see each other's holds. Material issues choose their
// lots freely; the reservation only keeps other documents from promising the same stock.
//
// Call it in the transaction that changes the order: release, issue, output report, cancel.
func syncReservations(ctx context.Context, tx pgx.Tx, woID uuid.UUID, status string) ([]MaterialPick, error) {
	if _, err := tx.Exec(ctx, `
		UPDATE inventory.stock_reservations SET released_at = now()
		WHERE source_type = $1 AND source_id = $2 AND released_at IS NULL`, WorkOrderSource, woID); err != nil {
		return nil, err
	}
	if status != "released" && status != "in_progress" {
		return nil, nil
	}
	var companyID, warehouseID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT company_id, warehouse_id FROM mfg.work_orders WHERE id = $1`, woID).Scan(&companyID, &warehouseID); err != nil {
		return nil, err
	}
	picks, err := releasePicks(ctx, tx, woID)
	if err != nil {
		return nil, err
	}
	id, ok := tenancy.From(ctx)
	if !ok {
		return nil, tenancy.ErrNoIdentity
	}
	for i, p := range picks {
		onHand, err := inventory.OnHand(ctx, tx, companyID, p.ItemID, warehouseID, inventory.StateAvailable)
		if err != nil {
			return nil, err
		}
		var held dec.Decimal
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(qty), 0) FROM inventory.stock_reservations
			WHERE company_id = $1 AND item_id = $2 AND warehouse_id = $3 AND released_at IS NULL AND (expires_at IS NULL OR expires_at > now())`,
			companyID, p.ItemID, warehouseID).Scan(&held); err != nil {
			return nil, err
		}
		take := minDec(p.Qty, onHand.Sub(held))
		if !take.IsPositive() {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.stock_reservations (id, tenant_id, company_id, item_id, warehouse_id, qty, source_type, source_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			ids.New(), id.TenantID, companyID, p.ItemID, warehouseID, take, WorkOrderSource, woID); err != nil {
			return nil, err
		}
		picks[i].Reserved = take
	}
	return picks, nil
}
