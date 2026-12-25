package wms

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/core"
)

// A company that gets the warehouse module has its main warehouse set up: receiving, inspection, dispatch and damaged
// locations, and one shelf to put goods on. Without the shelf nothing received could be put away.
func init() {
	core.RegisterStarter("bins", "wms", `SELECT EXISTS (SELECT 1 FROM wms.bins WHERE company_id = $1 AND deleted_at IS NULL)`,
		func(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) error {
			if _, err := EnsureSystemBinsTx(ctx, tx, companyID, warehouseID); err != nil {
				return err
			}
			_, err := CreateBinTx(ctx, tx, BinInput{CompanyID: companyID, WarehouseID: warehouseID, Level: "bin", Code: "SHELF-1", BinType: BinPick, PickSequence: 1})
			return err
		})
}
