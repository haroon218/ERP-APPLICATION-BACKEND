package wms

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
)

// ---------- dashboard ----------

// Dashboard is the supervisor's view of one warehouse.
type Dashboard struct {
	OpenTasks          map[string]int `json:"open_tasks"` // by task type
	TasksDoneToday     int            `json:"tasks_done_today"`
	ShortPicks         int            `json:"short_picks"` // pick tasks closed short and not yet re-picked
	OpenASNs           int            `json:"open_asns"`
	PlannedWaves       int            `json:"planned_waves"`
	PackedNotShipped   int            `json:"packed_not_shipped"`
	ShipmentsInTransit int            `json:"shipments_in_transit"`
	OpenCounts         int            `json:"open_counts"`
	InboundTransfers   int            `json:"inbound_transfers"`
	Bins               int            `json:"bins"`
	BinsInUse          int            `json:"bins_in_use"`
	BinsFrozen         int            `json:"bins_frozen"`
	PickFacesBelowMin  int            `json:"pick_faces_below_min"`
}

// GetDashboard returns the live counters of a warehouse.
func (s *Service) GetDashboard(ctx context.Context, companyID, warehouseID uuid.UUID) (Dashboard, error) {
	d := Dashboard{OpenTasks: map[string]int{}}
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT task_type, count(*) FROM wms.tasks
			WHERE company_id = $1 AND warehouse_id = $2 AND status IN ('open','assigned','in_progress') GROUP BY task_type`, companyID, warehouseID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var typ string
			var n int
			if err := rows.Scan(&typ, &n); err != nil {
				rows.Close()
				return err
			}
			d.OpenTasks[typ] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT
			 (SELECT count(*) FROM wms.tasks WHERE company_id = $1 AND warehouse_id = $2 AND done_at >= date_trunc('day', now()) AND status IN ('done','short')),
			 (SELECT count(*) FROM wms.tasks WHERE company_id = $1 AND warehouse_id = $2 AND task_type = 'pick' AND status = 'short'),
			 (SELECT count(*) FROM wms.asns WHERE company_id = $1 AND warehouse_id = $2 AND status IN ('expected','arrived','receiving')),
			 (SELECT count(*) FROM wms.waves WHERE company_id = $1 AND warehouse_id = $2 AND status = 'planned'),
			 (SELECT count(*) FROM wms.packages WHERE company_id = $1 AND warehouse_id = $2 AND status = 'packed'),
			 (SELECT count(*) FROM wms.shipments WHERE company_id = $1 AND warehouse_id = $2 AND status = 'dispatched'),
			 (SELECT count(*) FROM wms.counts WHERE company_id = $1 AND warehouse_id = $2 AND status IN ('draft','counting','review')),
			 (SELECT count(*) FROM inventory.transfers WHERE company_id = $1 AND to_warehouse_id = $2 AND status IN ('shipped','partially_received')),
			 (SELECT count(*) FROM wms.bins WHERE company_id = $1 AND warehouse_id = $2 AND level = 'bin' AND deleted_at IS NULL),
			 (SELECT count(DISTINCT bin_id) FROM wms.bin_stock WHERE company_id = $1 AND warehouse_id = $2 AND qty > 0),
			 (SELECT count(*) FROM wms.bins WHERE company_id = $1 AND warehouse_id = $2 AND level = 'bin' AND frozen AND deleted_at IS NULL),
			 (SELECT count(*) FROM wms.replenishment_rules r WHERE r.company_id = $1 AND r.warehouse_id = $2 AND r.is_active
			    AND coalesce((SELECT sum(s.qty) FROM wms.bin_stock s WHERE s.bin_id = r.pick_bin_id AND s.item_id = r.item_id AND s.state = 'available'), 0) < r.min_qty)`,
			companyID, warehouseID).Scan(&d.TasksDoneToday, &d.ShortPicks, &d.OpenASNs, &d.PlannedWaves, &d.PackedNotShipped, &d.ShipmentsInTransit,
			&d.OpenCounts, &d.InboundTransfers, &d.Bins, &d.BinsInUse, &d.BinsFrozen, &d.PickFacesBelowMin)
	})
	return d, err
}

// ---------- scanning ----------

// BinScan is what a handheld shows after a bin label is scanned.
type BinScan struct {
	Bin      Bin      `json:"bin"`
	Contents []BinQty `json:"contents"`
}

// ScanBin resolves a bin label and lists what the bin holds.
func (s *Service) ScanBin(ctx context.Context, warehouseID uuid.UUID, code string) (BinScan, error) {
	var out BinScan
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if out.Bin, err = BinByCode(ctx, tx, warehouseID, code); err != nil {
			return err
		}
		out.Contents, err = BinContents(ctx, tx, out.Bin.ID)
		return err
	})
	return out, err
}

// ItemScan is what a handheld shows after an item barcode is scanned.
type ItemScan struct {
	ItemID    uuid.UUID `json:"item_id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Uom       string    `json:"uom"`
	Locations []BinQty  `json:"locations"`
}

// ItemByBarcode resolves a scanned barcode (inventory.item_barcodes), falling back to the item code.
func ItemByBarcode(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, barcode string) (uuid.UUID, error) {
	barcode = strings.TrimSpace(barcode)
	if barcode == "" {
		return uuid.Nil, apperr.Validation("barcode_required", "scan or type a barcode")
	}
	var itemID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT item_id FROM inventory.item_barcodes WHERE company_id = $1 AND barcode = $2
		UNION ALL
		SELECT id FROM inventory.items WHERE company_id = $1 AND code = $2 AND deleted_at IS NULL
		LIMIT 1`, companyID, barcode).Scan(&itemID)
	if err == pgx.ErrNoRows {
		return uuid.Nil, apperr.NotFound("item for this barcode")
	}
	return itemID, err
}

// ScanItem resolves an item barcode and lists the bins of a warehouse that hold the item.
func (s *Service) ScanItem(ctx context.Context, companyID, warehouseID uuid.UUID, barcode string) (ItemScan, error) {
	var out ItemScan
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		itemID, err := ItemByBarcode(ctx, tx, companyID, barcode)
		if err != nil {
			return err
		}
		out.ItemID = itemID
		if err := tx.QueryRow(ctx, `
			SELECT i.code, i.name, coalesce(u.code, '') FROM inventory.items i LEFT JOIN inventory.uoms u ON u.id = i.base_uom_id WHERE i.id = $1`,
			itemID).Scan(&out.Code, &out.Name, &out.Uom); err != nil {
			return err
		}
		out.Locations, err = ItemLocations(ctx, tx, warehouseID, itemID)
		return err
	})
	return out, err
}
