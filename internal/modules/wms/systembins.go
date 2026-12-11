package wms

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// SystemBin is one of the bins every WMS warehouse has (doc 08 §2).
type SystemBin struct {
	Code    string
	BinType string
}

// SystemBins are created when a warehouse is set up for WMS: the dock where goods land, the
// inspection bin, the dispatch staging bin and the bin for unsellable stock.
var SystemBins = []SystemBin{
	{"RECV", BinReceiving},
	{"QC", BinQC},
	{"STAGE", BinStaging},
	{"DMG", BinDamaged},
}

// SetupWarehouse turns WMS on for a warehouse: it creates the system bins that are missing and
// returns the ones it created. Running it again creates nothing.
func (s *Service) SetupWarehouse(ctx context.Context, companyID, warehouseID uuid.UUID) ([]Bin, error) {
	var out []Bin
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = EnsureSystemBinsTx(ctx, tx, companyID, warehouseID)
		return err
	})
	return out, err
}

// EnsureSystemBinsTx creates the system bins of a warehouse that do not exist yet, inside the
// caller's transaction. A code already used by another bin of the warehouse (say, a "DMG" bin the
// user made before) is left alone: that bin plays the role. Two sessions running it at the same
// time are safe: the unique code index lets only one insert through.
func EnsureSystemBinsTx(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) ([]Bin, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return nil, tenancy.ErrNoIdentity
	}
	var kind string
	if err := tx.QueryRow(ctx, `SELECT kind FROM core.warehouses WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL`, warehouseID, companyID).Scan(&kind); err != nil {
		if err == pgx.ErrNoRows {
			return nil, apperr.NotFound("warehouse")
		}
		return nil, err
	}
	if kind != "normal" {
		return nil, apperr.Validation("not_a_physical_warehouse", "a %s warehouse has no bins", kind)
	}
	var out []Bin
	for _, sb := range SystemBins {
		binID := ids.New()
		tag, err := tx.Exec(ctx, `
			INSERT INTO wms.bins (id, tenant_id, company_id, warehouse_id, level, depth, code, path, bin_type, is_system, created_by, updated_by)
			VALUES ($1, $2, $3, $4, 'bin', 1, $5, $6, $7, true, $8, $8)
			ON CONFLICT (tenant_id, warehouse_id, code) WHERE deleted_at IS NULL DO NOTHING`,
			binID, id.TenantID, companyID, warehouseID, sb.Code, "/"+sb.Code+"/", sb.BinType, nullUUID(id.UserID))
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		b, err := GetBin(ctx, tx, binID)
		if err != nil {
			return nil, err
		}
		if err := record(ctx, tx, "wms.bin", binID, audit.ActionCreate, map[string]any{"bin": b, "system": true}, ""); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}
