package wms

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Bin stock is a sub-ledger of the warehouse-level stock ledger (ADR-0008). Modules that know
// nothing about bins (sales, POS, purchase returns, manufacturing, adjustments) post stock moves
// at warehouse level; the hook below keeps wms.bin_stock in step in the same transaction:
//
//   - An outgoing move first uses stock that is in no bin ("unassigned"). Only when bins would then
//     hold more than the ledger is the difference released from bins, in walking order
//     (pick_sequence, then code; frozen bins last).
//   - A state change ("state_change" moves in one warehouse) keeps stock where it is: what is
//     released from bins in the old state is put back into the same bins in the new state.
//   - Moves with BinsHandled set were already applied to bins by their caller and are skipped.
//
// Warehouses without bin stock cost one indexed lookup per Post call with outgoing moves, and
// calls without outgoing moves cost nothing.

func init() { inventory.RegisterAfterPost(syncBins) }

type stockKey struct {
	warehouse, item, lot uuid.UUID
	state                string
}

type binTake struct {
	bin       Bin
	qty, qty2 dec.Decimal
}

func moveState(s string) string {
	if s == "" {
		return inventory.StateAvailable
	}
	return s
}

func syncBins(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, posted []inventory.Posted) error {
	var keys []stockKey
	seen := map[stockKey]bool{}
	for _, p := range posted {
		m := p.Move
		if m.BinsHandled || !m.Qty.IsNegative() {
			continue
		}
		k := stockKey{m.WarehouseID, m.ItemID, m.LotID, moveState(m.State)}
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	short, err := shortfalls(ctx, tx, companyID, keys)
	if err != nil || len(short) == 0 {
		return err
	}
	for _, k := range keys {
		need, ok := short[k]
		if !ok {
			continue
		}
		taken, err := releaseShortfall(ctx, tx, companyID, k, need)
		if err != nil {
			return err
		}
		if err := followStateChange(ctx, tx, companyID, k, taken, posted); err != nil {
			return err
		}
	}
	return nil
}

// lockPools takes the cost pool locks of items in the order inventory.Post takes them (item, then
// lot). A command that must change bin stock before it posts (kit completion) calls it first, so
// that every writer locks the ledger before bin stock and two commands cannot deadlock.
func lockPools(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, items []uuid.UUID) error {
	if len(items) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		SELECT 1 FROM inventory.cost_pools WHERE company_id = $1 AND item_id = ANY($2::uuid[])
		ORDER BY item_id, lot_id FOR UPDATE`, companyID, items)
	return err
}

// shortfalls returns, for the keys where bins now hold more than the ledger, by how much.
func shortfalls(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, keys []stockKey) (map[stockKey]dec.Decimal, error) {
	whs, items, lots, states := make([]uuid.UUID, len(keys)), make([]uuid.UUID, len(keys)), make([]uuid.UUID, len(keys)), make([]string, len(keys))
	for i, k := range keys {
		whs[i], items[i], lots[i], states[i] = k.warehouse, k.item, k.lot, k.state
	}
	rows, err := tx.Query(ctx, `
		SELECT k.wh, k.item, k.lot, k.state, bs.binned - coalesce(bal.qty, 0)
		FROM unnest($2::uuid[], $3::uuid[], $4::uuid[], $5::text[]) AS k(wh, item, lot, state)
		CROSS JOIN LATERAL (
			SELECT coalesce(sum(s.qty), 0) AS binned FROM wms.bin_stock s
			WHERE s.company_id = $1 AND s.warehouse_id = k.wh AND s.item_id = k.item AND s.lot_id = k.lot AND s.state = k.state AND s.qty > 0) bs
		CROSS JOIN LATERAL (
			SELECT sum(b.qty) AS qty FROM inventory.stock_balances b
			WHERE b.company_id = $1 AND b.warehouse_id = k.wh AND b.item_id = k.item AND b.lot_id = k.lot AND b.state = k.state) bal
		WHERE bs.binned > 0 AND bs.binned > coalesce(bal.qty, 0)`, companyID, whs, items, lots, states)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[stockKey]dec.Decimal{}
	for rows.Next() {
		var k stockKey
		var need dec.Decimal
		if err := rows.Scan(&k.warehouse, &k.item, &k.lot, &k.state, &need); err != nil {
			return nil, err
		}
		out[k] = need
	}
	return out, rows.Err()
}

// releaseShortfall takes need out of the bins of a key in walking order. It fails when the bins
// cannot cover it, which happens only when the ledger went below zero: a warehouse that keeps the
// item in bins cannot sell what it does not hold.
func releaseShortfall(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, k stockKey, need dec.Decimal) ([]binTake, error) {
	if err := lockBinRows(ctx, tx, companyID, k.warehouse, k.item, k.lot, k.state); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT b.id, b.warehouse_id, b.code, s.qty, s.qty2
		FROM wms.bin_stock s JOIN wms.bins b ON b.id = s.bin_id
		WHERE s.company_id = $1 AND s.warehouse_id = $2 AND s.item_id = $3 AND s.lot_id = $4 AND s.state = $5 AND s.qty > 0
		ORDER BY b.frozen, b.pick_sequence, b.code, b.id
		FOR UPDATE OF s`, companyID, k.warehouse, k.item, k.lot, k.state)
	if err != nil {
		return nil, err
	}
	var plan []binTake
	remaining := need
	for rows.Next() {
		var t binTake
		var have, have2 dec.Decimal
		if err := rows.Scan(&t.bin.ID, &t.bin.WarehouseID, &t.bin.Code, &have, &have2); err != nil {
			rows.Close()
			return nil, err
		}
		if !remaining.IsPositive() {
			continue
		}
		t.qty, t.qty2 = have, have2
		if have.GreaterThan(remaining) {
			t.qty, t.qty2 = remaining, dec.Qty(have2.Mul(remaining).Div(have))
		}
		remaining = remaining.Sub(t.qty)
		plan = append(plan, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if remaining.IsPositive() {
		return nil, apperr.Conflict("insufficient_stock", "the bins of this warehouse are %s short of the stock that is leaving", remaining.String())
	}
	for _, t := range plan {
		if err := binAdd(ctx, tx, companyID, t.bin, k.item, k.lot, k.state, t.qty.Neg(), t.qty2.Neg()); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// followStateChange puts stock released from the old state back into the same bins in the new
// state, for the "state_change" moves of the same Post call in the same warehouse.
func followStateChange(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, k stockKey, taken []binTake, posted []inventory.Posted) error {
	for _, p := range posted {
		m := p.Move
		state := moveState(m.State)
		if len(taken) == 0 {
			return nil
		}
		if m.BinsHandled || !m.Qty.IsPositive() || m.MoveType != "state_change" ||
			m.WarehouseID != k.warehouse || m.ItemID != k.item || m.LotID != k.lot || state == k.state {
			continue
		}
		left := m.Qty
		for len(taken) > 0 && left.IsPositive() {
			t := &taken[0]
			q, q2 := t.qty, t.qty2
			if q.GreaterThan(left) {
				q, q2 = left, dec.Qty(t.qty2.Mul(left).Div(t.qty))
			}
			if err := binAdd(ctx, tx, companyID, t.bin, k.item, k.lot, state, q, q2); err != nil {
				return fmt.Errorf("wms: follow state change: %w", err)
			}
			t.qty, t.qty2, left = t.qty.Sub(q), t.qty2.Sub(q2), left.Sub(q)
			if !t.qty.IsPositive() {
				taken = taken[1:]
			}
		}
	}
	return nil
}
