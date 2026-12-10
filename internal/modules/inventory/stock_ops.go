package inventory

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// SourceWeightCorrection is the source_type of weight correction moves.
const SourceWeightCorrection = "inventory.weight_correction"

// WeightCorrection records the weight found when a dual-unit balance was re-weighed.
type WeightCorrection struct {
	CompanyID    uuid.UUID   `json:"-"`
	WarehouseID  uuid.UUID   `json:"warehouse_id"`
	ItemID       uuid.UUID   `json:"item_id"`
	LotID        uuid.UUID   `json:"lot_id"`
	Date         time.Time   `json:"date"`
	ActualWeight dec.Decimal `json:"actual_weight"` // total weight now on the scale, in the item's weight unit
	Note         string      `json:"note"`
}

// WeightResult says what a weight correction changed.
type WeightResult struct {
	ID        uuid.UUID   `json:"id"`
	Expected  dec.Decimal `json:"expected"`
	Actual    dec.Decimal `json:"actual"`
	Diff      dec.Decimal `json:"diff"`
	Value     dec.Decimal `json:"value"`      // posted to Weight Variance (zero when only the second measure changed)
	JournalID uuid.UUID   `json:"journal_id"` // uuid.Nil when nothing was posted to the ledger
	NewAvg    dec.Decimal `json:"new_avg"`    // the lot's new average of second unit per base unit
}

// CorrectWeight sets the weight of a dual-unit balance to what was actually weighed.
//
// When the weight is the item's second measure (stocked in pieces, weighed in grams) only qty2 and
// the lot average change: stock value is carried by the pieces, so nothing is posted to the ledger.
//
// When the weight is the base unit (stocked in grams, counted in pieces) the quantity itself changes:
// the difference is costed from the pool (loss) or at the average cost (gain) and posted
// Dr Weight Variance / Cr Inventory, or the other way round.
func (s *Service) CorrectWeight(ctx context.Context, in WeightCorrection) (WeightResult, error) {
	var out WeightResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = CorrectWeightTx(ctx, tx, in)
		return err
	})
	return out, err
}

