package wms

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Pick strategies.
const (
	PickSingle  = "single"  // one wave per order
	PickBatch   = "batch"   // all orders in one wave; the picker takes the total per bin and sorts later
	PickWave    = "wave"    // like batch, but the wave waits to be released
	PickZone    = "zone"    // one wave per zone of the warehouse, picked in parallel
	PickCluster = "cluster" // one walk, one tote per order
)

// PickLine is one line of an order to pick.
type PickLine struct {
	LineID uuid.UUID   `json:"line_id"` // the order line, stored on the task
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"` // optional: pick this lot only
	Qty    dec.Decimal `json:"qty"`
}

// PickOrder is the part of a sales order (or other demand) the warehouse must pick.
type PickOrder struct {
	SourceType string     `json:"source_type"` // e.g. sales.order
	SourceID   uuid.UUID  `json:"source_id"`
	Lines      []PickLine `json:"lines"`
}

// PickRequest asks for pick tasks.
type PickRequest struct {
	CompanyID    uuid.UUID   `json:"-"`
	WarehouseID  uuid.UUID   `json:"warehouse_id"`
	Strategy     string      `json:"strategy"`
	StagingBinID uuid.UUID   `json:"staging_bin_id"` // where picked goods are dropped; uuid.Nil = they stay in no bin
	Priority     int         `json:"priority"`
	Orders       []PickOrder `json:"orders"`
}

// Wave groups pick tasks that are walked together.
type Wave struct {
	ID        uuid.UUID `json:"id"`
	DocNo     string    `json:"doc_no"`
	Strategy  string    `json:"strategy"`
	Status    string    `json:"status"`
	ZoneBinID uuid.UUID `json:"zone_bin_id"`
}

// Shortage is demand that no bin could cover.
type Shortage struct {
	SourceID uuid.UUID   `json:"source_id"`
	LineID   uuid.UUID   `json:"line_id"`
	ItemID   uuid.UUID   `json:"item_id"`
	Qty      dec.Decimal `json:"qty"`
}

// PickPlan is the result of CreatePicks.
type PickPlan struct {
	Waves     []Wave     `json:"waves"`
	Tasks     []Task     `json:"tasks"`
	Shortages []Shortage `json:"shortages"`
}

type allocation struct {
	binID   uuid.UUID
	binPath string
	lotID   uuid.UUID
	qty     dec.Decimal
	qty2    dec.Decimal
}

type binLot struct{ bin, item, lot uuid.UUID }

// allocate finds bins to take qty of an item from: the earliest expiry first (FEFO), then pick
// faces, then walking order. Stock already promised to open pick and replenishment tasks, stock in
// frozen bins, lots that are not released (quarantine, hold) and lots past their expiry date are
// left out. taken carries what earlier lines of the same request have claimed. It returns what
// could not be covered.
func allocate(ctx context.Context, tx pgx.Tx, companyID, warehouseID, itemID, lotID uuid.UUID, qty dec.Decimal, binTypes []string, taken map[binLot]dec.Decimal) ([]allocation, dec.Decimal, error) {
	rows, err := tx.Query(ctx, `
		SELECT s.bin_id, b.path, s.lot_id, s.qty, s.qty2,
		       s.qty - coalesce((SELECT sum(t.qty - t.qty_done) FROM wms.tasks t
		                         WHERE t.from_bin_id = s.bin_id AND t.item_id = s.item_id AND t.lot_id = s.lot_id
		                           AND t.task_type IN ('pick','replenish') AND t.status IN ('open','assigned','in_progress')), 0)
		FROM wms.bin_stock s
		JOIN wms.bins b ON b.id = s.bin_id
		LEFT JOIN inventory.lots l ON l.id = s.lot_id
		WHERE s.company_id = $1 AND s.warehouse_id = $2 AND s.item_id = $3 AND s.state = 'available' AND s.qty > 0
		  AND ($4 = `+zeroUUID+` OR s.lot_id = $4) AND b.bin_type = ANY($5)
		  AND b.level = 'bin' AND NOT b.frozen AND b.deleted_at IS NULL AND coalesce(l.status, 'ok') = 'ok'
		  AND (l.expiry_date IS NULL OR l.expiry_date >= CURRENT_DATE)
		ORDER BY l.expiry_date NULLS LAST, (b.bin_type = 'pick') DESC, b.pick_sequence, b.code, s.lot_id
		FOR UPDATE OF s`, companyID, warehouseID, itemID, lotID, binTypes)
	if err != nil {
		return nil, qty, err
	}
	defer rows.Close()
	var out []allocation
	remaining := qty
	for rows.Next() {
		var a allocation
		var binQty, binQty2, free dec.Decimal
		if err := rows.Scan(&a.binID, &a.binPath, &a.lotID, &binQty, &binQty2, &free); err != nil {
			return nil, qty, err
		}
		if !remaining.IsPositive() {
			continue // drain the rows; the lock is already taken
		}
		k := binLot{a.binID, itemID, a.lotID}
		free = free.Sub(taken[k])
		if !free.IsPositive() {
			continue
		}
		a.qty = free
		if a.qty.GreaterThan(remaining) {
			a.qty = remaining
		}
		a.qty2 = dec.Qty(binQty2.Mul(a.qty).Div(binQty))
		taken[k] = taken[k].Add(a.qty)
		remaining = remaining.Sub(a.qty)
		out = append(out, a)
	}
	return out, remaining, rows.Err()
}

