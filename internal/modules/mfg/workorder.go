package mfg

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// WorkOrderSource is the source_type of material issues and closing entries of a work order.
const WorkOrderSource = "mfg.work_order"

// Account roles used by production. Overhead absorbed is credited to Production Variance because
// the chart of accounts has no separate "overhead absorbed" account.
const (
	roleWIP                = "wip"
	roleProductionVariance = "production_variance"
)

var sixty = dec.I(60)

// Work order events (outbox). Payloads: WorkOrder for created, cancelled, materials_issued,
// output_reported, done and closed; WorkOrderReleased and WorkOrderCompleted below.
const (
	EventWorkOrderCreated   = "mfg.work_order.created"
	EventWorkOrderReleased  = "mfg.work_order.released"  // the warehouse can pick the materials
	EventWorkOrderCompleted = "mfg.work_order.completed" // every output report: the warehouse can put the goods away
	EventWorkOrderDone      = "mfg.work_order.done"      // production finished (also sent as completed)
	EventWorkOrderClosed    = "mfg.work_order.closed"
)

// Costing methods of a work order (mfg.work_orders.costing).
const (
	CostingActual   = "actual"   // output carries what it actually cost
	CostingStandard = "standard" // output enters stock at standard; the difference goes to Production Variance
)

// WorkCenterInput is a machine or work station. Rates are per hour.
type WorkCenterInput struct {
	CompanyID      uuid.UUID   `json:"-"`
	Code           string      `json:"code"`
	Name           string      `json:"name"`
	CapacityPerDay dec.Decimal `json:"capacity_per_day"`
	LaborRate      dec.Decimal `json:"labor_rate"`
	MachineRate    dec.Decimal `json:"machine_rate"`
	OverheadRate   dec.Decimal `json:"overhead_rate"`
}

// CreateWorkCenter adds a work center.
func (s *Service) CreateWorkCenter(ctx context.Context, in WorkCenterInput) (uuid.UUID, error) {
	wcID := ids.New()
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if in.Code == "" || in.Name == "" {
			return apperr.Validation("name_required", "a work center needs a code and a name")
		}
		if in.LaborRate.IsNegative() || in.MachineRate.IsNegative() || in.OverheadRate.IsNegative() {
			return apperr.Validation("bad_rate", "rates cannot be negative")
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO mfg.work_centers (id, tenant_id, company_id, code, name, capacity_per_day, labor_rate, machine_rate, overhead_rate, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)`,
			wcID, id.TenantID, in.CompanyID, in.Code, in.Name, in.CapacityPerDay, dec.Money(in.LaborRate), dec.Money(in.MachineRate), dec.Money(in.OverheadRate), nullUUID(id.UserID))
		if err != nil {
			return mapUnique(err, "work center "+in.Code)
		}
		return record(ctx, tx, "mfg.work_center", wcID, audit.ActionCreate, nil, in, "")
	})
	return wcID, err
}

// RoutingOpInput is one step of a routing.
type RoutingOpInput struct {
	Seq               int         `json:"seq"`
	WorkCenterID      uuid.UUID   `json:"work_center_id"`
	Description       string      `json:"description"`
	SetupMinutes      dec.Decimal `json:"setup_minutes"`
	RunMinutesPerUnit dec.Decimal `json:"run_minutes_per_unit"`
}

// RoutingInput is the list of operations that make a product.
type RoutingInput struct {
	CompanyID  uuid.UUID        `json:"-"`
	ItemID     uuid.UUID        `json:"item_id"`
	Code       string           `json:"code"`
	Name       string           `json:"name"`
	Operations []RoutingOpInput `json:"operations"`
}

// CreateRouting adds a routing with its operations.
func (s *Service) CreateRouting(ctx context.Context, in RoutingInput) (uuid.UUID, error) {
	rID := ids.New()
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if in.Code == "" || len(in.Operations) == 0 {
			return apperr.Validation("no_operations", "a routing needs a code and at least one operation")
		}
		if in.Name == "" {
			in.Name = in.Code
		}
		if _, err := tx.Exec(ctx, `INSERT INTO mfg.routings (id, tenant_id, company_id, item_id, code, name, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			rID, id.TenantID, in.CompanyID, in.ItemID, in.Code, in.Name, nullUUID(id.UserID)); err != nil {
			return mapUnique(err, "routing "+in.Code)
		}
		for i, op := range in.Operations {
			if op.Seq == 0 {
				op.Seq = (i + 1) * 10
			}
			if op.SetupMinutes.IsNegative() || op.RunMinutesPerUnit.IsNegative() {
				return apperr.Validation("bad_minutes", "operation times cannot be negative")
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.routing_operations (id, tenant_id, routing_id, seq, work_center_id, description, setup_minutes, run_minutes_per_unit)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				ids.New(), id.TenantID, rID, op.Seq, op.WorkCenterID, nullStr(op.Description), op.SetupMinutes, op.RunMinutesPerUnit); err != nil {
				return mapUnique(err, "operation")
			}
		}
		return record(ctx, tx, "mfg.routing", rID, audit.ActionCreate, nil, in, "")
	})
	return rID, err
}

