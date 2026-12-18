package inventory

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Lot statuses (inventory.lots.status). Automatic lot picking (AllocateLots, the manufacturing
// engine, reservations, WMS picking) only takes lots that are ok.
const (
	LotOK         = "ok"
	LotQuarantine = "quarantine" // awaiting or failed quality control
	LotBlocked    = "blocked"    // on hold: kept out of every pick until released
	LotExpired    = "expired"    // set by ExpireLots once the expiry date has passed
)

// Events about lots.
const (
	EventLotStatusChanged = "inventory.lot.status_changed"
	EventLotExpired       = "inventory.lot.expired"
)

// LotPick says which lots an automatic allocation may take. Quarantined and blocked (on hold)
// lots are never taken.
type LotPick struct {
	// AsOf is the document date: a lot whose expiry date is before it is skipped even while its
	// status is still ok (ExpireLots has not run yet). Zero skips no lot by date.
	AsOf time.Time
	// IncludeExpired lets an expiry write-off take expired lots (past their date or with status
	// expired): they are what it removes.
	IncludeExpired bool
}

// pickable returns the lot condition of p on the lots alias l, with its arguments numbered from
// $n.
func (p LotPick) pickable(n int) (string, []any) {
	if p.IncludeExpired {
		return fmt.Sprintf("l.status = ANY($%d)", n), []any{[]string{LotOK, LotExpired}}
	}
	if p.AsOf.IsZero() {
		return fmt.Sprintf("l.status = $%d", n), []any{LotOK}
	}
	return fmt.Sprintf("l.status = $%d AND (l.expiry_date IS NULL OR l.expiry_date >= $%d::date)", n, n+1),
		[]any{LotOK, dateOnly(p.AsOf)}
}

// AllocateLotsWith chooses which lots an outgoing quantity comes from: earliest expiry first, then
// oldest lot (FEFO, falling back to FIFO), taking only the lots pick allows. For an item without
// lot tracking it returns one allocation with no lot. When the allowed lots are short it fails with
// insufficient_stock, and says how much more sits in lots it may not take.
func AllocateLotsWith(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, item Item, warehouseID uuid.UUID, state string, qty dec.Decimal, pick LotPick) ([]LotAlloc, error) {
	if item.Tracking != "lot" {
		return []LotAlloc{{LotID: uuid.Nil, Qty: qty}}, nil
	}
	if state == "" {
		state = StateAvailable
	}
	cond, condArgs := pick.pickable(5)
	args := append([]any{companyID, item.ID, warehouseID, state}, condArgs...)
	rows, err := tx.Query(ctx, `
		SELECT b.lot_id, b.qty FROM inventory.stock_balances b JOIN inventory.lots l ON l.id = b.lot_id
		WHERE b.company_id = $1 AND b.item_id = $2 AND b.warehouse_id = $3 AND b.state = $4 AND b.qty > 0 AND `+cond+`
		ORDER BY l.expiry_date NULLS LAST, l.created_at, l.id FOR UPDATE OF b`, args...)
	if err != nil {
		return nil, err
	}
	var out []LotAlloc
	need := qty
	for rows.Next() {
		var lot uuid.UUID
		var have dec.Decimal
		if err := rows.Scan(&lot, &have); err != nil {
			rows.Close()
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
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if need.IsPositive() {
		detail := fmt.Sprintf("%s: %s %s short", item.Name, need.String(), item.BaseUomCode)
		var held dec.Decimal
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(b.qty), 0) FROM inventory.stock_balances b JOIN inventory.lots l ON l.id = b.lot_id
			WHERE b.company_id = $1 AND b.item_id = $2 AND b.warehouse_id = $3 AND b.state = $4 AND b.qty > 0 AND NOT (`+cond+`)`, args...).Scan(&held); err != nil {
			return nil, err
		}
		if held.IsPositive() {
			detail += fmt.Sprintf(" (%s more is in lots on hold, in quarantine or expired)", held.String())
		}
		return nil, &apperr.Error{Status: 409, Code: "insufficient_stock", Title: "Not enough stock", Detail: detail}
	}
	return out, nil
}

// ExpireLots marks the ok lots of a company whose expiry date is before asOf as expired, so no
// automatic pick takes them any more, and raises one notification for the expired lots that still
// hold stock. It returns the number of lots marked. Run it daily (job).
func ExpireLots(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, asOf time.Time) (int64, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return 0, tenancy.ErrNoIdentity
	}
	rows, err := tx.Query(ctx, `
		UPDATE inventory.lots SET status = $3 WHERE company_id = $1 AND status = $4 AND expiry_date < $2::date
		RETURNING id`, companyID, dateOnly(asOf), LotExpired, LotOK)
	if err != nil {
		return 0, err
	}
	lots, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil || len(lots) == 0 {
		return 0, err
	}
	for _, lot := range lots {
		if err := trail(ctx, tx, "inventory.lot", lot, audit.ActionUpdate, map[string]any{"status": LotOK}, map[string]any{"status": LotExpired},
			EventLotExpired, map[string]any{"lot_id": lot, "company_id": companyID}); err != nil {
			return 0, err
		}
	}
	rows, err = tx.Query(ctx, `
		SELECT i.name, l.lot_no, sum(b.qty), u.code FROM inventory.lots l
		JOIN inventory.items i ON i.id = l.item_id JOIN inventory.uoms u ON u.id = i.base_uom_id
		JOIN inventory.stock_balances b ON b.lot_id = l.id AND b.company_id = l.company_id
		WHERE l.id = ANY($1) GROUP BY i.name, l.lot_no, u.code HAVING sum(b.qty) > 0 ORDER BY i.name, l.lot_no`, lots)
	if err != nil {
		return 0, err
	}
	var lines []string
	for rows.Next() {
		var name, lotNo, uom string
		var q dec.Decimal
		if err := rows.Scan(&name, &lotNo, &q, &uom); err != nil {
			rows.Close()
			return 0, err
		}
		lines = append(lines, fmt.Sprintf("%s lot %s: %s %s", name, lotNo, q.String(), uom))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if withStock := len(lines); withStock > 0 {
		more := ""
		if withStock > 10 {
			more = fmt.Sprintf("\n… and %d more", withStock-10)
			lines = lines[:10]
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO core.notifications (id, tenant_id, company_id, kind, title, body, entity)
			VALUES ($1, $2, $3, $4, $5, $6, 'inventory.lot')`,
			ids.New(), id.TenantID, companyID, EventLotExpired, fmt.Sprintf("%d lot(s) with stock have expired", withStock),
			"Write them off or return them to the vendor.\n"+strings.Join(lines, "\n")+more); err != nil {
			return 0, err
		}
	}
	return int64(len(lots)), nil
}

// LotStatusInput puts a lot on hold, in quarantine or back in use.
type LotStatusInput struct {
	LotID  uuid.UUID `json:"-"`
	Status string    `json:"status"` // ok, quarantine, blocked (on hold)
	Reason string    `json:"reason"`
}

// SetLotStatus changes the status of a lot. A lot past its expiry date cannot be released (ok).
func (s *Service) SetLotStatus(ctx context.Context, in LotStatusInput) error {
	switch in.Status {
	case LotOK, LotQuarantine, LotBlocked:
	default:
		return apperr.Validation("bad_status", "a lot can be set to ok, quarantine or blocked (on hold)")
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var before string
		var expired bool
		err := tx.QueryRow(ctx, `SELECT status, coalesce(expiry_date < (now() AT TIME ZONE c.timezone)::date, false)
			FROM inventory.lots l JOIN core.companies c ON c.id = l.company_id WHERE l.id = $1 FOR UPDATE OF l`, in.LotID).Scan(&before, &expired)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("lot")
		}
		if err != nil {
			return err
		}
		if before == in.Status {
			return nil
		}
		if in.Status == LotOK && expired {
			return apperr.Conflict("lot_expired", "this lot is past its expiry date: write it off instead of releasing it")
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.lots SET status = $2 WHERE id = $1`, in.LotID, in.Status); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.lot", in.LotID, audit.ActionUpdate,
			map[string]any{"status": before}, map[string]any{"status": in.Status, "reason": in.Reason},
			EventLotStatusChanged, map[string]any{"lot_id": in.LotID, "from": before, "to": in.Status, "reason": in.Reason})
	})
}

// LotPotencyInput records the strength of a lot (process manufacturing, ADR-0055): the share of the active
// ingredient in it, in percent, from the supplier's certificate or the lab. Zero clears it.
type LotPotencyInput struct {
	LotID      uuid.UUID   `json:"-"`
	PotencyPct dec.Decimal `json:"potency_pct"`
}

// SetLotPotency stores a lot's strength in its attributes. Batches made afterwards take the lot by it.
func (s *Service) SetLotPotency(ctx context.Context, in LotPotencyInput) error {
	if in.PotencyPct.IsNegative() || in.PotencyPct.GreaterThan(dec.I(100)) {
		return apperr.Validation("bad_potency", "a strength is between 0 and 100 percent")
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var before *string
		err := tx.QueryRow(ctx, `SELECT attributes->>'potency_pct' FROM inventory.lots WHERE id = $1 FOR UPDATE`, in.LotID).Scan(&before)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("lot")
		}
		if err != nil {
			return err
		}
		q := `UPDATE inventory.lots SET attributes = attributes || jsonb_build_object('potency_pct', $2::text) WHERE id = $1`
		if in.PotencyPct.IsZero() {
			q = `UPDATE inventory.lots SET attributes = attributes - 'potency_pct' WHERE id = $1 AND $2::text IS NOT NULL`
		}
		if _, err := tx.Exec(ctx, q, in.LotID, in.PotencyPct.String()); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.lot", in.LotID, audit.ActionUpdate,
			map[string]any{"potency_pct": before}, map[string]any{"potency_pct": in.PotencyPct.String()}, "", nil)
	})
}

// dateOnly is the calendar date of t as midnight UTC.
func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