var pickableBins = []string{BinPick, BinBulk, BinReserve}

func createWave(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID, strategy, status string, zone uuid.UUID) (Wave, error) {
	id, _ := tenancy.From(ctx)
	docNo, err := numbering.Next(ctx, tx, companyID, "wms.wave", "WV")
	if err != nil {
		return Wave{}, err
	}
	w := Wave{ID: ids.New(), DocNo: docNo, Strategy: strategy, Status: status, ZoneBinID: zone}
	_, err = tx.Exec(ctx, `
		INSERT INTO wms.waves (id, tenant_id, company_id, warehouse_id, doc_no, strategy, status, zone_bin_id, released_at, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CASE WHEN $7 = 'released' THEN now() END, $9)`,
		w.ID, id.TenantID, companyID, warehouseID, docNo, strategy, status, nullUUID(zone), nullUUID(id.UserID))
	return w, err
}

// CreatePicks turns order lines into pick tasks using the requested strategy. Lines that cannot
// be fully covered are picked as far as stock goes and reported in Shortages.
func (s *Service) CreatePicks(ctx context.Context, in PickRequest) (PickPlan, error) {
	var out PickPlan
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = CreatePicksTx(ctx, tx, in)
		return err
	})
	return out, err
}

// CreatePicksTx is CreatePicks inside the caller's transaction.
func CreatePicksTx(ctx context.Context, tx pgx.Tx, in PickRequest) (PickPlan, error) {
	var plan PickPlan
	if in.Strategy == "" {
		in.Strategy = PickSingle
	}
	switch in.Strategy {
	case PickSingle, PickBatch, PickWave, PickZone, PickCluster:
	default:
		return plan, apperr.Validation("bad_strategy", "unknown pick strategy %q", in.Strategy)
	}
	if len(in.Orders) == 0 {
		return plan, apperr.Validation("no_orders", "nothing to pick")
	}
	if in.StagingBinID != uuid.Nil {
		b, err := stockBin(ctx, tx, in.StagingBinID)
		if err != nil {
			return plan, err
		}
		if b.WarehouseID != in.WarehouseID {
			return plan, apperr.Validation("wrong_bin", "the staging bin is in another warehouse")
		}
	}

	// A sales order is never planned to be picked beyond what it has left (order_picks.go). Orders
	// are locked in id order, so two requests for the same orders cannot wait on each other.
	in.Orders = append([]PickOrder(nil), in.Orders...)
	byID := make([]int, len(in.Orders))
	for i := range byID {
		byID[i] = i
	}
	slices.SortStableFunc(byID, func(a, b int) int { return bytes.Compare(in.Orders[a].SourceID[:], in.Orders[b].SourceID[:]) })
	for i, oi := range byID {
		if i > 0 && in.Orders[oi].SourceID != uuid.Nil && in.Orders[oi].SourceID == in.Orders[byID[i-1]].SourceID {
			return plan, apperr.Validation("duplicate_order", "order %d is in the request twice", oi+1)
		}
		var err error
		if in.Orders[oi], err = planOrderPicks(ctx, tx, in.CompanyID, in.WarehouseID, in.Orders[oi]); err != nil {
			return plan, err
		}
	}

	// 1. Allocate every line to bins.
	type planned struct {
		order int
		line  PickLine
		a     allocation
	}
	var all []planned
	taken := map[binLot]dec.Decimal{}
	for oi, o := range in.Orders {
		for li, l := range o.Lines {
			if !l.Qty.IsPositive() {
				return plan, apperr.Validation("bad_qty", "order %d line %d: quantity must be greater than zero", oi+1, li+1)
			}
			allocs, short, err := allocate(ctx, tx, in.CompanyID, in.WarehouseID, l.ItemID, l.LotID, l.Qty, pickableBins, taken)
			if err != nil {
				return plan, err
			}
			for _, a := range allocs {
				all = append(all, planned{order: oi, line: l, a: a})
			}
			if short.IsPositive() {
				plan.Shortages = append(plan.Shortages, Shortage{SourceID: o.SourceID, LineID: l.LineID, ItemID: l.ItemID, Qty: short})
			}
		}
	}
	if len(all) == 0 {
		return plan, nil
	}

	// 2. Group the allocations into waves.
	waveOf := map[string]Wave{}
	wave := func(key, status string, zone uuid.UUID) (Wave, error) {
		if w, ok := waveOf[key]; ok {
			return w, nil
		}
		w, err := createWave(ctx, tx, in.CompanyID, in.WarehouseID, in.Strategy, status, zone)
		if err != nil {
			return w, err
		}
		waveOf[key] = w
		plan.Waves = append(plan.Waves, w)
		return w, nil
	}
	for _, p := range all {
		o := in.Orders[p.order]
		var w Wave
		var err error
		tote := ""
		switch in.Strategy {
		case PickSingle:
			w, err = wave(fmt.Sprintf("order-%d", p.order), "released", uuid.Nil)
		case PickBatch:
			w, err = wave("all", "released", uuid.Nil)
		case PickWave:
			w, err = wave("all", "planned", uuid.Nil)
		case PickCluster:
			w, err = wave("all", "released", uuid.Nil)
			tote = fmt.Sprintf("T%d", p.order+1)
		case PickZone:
			zoneCode := strings.SplitN(strings.TrimPrefix(p.a.binPath, "/"), "/", 2)[0]
			var zone Bin
			if zone, err = BinByCode(ctx, tx, in.WarehouseID, zoneCode); err == nil {
				w, err = wave("zone-"+zoneCode, "released", zone.ID)
			}
		}
		if err != nil {
			return plan, err
		}
		t := Task{CompanyID: in.CompanyID, WarehouseID: in.WarehouseID, Type: TaskPick, Priority: in.Priority, ItemID: p.line.ItemID, LotID: p.a.lotID,
			FromBinID: p.a.binID, ToBinID: in.StagingBinID, Qty: p.a.qty, Qty2: p.a.qty2, WaveID: w.ID, Tote: tote,
			SourceType: o.SourceType, SourceID: o.SourceID, SourceLineID: p.line.LineID}
		if _, err := insertTask(ctx, tx, &t); err != nil {
			return plan, err
		}
		plan.Tasks = append(plan.Tasks, t)
	}
	return plan, emitTasksCreated(ctx, tx, plan.Tasks)
}

