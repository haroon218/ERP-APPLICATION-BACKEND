package reports

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
)

// Electronics reports (X7, ADR-0052).

func init() {
	wrap(listReport{ID: "inventory.serial_history", Title: "Serial / IMEI history", Permission: PermInventory,
		Header: []string{"Date", "Serial / IMEI", "Item code", "Item", "What happened", "Document", "Party", "Warehouse", "Note"}},
		func(ctx context.Context, s *Service, p Params) ([]inventory.SerialEvent, any, error) {
			rg, err := p.rangeOf()
			if err != nil {
				return nil, nil, err
			}
			itemID, err := p.uuid("item_id")
			if err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			if rg, err = defaultRange(rg); err != nil {
				return nil, nil, err
			}
			out := []inventory.SerialEvent{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, inventory.SerialHistoryQuery+` LIMIT 5000`, co, nil, p.str("serial"), nullUUID(itemID), rg.From, rg.To)
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (inventory.SerialEvent, error) { return inventory.ScanSerialEvent(r) })
				return err
			})
			return out, map[string]any{"events": len(out)}, err
		},
		func(x inventory.SerialEvent) []string {
			return []string{x.At.Format("2006-01-02"), x.SerialNo, x.ItemCode, x.ItemName, x.Kind, x.DocNo, x.PartyName, x.Warehouse, x.Note}
		})
}
