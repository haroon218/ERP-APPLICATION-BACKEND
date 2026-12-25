package mfg

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// mapUnique turns unique and foreign-key violations into application errors.
func mapUnique(err error, what string) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return apperr.Conflict("duplicate", "%s already exists", what)
		case "23503":
			return apperr.Validation("reference_not_found", "%s refers to a record that does not exist", what)
		}
	}
	return err
}

// MRPInput runs a material requirements plan.
type MRPInput struct {
	CompanyID uuid.UUID `json:"-"`
	Date      time.Time `json:"date"`
	// HorizonDays: sales orders expected, and purchase orders due, within this many days count
	// (default 30).
	HorizonDays int `json:"horizon_days"`
}

// Suggestion is something to buy or make.
type Suggestion struct {
	ID           uuid.UUID   `json:"id"`
	ItemID       uuid.UUID   `json:"item_id"`
	ItemName     string      `json:"item_name"`
	Kind         string      `json:"kind"` // purchase or produce
	Qty          dec.Decimal `json:"qty"`  // in the item's base unit, after lot sizing
	NetQty       dec.Decimal `json:"net_qty"`
	NeedDate     time.Time   `json:"need_date"`  // when the item is needed
	OrderDate    time.Time   `json:"order_date"` // need date minus lead time: when to order or start making it
	LeadTimeDays int         `json:"lead_time_days"`
	Late         bool        `json:"late"` // the order date is before the run date
	OnHand       dec.Decimal `json:"on_hand"`
	Incoming     dec.Decimal `json:"incoming"` // open work orders making the item
	OnOrder      dec.Decimal `json:"on_order"` // open purchase orders due within the horizon
	Demand       dec.Decimal `json:"demand"`   // open sales orders, work-order materials and exploded recipes
	ReorderLevel dec.Decimal `json:"reorder_level"`
	SafetyStock  dec.Decimal `json:"safety_stock"`
	VendorID     *uuid.UUID  `json:"vendor_id,omitempty"` // preferred vendor of a purchase
	// LowLevelCode is the item's level in the company's recipes: 0 when no recipe uses it,
	// otherwise one below the lowest product that uses it. Items are planned level by level.
	LowLevelCode int `json:"low_level_code"`
}

// MRPResult is a finished run.
type MRPResult struct {
	RunID       uuid.UUID    `json:"run_id"`
	Suggestions []Suggestion `json:"suggestions"`
}

type mrpItem struct {
	name                              string
	stocked                           bool
	plan                              inventory.ItemPlanning
	onHand, incoming, onOrder, demand dec.Decimal
	bom                               *Bom
	suggested                         dec.Decimal // planned quantity, after lot sizing
	needDate                          time.Time   // earliest date the item is needed; zero: the run date
	level                             int         // low-level code
	planned                           bool        // sized (and exploded) already
}

// target is the stock the item should not fall below: its reorder level or safety stock.
func (m *mrpItem) target() dec.Decimal {
	if m.plan.SafetyStock.GreaterThan(m.plan.ReorderLevel) {
		return m.plan.SafetyStock
	}
	return m.plan.ReorderLevel
}

// avail is what the item has, and will have from open orders, less what is asked of it.
func (m *mrpItem) avail() dec.Decimal {
	return m.onHand.Add(m.incoming).Add(m.onOrder).Sub(m.demand)
}

// short is the net requirement: for a stocked item what brings it back to its target; a virtual
// combo holds no stock, so its whole demand passes to its components.
func (m *mrpItem) short() dec.Decimal {
	if !m.stocked {
		return m.demand
	}
	return m.target().Sub(m.avail())
}

func (m *mrpItem) leadTime() int {
	if m.bom != nil {
		return m.plan.LeadTimeDays
	}
	return m.plan.PurchaseLeadTime()
}

func (m *mrpItem) need(run time.Time) time.Time {
	if m.needDate.IsZero() {
		return run
	}
	return m.needDate
}