// WorkOrderInput plans the production of a quantity of a product.
type WorkOrderInput struct {
	CompanyID   uuid.UUID   `json:"-"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	Date        time.Time   `json:"date"`
	ItemID      uuid.UUID   `json:"item_id"`
	BomID       uuid.UUID   `json:"bom_id"`     // default recipe when empty
	RoutingID   uuid.UUID   `json:"routing_id"` // the recipe's routing when empty
	Qty         dec.Decimal `json:"qty"`
	// ManualIssue: materials are issued to work in progress by hand. Otherwise they are
	// backflushed (consumed automatically) when output is reported.
	ManualIssue      bool       `json:"manual_issue"`
	PlannedStart     *time.Time `json:"planned_start"`
	PlannedEnd       *time.Time `json:"planned_end"`
	SalesOrderLineID uuid.UUID  `json:"sales_order_line_id"`
	Notes            string     `json:"notes"`
	// Costing is actual or standard. Empty: standard when the product is valued at standard
	// (its valuation method, or the company's), actual otherwise.
	Costing string `json:"costing"`
	// QCRequired receives the output into stock state "qc" until it is inspected. Nil: as the recipe says.
	QCRequired *bool `json:"qc_required"`
}

// WorkOrderMaterial is a component requirement of a work order, in the recipe's unit.
type WorkOrderMaterial struct {
	ItemID      uuid.UUID   `json:"item_id"`
	Uom         string      `json:"uom"`
	QtyRequired dec.Decimal `json:"qty_required"`
	QtyIssued   dec.Decimal `json:"qty_issued"`
	CostIssued  dec.Decimal `json:"cost_issued"`
}

// WorkOrderOperation is a routing step of a work order.
type WorkOrderOperation struct {
	Seq            int         `json:"seq"`
	WorkCenterID   uuid.UUID   `json:"work_center_id"`
	PlannedMinutes dec.Decimal `json:"planned_minutes"`
	ActualMinutes  dec.Decimal `json:"actual_minutes"`
	Status         string      `json:"status"`
}

// WorkOrder is a production order with its requirements and progress.
type WorkOrder struct {
	ID           uuid.UUID   `json:"id"`
	CompanyID    uuid.UUID   `json:"company_id"`
	DocNo        string      `json:"doc_no"`
	Date         time.Time   `json:"date"`
	ItemID       uuid.UUID   `json:"item_id"`
	BomID        uuid.UUID   `json:"bom_id"`
	RoutingID    uuid.UUID   `json:"routing_id"`
	WarehouseID  uuid.UUID   `json:"warehouse_id"`
	QtyPlanned   dec.Decimal `json:"qty_planned"`
	QtyDone      dec.Decimal `json:"qty_done"`
	QtyScrap     dec.Decimal `json:"qty_scrap"`
	Status       string      `json:"status"`
	Backflush    bool        `json:"backflush"`
	WipIssued    dec.Decimal `json:"wip_issued"`
	WipRelieved  dec.Decimal `json:"wip_relieved"`
	StandardCost dec.Decimal `json:"standard_cost"` // for the planned quantity
	ActualCost   dec.Decimal `json:"actual_cost"`
	Variance     dec.Decimal `json:"variance"` // actual − standard for the quantity made
	Costing      string      `json:"costing"`
	// VariancePosted is what the work order has posted to Production Variance: completion
	// variances under standard costing, and unused work in progress on close.
	VariancePosted dec.Decimal `json:"variance_posted"`
	// QCRequired: output is received into stock state "qc" and waits for InspectOutput.
	QCRequired    bool                 `json:"qc_required"`
	QtyQCPending  dec.Decimal          `json:"qty_qc_pending"`
	QtyQCAccepted dec.Decimal          `json:"qty_qc_accepted"`
	QtyQCRejected dec.Decimal          `json:"qty_qc_rejected"`
	Materials     []WorkOrderMaterial  `json:"materials"`
	Operations    []WorkOrderOperation `json:"operations"`
}

// CreateWorkOrder plans a work order: it explodes the recipe into material requirements, copies the
// routing operations and works out the standard cost at current component costs and rates.
func (s *Service) CreateWorkOrder(ctx context.Context, in WorkOrderInput) (WorkOrder, error) {
	var out WorkOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if !in.Qty.IsPositive() {
			return apperr.Validation("bad_qty", "the quantity to make must be greater than zero")
		}
		date := dateOrToday(in.Date)
		var bom Bom
		var err error
		if in.BomID != uuid.Nil {
			bom, err = loadBom(ctx, tx, in.BomID)
		} else {
			// The recipe version valid on the order date (ADR-0015).
			bom, err = bomOn(ctx, tx, in.CompanyID, in.ItemID, date, false)
		}
		if err != nil {
			return err
		}
		if in.ItemID == uuid.Nil {
			in.ItemID = bom.ItemID
		}
		if bom.ItemID != in.ItemID || bom.Kind == "virtual" || bom.Kind == "disassembly" {
			return apperr.Validation("bom_mismatch", "the recipe cannot be used to make this product")
		}
		if in.RoutingID == uuid.Nil {
			in.RoutingID = bom.RoutingID
		}
		qc := bom.QCRequired
		if in.QCRequired != nil {
			qc = *in.QCRequired
		}
		costing, itemStd, err := workOrderCosting(ctx, tx, in.CompanyID, in.ItemID, in.Costing)
		if err != nil {
			return err
		}
		woID := ids.New()
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, WorkOrderSource, "WO")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO mfg.work_orders (id, tenant_id, company_id, doc_no, doc_date, item_id, bom_id, routing_id, warehouse_id, qty_planned,
				planned_start, planned_end, sales_order_line_id, backflush, notes, created_by, updated_by, costing, qc_required)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $16, $17, $18)`,
			woID, id.TenantID, in.CompanyID, docNo, date, in.ItemID, bom.ID, nullUUID(in.RoutingID), in.WarehouseID, in.Qty,
			in.PlannedStart, in.PlannedEnd, nullUUID(in.SalesOrderLineID), !in.ManualIssue, nullStr(in.Notes), nullUUID(id.UserID), costing, qc); err != nil {
			return fmt.Errorf("mfg: insert work order: %w", err)
		}
		ratio := dec.Div(in.Qty, bom.OutputQty)
		std := dec.Zero
		for _, l := range bom.Lines {
			need := dec.Qty(l.Qty.Mul(ratio).Mul(hundred.Add(l.ScrapPct)).Div(hundred))
			comp, err := inventory.GetItem(ctx, tx, l.ItemID)
			if err != nil {
				return err
			}
			conv, err := inventory.ToBase(ctx, tx, comp, comp.StdQty2PerQty, need, l.UomID)
			if err != nil {
				return err
			}
			cost, err := itemAvgCost(ctx, tx, in.CompanyID, l.ItemID)
			if err != nil {
				return err
			}
			std = std.Add(dec.Money(conv.Qty.Mul(cost)))
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.work_order_materials (id, tenant_id, work_order_id, item_id, uom_id, qty_required) VALUES ($1, $2, $3, $4, $5, $6)`,
				ids.New(), id.TenantID, woID, l.ItemID, l.UomID, need); err != nil {
				return err
			}
		}
		for _, c := range bom.Charges {
			std = std.Add(dec.Money(c.AmountPerUnit.Mul(in.Qty)))
		}
		if in.RoutingID != uuid.Nil {
			rows, err := tx.Query(ctx, `
				SELECT o.seq, o.work_center_id, o.setup_minutes + o.run_minutes_per_unit * $2::numeric, w.labor_rate + w.machine_rate + w.overhead_rate
				FROM mfg.routing_operations o JOIN mfg.work_centers w ON w.id = o.work_center_id WHERE o.routing_id = $1 ORDER BY o.seq`, in.RoutingID, in.Qty)
			if err != nil {
				return err
			}
			type op struct {
				seq     int
				wc      uuid.UUID
				minutes dec.Decimal
				rate    dec.Decimal
			}
			var ops []op
			for rows.Next() {
				var o op
				if err := rows.Scan(&o.seq, &o.wc, &o.minutes, &o.rate); err != nil {
					rows.Close()
					return err
				}
				ops = append(ops, o)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if len(ops) == 0 {
				return apperr.Validation("routing_not_found", "the routing has no operations")
			}
			for _, o := range ops {
				std = std.Add(dec.Money(dec.Div(o.minutes.Mul(o.rate), sixty)))
				if _, err := tx.Exec(ctx, `
					INSERT INTO mfg.work_order_operations (id, tenant_id, work_order_id, operation_seq, work_center_id, planned_minutes) VALUES ($1, $2, $3, $4, $5, $6)`,
					ids.New(), id.TenantID, woID, o.seq, o.wc, dec.Qty(o.minutes)); err != nil {
					return err
				}
			}
		}
		// Under standard costing the item's own standard cost, when it has one, is the standard the
		// output enters stock at, so the work order's standard and variance use it too.
		if costing == CostingStandard && itemStd.IsPositive() {
			std = dec.Money(itemStd.Mul(in.Qty))
		}
		if _, err := tx.Exec(ctx, `UPDATE mfg.work_orders SET standard_cost = $2 WHERE id = $1`, woID, std); err != nil {
			return err
		}
		if out, err = loadWorkOrder(ctx, tx, woID, false); err != nil {
			return err
		}
		return record(ctx, tx, "mfg.work_order", woID, audit.ActionCreate, nil, out, "mfg.work_order.created")
	})
	return out, err
}

func loadWorkOrder(ctx context.Context, tx pgx.Tx, woID uuid.UUID, lock bool) (WorkOrder, error) {
	var w WorkOrder
	var routing *uuid.UUID
	q := `SELECT id, company_id, doc_no, doc_date, item_id, bom_id, routing_id, warehouse_id, qty_planned, qty_done, qty_scrap, status, backflush,
		wip_issued, wip_relieved, standard_cost, actual_cost, variance, costing, variance_posted, qc_required, qty_qc_pending, qty_qc_accepted, qty_qc_rejected
		FROM mfg.work_orders WHERE id = $1`
	if lock {
		q += ` FOR UPDATE`
	}
	err := tx.QueryRow(ctx, q, woID).Scan(&w.ID, &w.CompanyID, &w.DocNo, &w.Date, &w.ItemID, &w.BomID, &routing, &w.WarehouseID, &w.QtyPlanned, &w.QtyDone, &w.QtyScrap,
		&w.Status, &w.Backflush, &w.WipIssued, &w.WipRelieved, &w.StandardCost, &w.ActualCost, &w.Variance, &w.Costing, &w.VariancePosted,
		&w.QCRequired, &w.QtyQCPending, &w.QtyQCAccepted, &w.QtyQCRejected)
	if err == pgx.ErrNoRows {
		return w, apperr.NotFound("work order")
	}
	if err != nil {
		return w, err
	}
	if routing != nil {
		w.RoutingID = *routing
	}
	rows, err := tx.Query(ctx, `
		SELECT m.item_id, u.code, m.qty_required, m.qty_issued, m.cost_issued FROM mfg.work_order_materials m JOIN inventory.uoms u ON u.id = m.uom_id
		WHERE m.work_order_id = $1 ORDER BY m.id`, woID)
	if err != nil {
		return w, err
	}
	for rows.Next() {
		var m WorkOrderMaterial
		if err := rows.Scan(&m.ItemID, &m.Uom, &m.QtyRequired, &m.QtyIssued, &m.CostIssued); err != nil {
			rows.Close()
			return w, err
		}
		w.Materials = append(w.Materials, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return w, err
	}
	rows, err = tx.Query(ctx, `SELECT operation_seq, work_center_id, planned_minutes, actual_minutes, status FROM mfg.work_order_operations WHERE work_order_id = $1 ORDER BY operation_seq`, woID)
	if err != nil {
		return w, err
	}
	defer rows.Close()
	for rows.Next() {
		var o WorkOrderOperation
		if err := rows.Scan(&o.Seq, &o.WorkCenterID, &o.PlannedMinutes, &o.ActualMinutes, &o.Status); err != nil {
			return w, err
		}
		w.Operations = append(w.Operations, o)
	}
	return w, rows.Err()
}

// GetWorkOrder returns a work order.
func (s *Service) GetWorkOrder(ctx context.Context, woID uuid.UUID) (WorkOrder, error) {
	var out WorkOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = loadWorkOrder(ctx, tx, woID, false)
		return err
	})
	return out, err
}

func wrongState(w WorkOrder, action string) error {
	return apperr.Conflict("wrong_state", "work order %s is %s: it cannot be %s", w.DocNo, w.Status, action)
}

// ReleaseWorkOrder moves a planned work order to the shop floor.
func (s *Service) ReleaseWorkOrder(ctx context.Context, woID uuid.UUID) (WorkOrder, error) {
	return s.setStatus(ctx, woID, "released", "released", "planned")
}

// CancelWorkOrder cancels a work order nothing has been issued to or produced on.
func (s *Service) CancelWorkOrder(ctx context.Context, woID uuid.UUID) (WorkOrder, error) {
	return s.setStatus(ctx, woID, "cancelled", "cancelled", "planned", "released")
}

func (s *Service) setStatus(ctx context.Context, woID uuid.UUID, status, action string, from ...string) (WorkOrder, error) {
	var out WorkOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		w, err := loadWorkOrder(ctx, tx, woID, true)
		if err != nil {
			return err
		}
		ok := false
		for _, f := range from {
			ok = ok || w.Status == f
		}
		if !ok || w.WipIssued.IsPositive() || w.QtyDone.IsPositive() {
			return wrongState(w, action)
		}
		if _, err := tx.Exec(ctx, `UPDATE mfg.work_orders SET status = $2, updated_at = now(), version = version + 1 WHERE id = $1`, woID, status); err != nil {
			return err
		}
		if out, err = loadWorkOrder(ctx, tx, woID, false); err != nil {
			return err
		}
		action := audit.ActionUpdate
		if status == "cancelled" {
			action = audit.ActionCancel
		}
		// Release reserves the materials still to issue; cancel gives the reservations back.
		picks, err := syncReservations(ctx, tx, woID, status)
		if err != nil {
			return err
		}
		if status != "released" {
			return record(ctx, tx, "mfg.work_order", woID, action, w, out, "mfg.work_order."+status)
		}
		// Release: the event carries the materials to pick, in base units, for the warehouse.
		if err := record(ctx, tx, "mfg.work_order", woID, action, w, out, ""); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventWorkOrderReleased, "mfg.work_order", woID, WorkOrderReleased{WorkOrder: out, Picks: picks})
	})
	return out, err
}

// IssueLine issues one component to a work order, in the recipe's unit.
type IssueLine struct {
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"`
	Qty    dec.Decimal `json:"qty"`
}

