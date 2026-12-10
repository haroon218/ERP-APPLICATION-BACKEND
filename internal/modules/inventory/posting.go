package inventory

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Stock states. A balance row exists per item + lot + warehouse + bin + state.
const (
	StateAvailable  = "available"
	StateQC         = "qc"
	StateDamaged    = "damaged"
	StateInTransit  = "in_transit"
	StateOnApproval = "on_approval"
)

// Move is one requested change to stock. Qty is signed: positive comes in, negative goes out.
type Move struct {
	Date        time.Time
	ItemID      uuid.UUID
	LotID       uuid.UUID // uuid.Nil when the item is not lot tracked
	WarehouseID uuid.UUID
	State       string // default "available"
	Qty         dec.Decimal
	Qty2        dec.Decimal // signed, secondary unit of dual-unit items
	// Value is the total cost of the move (always positive).
	// Incoming: required. Outgoing: leave nil to cost it from the pool (weighted average or FIFO);
	// set it to force a cost (e.g. a purchase return at the original price).
	// Qty zero with a Value revalues the pool (landed cost): the sign of Value is then kept.
	Value        *dec.Decimal
	MoveType     string
	SourceType   string
	SourceID     uuid.UUID
	SourceLineID uuid.UUID
	PartyID      uuid.UUID
	// PoolNeutral marks a move that only changes where stock is or what state it is in
	// (transfer, on approval, bin move). The cost pool is not touched.
	PoolNeutral bool
	// BinsHandled tells after-post hooks (WMS) that the caller already moved bin-level stock
	// for this move, e.g. a WMS shipment that released picked stock from its staging bin.
	BinsHandled bool
}

// AfterPostHook runs at the end of every Post call, inside the same transaction. The WMS module
// uses it to keep bin-level stock in step with the warehouse-level ledger (ADR-0008).
type AfterPostHook func(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, posted []Posted) error

var afterPost []AfterPostHook

// RegisterAfterPost adds a hook. Call it from an init function only.
func RegisterAfterPost(h AfterPostHook) { afterPost = append(afterPost, h) }

// Posted is a move as written to the ledger.
type Posted struct {
	ID       uuid.UUID
	Move     Move
	Value    dec.Decimal // signed like Qty
	UnitCost dec.Decimal
}

// Cost returns the absolute value of the move.
func (p Posted) Cost() dec.Decimal { return p.Value.Abs() }

// acquisition lists the move types whose incoming cost becomes the item's last cost.
var acquisition = map[string]bool{"purchase": true, "produce": true, "opening": true}

type poolKey struct{ item, lot uuid.UUID }

type pool struct {
	id         uuid.UUID
	qty, value dec.Decimal
	dirty      bool
}