func (m *mrpItem) orderDate(run time.Time) time.Time {
	return m.need(run).AddDate(0, 0, -m.leadTime())
}

func (m *mrpItem) neededBy(d time.Time) bool {
	if d.IsZero() || (!m.needDate.IsZero() && !d.Before(m.needDate)) {
		return false
	}
	m.needDate = d
	return true
}

// mrpDemand is demand for an item in some unit, needed by a date.
type mrpDemand struct {
	item uuid.UUID
	uom  uuid.UUID
	qty  dec.Decimal
	date time.Time
}

func scanDemand(row interface{ Scan(dest ...any) error }) (mrpDemand, error) {
	var d mrpDemand
	err := row.Scan(&d.item, &d.uom, &d.qty, &d.date)
	return d, err
}

// optionalRows runs q in a savepoint when every table it reads exists, so a module that is not
// installed, or whose schema differs, leaves its part out of the plan instead of failing the run.
// Errors that do not come from the database (a cancelled context) still fail it.
func optionalRows[T any](ctx context.Context, tx pgx.Tx, tables []string, scan func(pgx.Rows) (T, error), q string, args ...any) ([]T, error) {
	var present bool
	if err := tx.QueryRow(ctx, `SELECT coalesce(bool_and(to_regclass(t) IS NOT NULL), false) FROM unnest($1::text[]) t`, tables).Scan(&present); err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	var out []T
	rows, qerr := sp.Query(ctx, q, args...)
	if qerr == nil {
		for rows.Next() {
			var v T
			if v, qerr = scan(rows); qerr != nil {
				break
			}
			out = append(out, v)
		}
		rows.Close()
		if qerr == nil {
			qerr = rows.Err()
		}
	}
	if qerr != nil {
		_ = sp.Rollback(ctx)
		var pg *pgconn.PgError
		if errors.As(qerr, &pg) {
			return nil, nil
		}
		return nil, qerr
	}
	return out, sp.Commit(ctx)
}

func day(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// RunMRP plans what to make and buy. Demand is the reorder level or safety stock of each item,
// open sales orders expected within the horizon, and the materials open work orders still need.
// Supply is stock on hand, open work orders and open purchase orders due within the horizon. Each
// net shortage is sized by the item's lot sizing (order up to max, minimum order, order multiple)
// and, for an item with a recipe, exploded into demand for its components, level by level. Every
// suggestion carries the date the item is needed and, its lead time earlier, the date to order it
// or start making it; a component is needed when production of its parent starts.
func (s *Service) RunMRP(ctx context.Context, in MRPInput) (MRPResult, error) {
	var out MRPResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = runMRP(ctx, tx, in, MRPSourceManual)
		return err
	})
	return out, err
}

// Who started an MRP run (mrp_runs.source).
const (
	MRPSourceManual = "manual"
	MRPSourceJob    = "job"
)