// IssueInput issues materials to work in progress. No lines = everything still required.
type IssueInput struct {
	WorkOrderID uuid.UUID   `json:"-"`
	Date        time.Time   `json:"date"`
	Lines       []IssueLine `json:"lines"`
}

// IssueMaterials moves components out of stock into work in progress: Dr WIP / Cr Inventory at cost.
func (s *Service) IssueMaterials(ctx context.Context, in IssueInput) (WorkOrder, error) {
	var out WorkOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		w, err := loadWorkOrder(ctx, tx, in.WorkOrderID, true)
		if err != nil {
			return err
		}
		if w.Status != "released" && w.Status != "in_progress" {
			return wrongState(w, "issued to")
		}
		lines := in.Lines
		if len(lines) == 0 {
			for _, m := range w.Materials {
				if rest := m.QtyRequired.Sub(m.QtyIssued); rest.IsPositive() {
					lines = append(lines, IssueLine{ItemID: m.ItemID, Qty: rest})
				}
			}
		}
		if len(lines) == 0 {
			return apperr.Validation("nothing_to_issue", "all materials of this work order are already issued")
		}
		date := dateOrToday(in.Date)
		uomOf := map[uuid.UUID]string{}
		for _, m := range w.Materials {
			uomOf[m.ItemID] = m.Uom
		}
		total := dec.Zero
		var jl []acct.Line
		for _, l := range lines {
			uom, ok := uomOf[l.ItemID]
			if !ok {
				return apperr.Validation("not_a_material", "the item is not a material of this work order")
			}
			rs, err := resolveInput(ctx, tx, w.CompanyID, w.WarehouseID, date, InputLine{ItemID: l.ItemID, LotID: l.LotID, Qty: l.Qty, Uom: uom})
			if err != nil {
				return err
			}
			moves := make([]inventory.Move, len(rs))
			for i, r := range rs {
				moves[i] = inventory.Move{Date: date, ItemID: r.item.ID, LotID: r.lotID, WarehouseID: w.WarehouseID, Qty: r.qty.Neg(), Qty2: r.qty2.Neg(),
					MoveType: "consume", SourceType: WorkOrderSource, SourceID: w.ID}
			}
			posted, err := inventory.Post(ctx, tx, w.CompanyID, moves)
			if err != nil {
				return err
			}
			cost := dec.Zero
			for _, p := range posted {
				cost = cost.Add(p.Cost())
			}
			jl = append(jl, acct.Cr(acct.RoleInventory, cost).WithItem(rs[0].item.ID, rs[0].item.CategoryID))
			total = total.Add(cost)
			if _, err := tx.Exec(ctx, `UPDATE mfg.work_order_materials SET qty_issued = qty_issued + $3, cost_issued = cost_issued + $4 WHERE work_order_id = $1 AND item_id = $2`,
				w.ID, l.ItemID, l.Qty, cost); err != nil {
				return err
			}
		}
		jl = append(jl, acct.Dr(roleWIP, total))
		if _, err := acct.Post(ctx, tx, acct.Journal{CompanyID: w.CompanyID, Date: date, SourceType: WorkOrderSource, SourceID: w.ID,
			Memo: "Materials issued to " + w.DocNo, Lines: jl}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mfg.work_orders SET wip_issued = wip_issued + $2, status = 'in_progress', updated_at = now(), version = version + 1 WHERE id = $1`, w.ID, total); err != nil {
			return err
		}
		// What was issued no longer needs holding; the rest stays reserved.
		if _, err := syncReservations(ctx, tx, w.ID, "in_progress"); err != nil {
			return err
		}
		if out, err = loadWorkOrder(ctx, tx, w.ID, false); err != nil {
			return err
		}
		return record(ctx, tx, "mfg.work_order", w.ID, audit.ActionPost, w, out, "mfg.work_order.materials_issued")
	})
	return out, err
}

// OperationInput reports time spent on an operation.
type OperationInput struct {
	WorkOrderID uuid.UUID   `json:"-"`
	Seq         int         `json:"seq"`
	Minutes     dec.Decimal `json:"minutes"` // added to the time already reported
	WorkerID    uuid.UUID   `json:"worker_id"`
	Done        bool        `json:"done"`
}

// RecordOperation adds actual minutes to an operation. The time is costed when output is reported.
func (s *Service) RecordOperation(ctx context.Context, in OperationInput) (WorkOrder, error) {
	var out WorkOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		w, err := loadWorkOrder(ctx, tx, in.WorkOrderID, true)
		if err != nil {
			return err
		}
		if w.Status != "released" && w.Status != "in_progress" {
			return wrongState(w, "worked on")
		}
		if in.Minutes.IsNegative() {
			return apperr.Validation("bad_minutes", "minutes cannot be negative")
		}
		status := "in_progress"
		if in.Done {
			status = "done"
		}
		tag, err := tx.Exec(ctx, `
			UPDATE mfg.work_order_operations SET actual_minutes = actual_minutes + $3, status = $4, worker_id = coalesce($5, worker_id)
			WHERE work_order_id = $1 AND operation_seq = $2`, w.ID, in.Seq, in.Minutes, status, nullUUID(in.WorkerID))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("operation")
		}
		if _, err := tx.Exec(ctx, `UPDATE mfg.work_orders SET status = 'in_progress', updated_at = now() WHERE id = $1`, w.ID); err != nil {
			return err
		}
		if out, err = loadWorkOrder(ctx, tx, w.ID, false); err != nil {
			return err
		}
		return record(ctx, tx, "mfg.work_order", w.ID, audit.ActionUpdate, w, out, "")
	})
	return out, err
}

// CompleteInput reports output of a work order. It may be called several times (partial completion).
type CompleteInput struct {
	WorkOrderID uuid.UUID   `json:"-"`
	Date        time.Time   `json:"date"`
	Qty         dec.Decimal `json:"qty"`       // good units
	ScrapQty    dec.Decimal `json:"scrap_qty"` // units made and thrown away: their cost stays on the good units
	Qty2        dec.Decimal `json:"qty2"`
	LotNo       string      `json:"lot_no"`
	ExpiryDate  *time.Time  `json:"expiry_date"`
	// ByProducts are other items that came out. With them, choose how cost is split (AllocMethod).
	ByProducts  []OutputLine `json:"by_products"`
	AllocMethod string       `json:"alloc_method"`
	// Final closes production even when less than the planned quantity was made.
	Final bool `json:"final"`
}

// CompleteWorkOrder reports output. Backflush orders consume their materials now; materials issued
// by hand are relieved from work in progress. Labor and overhead come from the routing: reported
// minutes when there are any, planned minutes otherwise, times the work center's rates.
func (s *Service) CompleteWorkOrder(ctx context.Context, in CompleteInput) (Result, error) {
	var res Result
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		w, err := loadWorkOrder(ctx, tx, in.WorkOrderID, true)
		if err != nil {
			return err
		}
		if w.Status != "released" && w.Status != "in_progress" {
			return wrongState(w, "completed")
		}
		if in.Qty.IsNegative() || in.ScrapQty.IsNegative() {
			return apperr.Validation("bad_qty", "quantities cannot be negative")
		}
		n := in.Qty.Add(in.ScrapQty)
		if !n.IsPositive() {
			return apperr.Validation("bad_qty", "report a quantity made or scrapped")
		}
		final := in.Final || !n.LessThan(w.QtyPlanned.Sub(w.QtyDone).Sub(w.QtyScrap))
		share := dec.Div(n, w.QtyPlanned)

		t := TransformInput{CompanyID: w.CompanyID, WarehouseID: w.WarehouseID, Date: in.Date, Kind: KindWorkOrder, BomID: w.BomID,
			WorkOrderID: w.ID, AllocMethod: in.AllocMethod, Notes: w.DocNo, Standard: standardFor(w)}
		if w.QCRequired {
			t.QCItemID = w.ItemID
		}
		bom, err := loadBom(ctx, tx, w.BomID)
		if err != nil {
			return err
		}
		if w.Backflush {
			for _, m := range w.Materials {
				take := dec.Qty(m.QtyRequired.Mul(share))
				if !take.IsPositive() {
					continue
				}
				// A short material with substitutes in the recipe is completed from them (ADR-0015).
				// The requirement counts as issued; each substitute gets a material row of its own.
				substituted, err := backflushSubstitutes(ctx, tx, w, bom, m, take, &t)
				if err != nil {
					return err
				}
				if !substituted {
					t.Inputs = append(t.Inputs, InputLine{ItemID: m.ItemID, Qty: take, Uom: m.Uom})
				}
				if _, err := tx.Exec(ctx, `UPDATE mfg.work_order_materials SET qty_issued = qty_issued + $3 WHERE work_order_id = $1 AND item_id = $2`, w.ID, m.ItemID, take); err != nil {
					return err
				}
			}
		}
		relief := dec.Zero
		if bal := w.WipIssued.Sub(w.WipRelieved); bal.IsPositive() {
			relief = bal
			if !final {
				relief = minDec(bal, dec.Money(w.WipIssued.Mul(share)))
			}
			t.Charges = append(t.Charges, ChargeLine{Type: "other", Description: "Materials issued", Amount: relief, CreditRole: roleWIP})
		}

		// Labor and overhead from the routing.
		rows, err := tx.Query(ctx, `
			SELECT o.id, o.operation_seq, o.planned_minutes, o.actual_minutes, o.charged_minutes, c.labor_rate, c.machine_rate + c.overhead_rate, c.name
			FROM mfg.work_order_operations o JOIN mfg.work_centers c ON c.id = o.work_center_id WHERE o.work_order_id = $1 ORDER BY o.operation_seq`, w.ID)
		if err != nil {
			return err
		}
		type opRow struct {
			id                       uuid.UUID
			seq                      int
			planned, actual, charged dec.Decimal
			labor, overhead          dec.Decimal
			name                     string
		}
		var ops []opRow
		for rows.Next() {
			var o opRow
			if err := rows.Scan(&o.id, &o.seq, &o.planned, &o.actual, &o.charged, &o.labor, &o.overhead, &o.name); err != nil {
				rows.Close()
				return err
			}
			ops = append(ops, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, o := range ops {
			minutes := dec.Qty(o.planned.Mul(share))
			if o.actual.IsPositive() {
				open := o.actual.Sub(o.charged)
				if open.IsNegative() {
					open = dec.Zero
				}
				if final {
					minutes = open
				} else {
					minutes = minDec(minutes, open)
				}
			}
			if !minutes.IsPositive() {
				continue
			}
			t.Charges = append(t.Charges,
				ChargeLine{Type: "labor", Description: fmt.Sprintf("Labor: %s (op %d)", o.name, o.seq), Amount: dec.Money(dec.Div(minutes.Mul(o.labor), sixty)), CreditRole: acct.RoleWagesPayable},
				ChargeLine{Type: "overhead", Description: fmt.Sprintf("Machine and overhead: %s (op %d)", o.name, o.seq), Amount: dec.Money(dec.Div(minutes.Mul(o.overhead), sixty)), CreditRole: roleProductionVariance})
			status := "in_progress"
			if final {
				status = "done"
			}
			if _, err := tx.Exec(ctx, `UPDATE mfg.work_order_operations SET charged_minutes = charged_minutes + $2, status = $3 WHERE id = $1`, o.id, minutes, status); err != nil {
				return err
			}
		}
		for _, c := range bom.Charges {
			t.Charges = append(t.Charges, ChargeLine{Type: c.Type, Description: c.Description, Amount: dec.Money(c.AmountPerUnit.Mul(n)), CreditRole: c.CreditRole})
		}

		if in.Qty.IsPositive() {
			t.Outputs = append(t.Outputs, OutputLine{ItemID: w.ItemID, LotNo: in.LotNo, Qty: in.Qty, Qty2: in.Qty2, ExpiryDate: in.ExpiryDate})
		}
		for _, b := range in.ByProducts {
			b.IsWaste = false
			t.Outputs = append(t.Outputs, b)
		}
		if in.ScrapQty.IsPositive() {
			t.Outputs = append(t.Outputs, OutputLine{ItemID: w.ItemID, Qty: in.ScrapQty, IsWaste: true})
		}
		if res, err = TransformTx(ctx, tx, t); err != nil {
			return err
		}
		// Materials issued by hand reach the output only through work in progress: link their lots
		// to the output lots so the output traces back to them.
		if err := linkIssuedLots(ctx, tx, w, res, relief); err != nil {
			return err
		}

		status := "in_progress"
		if final {
			status = "done"
		}
		done := w.QtyDone.Add(in.Qty)
		// Under standard costing the output entered stock at standard and res.Variance (already in
		// the completion's journal) is the rest of what it actually cost.
		actual := w.ActualCost.Add(res.OutputCost).Add(res.Variance).Add(res.WasteCost).Add(res.LossCost)
		variance := dec.Money(actual.Sub(w.StandardCost.Mul(dec.Div(done, w.QtyPlanned))))
		if _, err = tx.Exec(ctx, `
			UPDATE mfg.work_orders SET qty_done = $2, qty_scrap = qty_scrap + $3, wip_relieved = wip_relieved + $4, actual_cost = $5, variance = $6,
				status = $7, updated_at = now(), updated_by = $8, version = version + 1, variance_posted = variance_posted + $9 WHERE id = $1`,
			w.ID, done, in.ScrapQty, relief, actual, variance, status, nullUUID(id.UserID), res.Variance); err != nil {
			return err
		}
		if w.QCRequired && in.Qty.IsPositive() {
			// The good output waits in stock state "qc" for InspectOutput.
			if _, err = tx.Exec(ctx, `UPDATE mfg.work_orders SET qty_qc_pending = qty_qc_pending + $2 WHERE id = $1`, w.ID, in.Qty); err != nil {
				return err
			}
		}
		// Backflushed materials are consumed; a finished order holds nothing any more.
		if _, err := syncReservations(ctx, tx, w.ID, status); err != nil {
			return err
		}
		after, err := loadWorkOrder(ctx, tx, w.ID, false)
		if err != nil {
			return err
		}
		event := "mfg.work_order.output_reported"
		if final {
			event = EventWorkOrderDone
		}
		if err := record(ctx, tx, "mfg.work_order", w.ID, audit.ActionPost, w, after, event); err != nil {
			return err
		}
		// Every output report also tells the warehouse what came into stock, for putaway.
		outs, err := completedOutputs(ctx, tx, w, res)
		if err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventWorkOrderCompleted, "mfg.work_order", w.ID, WorkOrderCompleted{
			WorkOrderID: w.ID, CompanyID: w.CompanyID, WarehouseID: w.WarehouseID, DocNo: w.DocNo, ItemID: w.ItemID,
			TransformationID: res.ID, TransformationNo: res.DocNo, Date: dateOrToday(in.Date), QtyGood: in.Qty, QtyScrap: in.ScrapQty,
			Final: final, Status: status, Costing: w.Costing, Variance: res.Variance, Outputs: outs})
	})
	return res, err
}

// CloseWorkOrder closes a finished work order. Whatever is still in work in progress (materials
// issued but not used) is written off to Production Variance.
func (s *Service) CloseWorkOrder(ctx context.Context, woID uuid.UUID, date time.Time) (WorkOrder, error) {
	var out WorkOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		w, err := loadWorkOrder(ctx, tx, woID, true)
		if err != nil {
			return err
		}
		if w.Status != "done" {
			return wrongState(w, "closed")
		}
		left := w.WipIssued.Sub(w.WipRelieved)
		if left.IsPositive() {
			if _, err := acct.Post(ctx, tx, acct.Journal{CompanyID: w.CompanyID, Date: dateOrToday(date), SourceType: WorkOrderSource, SourceID: w.ID,
				Memo:  "Close " + w.DocNo + ": unused work in progress",
				Lines: []acct.Line{acct.Dr(roleProductionVariance, left), acct.Cr(roleWIP, left)}}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE mfg.work_orders SET status = 'closed', wip_relieved = wip_issued, actual_cost = actual_cost + $2, variance = variance + $2,
				variance_posted = variance_posted + $2, updated_at = now(), version = version + 1 WHERE id = $1`, woID, left); err != nil {
			return err
		}
		if out, err = loadWorkOrder(ctx, tx, woID, false); err != nil {
			return err
		}
		return record(ctx, tx, "mfg.work_order", woID, audit.ActionUpdate, w, out, "mfg.work_order.closed")
	})
	return out, err
}

