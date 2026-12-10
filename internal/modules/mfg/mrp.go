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

// MRPInput runs a simple material requirements plan.
type MRPInput struct {
	CompanyID   uuid.UUID `json:"-"`
	Date        time.Time `json:"date"`
	HorizonDays int       `json:"horizon_days"` // sales orders expected within this many days count as demand (default 30)
}

// Suggestion is something to buy or make.
type Suggestion struct {
	ItemID       uuid.UUID   `json:"item_id"`
	ItemName     string      `json:"item_name"`
	Kind         string      `json:"kind"` // purchase or produce
	Qty          dec.Decimal `json:"qty"`  // in the item's base unit
	NeedDate     time.Time   `json:"need_date"`
	OnHand       dec.Decimal `json:"on_hand"`
	Incoming     dec.Decimal `json:"incoming"` // open work orders making the item
	Demand       dec.Decimal `json:"demand"`   // open sales orders, work-order materials and exploded recipes
	ReorderLevel dec.Decimal `json:"reorder_level"`
}

// MRPResult is a finished run.
type MRPResult struct {
	RunID       uuid.UUID    `json:"run_id"`
	Suggestions []Suggestion `json:"suggestions"`
}

type mrpItem struct {
	name                              string
	stocked                           bool
	onHand, incoming, demand, reorder dec.Decimal
	bom                               *Bom
	suggested                         dec.Decimal
}