// ReleaseWave makes the tasks of a planned wave available to pickers.
func (s *Service) ReleaseWave(ctx context.Context, waveID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE wms.waves SET status = 'released', released_at = now(), updated_at = now(), version = version + 1 WHERE id = $1 AND status = 'planned'`, waveID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("wave_not_planned", "this wave is not waiting to be released")
		}
		return record(ctx, tx, "wms.wave", waveID, audit.ActionApprove, map[string]any{"status": "released"}, EventWaveReleased)
	})
}

// PickStopPart is the share of one order in a pick stop.
type PickStopPart struct {
	TaskID   uuid.UUID   `json:"task_id"`
	SourceID uuid.UUID   `json:"source_id"`
	Tote     string      `json:"tote"`
	Qty      dec.Decimal `json:"qty"`
}

// PickStop is one stop on the picker's walk: a bin and the total to take of one item and lot.
type PickStop struct {
	BinID        uuid.UUID      `json:"bin_id"`
	BinCode      string         `json:"bin_code"`
	PickSequence int            `json:"pick_sequence"`
	ItemID       uuid.UUID      `json:"item_id"`
	ItemCode     string         `json:"item_code"`
	ItemName     string         `json:"item_name"`
	LotID        uuid.UUID      `json:"lot_id"`
	Qty          dec.Decimal    `json:"qty"`
	Parts        []PickStopPart `json:"parts"`
}

// PickList returns the open stops of a wave in walking order (pick_sequence, then bin code). Tasks
// for the same bin, item and lot are merged into one stop.
func PickList(ctx context.Context, tx pgx.Tx, waveID uuid.UUID) ([]PickStop, error) {
	rows, err := tx.Query(ctx, `
		SELECT t.id, t.from_bin_id, b.code, b.pick_sequence, t.item_id, i.code, i.name, t.lot_id, t.qty - t.qty_done, coalesce(t.source_id, `+zeroUUID+`), coalesce(t.tote, '')
		FROM wms.tasks t JOIN wms.bins b ON b.id = t.from_bin_id JOIN inventory.items i ON i.id = t.item_id
		WHERE t.wave_id = $1 AND t.task_type = 'pick' AND t.status IN ('open','assigned','in_progress')
		ORDER BY b.pick_sequence, b.code, i.code, t.lot_id, t.created_at, t.id`, waveID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PickStop
	for rows.Next() {
		var st PickStop
		var p PickStopPart
		if err := rows.Scan(&p.TaskID, &st.BinID, &st.BinCode, &st.PickSequence, &st.ItemID, &st.ItemCode, &st.ItemName, &st.LotID, &p.Qty, &p.SourceID, &p.Tote); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && out[n-1].BinID == st.BinID && out[n-1].ItemID == st.ItemID && out[n-1].LotID == st.LotID {
			out[n-1].Qty = out[n-1].Qty.Add(p.Qty)
			out[n-1].Parts = append(out[n-1].Parts, p)
			continue
		}
		st.Qty, st.Parts = p.Qty, []PickStopPart{p}
		out = append(out, st)
	}
	return out, rows.Err()
}

// PickList is the service form of PickList.
func (s *Service) PickList(ctx context.Context, waveID uuid.UUID) ([]PickStop, error) {
	var out []PickStop
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = PickList(ctx, tx, waveID)
		return err
	})
	return out, err
}

// ---------- packing ----------

// PackLine is what goes into a carton.
type PackLine struct {
	ItemID uuid.UUID   `json:"item_id"`
	LotID  uuid.UUID   `json:"lot_id"`
	Qty    dec.Decimal `json:"qty"`
	Qty2   dec.Decimal `json:"qty2"`
}

// PackInput packs picked goods of one order into one carton.
type PackInput struct {
	CompanyID   uuid.UUID    `json:"-"`
	WarehouseID uuid.UUID    `json:"warehouse_id"`
	SourceType  string       `json:"source_type"`
	SourceID    uuid.UUID    `json:"source_id"`
	WaveID      uuid.UUID    `json:"wave_id"`
	BinID       uuid.UUID    `json:"bin_id"` // staging bin the goods are in; uuid.Nil = in no bin
	CartonType  string       `json:"carton_type"`
	Weight      *dec.Decimal `json:"weight"` // gross weight; nil = sum of the item weights
	Length      *dec.Decimal `json:"length"`
	Width       *dec.Decimal `json:"width"`
	Height      *dec.Decimal `json:"height"`
	Lines       []PackLine   `json:"lines"`
}

// Package is a packed carton.
type Package struct {
	ID     uuid.UUID    `json:"id"`
	DocNo  string       `json:"doc_no"`
	Weight *dec.Decimal `json:"weight"`
}

// Pack records a carton. No more can be packed for an order than was picked for it.
func (s *Service) Pack(ctx context.Context, in PackInput) (Package, error) {
	var out Package
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if len(in.Lines) == 0 {
			return apperr.Validation("no_lines", "a carton needs at least one line")
		}
		if in.SourceID == uuid.Nil {
			return apperr.Validation("source_required", "the order being packed is required")
		}
		// Serialise packing of the same order so two packers cannot both pack the last units.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, in.SourceID); err != nil {
			return err
		}
		computed := dec.Zero
		for i, l := range in.Lines {
			if !l.Qty.IsPositive() {
				return apperr.Validation("bad_qty", "line %d: quantity must be greater than zero", i+1)
			}
			var picked, packed dec.Decimal
			var unitWeight *dec.Decimal
			if err := tx.QueryRow(ctx, `
				SELECT (SELECT coalesce(sum(t.qty_done), 0) FROM wms.tasks t
				        WHERE t.source_id = $1 AND t.task_type = 'pick' AND t.item_id = $2 AND t.lot_id = $3 AND t.status <> 'cancelled'),
				       (SELECT coalesce(sum(pl.qty), 0) FROM wms.package_lines pl JOIN wms.packages p ON p.id = pl.package_id
				        WHERE p.source_id = $1 AND p.status <> 'cancelled' AND pl.item_id = $2 AND pl.lot_id = $3),
				       (SELECT weight FROM inventory.items WHERE id = $2)`, in.SourceID, l.ItemID, l.LotID).Scan(&picked, &packed, &unitWeight); err != nil {
				return err
			}
			// Earlier lines of this same carton count too.
			for _, e := range in.Lines[:i] {
				if e.ItemID == l.ItemID && e.LotID == l.LotID {
					packed = packed.Add(e.Qty)
				}
			}
			if packed.Add(l.Qty).GreaterThan(picked) {
				return apperr.Conflict("pack_exceeds_pick", "line %d: %s picked, %s already packed: cannot pack %s more", i+1, picked.String(), packed.String(), l.Qty.String())
			}
			if unitWeight != nil {
				computed = computed.Add(unitWeight.Mul(l.Qty))
			}
		}
		weight := in.Weight
		if weight == nil && computed.IsPositive() {
			weight = &computed
		}
		if weight != nil && weight.IsNegative() {
			return apperr.Validation("bad_weight", "weight cannot be negative")
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "wms.package", "PKG")
		if err != nil {
			return err
		}
		out = Package{ID: ids.New(), DocNo: docNo, Weight: weight}
		if _, err := tx.Exec(ctx, `
			INSERT INTO wms.packages (id, tenant_id, company_id, warehouse_id, doc_no, source_type, source_id, wave_id, bin_id, carton_type, weight, length, width, height, packed_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			out.ID, id.TenantID, in.CompanyID, in.WarehouseID, docNo, nullStr(in.SourceType), in.SourceID, nullUUID(in.WaveID), nullUUID(in.BinID),
			nullStr(in.CartonType), weight, in.Length, in.Width, in.Height, nullUUID(id.UserID)); err != nil {
			return err
		}
		for i, l := range in.Lines {
			if _, err := tx.Exec(ctx, `
				INSERT INTO wms.package_lines (id, tenant_id, package_id, line_no, item_id, lot_id, qty, qty2) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				ids.New(), id.TenantID, out.ID, i+1, l.ItemID, l.LotID, l.Qty, l.Qty2); err != nil {
				return err
			}
		}
		return record(ctx, tx, "wms.package", out.ID, audit.ActionCreate, map[string]any{"doc_no": out.DocNo, "weight": out.Weight, "input": in}, EventPackagePacked)
	})
	return out, err
}

// SlipLine is one line of a packing slip.
type SlipLine struct {
	ItemCode string      `json:"item_code"`
	ItemName string      `json:"item_name"`
	LotNo    string      `json:"lot_no"`
	Qty      dec.Decimal `json:"qty"`
	Uom      string      `json:"uom"`
}

// SlipCarton is one carton of a packing slip.
type SlipCarton struct {
	PackageID  uuid.UUID   `json:"package_id"`
	DocNo      string      `json:"doc_no"`
	CartonType string      `json:"carton_type"`
	Weight     dec.Decimal `json:"weight"`
	TrackingNo string      `json:"tracking_no"`
	Status     string      `json:"status"`
	Lines      []SlipLine  `json:"lines"`
}

// PackingSlip is the document that goes with the goods of one order.
type PackingSlip struct {
	SourceType  string       `json:"source_type"`
	SourceID    uuid.UUID    `json:"source_id"`
	Cartons     []SlipCarton `json:"cartons"`
	CartonCount int          `json:"carton_count"`
	TotalQty    dec.Decimal  `json:"total_qty"`
	TotalWeight dec.Decimal  `json:"total_weight"`
}

// GetPackingSlip builds the packing slip of an order from its cartons.
func (s *Service) GetPackingSlip(ctx context.Context, sourceID uuid.UUID) (PackingSlip, error) {
	slip := PackingSlip{SourceID: sourceID}
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT p.id, p.doc_no, coalesce(p.source_type, ''), coalesce(p.carton_type, ''), coalesce(p.weight, 0), coalesce(p.tracking_no, ''), p.status,
			       i.code, i.name, coalesce(l.lot_no, ''), pl.qty, coalesce(u.code, '')
			FROM wms.packages p
			JOIN wms.package_lines pl ON pl.package_id = p.id
			JOIN inventory.items i ON i.id = pl.item_id
			LEFT JOIN inventory.uoms u ON u.id = i.base_uom_id
			LEFT JOIN inventory.lots l ON l.id = pl.lot_id
			WHERE p.source_id = $1 AND p.status <> 'cancelled'
			ORDER BY p.doc_no, pl.line_no`, sourceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c SlipCarton
			var l SlipLine
			if err := rows.Scan(&c.PackageID, &c.DocNo, &slip.SourceType, &c.CartonType, &c.Weight, &c.TrackingNo, &c.Status, &l.ItemCode, &l.ItemName, &l.LotNo, &l.Qty, &l.Uom); err != nil {
				return err
			}
			if n := len(slip.Cartons); n == 0 || slip.Cartons[n-1].PackageID != c.PackageID {
				slip.Cartons = append(slip.Cartons, c)
				slip.TotalWeight = slip.TotalWeight.Add(c.Weight)
			}
			last := &slip.Cartons[len(slip.Cartons)-1]
			last.Lines = append(last.Lines, l)
			slip.TotalQty = slip.TotalQty.Add(l.Qty)
		}
		slip.CartonCount = len(slip.Cartons)
		return rows.Err()
	})
	return slip, err
}