// ---------- subcontracting ----------

// SubcontractInput sends materials to a vendor who makes a product from them for a fee.
type SubcontractInput struct {
	CompanyID   uuid.UUID   `json:"-"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	Date        time.Time   `json:"date"`
	VendorID    uuid.UUID   `json:"vendor_id"`
	ItemID      uuid.UUID   `json:"item_id"` // the product that comes back
	Qty         dec.Decimal `json:"qty"`
	FeePerUnit  dec.Decimal `json:"fee_per_unit"`
	Materials   []InputLine `json:"materials"`
	Notes       string      `json:"notes"`
}

// SubcontractOrder is the state of a subcontract order.
type SubcontractOrder struct {
	ID          uuid.UUID   `json:"id"`
	DocNo       string      `json:"doc_no"`
	Date        time.Time   `json:"date"`
	Status      string      `json:"status"`
	VendorID    uuid.UUID   `json:"vendor_id"`
	VendorName  string      `json:"vendor_name,omitempty"`
	ItemID      uuid.UUID   `json:"item_id"`
	ItemCode    string      `json:"item_code,omitempty"`
	ItemName    string      `json:"item_name,omitempty"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	QtyOrdered  dec.Decimal `json:"qty_ordered"`
	QtyReceived dec.Decimal `json:"qty_received"`
	FeePerUnit  dec.Decimal `json:"fee_per_unit"`
}

