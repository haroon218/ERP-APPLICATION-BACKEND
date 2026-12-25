package core

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
)

// Starter is what a module puts into a company that has just got it, so that the company can work on day one: a
// register for the till, tables and a kitchen for a restaurant, shifts and leave types for HR (ADR-0057). It runs
// with the company as the active one and with every permission, inside the transaction that switches the module on.
type Starter func(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) error

// RegisterStarter runs fn when module is switched on in a company for which has (a query with the company id as $1
// that returns a boolean) says there is nothing of its kind yet. What the company made itself is never touched.
func RegisterStarter(name, module, has string, fn Starter) {
	RegisterModuleHook("starter:"+name, func(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, on string) error {
		if on != module {
			return nil
		}
		var exists bool
		if err := tx.QueryRow(ctx, has, companyID).Scan(&exists); err != nil || exists {
			return err
		}
		var warehouseID uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM core.warehouses WHERE company_id = $1 AND kind = 'normal' AND deleted_at IS NULL
			ORDER BY created_at, code LIMIT 1`, companyID).Scan(&warehouseID)
		if err == pgx.ErrNoRows {
			return nil // nowhere to sell from or work in yet
		}
		if err != nil {
			return err
		}
		id, _ := tenancy.From(ctx)
		return fn(tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID, CompanyID: companyID, UserID: id.UserID}), tx, companyID, warehouseID)
	})
}
