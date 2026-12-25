package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
)

// Shop-floor lists (manufacturing, X8, ADR-0054): work centers, routings and the open MRP suggestions, for the
// screens that set them up and act on them.

// WorkCenter is a machine or work station. CapacityPerDay is in minutes; rates are per hour.
type WorkCenter struct {
	ID             uuid.UUID   `json:"id"`
	Code           string      `json:"code"`
	Name           string      `json:"name"`
	CapacityPerDay dec.Decimal `json:"capacity_per_day"`
	LaborRate      dec.Decimal `json:"labor_rate"`
	MachineRate    dec.Decimal `json:"machine_rate"`
	OverheadRate   dec.Decimal `json:"overhead_rate"`
	IsActive       bool        `json:"is_active"`
	Version        int         `json:"version"`
}

// ListWorkCenters lists the company's work centers by code.
func (s *Service) ListWorkCenters(ctx context.Context, companyID uuid.UUID) ([]WorkCenter, error) {
	out := []WorkCenter{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, code, name, capacity_per_day, labor_rate, machine_rate, overhead_rate, is_active, version
			FROM mfg.work_centers WHERE company_id = $1 ORDER BY code, id LIMIT 500`, companyID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (WorkCenter, error) {
			var w WorkCenter
			err := r.Scan(&w.ID, &w.Code, &w.Name, &w.CapacityPerDay, &w.LaborRate, &w.MachineRate, &w.OverheadRate, &w.IsActive, &w.Version)
			return w, err
		})
		return err
	})
	return out, err
}

// RoutingOp is one stored step of a routing.
type RoutingOp struct {
	Seq               int         `json:"seq"`
	WorkCenterID      uuid.UUID   `json:"work_center_id"`
	WorkCenterCode    string      `json:"work_center_code"`
	WorkCenterName    string      `json:"work_center_name"`
	Description       string      `json:"description"`
	SetupMinutes      dec.Decimal `json:"setup_minutes"`
	RunMinutesPerUnit dec.Decimal `json:"run_minutes_per_unit"`
}

// Routing is a product's list of operations.
type Routing struct {
	ID         uuid.UUID   `json:"id"`
	ItemID     uuid.UUID   `json:"item_id"`
	ItemCode   string      `json:"item_code"`
	ItemName   string      `json:"item_name"`
	Code       string      `json:"code"`
	Name       string      `json:"name"`
	IsDefault  bool        `json:"is_default"`
	Version    int         `json:"version"`
	Operations []RoutingOp `json:"operations"`
}

// ListRoutings lists routings with their operations, of one product when itemID is set.
func (s *Service) ListRoutings(ctx context.Context, companyID, itemID uuid.UUID) ([]Routing, error) {
	out := []Routing{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = routingsTx(ctx, tx, companyID, itemID, uuid.Nil)
		return err
	})
	return out, err
}

// routingsTx reads routings with their operations: all of the company, of one product, or one of them.
func routingsTx(ctx context.Context, tx pgx.Tx, companyID, itemID, routingID uuid.UUID) ([]Routing, error) {
	rows, err := tx.Query(ctx, `
		SELECT r.id, r.item_id, i.code, i.name, r.code, r.name, r.is_default, r.version
		FROM mfg.routings r JOIN inventory.items i ON i.id = r.item_id
		WHERE r.company_id = $1 AND ($2::uuid IS NULL OR r.item_id = $2) AND ($3::uuid IS NULL OR r.id = $3)
		ORDER BY i.code, r.code, r.id LIMIT 500`, companyID, nullUUID(itemID), nullUUID(routingID))
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Routing, error) {
		var x Routing
		err := r.Scan(&x.ID, &x.ItemID, &x.ItemCode, &x.ItemName, &x.Code, &x.Name, &x.IsDefault, &x.Version)
		x.Operations = []RoutingOp{}
		return x, err
	})
	if err != nil || len(out) == 0 {
		return out, err
	}
	byID := map[uuid.UUID]int{}
	ids := make([]uuid.UUID, len(out))
	for i, r := range out {
		byID[r.ID], ids[i] = i, r.ID
	}
	ops, err := tx.Query(ctx, `
		SELECT o.routing_id, o.seq, o.work_center_id, w.code, w.name, coalesce(o.description, ''), o.setup_minutes, o.run_minutes_per_unit
		FROM mfg.routing_operations o JOIN mfg.work_centers w ON w.id = o.work_center_id
		WHERE o.routing_id = ANY($1) ORDER BY o.routing_id, o.seq`, ids)
	if err != nil {
		return nil, err
	}
	defer ops.Close()
	for ops.Next() {
		var rid uuid.UUID
		var op RoutingOp
		if err := ops.Scan(&rid, &op.Seq, &op.WorkCenterID, &op.WorkCenterCode, &op.WorkCenterName, &op.Description, &op.SetupMinutes, &op.RunMinutesPerUnit); err != nil {
			return nil, err
		}
		out[byID[rid]].Operations = append(out[byID[rid]].Operations, op)
	}
	return out, ops.Err()
}

// OpenSuggestions is the latest MRP run and its suggestions still open (not yet made into orders).
type OpenSuggestions struct {
	RunID       *uuid.UUID   `json:"run_id"`
	RunDate     *string      `json:"run_date"`
	RanAt       *time.Time   `json:"ran_at"`
	Suggestions []Suggestion `json:"suggestions"`
}

// LatestSuggestions returns the open suggestions of the company's latest MRP run.
func (s *Service) LatestSuggestions(ctx context.Context, companyID uuid.UUID) (OpenSuggestions, error) {
	out := OpenSuggestions{Suggestions: []Suggestion{}}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var runID uuid.UUID
		var runDate time.Time
		var ranAt time.Time
		err := tx.QueryRow(ctx, `SELECT id, run_date, created_at FROM mfg.mrp_runs WHERE company_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`,
			companyID).Scan(&runID, &runDate, &ranAt)
		if err == pgx.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		d := runDate.Format("2006-01-02")
		out.RunID, out.RunDate, out.RanAt = &runID, &d, &ranAt
		rows, err := tx.Query(ctx, `
			SELECT s.id, s.item_id, i.name, s.kind, s.qty, coalesce(s.net_qty, s.qty), s.need_date, coalesce(s.order_date, s.need_date),
			       coalesce(s.lead_time_days, 0), coalesce(s.low_level_code, 0), s.vendor_id
			FROM mfg.mrp_suggestions s JOIN inventory.items i ON i.id = s.item_id
			WHERE s.mrp_run_id = $1 AND s.status = 'open'
			ORDER BY s.low_level_code, s.order_date, i.name, s.id`, runID)
		if err != nil {
			return err
		}
		out.Suggestions, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Suggestion, error) {
			var x Suggestion
			err := r.Scan(&x.ID, &x.ItemID, &x.ItemName, &x.Kind, &x.Qty, &x.NetQty, &x.NeedDate, &x.OrderDate, &x.LeadTimeDays, &x.LowLevelCode, &x.VendorID)
			x.Late = x.OrderDate.Before(runDate)
			return x, err
		})
		return err
	})
	return out, err
}
