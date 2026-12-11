package inventory

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// SourceRepost is the source_type of the adjusting move and journal written by Repost.
const SourceRepost = "inventory.repost"

// RepostResult says what a repost found and posted.
type RepostResult struct {
	PoolID    uuid.UUID   `json:"pool_id"`
	Moves     int         `json:"moves"`      // moves replayed from the date
	Recosted  int         `json:"recosted"`   // outgoing moves whose cost would have been different
	Delta     dec.Decimal `json:"delta"`      // what the pool holds minus what it should hold (positive: cost of goods was understated)
	JournalID uuid.UUID   `json:"journal_id"` // uuid.Nil when Delta is zero
}

// Repost repairs a cost pool after a back-dated posting (docs/07 "back-dated posting").
//
// A move posted today with an earlier date is costed at today's average, and the moves that were
// already in the ledger after that date keep the cost they were given. Repost replays the pool's
// moves in (move_date, seq) order from fromDate, works out the cost each outgoing move would have
// had with the moves in date order, and posts the total difference once: a "revalue" move on the
// pool and one adjusting journal (Dr Cost of Goods Sold / Cr Inventory, or the reverse), dated
// postDate. The ledger rows themselves are never changed.
//
// Limits (also in the final report of this module):
//   - Weighted average only. A FIFO/FEFO pool is refused (repost_unsupported): layers already
//     consumed cannot be re-sequenced without rewriting history.
//   - The whole difference goes to Cost of Goods Sold, whatever the outgoing moves were (sales,
//     write-offs, consumption). Line costs stored on sales invoices, write-offs and production
//     orders are not rewritten, so profit by document is as originally posted and the correction
//     shows as one line in the period of postDate.
//   - Outgoing moves posted with a forced cost (purchase returns, cancellations) keep that cost.
//   - A pool that went negative at some point is replayed with the same rule Post uses (cost zero
//     while there is nothing to cost from).
func Repost(ctx context.Context, tx pgx.Tx, poolID uuid.UUID, fromDate time.Time) (RepostResult, error) {
	now := time.Now().UTC()
	return RepostAt(ctx, tx, poolID, fromDate, time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC))
}