// ---------- shipping ----------

// ShipInput dispatches packed cartons.
type ShipInput struct {
	CompanyID   uuid.UUID   `json:"-"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	Date        time.Time   `json:"date"`
	SourceType  string      `json:"source_type"`
	SourceID    uuid.UUID   `json:"source_id"`
	Carrier     string      `json:"carrier"`
	VehicleNo   string      `json:"vehicle_no"`
	TrackingNo  string      `json:"tracking_no"`
	PackageIDs  []uuid.UUID `json:"package_ids"`
}

// Shipment is a dispatched consignment.
type Shipment struct {
	ID          uuid.UUID   `json:"id"`
	DocNo       string      `json:"doc_no"`
	Status      string      `json:"status"`
	Carrier     string      `json:"carrier"`
	TrackingNo  string      `json:"tracking_no"`
	TotalWeight dec.Decimal `json:"total_weight"`
	PODRef      string      `json:"pod_ref"`
	ReceivedBy  string      `json:"received_by"`
	// DeliveryID and DeliveryDocNo are the sales delivery the shipment posted (zero when none).
	DeliveryID    uuid.UUID `json:"delivery_id"`
	DeliveryDocNo string    `json:"delivery_doc_no"`
}

// Ship dispatches cartons: they become "shipped" and leave their staging bin. For a sales order,
// when a Deliverer is set, the sales delivery is posted in the same transaction (stock out at
// cost, with BinsHandled); otherwise the delivery is posted in sales afterwards.
func (s *Service) Ship(ctx context.Context, in ShipInput) (Shipment, error) {
	var out Shipment
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = ShipTx(ctx, tx, in, s.Deliverer)
		return err
	})
	return out, err
}

// ShipTx is Ship inside the caller's transaction. d may be nil.
func ShipTx(ctx context.Context, tx pgx.Tx, in ShipInput, d Deliverer) (Shipment, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return Shipment{}, tenancy.ErrNoIdentity
	}
	if len(in.PackageIDs) == 0 {
		return Shipment{}, apperr.Validation("no_packages", "a shipment needs at least one carton")
	}
	deliver := d != nil && in.SourceType == SourceSalesOrder && in.SourceID != uuid.Nil
	if deliver {
		var wh uuid.UUID
		err := tx.QueryRow(ctx, `SELECT warehouse_id FROM sales.sales_orders WHERE id = $1 AND company_id = $2`, in.SourceID, in.CompanyID).Scan(&wh)
		if err == pgx.ErrNoRows {
			return Shipment{}, apperr.NotFound("sales order")
		}
		if err != nil {
			return Shipment{}, err
		}
		if wh != in.WarehouseID {
			return Shipment{}, apperr.Validation("wrong_warehouse", "the sales order is delivered from another warehouse")
		}
	}
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, "wms.shipment", "SHP")
	if err != nil {
		return Shipment{}, err
	}
	out := Shipment{ID: ids.New(), DocNo: docNo, Status: "dispatched", Carrier: in.Carrier, TrackingNo: in.TrackingNo}
	if _, err := tx.Exec(ctx, `
		INSERT INTO wms.shipments (id, tenant_id, company_id, warehouse_id, doc_no, doc_date, source_type, source_id, carrier, vehicle_no, tracking_no, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		out.ID, id.TenantID, in.CompanyID, in.WarehouseID, docNo, in.Date, nullStr(in.SourceType), nullUUID(in.SourceID), nullStr(in.Carrier),
		nullStr(in.VehicleNo), nullStr(in.TrackingNo), nullUUID(id.UserID)); err != nil {
		return out, err
	}
	type carton struct {
		id, bin uuid.UUID
		lines   []PackLine
	}
	var cartons []carton
	for _, pid := range in.PackageIDs {
		var status string
		var binID uuid.UUID
		var weight dec.Decimal
		if err := tx.QueryRow(ctx, `
			SELECT status, coalesce(bin_id, `+zeroUUID+`), coalesce(weight, 0) FROM wms.packages WHERE id = $1 AND warehouse_id = $2 FOR UPDATE`,
			pid, in.WarehouseID).Scan(&status, &binID, &weight); err != nil {
			if err == pgx.ErrNoRows {
				return out, apperr.NotFound("package")
			}
			return out, err
		}
		if status != "packed" {
			return out, apperr.Conflict("package_not_packed", "a carton of this shipment is already %s", status)
		}
		out.TotalWeight = out.TotalWeight.Add(weight)
		rows, err := tx.Query(ctx, `SELECT item_id, lot_id, qty, qty2 FROM wms.package_lines WHERE package_id = $1 ORDER BY line_no`, pid)
		if err != nil {
			return out, err
		}
		c := carton{id: pid, bin: binID}
		for rows.Next() {
			var l PackLine
			if err := rows.Scan(&l.ItemID, &l.LotID, &l.Qty, &l.Qty2); err != nil {
				rows.Close()
				return out, err
			}
			c.lines = append(c.lines, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
		cartons = append(cartons, c)
	}
	// Shipped quantities per item and lot, in first-seen order.
	var shipped []PackLine
	at := map[binLot]int{}
	var items []uuid.UUID
	for _, c := range cartons {
		for _, l := range c.lines {
			k := binLot{item: l.ItemID, lot: l.LotID}
			i, seen := at[k]
			if !seen {
				i = len(shipped)
				at[k] = i
				shipped = append(shipped, PackLine{ItemID: l.ItemID, LotID: l.LotID})
				items = append(items, l.ItemID)
			}
			shipped[i].Qty, shipped[i].Qty2 = shipped[i].Qty.Add(l.Qty), shipped[i].Qty2.Add(l.Qty2)
		}
	}
	if deliver {
		// The staging bins change before the delivery posts: lock the ledger first (lock order).
		if err := lockPools(ctx, tx, in.CompanyID, items); err != nil {
			return out, err
		}
	}
	for _, c := range cartons {
		if c.bin != uuid.Nil {
			b, err := stockBin(ctx, tx, c.bin)
			if err != nil {
				return out, err
			}
			for _, l := range c.lines {
				if err := binAdd(ctx, tx, in.CompanyID, b, l.ItemID, l.LotID, "available", l.Qty.Neg(), l.Qty2.Neg()); err != nil {
					return out, err
				}
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE wms.packages SET status = 'shipped', shipment_id = $2, tracking_no = coalesce($3, tracking_no), updated_at = now(), version = version + 1
			WHERE id = $1`, c.id, out.ID, nullStr(in.TrackingNo)); err != nil {
			return out, err
		}
	}
	if deliver {
		lines, err := deliveryLines(ctx, tx, in.SourceID, shipped)
		if err != nil {
			return out, err
		}
		ref, err := d.DeliverShipment(ctx, tx, ShipmentDelivery{CompanyID: in.CompanyID, OrderID: in.SourceID, ShipmentID: out.ID, ShipmentNo: out.DocNo,
			Date: in.Date, Lines: lines})
		if err != nil {
			return out, err
		}
		out.DeliveryID, out.DeliveryDocNo = ref.ID, ref.DocNo
		if _, err := tx.Exec(ctx, `UPDATE wms.shipments SET delivery_id = $2, delivery_doc_no = $3 WHERE id = $1`, out.ID, nullUUID(ref.ID), nullStr(ref.DocNo)); err != nil {
			return out, err
		}
		// The delivery must have taken out of the ledger what left the bins.
		for _, l := range shipped {
			if err := assertBinned(ctx, tx, in.CompanyID, in.WarehouseID, l.ItemID, l.LotID, "available"); err != nil {
				return out, err
			}
		}
	}
	return out, record(ctx, tx, "wms.shipment", out.ID, audit.ActionPost, map[string]any{"shipment": out, "input": in}, EventShipmentShipped)
}

// PODInput is the proof of delivery of a shipment.
type PODInput struct {
	ShipmentID  uuid.UUID `json:"-"`
	PODRef      string    `json:"pod_ref"` // signed note number, photo or document reference
	ReceivedBy  string    `json:"received_by"`
	DeliveredAt time.Time `json:"delivered_at"` // zero = now
}

// ConfirmDelivery records the proof of delivery.
func (s *Service) ConfirmDelivery(ctx context.Context, in PODInput) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if in.ReceivedBy == "" && in.PODRef == "" {
			return apperr.Validation("pod_required", "give who received the goods or a proof-of-delivery reference")
		}
		at := in.DeliveredAt
		if at.IsZero() {
			at = time.Now()
		}
		tag, err := tx.Exec(ctx, `
			UPDATE wms.shipments SET status = 'delivered', delivered_at = $2, pod_ref = $3, received_by = $4, updated_at = now(), version = version + 1
			WHERE id = $1 AND status = 'dispatched'`, in.ShipmentID, at, nullStr(in.PODRef), nullStr(in.ReceivedBy))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("shipment_not_dispatched", "this shipment is not on its way")
		}
		return record(ctx, tx, "wms.shipment", in.ShipmentID, audit.ActionUpdate, map[string]any{"status": "delivered", "pod_ref": in.PODRef, "received_by": in.ReceivedBy, "delivered_at": at}, EventShipmentDelivered)
	})
}

// GetShipment loads a shipment.
func (s *Service) GetShipment(ctx context.Context, shipmentID uuid.UUID) (Shipment, error) {
	var out Shipment
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT s.id, s.doc_no, s.status, coalesce(s.carrier, ''), coalesce(s.tracking_no, ''), coalesce(s.pod_ref, ''), coalesce(s.received_by, ''),
			       (SELECT coalesce(sum(p.weight), 0) FROM wms.packages p WHERE p.shipment_id = s.id),
			       coalesce(s.delivery_id, `+zeroUUID+`), coalesce(s.delivery_doc_no, '')
			FROM wms.shipments s WHERE s.id = $1`, shipmentID).Scan(&out.ID, &out.DocNo, &out.Status, &out.Carrier, &out.TrackingNo, &out.PODRef, &out.ReceivedBy, &out.TotalWeight,
			&out.DeliveryID, &out.DeliveryDocNo)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("shipment")
		}
		return err
	})
	return out, err
}