// SendSubcontract creates the order and moves the materials to "with the subcontractor"
// (stock state in_transit). The stock is still ours, so its value does not move.
func (s *Service) SendSubcontract(ctx context.Context, in SubcontractInput) (SubcontractOrder, error) {
	var out SubcontractOrder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if !in.Qty.IsPositive() || in.FeePerUnit.IsNegative() {
			return apperr.Validation("bad_qty", "the quantity must be greater than zero and the fee cannot be negative")
		}
		if len(in.Materials) == 0 {
			return apperr.Validation("no_inputs", "send at least one material")
		}
		date := dateOrToday(in.Date)
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "mfg.subcontract", "SC")
		if err != nil {
			return err
		}
		out = SubcontractOrder{ID: ids.New(), DocNo: docNo, Date: date, Status: "sent", VendorID: in.VendorID, ItemID: in.ItemID,
			WarehouseID: in.WarehouseID, QtyOrdered: in.Qty, FeePerUnit: dec.Money(in.FeePerUnit)}
		if _, err := tx.Exec(ctx, `
			INSERT INTO mfg.subcontract_orders (id, tenant_id, company_id, doc_no, doc_date, vendor_id, item_id, warehouse_id, qty_ordered, fee_per_unit, status, notes, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'sent', $11, $12, $12)`,
			out.ID, id.TenantID, in.CompanyID, docNo, date, in.VendorID, in.ItemID, in.WarehouseID, in.Qty, dec.Money(in.FeePerUnit), nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
			return mapUnique(err, "subcontract order")
		}
		lineNo := 0
		var moves []inventory.Move
		for _, m := range in.Materials {
			rs, err := resolveInput(ctx, tx, in.CompanyID, in.WarehouseID, date, m)
			if err != nil {
				return err
			}
			for _, r := range rs {
				lineNo++
				mv := inventory.Move{Date: date, ItemID: r.item.ID, LotID: r.lotID, WarehouseID: in.WarehouseID, MoveType: "state_change",
					SourceType: "mfg.subcontract", SourceID: out.ID, PartyID: in.VendorID, PoolNeutral: true}
				from, to := mv, mv
				from.State, from.Qty, from.Qty2 = inventory.StateAvailable, r.qty.Neg(), r.qty2.Neg()
				to.State, to.Qty, to.Qty2 = inventory.StateInTransit, r.qty, r.qty2
				moves = append(moves, from, to)
				if _, err := tx.Exec(ctx, `
					INSERT INTO mfg.subcontract_order_lines (id, tenant_id, subcontract_order_id, line_no, item_id, lot_id, qty, qty2) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
					ids.New(), id.TenantID, out.ID, lineNo, r.item.ID, r.lotID, r.qty, r.qty2); err != nil {
					return err
				}
			}
		}
		if _, err = inventory.Post(ctx, tx, in.CompanyID, moves); err != nil {
			return err
		}
		return record(ctx, tx, "mfg.subcontract_order", out.ID, audit.ActionCreate, nil, in, "mfg.subcontract.sent")
	})
	return out, err
}

// SubcontractReceiveInput receives finished goods back from the subcontractor.
type SubcontractReceiveInput struct {
	OrderID    uuid.UUID   `json:"-"`
	Date       time.Time   `json:"date"`
	Qty        dec.Decimal `json:"qty"`
	LotNo      string      `json:"lot_no"`
	ExpiryDate *time.Time  `json:"expiry_date"`
	Final      bool        `json:"final"` // nothing more will come back: use up all materials sent
}

// ReceiveSubcontract takes the product into stock at the cost of the materials used plus the
// vendor's fee, and books the fee as a bill owed to the vendor.
func (s *Service) ReceiveSubcontract(ctx context.Context, in SubcontractReceiveInput) (Result, error) {
	var res Result
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var companyID, vendorID, itemID, warehouseID uuid.UUID
		var ordered, received, fee dec.Decimal
		var status, docNo string
		err := tx.QueryRow(ctx, `
			SELECT company_id, vendor_id, item_id, warehouse_id, qty_ordered, qty_received, fee_per_unit, status, doc_no
			FROM mfg.subcontract_orders WHERE id = $1 FOR UPDATE`, in.OrderID).Scan(&companyID, &vendorID, &itemID, &warehouseID, &ordered, &received, &fee, &status, &docNo)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("subcontract order")
		}
		if err != nil {
			return err
		}
		if status != "sent" && status != "partially_received" {
			return apperr.Conflict("wrong_state", "subcontract order %s is %s: nothing can be received on it", docNo, status)
		}
		if !in.Qty.IsPositive() {
			return apperr.Validation("bad_qty", "the quantity received must be greater than zero")
		}
		final := in.Final || !in.Qty.LessThan(ordered.Sub(received))
		share := dec.Div(in.Qty, ordered)
		rows, err := tx.Query(ctx, `SELECT id, item_id, lot_id, qty, qty_consumed FROM mfg.subcontract_order_lines WHERE subcontract_order_id = $1 ORDER BY line_no`, in.OrderID)
		if err != nil {
			return err
		}
		type line struct {
			id, item, lot uuid.UUID
			qty, used     dec.Decimal
		}
		var lines []line
		for rows.Next() {
			var l line
			if err := rows.Scan(&l.id, &l.item, &l.lot, &l.qty, &l.used); err != nil {
				rows.Close()
				return err
			}
			lines = append(lines, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		t := TransformInput{CompanyID: companyID, WarehouseID: warehouseID, Date: in.Date, Kind: KindSubcontract, Notes: docNo,
			Outputs: []OutputLine{{ItemID: itemID, LotNo: in.LotNo, Qty: in.Qty, ExpiryDate: in.ExpiryDate}},
			Charges: []ChargeLine{{Type: "other", Description: "Subcontract fee " + docNo, Amount: dec.Money(fee.Mul(in.Qty)), CreditRole: acct.RoleAP, PartyID: vendorID}}}
		for _, l := range lines {
			left := l.qty.Sub(l.used)
			take := left
			if !final {
				take = minDec(left, dec.Qty(l.qty.Mul(share)))
			}
			if !take.IsPositive() {
				continue
			}
			t.Inputs = append(t.Inputs, InputLine{ItemID: l.item, LotID: l.lot, Qty: take, State: inventory.StateInTransit})
			if _, err := tx.Exec(ctx, `UPDATE mfg.subcontract_order_lines SET qty_consumed = qty_consumed + $2 WHERE id = $1`, l.id, take); err != nil {
				return err
			}
		}
		if res, err = TransformTx(ctx, tx, t); err != nil {
			return err
		}
		newStatus := "partially_received"
		if final {
			newStatus = "received"
		}
		if _, err = tx.Exec(ctx, `UPDATE mfg.subcontract_orders SET qty_received = qty_received + $2, status = $3, updated_at = now(), version = version + 1 WHERE id = $1`,
			in.OrderID, in.Qty, newStatus); err != nil {
			return err
		}
		after := SubcontractOrder{ID: in.OrderID, DocNo: docNo, Status: newStatus, VendorID: vendorID, ItemID: itemID, WarehouseID: warehouseID,
			QtyOrdered: ordered, QtyReceived: received.Add(in.Qty), FeePerUnit: fee}
		return record(ctx, tx, "mfg.subcontract_order", in.OrderID, audit.ActionPost, nil, after, "mfg.subcontract.received")
	})
	return res, err
}