// Post writes stock moves to the append-only ledger and updates balances and cost pools in the
// caller's transaction (docs/07 "stock posting algorithm"):
//
//  1. Cost pools of all items involved are created if missing and locked in (item, lot) order, which
//     serialises concurrent postings of the same item and cannot deadlock.
//  2. Each move is costed in order, so a later move in the same call sees the effect of earlier ones.
//  3. The balance row is updated; with the "block" policy a move that would make it negative fails.
//  4. The move row is inserted. Pools are saved at the end.
func Post(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, moves []Move) ([]Posted, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return nil, tenancy.ErrNoIdentity
	}
	if len(moves) == 0 {
		return nil, nil
	}
	settings, err := LoadSettings(ctx, tx, companyID)
	if err != nil {
		return nil, err
	}
	itemIDs := make([]uuid.UUID, 0, len(moves))
	seen := map[uuid.UUID]bool{}
	for _, m := range moves {
		if !seen[m.ItemID] {
			seen[m.ItemID] = true
			itemIDs = append(itemIDs, m.ItemID)
		}
	}
	items, err := GetItems(ctx, tx, itemIDs)
	if err != nil {
		return nil, err
	}

	// 1. Lock pools in a stable order.
	keySet := map[poolKey]bool{}
	for i := range moves {
		m := &moves[i]
		it, found := items[m.ItemID]
		if !found {
			return nil, apperr.NotFound("item")
		}
		if !it.Stocked() {
			return nil, apperr.Validation("not_stocked", "item %s does not hold stock", it.Name)
		}
		if it.Tracking == "lot" && m.LotID == uuid.Nil {
			return nil, apperr.Validation("lot_required", "item %s is tracked by lot: a lot is required", it.Name)
		}
		if m.State == "" {
			m.State = StateAvailable
		}
		keySet[keyFor(it, m.LotID)] = true
	}
	keys := make([]poolKey, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		if keys[a].item != keys[b].item {
			return keys[a].item.String() < keys[b].item.String()
		}
		return keys[a].lot.String() < keys[b].lot.String()
	})
	pools := map[poolKey]*pool{}
	for _, k := range keys {
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.cost_pools (id, tenant_id, company_id, item_id, lot_id) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (tenant_id, company_id, item_id, lot_id) DO NOTHING`, ids.New(), id.TenantID, companyID, k.item, k.lot); err != nil {
			return nil, err
		}
		p := &pool{}
		if err := tx.QueryRow(ctx, `
			SELECT id, qty, value FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 FOR UPDATE`,
			companyID, k.item, k.lot).Scan(&p.id, &p.qty, &p.value); err != nil {
			return nil, err
		}
		pools[k] = p
	}

	out := make([]Posted, 0, len(moves))
	for _, m := range moves {
		it := items[m.ItemID]
		p := pools[keyFor(it, m.LotID)]
		method := it.Valuation
		if method == "" {
			method = settings.Valuation
		}
		layered := method == "fifo" || method == "fefo"
		moveID := ids.New()
		var value dec.Decimal // signed

		switch {
		case m.PoolNeutral:
			if p.qty.IsPositive() {
				value = dec.Money(p.value.Mul(m.Qty).Div(p.qty))
			}
		case m.Qty.IsPositive():
			if m.Value == nil || m.Value.IsNegative() {
				return nil, fmt.Errorf("inventory: incoming move of %s needs a value", it.Name)
			}
			value = dec.Money(*m.Value)
			p.qty, p.value, p.dirty = p.qty.Add(m.Qty), p.value.Add(value), true
			if layered {
				if err := addLayer(ctx, tx, id.TenantID, p.id, m, moveID, value); err != nil {
					return nil, err
				}
			}
		case m.Qty.IsNegative():
			out := m.Qty.Neg()
			var cost dec.Decimal
			switch {
			case m.Value != nil:
				cost = dec.Money(m.Value.Abs())
				if layered {
					if _, err := consumeLayers(ctx, tx, p.id, out, method == "fefo"); err != nil {
						return nil, err
					}
				}
			case layered:
				if cost, err = consumeLayers(ctx, tx, p.id, out, method == "fefo"); err != nil {
					return nil, err
				}
			case !p.qty.IsPositive():
				cost = dec.Zero
			case out.GreaterThanOrEqual(p.qty):
				cost = p.value // the last units take whatever value is left (ADR-0005)
			default:
				cost = dec.Money(p.value.Mul(out).Div(p.qty))
			}
			value = cost.Neg()
			p.qty, p.value, p.dirty = p.qty.Sub(out), p.value.Sub(cost), true
		default: // revaluation
			if m.Value == nil {
				continue
			}
			value = dec.Money(*m.Value)
			p.value, p.dirty = p.value.Add(value), true
			if layered {
				if err := revalueLayers(ctx, tx, p.id, value); err != nil {
					return nil, err
				}
			}
		}

		// 3. Balance.
		if !m.Qty.IsZero() || !m.Qty2.IsZero() {
			var current dec.Decimal
			err := tx.QueryRow(ctx, `
				SELECT qty FROM inventory.stock_balances
				WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 AND warehouse_id = $4 AND bin_id = $5 AND state = $6 FOR UPDATE`,
				companyID, m.ItemID, m.LotID, m.WarehouseID, uuid.Nil, m.State).Scan(&current)
			if err != nil && err != pgx.ErrNoRows {
				return nil, err
			}
			if settings.NegativeStock == "block" && current.Add(m.Qty).IsNegative() {
				return nil, &apperr.Error{Status: 409, Code: "insufficient_stock", Title: "Not enough stock",
					Detail: fmt.Sprintf("%s: %s %s in stock, %s needed", it.Name, current.String(), it.BaseUomCode, m.Qty.Neg().String())}
			}
			// The pool lock above serialises writers of this item, so update-then-insert is safe.
			// (An upsert would run the no-negative CHECK on the proposed insert row first.)
			allowNeg := settings.NegativeStock != "block"
			if err == pgx.ErrNoRows {
				_, err = tx.Exec(ctx, `
					INSERT INTO inventory.stock_balances (tenant_id, company_id, item_id, lot_id, warehouse_id, bin_id, state, qty, qty2, allow_negative)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
					id.TenantID, companyID, m.ItemID, m.LotID, m.WarehouseID, uuid.Nil, m.State, m.Qty, m.Qty2, allowNeg)
			} else {
				_, err = tx.Exec(ctx, `
					UPDATE inventory.stock_balances SET qty = qty + $7, qty2 = qty2 + $8, allow_negative = $9, updated_at = now()
					WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 AND warehouse_id = $4 AND bin_id = $5 AND state = $6`,
					companyID, m.ItemID, m.LotID, m.WarehouseID, uuid.Nil, m.State, m.Qty, m.Qty2, allowNeg)
			}
			if err != nil {
				return nil, fmt.Errorf("inventory: balance: %w", err)
			}
		}

		// 4. Ledger row.
		unit := dec.Zero
		if !m.Qty.IsZero() {
			unit = dec.Cost(dec.Div(value, m.Qty).Abs())
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.stock_moves (id, tenant_id, company_id, move_date, item_id, lot_id, warehouse_id, state, qty, qty2, unit_cost, value,
				pool_neutral, move_type, source_type, source_id, source_line_id, party_id, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)`,
			moveID, id.TenantID, companyID, m.Date, m.ItemID, m.LotID, m.WarehouseID, m.State, m.Qty, m.Qty2, unit, value,
			m.PoolNeutral, m.MoveType, m.SourceType, m.SourceID, nullUUID(m.SourceLineID), nullUUID(m.PartyID), nullUUID(id.UserID)); err != nil {
			return nil, fmt.Errorf("inventory: insert move: %w", err)
		}
		// Last cost is the latest acquisition cost: bought, made or brought in as opening stock.
		// Cost reports fall back to it once an item is sold out (e.g. a made set's lot cost breakdown).
		if acquisition[m.MoveType] && m.Qty.IsPositive() && !m.PoolNeutral {
			if _, err := tx.Exec(ctx, `UPDATE inventory.items SET last_cost = $2, updated_at = now() WHERE id = $1`, m.ItemID, unit); err != nil {
				return nil, err
			}
		}
		out = append(out, Posted{ID: moveID, Move: m, Value: value, UnitCost: unit})
	}

	for _, p := range pools {
		if !p.dirty {
			continue
		}
		avg := dec.Zero
		if p.qty.IsPositive() {
			avg = dec.Cost(dec.Div(p.value, p.qty))
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.cost_pools SET qty = $2, value = $3, avg_cost = $4, updated_at = now() WHERE id = $1`, p.id, p.qty, p.value, avg); err != nil {
			return nil, err
		}
	}
	for _, h := range afterPost {
		if err := h(ctx, tx, companyID, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func keyFor(it Item, lotID uuid.UUID) poolKey {
	if it.CostByLot {
		return poolKey{it.ID, lotID}
	}
	return poolKey{it.ID, uuid.Nil}
}

func addLayer(ctx context.Context, tx pgx.Tx, tenantID, poolID uuid.UUID, m Move, moveID uuid.UUID, value dec.Decimal) error {
	var expiry *time.Time
	if m.LotID != uuid.Nil {
		if err := tx.QueryRow(ctx, `SELECT expiry_date FROM inventory.lots WHERE id = $1`, m.LotID).Scan(&expiry); err != nil && err != pgx.ErrNoRows {
			return err
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO inventory.cost_layers (id, tenant_id, cost_pool_id, received_date, expiry_date, source_move_id, qty_in, qty_left, value_in, value_left)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7, $8, $8)`, ids.New(), tenantID, poolID, m.Date, expiry, moveID, m.Qty, value)
	return err
}

// consumeLayers takes qty from the oldest layers (or the earliest-expiring ones) and returns their cost.
func consumeLayers(ctx context.Context, tx pgx.Tx, poolID uuid.UUID, qty dec.Decimal, fefo bool) (dec.Decimal, error) {
	order := `received_date, seq`
	if fefo {
		order = `expiry_date NULLS LAST, received_date, seq`
	}
	rows, err := tx.Query(ctx, `SELECT id, qty_left, value_left FROM inventory.cost_layers WHERE cost_pool_id = $1 AND qty_left > 0 ORDER BY `+order+` FOR UPDATE`, poolID)
	if err != nil {
		return dec.Zero, err
	}
	type layer struct {
		id         uuid.UUID
		qty, value dec.Decimal
	}
	var layers []layer
	for rows.Next() {
		var l layer
		if err := rows.Scan(&l.id, &l.qty, &l.value); err != nil {
			rows.Close()
			return dec.Zero, err
		}
		layers = append(layers, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return dec.Zero, err
	}
	cost, need := dec.Zero, qty
	for _, l := range layers {
		if !need.IsPositive() {
			break
		}
		take := need
		v := l.value
		if take.LessThan(l.qty) {
			v = dec.Money(l.value.Mul(take).Div(l.qty))
		} else {
			take = l.qty
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.cost_layers SET qty_left = qty_left - $2, value_left = value_left - $3 WHERE id = $1`, l.id, take, v); err != nil {
			return dec.Zero, err
		}
		cost, need = cost.Add(v), need.Sub(take)
	}
	return cost, nil
}

// revalueLayers spreads a value change over the open layers in proportion to what is left in each.
func revalueLayers(ctx context.Context, tx pgx.Tx, poolID uuid.UUID, delta dec.Decimal) error {
	rows, err := tx.Query(ctx, `SELECT id, qty_left FROM inventory.cost_layers WHERE cost_pool_id = $1 AND qty_left > 0 ORDER BY received_date, seq FOR UPDATE`, poolID)
	if err != nil {
		return err
	}
	var layerIDs []uuid.UUID
	var weights []dec.Decimal
	for rows.Next() {
		var lid uuid.UUID
		var q dec.Decimal
		if err := rows.Scan(&lid, &q); err != nil {
			rows.Close()
			return err
		}
		layerIDs, weights = append(layerIDs, lid), append(weights, q)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i, share := range dec.Allocate(delta, weights) {
		if _, err := tx.Exec(ctx, `UPDATE inventory.cost_layers SET value_left = value_left + $2, value_in = value_in + $2 WHERE id = $1`, layerIDs[i], share); err != nil {
			return err
		}
	}
	return nil
}

// LotAlloc is part of a quantity taken from one lot.
type LotAlloc struct {
	LotID uuid.UUID
	Qty   dec.Decimal
}

// AllocateLots chooses which lots an outgoing quantity comes from: earliest expiry first, then
// oldest lot (FEFO, falling back to FIFO). For an item without lot tracking it returns one
// allocation with no lot. It fails when stock is short and the company blocks negative stock.
func AllocateLots(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, item Item, warehouseID uuid.UUID, state string, qty dec.Decimal) ([]LotAlloc, error) {
	if item.Tracking != "lot" {
		return []LotAlloc{{LotID: uuid.Nil, Qty: qty}}, nil
	}
	if state == "" {
		state = StateAvailable
	}
	rows, err := tx.Query(ctx, `
		SELECT b.lot_id, b.qty FROM inventory.stock_balances b JOIN inventory.lots l ON l.id = b.lot_id
		WHERE b.company_id = $1 AND b.item_id = $2 AND b.warehouse_id = $3 AND b.state = $4 AND b.qty > 0 AND l.status = 'ok'
		ORDER BY l.expiry_date NULLS LAST, l.created_at, l.id FOR UPDATE OF b`, companyID, item.ID, warehouseID, state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LotAlloc
	need := qty
	for rows.Next() {
		var lot uuid.UUID
		var have dec.Decimal
		if err := rows.Scan(&lot, &have); err != nil {
			return nil, err
		}
		if !need.IsPositive() {
			continue
		}
		take := have
		if need.LessThan(have) {
			take = need
		}
		out = append(out, LotAlloc{LotID: lot, Qty: take})
		need = need.Sub(take)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if need.IsPositive() {
		return nil, &apperr.Error{Status: 409, Code: "insufficient_stock", Title: "Not enough stock",
			Detail: fmt.Sprintf("%s: %s %s short", item.Name, need.String(), item.BaseUomCode)}
	}
	return out, nil
}

// OnHand returns the quantity of an item in a warehouse and state, across lots.
func OnHand(ctx context.Context, tx pgx.Tx, companyID, itemID, warehouseID uuid.UUID, state string) (dec.Decimal, error) {
	if state == "" {
		state = StateAvailable
	}
	var q dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances
		WHERE company_id = $1 AND item_id = $2 AND warehouse_id = $3 AND state = $4`, companyID, itemID, warehouseID, state).Scan(&q)
	return q, err
}

// AvgCost returns the current average unit cost of an item (or of one lot when the item is costed by lot).
func AvgCost(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, item Item, lotID uuid.UUID) (dec.Decimal, error) {
	k := keyFor(item, lotID)
	var qty, value dec.Decimal
	err := tx.QueryRow(ctx, `SELECT qty, value FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2 AND lot_id = $3`, companyID, k.item, k.lot).Scan(&qty, &value)
	if err == pgx.ErrNoRows || (err == nil && !qty.IsPositive()) {
		var last dec.Decimal
		if e := tx.QueryRow(ctx, `SELECT last_cost FROM inventory.items WHERE id = $1`, item.ID).Scan(&last); e != nil {
			return dec.Zero, e
		}
		return last, nil
	}
	if err != nil {
		return dec.Zero, err
	}
	return dec.Cost(dec.Div(value, qty)), nil
}
