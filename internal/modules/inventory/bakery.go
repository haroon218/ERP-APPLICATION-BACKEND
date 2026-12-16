package inventory

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Bakery (X4, ADR-0053): the day-end wastage list. Batches whose last selling day is the given day or earlier,
// still on the shelf, are what goes in the bin at closing; the screen writes them off with the STALE reason
// through the ordinary write-off.

// StaleRow is one batch past its last selling day.
type StaleRow struct {
	ItemID     uuid.UUID   `json:"item_id"`
	Code       string      `json:"code"`
	Name       string      `json:"name"`
	Uom        string      `json:"uom"`
	LotID      uuid.UUID   `json:"lot_id"`
	LotNo      string      `json:"lot_no"`
	MadeOn     string      `json:"made_on"`
	ExpiryDate string      `json:"expiry_date"`
	Qty        dec.Decimal `json:"qty"`
	SalePrice  dec.Decimal `json:"sale_price"`
}

// StaleStock lists the batches in a warehouse whose expiry is on or before date (today when blank).
func (s *Service) StaleStock(ctx context.Context, warehouseID uuid.UUID, date string) ([]StaleRow, error) {
	var out []StaleRow
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		companyID, err := companyOf(ctx)
		if err != nil {
			return err
		}
		day := time.Now().UTC()
		if strings.TrimSpace(date) != "" {
			if day, err = time.Parse("2006-01-02", strings.TrimSpace(date)); err != nil {
				return apperr.Validation("bad_date", "date must be YYYY-MM-DD")
			}
		}
		if warehouseID == uuid.Nil {
			return apperr.Validation("warehouse_required", "choose the warehouse")
		}
		rows, err := tx.Query(ctx, `
			SELECT i.id, i.code, i.name, u.code, l.id, l.lot_no, to_char(l.created_at, 'YYYY-MM-DD'), to_char(l.expiry_date, 'YYYY-MM-DD'),
			       sum(b.qty), i.sale_price
			FROM inventory.stock_balances b
			JOIN inventory.lots l ON l.id = b.lot_id
			JOIN inventory.items i ON i.id = b.item_id
			JOIN inventory.uoms u ON u.id = i.base_uom_id
			WHERE b.company_id = $1 AND b.warehouse_id = $2 AND b.state = 'available' AND l.expiry_date <= $3::date
			GROUP BY i.id, i.code, i.name, u.code, l.id, l.lot_no, l.created_at, l.expiry_date, i.sale_price
			HAVING sum(b.qty) > 0
			ORDER BY l.expiry_date, i.code, l.lot_no`, companyID, warehouseID, day)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (StaleRow, error) {
			var x StaleRow
			err := r.Scan(&x.ItemID, &x.Code, &x.Name, &x.Uom, &x.LotID, &x.LotNo, &x.MadeOn, &x.ExpiryDate, &x.Qty, &x.SalePrice)
			x.SalePrice = dec.Cost(x.SalePrice)
			return x, err
		})
		return err
	})
	return out, err
}