// CorrectWeightTx is CorrectWeight inside the caller's transaction.
func CorrectWeightTx(ctx context.Context, tx pgx.Tx, in WeightCorrection) (WeightResult, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return WeightResult{}, tenancy.ErrNoIdentity
	}
	it, err := GetItem(ctx, tx, in.ItemID)
	if err != nil {
		return WeightResult{}, err
	}
	if !it.Dual() {
		return WeightResult{}, apperr.Validation("not_dual_unit", "%s is not tracked in two units", it.Name)
	}
	if it.Tracking == "lot" && in.LotID == uuid.Nil {
		return WeightResult{}, apperr.Validation("lot_required", "item %s is tracked by lot: a lot is required", it.Name)
	}
	if in.ActualWeight.IsNegative() {
		return WeightResult{}, apperr.Validation("bad_weight", "the weight cannot be negative")
	}
	if in.Date.IsZero() {
		return WeightResult{}, apperr.Validation("date_required", "the date is required")
	}
	var baseCat string
	if err := tx.QueryRow(ctx, `SELECT c.code FROM inventory.uoms u JOIN inventory.uom_categories c ON c.id = u.category_id WHERE u.id = $1`, it.BaseUomID).Scan(&baseCat); err != nil {
		return WeightResult{}, err
	}
	// Lock the pool first (the same order Post uses), then the balance.
	k := keyFor(it, in.LotID)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM inventory.cost_pools WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 FOR UPDATE`, in.CompanyID, k.item, k.lot); err != nil {
		return WeightResult{}, err
	}
	var qty, qty2 dec.Decimal
	err = tx.QueryRow(ctx, `
		SELECT qty, qty2 FROM inventory.stock_balances
		WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 AND warehouse_id = $4 AND bin_id = $5 AND state = 'available' FOR UPDATE`,
		in.CompanyID, it.ID, in.LotID, in.WarehouseID, uuid.Nil).Scan(&qty, &qty2)
	if err == pgx.ErrNoRows || (err == nil && !qty.IsPositive()) {
		return WeightResult{}, apperr.Conflict("no_stock", "%s has no stock here to re-weigh", it.Name)
	}
	if err != nil {
		return WeightResult{}, err
	}
	res := WeightResult{ID: ids.New(), Actual: dec.Qty(in.ActualWeight)}
	move := Move{Date: in.Date, ItemID: it.ID, LotID: in.LotID, WarehouseID: in.WarehouseID, State: StateAvailable,
		MoveType: "weight_variance", SourceType: SourceWeightCorrection, SourceID: res.ID}
	zero := dec.Zero

	if baseCat != "weight" {
		// The weight is the second measure.
		res.Expected, res.Diff = qty2, res.Actual.Sub(qty2)
		if res.Diff.IsZero() {
			return WeightResult{}, apperr.Validation("no_change", "the weight is already %s", qty2.String())
		}
		move.Qty2, move.Value = res.Diff, &zero // a zero revaluation: only the second measure moves
		if _, err := Post(ctx, tx, in.CompanyID, []Move{move}); err != nil {
			return WeightResult{}, err
		}
		res.NewAvg = dec.Cost(dec.Div(res.Actual, qty))
	} else {
		// The weight is the stock quantity itself.
		if !res.Actual.IsPositive() {
			return WeightResult{}, apperr.Validation("bad_weight", "to remove all of the stock use a write-off")
		}
		res.Expected, res.Diff = qty, res.Actual.Sub(qty)
		if res.Diff.IsZero() {
			return WeightResult{}, apperr.Validation("no_change", "the weight is already %s", qty.String())
		}
		move.Qty = res.Diff
		if res.Diff.IsPositive() {
			cost, err := AvgCost(ctx, tx, in.CompanyID, it, in.LotID)
			if err != nil {
				return WeightResult{}, err
			}
			v := dec.Money(res.Diff.Mul(cost))
			move.Value = &v
		}
		posted, err := Post(ctx, tx, in.CompanyID, []Move{move})
		if err != nil {
			return WeightResult{}, err
		}
		res.Value = posted[0].Cost()
		lines := []acct.Line{acct.Dr(acct.RoleWeightVariance, res.Value).WithItem(it.ID, it.CategoryID), acct.Cr(acct.RoleInventory, res.Value).WithItem(it.ID, it.CategoryID)}
		if res.Diff.IsPositive() {
			lines = []acct.Line{acct.Dr(acct.RoleInventory, res.Value).WithItem(it.ID, it.CategoryID), acct.Cr(acct.RoleWeightVariance, res.Value).WithItem(it.ID, it.CategoryID)}
		}
		if res.JournalID, err = acct.Post(ctx, tx, acct.Journal{CompanyID: in.CompanyID, Date: in.Date, SourceType: SourceWeightCorrection, SourceID: res.ID,
			Memo: fmt.Sprintf("Weight correction %s: %s to %s %s", it.Name, qty.String(), res.Actual.String(), it.BaseUomCode), Lines: lines}); err != nil {
			return WeightResult{}, err
		}
		res.NewAvg = dec.Cost(dec.Div(qty2, res.Actual))
	}
	if in.LotID != uuid.Nil {
		// The lot average is exact only when the whole lot is in this one balance; with stock in
		// several warehouses it is recomputed over all of them.
		if _, err := tx.Exec(ctx, `
			UPDATE inventory.lots l SET avg_qty2_per_qty = coalesce((
				SELECT round(sum(b.qty2) / nullif(sum(b.qty), 0), 10) FROM inventory.stock_balances b
				WHERE b.lot_id = l.id AND b.qty > 0), l.avg_qty2_per_qty)
			WHERE l.id = $1`, in.LotID); err != nil {
			return WeightResult{}, err
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(avg_qty2_per_qty, 0) FROM inventory.lots WHERE id = $1`, in.LotID).Scan(&res.NewAvg); err != nil {
			return WeightResult{}, err
		}
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO inventory.weight_variances (id, tenant_id, company_id, doc_date, item_id, lot_id, source_type, source_id, expected_qty2, actual_qty2, diff_qty2, value)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $1, $8, $9, $10, $11)`,
		res.ID, id.TenantID, in.CompanyID, in.Date, it.ID, in.LotID, SourceWeightCorrection, res.Expected, res.Actual, res.Diff, res.Value)
	if err != nil {
		return res, err
	}
	if err := trail(ctx, tx, "inventory.weight_correction", res.ID, audit.ActionPost, nil, res, "", nil); err != nil {
		return res, err
	}
	return res, stockChanged(ctx, tx, SourceWeightCorrection, res.ID, []uuid.UUID{it.ID})
}

// ---- reservations ----

// ReserveInput asks to hold stock for a document (sales order, pick list, work order).
type ReserveInput struct {
	CompanyID    uuid.UUID
	ItemID       uuid.UUID
	LotID        uuid.UUID // uuid.Nil: any lot, first expiring first
	WarehouseID  uuid.UUID
	Qty          dec.Decimal // base unit
	SourceType   string
	SourceID     uuid.UUID
	SourceLineID uuid.UUID
	ExpiresAt    *time.Time
}

// Reservation is stock held for a document.
type Reservation struct {
	ID          uuid.UUID   `json:"id"`
	ItemID      uuid.UUID   `json:"item_id"`
	LotID       uuid.UUID   `json:"lot_id"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	Qty         dec.Decimal `json:"qty"`
}