// RepostAt is Repost with the date of the adjusting entry given.
func RepostAt(ctx context.Context, tx pgx.Tx, poolID uuid.UUID, fromDate, postDate time.Time) (RepostResult, error) {
	res := RepostResult{PoolID: poolID}
	var companyID, itemID, lotID uuid.UUID
	var poolQty, poolValue dec.Decimal
	err := tx.QueryRow(ctx, `SELECT company_id, item_id, lot_id, qty, value FROM inventory.cost_pools WHERE id = $1 FOR UPDATE`, poolID).
		Scan(&companyID, &itemID, &lotID, &poolQty, &poolValue)
	if err == pgx.ErrNoRows {
		return res, apperr.NotFound("cost pool")
	}
	if err != nil {
		return res, err
	}
	it, err := GetItem(ctx, tx, itemID)
	if err != nil {
		return res, err
	}
	settings, err := LoadSettings(ctx, tx, companyID)
	if err != nil {
		return res, err
	}
	method := it.Valuation
	if method == "" {
		method = settings.Valuation
	}
	if method != "wavg" {
		return res, apperr.Validation("repost_unsupported", "%s is valued by %s; only weighted-average stock can be re-costed", it.Name, method)
	}

	// Earlier reposts of this pool: their corrections are left out of the replay and netted off at
	// the end, and the replay never starts later than they did, so running Repost twice posts nothing new.
	var earlier *time.Time
	if err := tx.QueryRow(ctx, `SELECT min(from_date) FROM inventory.repost_queue WHERE cost_pool_id = $1 AND status = 'done'`, poolID).Scan(&earlier); err != nil {
		return res, err
	}
	if earlier != nil && earlier.Before(fromDate) {
		fromDate = *earlier
	}

	rows, err := tx.Query(ctx, `
		SELECT move_date, qty, value, move_type FROM inventory.stock_moves
		WHERE company_id = $1 AND item_id = $2 AND NOT pool_neutral AND ($3 OR lot_id = $4) AND source_type <> $5
		ORDER BY move_date, seq`, companyID, itemID, !it.CostByLot, lotID, SourceRepost)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	qty, value := dec.Zero, dec.Zero
	for rows.Next() {
		var (
			d        time.Time
			q, v     dec.Decimal
			moveType string
		)
		if err := rows.Scan(&d, &q, &v, &moveType); err != nil {
			return res, err
		}
		replay := !d.Before(fromDate)
		if replay {
			res.Moves++
		}
		if !q.IsNegative() {
			qty, value = qty.Add(q), value.Add(v)
			continue
		}
		out, recorded := q.Neg(), v.Neg()
		cost := recorded
		if replay && moveType != "purchase_return" {
			switch {
			case !qty.IsPositive():
				cost = dec.Zero
			case out.GreaterThanOrEqual(qty):
				cost = value
			default:
				cost = dec.Money(value.Mul(out).Div(qty))
			}
			if !cost.Equal(recorded) {
				res.Recosted++
			}
		}
		qty, value = qty.Sub(out), value.Sub(cost)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	if !qty.Equal(poolQty) {
		return res, fmt.Errorf("inventory: repost of pool %s: replayed quantity %s differs from pool quantity %s", poolID, qty, poolQty)
	}
	// value is what the pool should hold; the pool holds poolValue (earlier corrections included).
	res.Delta = poolValue.Sub(value)
	if res.Delta.IsZero() {
		return res, nil
	}
	if value.IsNegative() || (poolQty.IsZero() && !value.IsZero()) {
		return res, apperr.Conflict("repost_not_possible", "re-costing %s would leave its stock value at %s for %s units; correct it with a stock adjustment", it.Name, value.String(), poolQty.String())
	}

	// One revaluation of the pool. It is booked on a balance row that has stock so reports by warehouse stay sensible.
	var warehouseID uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT warehouse_id FROM inventory.stock_balances WHERE company_id = $1 AND item_id = $2 AND ($3 OR lot_id = $4)
		ORDER BY qty DESC LIMIT 1`, companyID, itemID, !it.CostByLot, lotID).Scan(&warehouseID)
	if err != nil {
		return res, err
	}
	srcID := ids.New()
	adj := res.Delta.Neg()
	moveLot := lotID
	if it.Tracking == "lot" && moveLot == uuid.Nil {
		// A pool shared by all lots: the ledger row still needs a lot; use the one with most stock.
		if err := tx.QueryRow(ctx, `
			SELECT lot_id FROM inventory.stock_balances WHERE company_id = $1 AND item_id = $2 AND warehouse_id = $3 ORDER BY qty DESC LIMIT 1`,
			companyID, itemID, warehouseID).Scan(&moveLot); err != nil {
			return res, err
		}
	}
	if _, err := Post(ctx, tx, companyID, []Move{{Date: postDate, ItemID: itemID, LotID: moveLot, WarehouseID: warehouseID, Value: &adj,
		MoveType: "revalue", SourceType: SourceRepost, SourceID: srcID}}); err != nil {
		return res, err
	}
	res.JournalID, err = acct.Post(ctx, tx, acct.Journal{CompanyID: companyID, Date: postDate, SourceType: SourceRepost, SourceID: srcID,
		Memo: fmt.Sprintf("Re-cost %s from %s after back-dated posting", it.Name, fromDate.Format("2006-01-02")),
		Lines: []acct.Line{
			acct.Dr(acct.RoleCOGS, res.Delta).WithItem(it.ID, it.CategoryID),
			acct.Cr(acct.RoleInventory, res.Delta).WithItem(it.ID, it.CategoryID),
		}})
	if err != nil {
		return res, err
	}
	id, _ := tenancy.From(ctx)
	_, err = tx.Exec(ctx, `INSERT INTO inventory.repost_queue (id, tenant_id, company_id, cost_pool_id, from_date, status) VALUES ($1, $2, $3, $4, $5, 'done')`,
		srcID, id.TenantID, companyID, poolID, fromDate)
	if err != nil {
		return res, err
	}
	if err := trail(ctx, tx, "inventory.cost_pool", poolID, audit.ActionPost, nil, res, "", nil); err != nil {
		return res, err
	}
	return res, stockChanged(ctx, tx, SourceRepost, srcID, []uuid.UUID{itemID})
}

// EnqueueRepost asks for a pool to be re-costed from a date. Posting code calls it when it writes
// a move dated before the pool's latest move. An earlier pending request for the same pool is
// widened instead of duplicated.
func EnqueueRepost(ctx context.Context, tx pgx.Tx, companyID, poolID uuid.UUID, fromDate time.Time) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	tag, err := tx.Exec(ctx, `UPDATE inventory.repost_queue SET from_date = least(from_date, $2::date) WHERE cost_pool_id = $1 AND status = 'pending'`, poolID, fromDate)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO inventory.repost_queue (id, tenant_id, company_id, cost_pool_id, from_date) VALUES ($1, $2, $3, $4, $5)`,
		ids.New(), id.TenantID, companyID, poolID, fromDate)
	return err
}