// RunMRP compares stock on hand plus open work orders with reorder levels, open sales orders and
// the materials open work orders still need. For each shortage it suggests a purchase, or a
// production when the item has a recipe; the shortage of a made item is exploded through its
// recipe into demand for its components, level by level.
func (s *Service) RunMRP(ctx context.Context, in MRPInput) (MRPResult, error) {
	var out MRPResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		date := dateOrToday(in.Date)
		if in.HorizonDays <= 0 {
			in.HorizonDays = 30
		}
		horizon := date.AddDate(0, 0, in.HorizonDays)
		items := map[uuid.UUID]*mrpItem{}
		get := func(itemID uuid.UUID) (*mrpItem, error) {
			if m, ok := items[itemID]; ok {
				return m, nil
			}
			it, err := inventory.GetItem(ctx, tx, itemID)
			if err != nil {
				return nil, err
			}
			m := &mrpItem{name: it.Name, stocked: it.Stocked()}
			if it.ReorderLevel != nil {
				m.reorder = *it.ReorderLevel
			}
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
			err = tx.QueryRow(ctx, `SELECT id FROM mfg.boms WHERE company_id = $1 AND item_id = $2 AND is_default AND is_active`, in.CompanyID, itemID).Scan(&bomID)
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
		type pair struct {
			item uuid.UUID
			uom  uuid.UUID
			qty  dec.Decimal
		}
		collect := func(q string, args ...any) ([]pair, error) {
			rows, err := tx.Query(ctx, q, args...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var ps []pair
			for rows.Next() {
				var p pair
				if err := rows.Scan(&p.item, &p.uom, &p.qty); err != nil {
					return nil, err
				}
				ps = append(ps, p)
			}
			return ps, rows.Err()
		}

		// Items with a reorder level.
		ps, err := collect(`SELECT id, base_uom_id, 0::numeric FROM inventory.items WHERE company_id = $1 AND reorder_level > 0 AND deleted_at IS NULL`, in.CompanyID)
		if err != nil {
			return err
		}
		// Materials open work orders still need (in the recipe's unit).
		more, err := collect(`
			SELECT m.item_id, m.uom_id, m.qty_required - m.qty_issued FROM mfg.work_order_materials m JOIN mfg.work_orders w ON w.id = m.work_order_id
			WHERE w.company_id = $1 AND w.status IN ('planned', 'released', 'in_progress') AND m.qty_required > m.qty_issued`, in.CompanyID)
		if err != nil {
			return err
		}
		ps = append(ps, more...)
		// Open sales orders, when the sales module is installed. A savepoint keeps a schema
		// difference there from failing the run.
		var hasSales bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('sales.sales_orders') IS NOT NULL AND to_regclass('sales.sales_order_lines') IS NOT NULL`).Scan(&hasSales); err != nil {
			return err
		}
		if hasSales {
			sp, err := tx.Begin(ctx)
			if err != nil {
				return err
			}
			rows, qerr := sp.Query(ctx, `
				SELECT l.item_id, i.base_uom_id, sum(l.qty - l.qty_delivered) FROM sales.sales_order_lines l
				JOIN sales.sales_orders o ON o.id = l.sales_order_id JOIN inventory.items i ON i.id = l.item_id
				WHERE o.company_id = $1 AND o.status IN ('confirmed', 'picking', 'partially_delivered') AND l.qty > l.qty_delivered
				  AND (o.expected_date IS NULL OR o.expected_date <= $2)
				GROUP BY l.item_id, i.base_uom_id`, in.CompanyID, horizon)
			var so []pair
			if qerr == nil {
				for rows.Next() {
					var p pair
					if qerr = rows.Scan(&p.item, &p.uom, &p.qty); qerr != nil {
						break
					}
					so = append(so, p)
				}
				rows.Close()
				if qerr == nil {
					qerr = rows.Err()
				}
			}
			if qerr != nil {
				_ = sp.Rollback(ctx)
			} else {
				if err := sp.Commit(ctx); err != nil {
					return err
				}
				ps = append(ps, so...)
			}
		}
		for _, p := range ps {
			m, err := get(p.item)
			if err != nil {
				return err
			}
			if !p.qty.IsPositive() {
				continue
			}
			it, err := inventory.GetItem(ctx, tx, p.item)
			if err != nil {
				return err
			}
			conv, err := inventory.ToBase(ctx, tx, it, it.StdQty2PerQty, p.qty, p.uom)
			if err != nil {
				return err
			}
			m.demand = m.demand.Add(conv.Qty)
		}

		// Passes: each shortage found is exploded one level; repeat until nothing new appears.
		for pass := 0; pass < 8; pass++ {
			changed := false
			keys := make([]uuid.UUID, 0, len(items))
			for k := range items {
				keys = append(keys, k)
			}
			for _, k := range keys {
				m := items[k]
				short := m.demand
				if m.stocked {
					short = m.reorder.Add(m.demand).Sub(m.onHand).Sub(m.incoming)
				}
				delta := short.Sub(m.suggested)
				if !delta.IsPositive() {
					continue
				}
				m.suggested = m.suggested.Add(delta)
				changed = true
				if m.bom == nil {
					continue
				}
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
					need := conv.Qty.Mul(delta).Mul(hundred.Add(l.ScrapPct)).Div(hundred)
					cm.demand = cm.demand.Add(dec.Qty(dec.Div(need, m.bom.OutputQty)))
				}
			}
			if !changed {
				break
			}
		}

		out.RunID = ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO mfg.mrp_runs (id, tenant_id, company_id, run_date, horizon_days, created_by) VALUES ($1, $2, $3, $4, $5, $6)`,
			out.RunID, id.TenantID, in.CompanyID, date, in.HorizonDays, nullUUID(id.UserID)); err != nil {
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
			out.Suggestions = append(out.Suggestions, Suggestion{ItemID: itemID, ItemName: m.name, Kind: kind, Qty: dec.Qty(m.suggested), NeedDate: date,
				OnHand: m.onHand, Incoming: m.incoming, Demand: dec.Qty(m.demand), ReorderLevel: m.reorder})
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
			src, _ := json.Marshal(map[string]string{"on_hand": sg.OnHand.String(), "incoming": sg.Incoming.String(), "demand": sg.Demand.String(), "reorder_level": sg.ReorderLevel.String()})
			if _, err := tx.Exec(ctx, `
				INSERT INTO mfg.mrp_suggestions (id, tenant_id, company_id, mrp_run_id, item_id, kind, qty, need_date, source) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				ids.New(), id.TenantID, in.CompanyID, out.RunID, sg.ItemID, sg.Kind, sg.Qty, sg.NeedDate, src); err != nil {
				return err
			}
		}
		summary := map[string]any{"run_date": date, "horizon_days": in.HorizonDays, "suggestions": len(out.Suggestions)}
		return record(ctx, tx, "mfg.mrp_run", out.RunID, audit.ActionCreate, nil, summary, "mfg.mrp.completed")
	})
	return out, err
}