// Available returns what can still be promised: on hand minus reserved, in the available state.
func Available(ctx context.Context, tx pgx.Tx, companyID, itemID, warehouseID uuid.UUID) (dec.Decimal, error) {
	var q dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(qty - reserved_qty), 0) FROM inventory.stock_balances
		WHERE company_id = $1 AND item_id = $2 AND warehouse_id = $3 AND state = 'available'`, companyID, itemID, warehouseID).Scan(&q)
	return q, err
}

// Reserve holds stock for a document. It fails with insufficient_stock when less than Qty is
// available (on hand minus what is already reserved). For a lot-tracked item without a named lot
// the quantity is spread over lots first-expiring-first, one reservation per lot.
// A reservation does not move stock: it only lowers what Available reports.
func Reserve(ctx context.Context, tx pgx.Tx, in ReserveInput) ([]Reservation, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return nil, tenancy.ErrNoIdentity
	}
	if !in.Qty.IsPositive() {
		return nil, apperr.Validation("bad_qty", "the quantity to reserve must be more than zero")
	}
	it, err := GetItem(ctx, tx, in.ItemID)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT b.lot_id, b.qty - b.reserved_qty FROM inventory.stock_balances b LEFT JOIN inventory.lots l ON l.id = b.lot_id
		WHERE b.company_id = $1 AND b.item_id = $2 AND b.warehouse_id = $3 AND b.state = 'available' AND b.bin_id = $5
		  AND ($4::uuid IS NULL OR b.lot_id = $4) AND b.qty - b.reserved_qty > 0 AND coalesce(l.status, 'ok') = 'ok'
		ORDER BY l.expiry_date NULLS LAST, l.created_at NULLS FIRST, b.lot_id FOR UPDATE OF b`,
		in.CompanyID, in.ItemID, in.WarehouseID, nullUUID(in.LotID), uuid.Nil)
	if err != nil {
		return nil, err
	}
	var out []Reservation
	need := in.Qty
	for rows.Next() {
		var lot uuid.UUID
		var free dec.Decimal
		if err := rows.Scan(&lot, &free); err != nil {
			rows.Close()
			return nil, err
		}
		if !need.IsPositive() {
			continue
		}
		take := free
		if need.LessThan(free) {
			take = need
		}
		out = append(out, Reservation{ID: ids.New(), ItemID: in.ItemID, LotID: lot, WarehouseID: in.WarehouseID, Qty: take})
		need = need.Sub(take)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if need.IsPositive() {
		return nil, &apperr.Error{Status: 409, Code: "insufficient_stock", Title: "Not enough stock",
			Detail: fmt.Sprintf("%s: %s %s available to reserve, %s needed", it.Name, in.Qty.Sub(need).String(), it.BaseUomCode, in.Qty.String())}
	}
	for _, r := range out {
		if _, err := tx.Exec(ctx, `
			UPDATE inventory.stock_balances SET reserved_qty = reserved_qty + $6, updated_at = now()
			WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 AND warehouse_id = $4 AND bin_id = $5 AND state = 'available'`,
			in.CompanyID, r.ItemID, r.LotID, r.WarehouseID, uuid.Nil, r.Qty); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.stock_reservations (id, tenant_id, company_id, item_id, lot_id, warehouse_id, qty, source_type, source_id, source_line_id, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			r.ID, id.TenantID, in.CompanyID, r.ItemID, r.LotID, r.WarehouseID, r.Qty, in.SourceType, in.SourceID, nullUUID(in.SourceLineID), in.ExpiresAt); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Release gives back the open reservations of a document (all of them, or one line when
// sourceLineID is set) and returns them.
func Release(ctx context.Context, tx pgx.Tx, sourceType string, sourceID, sourceLineID uuid.UUID) ([]Reservation, error) {
	return closeReservations(ctx, tx, `source_type = $1 AND source_id = $2 AND ($3::uuid IS NULL OR source_line_id = $3)`, sourceType, sourceID, nullUUID(sourceLineID))
}

// Consume closes the reservations of a document that is about to issue the stock, and returns
// them so the caller can issue exactly the reserved lots. Call it in the same transaction as, and
// just before, the stock moves: the held quantity then becomes available to that posting.
func Consume(ctx context.Context, tx pgx.Tx, sourceType string, sourceID, sourceLineID uuid.UUID) ([]Reservation, error) {
	return Release(ctx, tx, sourceType, sourceID, sourceLineID)
}

// ReleaseExpired gives back the reservations whose expiry time has passed. Run it from a job.
func ReleaseExpired(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, now time.Time) (int, error) {
	rs, err := closeReservations(ctx, tx, `company_id = $1 AND expires_at IS NOT NULL AND expires_at <= $2`, companyID, now)
	return len(rs), err
}

func closeReservations(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Reservation, error) {
	rows, err := tx.Query(ctx, `
		UPDATE inventory.stock_reservations SET released_at = now() WHERE released_at IS NULL AND `+where+`
		RETURNING id, company_id, item_id, lot_id, warehouse_id, qty`, args...)
	if err != nil {
		return nil, err
	}
	var out []Reservation
	var companies []uuid.UUID
	for rows.Next() {
		var r Reservation
		var c uuid.UUID
		if err := rows.Scan(&r.ID, &c, &r.ItemID, &r.LotID, &r.WarehouseID, &r.Qty); err != nil {
			rows.Close()
			return nil, err
		}
		out, companies = append(out, r), append(companies, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, r := range out {
		if _, err := tx.Exec(ctx, `
			UPDATE inventory.stock_balances SET reserved_qty = greatest(reserved_qty - $6, 0), updated_at = now()
			WHERE company_id = $1 AND item_id = $2 AND lot_id = $3 AND warehouse_id = $4 AND bin_id = $5 AND state = 'available'`,
			companies[i], r.ItemID, r.LotID, r.WarehouseID, uuid.Nil, r.Qty); err != nil {
			return nil, err
		}
	}
	return out, nil
}