// EnqueueRepostIfBackdated enqueues a repost when date is before the latest move of the item's pool.
// It returns whether a repost was requested.
func EnqueueRepostIfBackdated(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, item Item, lotID uuid.UUID, date time.Time) (bool, error) {
	k := keyFor(item, lotID)
	var poolID uuid.UUID
	var later bool
	err := tx.QueryRow(ctx, `
		SELECT p.id, EXISTS (SELECT 1 FROM inventory.stock_moves m WHERE m.company_id = p.company_id AND m.item_id = p.item_id
			AND ($4 OR m.lot_id = p.lot_id) AND NOT m.pool_neutral AND m.move_date > $5::date)
		FROM inventory.cost_pools p WHERE p.company_id = $1 AND p.item_id = $2 AND p.lot_id = $3`,
		companyID, k.item, k.lot, !item.CostByLot, date).Scan(&poolID, &later)
	if err == pgx.ErrNoRows || (err == nil && !later) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, EnqueueRepost(ctx, tx, companyID, poolID, date)
}

// RunRepostQueue processes up to limit pending repost requests of the tenant in ctx (all its
// companies), each in its own transaction, and returns how many succeeded. A failed request is
// marked failed with its error.
func RunRepostQueue(ctx context.Context, pool *pgxpool.Pool, limit int) (int, error) {
	return runRepostQueue(ctx, pool, uuid.Nil, limit)
}

// RunRepostQueueForCompany is RunRepostQueue for the requests of one company only, so a job can
// run it per company.
func RunRepostQueueForCompany(ctx context.Context, pool *pgxpool.Pool, companyID uuid.UUID, limit int) (int, error) {
	if companyID == uuid.Nil {
		return 0, apperr.Validation("company_required", "a company is required")
	}
	return runRepostQueue(ctx, pool, companyID, limit)
}

func runRepostQueue(ctx context.Context, pool *pgxpool.Pool, companyID uuid.UUID, limit int) (int, error) {
	claim := `SELECT id, cost_pool_id, from_date FROM inventory.repost_queue WHERE status = 'pending'`
	var claimArgs []any
	if companyID != uuid.Nil {
		claim += ` AND company_id = $1`
		claimArgs = append(claimArgs, companyID)
	}
	claim += ` ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED`
	done := 0
	for i := 0; i < limit; i++ {
		// The repost runs in the job's own transaction, not in a savepoint: its journal must get its
		// lines in the top-level transaction that created it (acct.journal_line_guard). A failure
		// rolls everything back and the job is then marked failed in a second transaction.
		var jobID uuid.UUID
		found := false
		runErr := tenancy.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			var poolID uuid.UUID
			var from time.Time
			err := tx.QueryRow(ctx, claim, claimArgs...).Scan(&jobID, &poolID, &from)
			if err == pgx.ErrNoRows {
				return nil
			}
			if err != nil {
				return err
			}
			found = true
			if _, err := Repost(ctx, tx, poolID, from); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE inventory.repost_queue SET status = 'done', error = NULL WHERE id = $1`, jobID)
			return err
		})
		if !found {
			if runErr != nil {
				return done, runErr
			}
			break
		}
		if runErr == nil {
			done++
			continue
		}
		if err := tenancy.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE inventory.repost_queue SET status = 'failed', error = $2 WHERE id = $1 AND status = 'pending'`, jobID, runErr.Error())
			return err
		}); err != nil {
			return done, err
		}
	}
	return done, nil
}