// runMRP is one run in tx, started by a user or by the nightly job.
func runMRP(ctx context.Context, tx pgx.Tx, in MRPInput, source string) (MRPResult, error) {
	out := MRPResult{Suggestions: []Suggestion{}} // an empty plan is an empty list, never null
	err := func() error {
		id, _ := tenancy.From(ctx)
		date := day(dateOrToday(in.Date))
		if in.HorizonDays <= 0 {
			in.HorizonDays = 30
		}
		horizon := date.AddDate(0, 0, in.HorizonDays)

		// Open purchase orders by item, when the purchase module is installed.
		type supply struct {
			item uuid.UUID
			qty  dec.Decimal
		}
		pos, err := optionalRows(ctx, tx, []string{"purchase.purchase_orders", "purchase.purchase_order_lines"},
			func(rows pgx.Rows) (supply, error) {
				var v supply
				err := rows.Scan(&v.item, &v.qty)
				return v, err
			}, `
			SELECT l.item_id, sum(l.qty - l.qty_received) FROM purchase.purchase_order_lines l
			JOIN purchase.purchase_orders o ON o.id = l.purchase_order_id
			WHERE o.company_id = $1 AND o.status IN ('submitted', 'approved', 'partially_received') AND l.qty > l.qty_received
			  AND coalesce(l.expected_date, o.expected_date, o.doc_date) <= $2
			GROUP BY l.item_id`, in.CompanyID, horizon)
		if err != nil {
			return err
		}
		onOrder := map[uuid.UUID]dec.Decimal{}
		for _, p := range pos {
			onOrder[p.item] = p.qty
		}

		items := map[uuid.UUID]*mrpItem{}
		get := func(itemID uuid.UUID) (*mrpItem, error) {
			if m, ok := items[itemID]; ok {
				return m, nil
			}
			it, err := inventory.GetItem(ctx, tx, itemID)
			if err != nil {
				return nil, err
			}
			plan, err := inventory.LoadItemPlanning(ctx, tx, itemID)
			if err != nil {
				return nil, err
			}
			m := &mrpItem{name: it.Name, stocked: it.Stocked(), plan: plan, onOrder: onOrder[itemID]}
			if err := tx.QueryRow(ctx, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances WHERE company_id = $1 AND item_id = $2 AND state = 'available'`,
				in.CompanyID, itemID).Scan(&m.onHand); err != nil {
				return nil, err
			}
			if err := tx.QueryRow(ctx, `
				SELECT coalesce(sum(qty_planned - qty_done - qty_scrap), 0) FROM mfg.work_orders
				WHERE company_id = $1 AND item_id = $2 AND status IN ('planned', 'released', 'in_progress') AND qty_planned > qty_done + qty_scrap`,
				in.CompanyID, itemID).Scan(&m.incoming); err != nil {
				return nil, err
			}
			var bomID uuid.UUID
			err = tx.QueryRow(ctx, `SELECT id FROM mfg.boms WHERE company_id = $1 AND item_id = $2 AND is_default AND is_active AND kind <> 'disassembly'`, in.CompanyID, itemID).Scan(&bomID)
			if err != nil && err != pgx.ErrNoRows {
				return nil, err
			}
			if err == nil {
				b, err := loadBom(ctx, tx, bomID)
				if err != nil {
					return nil, err
				}
				m.bom = &b
			}
			items[itemID] = m
			return m, nil
		}
		collect := func(q string, args ...any) ([]mrpDemand, error) {
			rows, err := tx.Query(ctx, q, args...)
			if err != nil {
				return nil, err
			}
			return pgx.CollectRows(rows, func(r pgx.CollectableRow) (mrpDemand, error) { return scanDemand(r) })
		}

		// Items with a reorder level or safety stock, needed now.
		ds, err := collect(`
			SELECT id, base_uom_id, 0::numeric, $2::date FROM inventory.items
			WHERE company_id = $1 AND (reorder_level > 0 OR safety_stock > 0) AND deleted_at IS NULL`, in.CompanyID, date)
		if err != nil {
			return err
		}
		// Materials open work orders still need (in the recipe's unit), when the work order starts.
		more, err := collect(`
			SELECT m.item_id, m.uom_id, m.qty_required - m.qty_issued, coalesce(w.planned_start, w.doc_date)
			FROM mfg.work_order_materials m JOIN mfg.work_orders w ON w.id = m.work_order_id
			WHERE w.company_id = $1 AND w.status IN ('planned', 'released', 'in_progress') AND m.qty_required > m.qty_issued`, in.CompanyID)
		if err != nil {
			return err
		}
		ds = append(ds, more...)
		// Open sales orders expected within the horizon, when the sales module is installed.
		so, err := optionalRows(ctx, tx, []string{"sales.sales_orders", "sales.sales_order_lines"},
			func(r pgx.Rows) (mrpDemand, error) { return scanDemand(r) }, `
			SELECT l.item_id, i.base_uom_id, sum(l.qty - l.qty_delivered), min(coalesce(o.expected_date, $3::date))
			FROM sales.sales_order_lines l
			JOIN sales.sales_orders o ON o.id = l.sales_order_id JOIN inventory.items i ON i.id = l.item_id
			WHERE o.company_id = $1 AND o.status IN ('confirmed', 'picking', 'partially_delivered') AND l.qty > l.qty_delivered
			  AND (o.expected_date IS NULL OR o.expected_date <= $2)
			GROUP BY l.item_id, i.base_uom_id`, in.CompanyID, horizon, date)
		if err != nil {
			return err
		}
		ds = append(ds, so...)
		for _, d := range ds {
			m, err := get(d.item)
			if err != nil {
				return err
			}
			if !d.qty.IsPositive() && !m.target().IsPositive() {
				continue
			}
			m.neededBy(day(d.date))
			if !d.qty.IsPositive() {
				continue
			}
			it, err := inventory.GetItem(ctx, tx, d.item)
			if err != nil {
				return err
			}
			conv, err := inventory.ToBase(ctx, tx, it, it.StdQty2PerQty, d.qty, d.uom)
			if err != nil {
				return err
			}
			m.demand = m.demand.Add(conv.Qty)
		}

		sortedKeys := func() []uuid.UUID {
			keys := make([]uuid.UUID, 0, len(items))
			for k := range items {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(a, b int) bool { return keys[a].String() < keys[b].String() })
			return keys
		}

		// Quantities and dates, level by level: an item is sized once, after every product that
		// uses it (a lower low-level code) has added its demand, then exploded into its components.
		// A component is needed when production of its parent starts (the parent's need date less
		// its lead time).
		llc, err := lowLevelCodes(ctx, tx, in.CompanyID)
		if err != nil {
			return err
		}
		maxLevel := 0
		for _, l := range llc {
			if l > maxLevel {
				maxLevel = l
			}
		}
		for level := 0; level <= maxLevel; level++ {
			for _, k := range sortedKeys() {
				m := items[k]
				if llc[k] != level || m.planned {
					continue
				}
				m.planned, m.level = true, level
				short := m.short()
				if !short.IsPositive() {
					continue
				}
				m.suggested = short
				if m.stocked {
					m.suggested = m.plan.LotSize(short, m.avail())
				}
				if m.bom == nil {
					continue
				}
				start := m.orderDate(date)
				for _, l := range m.bom.Lines {
					comp, err := inventory.GetItem(ctx, tx, l.ItemID)
					if err != nil {
						return err
					}
					conv, err := inventory.ToBase(ctx, tx, comp, comp.StdQty2PerQty, l.Qty, l.UomID)
					if err != nil {
						return err
					}
					cm, err := get(l.ItemID)
					if err != nil {
						return err
					}
					need := conv.Qty.Mul(m.suggested).Mul(hundred.Add(l.ScrapPct)).Div(hundred)
					cm.demand = cm.demand.Add(dec.Qty(dec.Div(need, m.bom.OutputQty)))
					cm.neededBy(start)
				}
			}
		}

		out.RunID = ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO mfg.mrp_runs (id, tenant_id, company_id, run_date, horizon_days, created_by, source) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			out.RunID, id.TenantID, in.CompanyID, date, in.HorizonDays, nullUUID(id.UserID), source); err != nil {
			return err
		}
		for itemID, m := range items {
			if !m.suggested.IsPositive() || !m.stocked {
				continue // a virtual combo is never made or bought: only its components are
			}
			kind := "purchase"
			if m.bom != nil {
				kind = "produce"
			}
			need, order := m.need(date), m.orderDate(date)
			sg := Suggestion{ID: ids.New(), LowLevelCode: m.level, ItemID: itemID, ItemName: m.name, Kind: kind, Qty: dec.Qty(m.suggested), NetQty: dec.Qty(m.short()),
				NeedDate: need, OrderDate: order, LeadTimeDays: m.leadTime(), Late: order.Before(date),
				OnHand: m.onHand, Incoming: m.incoming, OnOrder: m.onOrder, Demand: dec.Qty(m.demand),
				ReorderLevel: m.plan.ReorderLevel, SafetyStock: m.plan.SafetyStock}
			if kind == "purchase" {
				sg.VendorID = m.plan.VendorID
			}
			out.Suggestions = append(out.Suggestions, sg)
		}
		sort.Slice(out.Suggestions, func(a, b int) bool {
			x, y := out.Suggestions[a], out.Suggestions[b]
			if x.Kind != y.Kind {
				return x.Kind < y.Kind // "produce" sorts before "purchase"
			}
			if x.ItemName != y.ItemName {
				return x.ItemName < y.ItemName
			}
			return x.ItemID.String() < y.ItemID.String()
		})
		for _, sg := range out.Suggestions {
			src, _ := json.Marshal(map[string]any{"on_hand": sg.OnHand.String(), "incoming": sg.Incoming.String(), "on_order": sg.OnOrder.String(),
				"demand": sg.Demand.String(), "reorder_level": sg.ReorderLevel.String(), "safety_stock": sg.SafetyStock.String(),
				"late": sg.Late, "vendor_id": sg.VendorID})
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.mrp_suggestions (id, tenant_id, company_id, mrp_run_id, item_id, kind, qty, need_date, source, order_date, lead_time_days, net_qty,
					low_level_code, vendor_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
				sg.ID, id.TenantID, in.CompanyID, out.RunID, sg.ItemID, sg.Kind, sg.Qty, sg.NeedDate, src, sg.OrderDate, sg.LeadTimeDays, sg.NetQty,
				sg.LowLevelCode, sg.VendorID); err != nil {
				return err
			}
		}
		summary := map[string]any{"run_date": date, "horizon_days": in.HorizonDays, "suggestions": len(out.Suggestions)}
		return record(ctx, tx, "mfg.mrp_run", out.RunID, audit.ActionCreate, nil, summary, "mfg.mrp.completed")
	}()
	return out, err
}

// lowLevelCodes gives every item in the company's recipes (the default, active recipe of each
// product that is not a disassembly) its low-level code: 0 for a product no recipe uses, otherwise
// one more than the highest code of the products whose recipes use it. A component used both in
// a product and in one of its sub-assemblies is planned once, below both. Items not in any recipe
// are level 0 (missing from the map). Recipes that use each other in a loop are refused.
func lowLevelCodes(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (map[uuid.UUID]int, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT b.item_id, l.component_item_id FROM mfg.boms b JOIN mfg.bom_lines l ON l.bom_id = b.id
		WHERE b.company_id = $1 AND b.is_default AND b.is_active AND b.kind <> 'disassembly' AND NOT l.is_byproduct
		ORDER BY 1, 2`, companyID)
	if err != nil {
		return nil, err
	}
	type edge struct{ parent, child uuid.UUID }
	edges, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (edge, error) {
		var e edge
		err := r.Scan(&e.parent, &e.child)
		return e, err
	})
	if err != nil {
		return nil, err
	}
	llc := map[uuid.UUID]int{}
	for _, e := range edges {
		llc[e.parent] += 0
		llc[e.child] += 0
	}
	// Longest path from the top: relax until nothing changes. Without a loop no code can exceed
	// the number of items, so a longer pass means the recipes loop.
	for pass := 0; ; pass++ {
		changed := false
		for _, e := range edges {
			if llc[e.parent]+1 > llc[e.child] {
				llc[e.child] = llc[e.parent] + 1
				changed = true
			}
		}
		if !changed {
			return llc, nil
		}
		if pass > len(llc) {
			return nil, apperr.Conflict("bom_loop", "the recipes use each other in a loop: an item is a component of itself")
		}
	}
}
