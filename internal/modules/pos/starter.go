package pos

import (
	"context"
	"errors"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/shared/apperr"
)

// StarterTables is how many tables a new restaurant starts with.
const StarterTables = 8

// A company that gets the till has a register; a restaurant also has tables and a kitchen that takes every dish.
func init() {
	core.RegisterStarter("register", "pos", `SELECT EXISTS (SELECT 1 FROM pos.terminals WHERE company_id = $1)`,
		func(ctx context.Context, _ pgx.Tx, _, warehouseID uuid.UUID) error {
			_, err := (&Service{}).CreateTerminal(ctx, TerminalInput{Code: "MAIN", Name: "Till 1", WarehouseID: warehouseID})
			var e *apperr.Error
			if errors.As(err, &e) && e.Code == "plan_limit" {
				return nil // the plan's registers are all in use in the account's other companies
			}
			return err
		})
	core.RegisterStarter("tables", "restaurant", `SELECT EXISTS (SELECT 1 FROM pos.tables WHERE company_id = $1)`,
		func(ctx context.Context, _ pgx.Tx, _, _ uuid.UUID) error {
			for n := 1; n <= StarterTables; n++ {
				if _, err := (&Service{}).SaveTable(ctx, uuid.Nil, TableInput{Code: "T" + strconv.Itoa(n), Area: "Main hall", Seats: 4}); err != nil {
					return err
				}
			}
			return nil
		})
	core.RegisterStarter("kitchen", "restaurant", `SELECT EXISTS (SELECT 1 FROM pos.kitchen_stations WHERE company_id = $1)`,
		func(ctx context.Context, _ pgx.Tx, _, _ uuid.UUID) error {
			_, err := (&Service{}).SaveStation(ctx, uuid.Nil, StationInput{Name: "Kitchen", Sort: 1})
			return err
		})
}
