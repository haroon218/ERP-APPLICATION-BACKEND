package wms

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// PutawayRuleRow is a putaway rule with the names a screen shows.
type PutawayRuleRow struct {
	ID           uuid.UUID `json:"id"`
	Priority     int       `json:"priority"`
	Strategy     string    `json:"strategy"`
	ItemName     string    `json:"item_name"`
	CategoryName string    `json:"category_name"`
	BinCode      string    `json:"bin_code"`
	ItemID       uuid.UUID `json:"item_id"` // zero: any item
	CategoryID   uuid.UUID `json:"category_id"`
	BinID        uuid.UUID `json:"bin_id"`
	Version      int       `json:"version"`
}

// ListPutawayRules returns the active putaway rules of a warehouse in the order they are tried.
func (s *Service) ListPutawayRules(ctx context.Context, warehouseID uuid.UUID) ([]PutawayRuleRow, error) {
	var out []PutawayRuleRow
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT r.id, r.priority, r.strategy, coalesce(i.name, ''), coalesce(c.name, ''), coalesce(b.code, ''),
			       coalesce(r.item_id, `+zeroUUID+`), coalesce(r.category_id, `+zeroUUID+`), coalesce(r.bin_id, `+zeroUUID+`), r.version
			FROM wms.putaway_rules r
			LEFT JOIN inventory.items i ON i.id = r.item_id
			LEFT JOIN inventory.item_categories c ON c.id = r.category_id
			LEFT JOIN wms.bins b ON b.id = r.bin_id
			WHERE r.warehouse_id = $1 AND r.is_active
			ORDER BY r.priority, r.id LIMIT 500`, warehouseID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r PutawayRuleRow
			if err := rows.Scan(&r.ID, &r.Priority, &r.Strategy, &r.ItemName, &r.CategoryName, &r.BinCode, &r.ItemID, &r.CategoryID, &r.BinID, &r.Version); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// ReplenishRuleRow is the min/max of an item on a pick bin, with what the bin holds now.
type ReplenishRuleRow struct {
	ID        uuid.UUID   `json:"id"`
	ItemID    uuid.UUID   `json:"item_id"`
	ItemCode  string      `json:"item_code"`
	ItemName  string      `json:"item_name"`
	PickBinID uuid.UUID   `json:"pick_bin_id"`
	BinCode   string      `json:"bin_code"`
	Min       dec.Decimal `json:"min_qty"`
	Max       dec.Decimal `json:"max_qty"`
	Qty       dec.Decimal `json:"qty"`
	Version   int         `json:"version"`
}

// ListReplenishmentRules returns the active replenishment rules of a warehouse.
func (s *Service) ListReplenishmentRules(ctx context.Context, warehouseID uuid.UUID) ([]ReplenishRuleRow, error) {
	var out []ReplenishRuleRow
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT r.id, r.version, r.item_id, i.code, i.name, r.pick_bin_id, b.code, r.min_qty, r.max_qty,
			       coalesce((SELECT sum(s.qty) FROM wms.bin_stock s WHERE s.bin_id = r.pick_bin_id AND s.item_id = r.item_id AND s.state = 'available'), 0)
			FROM wms.replenishment_rules r
			JOIN inventory.items i ON i.id = r.item_id
			JOIN wms.bins b ON b.id = r.pick_bin_id
			WHERE r.warehouse_id = $1 AND r.is_active
			ORDER BY b.code, i.name, r.item_id LIMIT 500`, warehouseID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ReplenishRuleRow
			if err := rows.Scan(&r.ID, &r.Version, &r.ItemID, &r.ItemCode, &r.ItemName, &r.PickBinID, &r.BinCode, &r.Min, &r.Max, &r.Qty); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}
