package mfg

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Correcting work centers and routings. A work order copies the steps, times and rates of its routing
// when it is made, so a change counts for work orders made after it.

func lockWorkCenter(ctx context.Context, tx pgx.Tx, companyID, wcID uuid.UUID) (WorkCenter, error) {
	var w WorkCenter
	err := tx.QueryRow(ctx, `
		SELECT id, code, name, capacity_per_day, labor_rate, machine_rate, overhead_rate, is_active, version
		FROM mfg.work_centers WHERE id = $1 AND company_id = $2 FOR UPDATE`, wcID, companyID).
		Scan(&w.ID, &w.Code, &w.Name, &w.CapacityPerDay, &w.LaborRate, &w.MachineRate, &w.OverheadRate, &w.IsActive, &w.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return w, apperr.NotFound("work center")
	}
	return w, err
}

// UpdateWorkCenter changes a work center. It can only be switched off when no routing uses it.
func (s *Service) UpdateWorkCenter(ctx context.Context, wcID uuid.UUID, in WorkCenterInput) (WorkCenter, error) {
	var out WorkCenter
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if err := in.check(); err != nil {
			return err
		}
		before, err := lockWorkCenter(ctx, tx, in.CompanyID, wcID)
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return apperr.Conflict("version_conflict", "the work center was changed by someone else; reload and try again")
		}
		active := before.IsActive
		if in.IsActive != nil {
			active = *in.IsActive
		}
		if before.IsActive && !active {
			var used int
			if err := tx.QueryRow(ctx, `SELECT count(DISTINCT routing_id) FROM mfg.routing_operations WHERE work_center_id = $1`, wcID).Scan(&used); err != nil {
				return err
			}
			if used > 0 {
				return apperr.Conflict("work_center_in_use", "work center %s is used by routings (%d); change them first", before.Name, used)
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE mfg.work_centers SET code = $2, name = $3, capacity_per_day = $4, labor_rate = $5, machine_rate = $6, overhead_rate = $7, is_active = $8,
				updated_at = now(), updated_by = $9, version = version + 1 WHERE id = $1`,
			wcID, in.Code, in.Name, in.CapacityPerDay, dec.Money(in.LaborRate), dec.Money(in.MachineRate), dec.Money(in.OverheadRate), active, nullUUID(id.UserID)); err != nil {
			return mapUnique(err, "work center "+in.Code)
		}
		if out, err = lockWorkCenter(ctx, tx, in.CompanyID, wcID); err != nil {
			return err
		}
		return record(ctx, tx, "mfg.work_center", wcID, audit.ActionUpdate, before, out, "")
	})
	return out, err
}

// UpdateRouting replaces the code, name and operations of a routing. The product it makes is fixed:
// recipes point at the routing of their product.
func (s *Service) UpdateRouting(ctx context.Context, routingID uuid.UUID, in RoutingInput) (Routing, error) {
	var out Routing
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if in.Code == "" || len(in.Operations) == 0 {
			return apperr.Validation("no_operations", "a routing needs a code and at least one operation")
		}
		if in.Name == "" {
			in.Name = in.Code
		}
		var item uuid.UUID
		var version int
		err := tx.QueryRow(ctx, `SELECT item_id, version FROM mfg.routings WHERE id = $1 AND company_id = $2 FOR UPDATE`, routingID, in.CompanyID).Scan(&item, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("routing")
		}
		if err != nil {
			return err
		}
		if version != in.Version {
			return apperr.Conflict("version_conflict", "the routing was changed by someone else; reload and try again")
		}
		if in.ItemID != uuid.Nil && in.ItemID != item {
			return apperr.Validation("routing_item_fixed", "the product of a routing cannot change; make a new routing for the other product")
		}
		before, err := routingsTx(ctx, tx, in.CompanyID, uuid.Nil, routingID)
		if err != nil {
			return err
		}
		var kept []uuid.UUID
		for _, op := range before[0].Operations {
			kept = append(kept, op.WorkCenterID)
		}
		if _, err := tx.Exec(ctx, `UPDATE mfg.routings SET code = $2, name = $3, updated_at = now(), version = version + 1 WHERE id = $1`, routingID, in.Code, in.Name); err != nil {
			return mapUnique(err, "routing "+in.Code)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM mfg.routing_operations WHERE routing_id = $1`, routingID); err != nil {
			return err
		}
		if err := addRoutingOps(ctx, tx, in.CompanyID, routingID, in.Operations, kept); err != nil {
			return err
		}
		after, err := routingsTx(ctx, tx, in.CompanyID, uuid.Nil, routingID)
		if err != nil {
			return err
		}
		out = after[0]
		return record(ctx, tx, "mfg.routing", routingID, audit.ActionUpdate, before[0], out, "")
	})
	return out, err
}
