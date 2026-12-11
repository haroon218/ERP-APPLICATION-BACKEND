package wms

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// CountInput plans a stock count. Counts cover stock in the "available" state.
type CountInput struct {
	CompanyID   uuid.UUID `json:"-"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	Date        time.Time `json:"date"`
	// ScheduledDate after Date creates the count as a draft; StartCount begins it on the day.
	ScheduledDate time.Time   `json:"scheduled_date"`
	Kind          string      `json:"kind"`          // cycle (part of the warehouse) or full (stock take of everything)
	Blind         bool        `json:"blind"`         // counters do not see the system quantity
	Freeze        bool        `json:"freeze"`        // freeze the bins while counting: no task can move stock in or out
	TolerancePct  dec.Decimal `json:"tolerance_pct"` // a variance beyond this percentage of the system quantity must be counted again
	// Cycle counts: what to count. Any combination; all empty = every bin with stock.
	BinIDs   []uuid.UUID `json:"bin_ids"`
	ItemIDs  []uuid.UUID `json:"item_ids"`
	ABCClass string      `json:"abc_class"` // "A", "B" or "C": items of that class by stock value
	Notes    string      `json:"notes"`
}

// Count is a created stock count.
type Count struct {
	ID     uuid.UUID `json:"id"`
	DocNo  string    `json:"doc_no"`
	Status string    `json:"status"`
	Lines  int       `json:"lines"`
}

// ABCClasses ranks the items in a warehouse by stock value: A = the items that make up the first
// 80% of the value, B = the next 15%, C = the rest.
func ABCClasses(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := tx.Query(ctx, `
		WITH v AS (
			SELECT b.item_id, sum(b.qty) * coalesce((SELECT sum(p.value) / nullif(sum(p.qty), 0) FROM inventory.cost_pools p
			                                         WHERE p.company_id = $1 AND p.item_id = b.item_id), 0) AS val
			FROM inventory.stock_balances b
			WHERE b.company_id = $1 AND b.warehouse_id = $2 AND b.state = 'available' AND b.qty > 0
			GROUP BY b.item_id),
		r AS (SELECT item_id, sum(val) OVER (ORDER BY val DESC, item_id) - val AS before, sum(val) OVER () AS total FROM v)
		SELECT item_id, CASE WHEN total = 0 OR before < total * 0.80 THEN 'A' WHEN before < total * 0.95 THEN 'B' ELSE 'C' END FROM r`,
		companyID, warehouseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]string{}
	for rows.Next() {
		var item uuid.UUID
		var class string
		if err := rows.Scan(&item, &class); err != nil {
			return nil, err
		}
		out[item] = class
	}
	return out, rows.Err()
}

// CreateCount plans a count and takes a snapshot of the system quantities.
func (s *Service) CreateCount(ctx context.Context, in CountInput) (Count, error) {
	var out Count
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if in.Kind != "cycle" && in.Kind != "full" {
			return apperr.Validation("bad_kind", "kind must be cycle or full")
		}
		if in.TolerancePct.IsNegative() {
			return apperr.Validation("bad_tolerance", "tolerance cannot be negative")
		}
		bins, items := append([]uuid.UUID{}, in.BinIDs...), append([]uuid.UUID{}, in.ItemIDs...)
		if in.Kind == "full" {
			bins, items = []uuid.UUID{}, []uuid.UUID{}
		} else if in.ABCClass != "" {
			classes, err := ABCClasses(ctx, tx, in.CompanyID, in.WarehouseID)
			if err != nil {
				return err
			}
			for item, c := range classes {
				if c == in.ABCClass {
					items = append(items, item)
				}
			}
			if len(items) == 0 {
				return apperr.Validation("nothing_to_count", "no item is in class %s", in.ABCClass)
			}
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "wms.count", "CNT")
		if err != nil {
			return err
		}
		out = Count{ID: ids.New(), DocNo: docNo, Status: "counting"}
		var scheduled *time.Time
		if !in.ScheduledDate.IsZero() {
			scheduled = &in.ScheduledDate
			if in.ScheduledDate.After(in.Date) {
				out.Status = "draft"
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO wms.counts (id, tenant_id, company_id, warehouse_id, doc_no, doc_date, scheduled_date, kind, is_blind, frozen, tolerance_pct, status, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			out.ID, id.TenantID, in.CompanyID, in.WarehouseID, docNo, in.Date, scheduled, in.Kind, in.Blind, in.Freeze, in.TolerancePct, out.Status,
			nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO wms.count_lines (id, tenant_id, count_id, line_no, bin_id, item_id, lot_id, system_qty, system_qty2)
			SELECT gen_random_uuid(), $1, $2, row_number() OVER (ORDER BY b.pick_sequence, b.code, s.item_id, s.lot_id), s.bin_id, s.item_id, s.lot_id, s.qty, s.qty2
			FROM wms.bin_stock s JOIN wms.bins b ON b.id = s.bin_id
			WHERE s.company_id = $3 AND s.warehouse_id = $4 AND s.state = 'available' AND s.qty > 0
			  AND (cardinality($5::uuid[]) = 0 OR s.bin_id = ANY($5)) AND (cardinality($6::uuid[]) = 0 OR s.item_id = ANY($6))`,
			id.TenantID, out.ID, in.CompanyID, in.WarehouseID, bins, items)
		if err != nil {
			return err
		}
		out.Lines = int(tag.RowsAffected())
		if in.Kind == "full" {
			// Stock that is in the ledger but in no bin is counted too.
			tag, err := tx.Exec(ctx, `
				INSERT INTO wms.count_lines (id, tenant_id, count_id, line_no, item_id, lot_id, system_qty, system_qty2)
				SELECT gen_random_uuid(), $1, $2, $5 + row_number() OVER (ORDER BY u.item_id, u.lot_id), u.item_id, u.lot_id, u.qty, u.qty2
				FROM (SELECT b.item_id, b.lot_id,
				             sum(b.qty) - coalesce((SELECT sum(s.qty) FROM wms.bin_stock s WHERE s.company_id = $3 AND s.warehouse_id = $4
				                                    AND s.item_id = b.item_id AND s.lot_id = b.lot_id AND s.state = 'available'), 0) AS qty,
				             sum(b.qty2) - coalesce((SELECT sum(s.qty2) FROM wms.bin_stock s WHERE s.company_id = $3 AND s.warehouse_id = $4
				                                    AND s.item_id = b.item_id AND s.lot_id = b.lot_id AND s.state = 'available'), 0) AS qty2
				      FROM inventory.stock_balances b
				      WHERE b.company_id = $3 AND b.warehouse_id = $4 AND b.state = 'available'
				      GROUP BY b.item_id, b.lot_id) u
				WHERE u.qty > 0`, id.TenantID, out.ID, in.CompanyID, in.WarehouseID, out.Lines)
			if err != nil {
				return err
			}
			out.Lines += int(tag.RowsAffected())
		}
		if out.Lines == 0 {
			return apperr.Validation("nothing_to_count", "there is no stock to count in this selection")
		}
		if out.Status == "counting" && in.Freeze {
			if err := setCountFreeze(ctx, tx, out.ID, in.WarehouseID, in.Kind, true); err != nil {
				return err
			}
		}
		return record(ctx, tx, "wms.count", out.ID, audit.ActionCreate, map[string]any{"count": out, "input": in}, "")
	})
	return out, err
}

// setCountFreeze freezes or releases the bins of a count: every bin of the warehouse for a full
// stock take, the counted bins for a cycle count. A bin another running count still holds frozen
// is left frozen.
func setCountFreeze(ctx context.Context, tx pgx.Tx, countID, warehouseID uuid.UUID, kind string, frozen bool) error {
	_, err := tx.Exec(ctx, `
		UPDATE wms.bins b SET frozen = $4, updated_at = now(), version = version + 1
		WHERE b.warehouse_id = $2 AND b.level = 'bin' AND b.frozen <> $4
		  AND ($3 = 'full' OR b.id IN (SELECT l.bin_id FROM wms.count_lines l WHERE l.count_id = $1))
		  AND ($4 OR NOT EXISTS (
		        SELECT 1 FROM wms.counts c
		        WHERE c.id <> $1 AND c.warehouse_id = b.warehouse_id AND c.frozen AND c.status IN ('counting','review')
		          AND (c.kind = 'full' OR EXISTS (SELECT 1 FROM wms.count_lines l WHERE l.count_id = c.id AND l.bin_id = b.id))))`,
		countID, warehouseID, kind, frozen)
	return err
}

// SetFrozen freezes or releases bins by hand (outside a count).
func (s *Service) SetFrozen(ctx context.Context, warehouseID uuid.UUID, binIDs []uuid.UUID, frozen bool) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE wms.bins SET frozen = $3, updated_at = now(), version = version + 1 WHERE warehouse_id = $1 AND id = ANY($2)`, warehouseID, binIDs, frozen)
		if err != nil {
			return err
		}
		return record(ctx, tx, "wms.bin", warehouseID, audit.ActionOverride, map[string]any{"bin_ids": binIDs, "frozen": frozen}, "")
	})
}

type countHead struct {
	companyID, warehouseID uuid.UUID
	kind, status           string
	blind, frozen          bool
	tolerance              dec.Decimal
}

func lockCount(ctx context.Context, tx pgx.Tx, countID uuid.UUID) (countHead, error) {
	var c countHead
	err := tx.QueryRow(ctx, `SELECT company_id, warehouse_id, kind, status, is_blind, frozen, tolerance_pct FROM wms.counts WHERE id = $1 FOR UPDATE`, countID).
		Scan(&c.companyID, &c.warehouseID, &c.kind, &c.status, &c.blind, &c.frozen, &c.tolerance)
	if err == pgx.ErrNoRows {
		return c, apperr.NotFound("count")
	}
	return c, err
}

// StartCount begins a scheduled (draft) count: the system quantities are read again and the bins
// are frozen when the count asks for it.
func (s *Service) StartCount(ctx context.Context, countID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		c, err := lockCount(ctx, tx, countID)
		if err != nil {
			return err
		}
		if c.status != "draft" {
			return apperr.Conflict("count_not_draft", "this count is %s", c.status)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE wms.count_lines l SET system_qty = CASE WHEN l.bin_id <> `+zeroUUID+` THEN
				coalesce((SELECT s.qty FROM wms.bin_stock s WHERE s.bin_id = l.bin_id AND s.item_id = l.item_id AND s.lot_id = l.lot_id AND s.state = 'available'), 0)
			ELSE
				coalesce((SELECT sum(b.qty) FROM inventory.stock_balances b WHERE b.company_id = $2 AND b.warehouse_id = $3 AND b.item_id = l.item_id AND b.lot_id = l.lot_id AND b.state = 'available'), 0)
				- coalesce((SELECT sum(s.qty) FROM wms.bin_stock s WHERE s.company_id = $2 AND s.warehouse_id = $3 AND s.item_id = l.item_id AND s.lot_id = l.lot_id AND s.state = 'available'), 0)
			END,
			system_qty2 = CASE WHEN l.bin_id <> `+zeroUUID+` THEN
				coalesce((SELECT s.qty2 FROM wms.bin_stock s WHERE s.bin_id = l.bin_id AND s.item_id = l.item_id AND s.lot_id = l.lot_id AND s.state = 'available'), 0)
			ELSE
				coalesce((SELECT sum(b.qty2) FROM inventory.stock_balances b WHERE b.company_id = $2 AND b.warehouse_id = $3 AND b.item_id = l.item_id AND b.lot_id = l.lot_id AND b.state = 'available'), 0)
				- coalesce((SELECT sum(s.qty2) FROM wms.bin_stock s WHERE s.company_id = $2 AND s.warehouse_id = $3 AND s.item_id = l.item_id AND s.lot_id = l.lot_id AND s.state = 'available'), 0)
			END
			WHERE l.count_id = $1`, countID, c.companyID, c.warehouseID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.counts SET status = 'counting', updated_at = now(), version = version + 1 WHERE id = $1`, countID); err != nil {
			return err
		}
		if c.frozen {
			if err := setCountFreeze(ctx, tx, countID, c.warehouseID, c.kind, true); err != nil {
				return err
			}
		}
		return record(ctx, tx, "wms.count", countID, audit.ActionUpdate, map[string]any{"status": "counting"}, "")
	})
}

// CountSummary is a count in a list.
type CountSummary struct {
	ID            uuid.UUID  `json:"id"`
	DocNo         string     `json:"doc_no"`
	Kind          string     `json:"kind"`
	Status        string     `json:"status"`
	ScheduledDate *time.Time `json:"scheduled_date"`
}

// DueCounts lists the counts of a company that are not finished and are scheduled on or before asOf.
func (s *Service) DueCounts(ctx context.Context, companyID uuid.UUID, asOf time.Time) ([]CountSummary, error) {
	var out []CountSummary
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, doc_no, kind, status, scheduled_date FROM wms.counts
			WHERE company_id = $1 AND status IN ('draft','counting','review') AND coalesce(scheduled_date, doc_date) <= $2
			ORDER BY coalesce(scheduled_date, doc_date), doc_no`, companyID, asOf)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c CountSummary
			if err := rows.Scan(&c.ID, &c.DocNo, &c.Kind, &c.Status, &c.ScheduledDate); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// CountSheetLine is one line of the sheet a counter works from.
type CountSheetLine struct {
	LineID     uuid.UUID    `json:"line_id"`
	BinID      uuid.UUID    `json:"bin_id"` // zero = stock in no bin
	BinCode    string       `json:"bin_code"`
	ItemID     uuid.UUID    `json:"item_id"`
	ItemCode   string       `json:"item_code"`
	ItemName   string       `json:"item_name"`
	LotID      uuid.UUID    `json:"lot_id"`
	LotNo      string       `json:"lot_no"`
	SystemQty  *dec.Decimal `json:"system_qty"` // nil on a blind count
	CountedQty *dec.Decimal `json:"counted_qty"`
	// SystemQty2 and CountedQty2 are the second measure of a dual-unit item (ADR-0023).
	SystemQty2  *dec.Decimal `json:"system_qty2,omitempty"` // nil on a blind count and for single-unit items
	CountedQty2 *dec.Decimal `json:"counted_qty2,omitempty"`
	Status      string       `json:"status"`
}

// CountSheet returns the lines of a count in walking order. A blind count hides system quantities.
func (s *Service) CountSheet(ctx context.Context, countID uuid.UUID) ([]CountSheetLine, error) {
	var out []CountSheetLine
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var blind bool
		if err := tx.QueryRow(ctx, `SELECT is_blind FROM wms.counts WHERE id = $1`, countID).Scan(&blind); err != nil {
			if err == pgx.ErrNoRows {
				return apperr.NotFound("count")
			}
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT l.id, l.bin_id, coalesce(b.code, ''), l.item_id, i.code, i.name, l.lot_id, coalesce(lt.lot_no, ''), l.system_qty, coalesce(l.recount_qty, l.counted_qty), l.status,
				i.track_mode = 'dual', l.system_qty2, CASE WHEN l.recount_qty IS NOT NULL THEN l.recount_qty2 ELSE l.counted_qty2 END
			FROM wms.count_lines l
			JOIN inventory.items i ON i.id = l.item_id
			LEFT JOIN wms.bins b ON b.id = l.bin_id
			LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
			WHERE l.count_id = $1 ORDER BY l.line_no`, countID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l CountSheetLine
			var system, system2 dec.Decimal
			var dual bool
			if err := rows.Scan(&l.LineID, &l.BinID, &l.BinCode, &l.ItemID, &l.ItemCode, &l.ItemName, &l.LotID, &l.LotNo, &system, &l.CountedQty, &l.Status,
				&dual, &system2, &l.CountedQty2); err != nil {
				return err
			}
			if !blind {
				l.SystemQty = &system
				if dual {
					l.SystemQty2 = &system2
				}
			}
			out = append(out, l)
		}
		return rows.Err()
	})
	return out, err
}

// CountEntry is a quantity a counter found.
type CountEntry struct {
	CountID uuid.UUID   `json:"-"`
	LineID  uuid.UUID   `json:"line_id"` // a line of the sheet, or:
	BinID   uuid.UUID   `json:"bin_id"`  // stock found where the system expected none (uuid.Nil = in no bin)
	ItemID  uuid.UUID   `json:"item_id"`
	LotID   uuid.UUID   `json:"lot_id"`
	Qty     dec.Decimal `json:"qty"`
	// Qty2 is the second measure found of a dual-unit item (pieces and weight: whichever is not
	// the stock unit). Nil: not measured; the second measure then follows at the standard ratio.
	Qty2 *dec.Decimal `json:"qty2"`
}

// RecordCount stores a counted quantity and returns the status of the line: "counted" when it is
// within tolerance, "recount" when the variance is beyond tolerance and the line must be counted
// again, "final" when that second count is in (the second count is taken as the truth).
func (s *Service) RecordCount(ctx context.Context, in CountEntry) (string, error) {
	var status string
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if in.Qty.IsNegative() || (in.Qty2 != nil && in.Qty2.IsNegative()) {
			return apperr.Validation("bad_qty", "a counted quantity cannot be negative")
		}
		c, err := lockCount(ctx, tx, in.CountID)
		if err != nil {
			return err
		}
		if c.status != "counting" && c.status != "review" {
			return apperr.Conflict("count_not_open", "this count is %s", c.status)
		}
		var lineID uuid.UUID
		var system dec.Decimal
		q := `SELECT id, system_qty, status FROM wms.count_lines WHERE count_id = $1 AND id = $2`
		args := []any{in.CountID, in.LineID}
		if in.LineID == uuid.Nil {
			q = `SELECT id, system_qty, status FROM wms.count_lines WHERE count_id = $1 AND bin_id = $2 AND item_id = $3 AND lot_id = $4`
			args = []any{in.CountID, in.BinID, in.ItemID, in.LotID}
		}
		err = tx.QueryRow(ctx, q, args...).Scan(&lineID, &system, &status)
		switch {
		case err == pgx.ErrNoRows && in.LineID == uuid.Nil && in.ItemID != uuid.Nil:
			// Stock found where the system has none: a new line with system quantity zero.
			if in.BinID != uuid.Nil {
				b, err := GetBin(ctx, tx, in.BinID)
				if err != nil {
					return err
				}
				if b.Level != "bin" || b.WarehouseID != c.warehouseID {
					return apperr.Validation("wrong_bin", "%s is not a bin of the counted warehouse", b.Code)
				}
			}
			lineID, system, status = ids.New(), dec.Zero, "pending"
			if _, err := tx.Exec(ctx, `
				INSERT INTO wms.count_lines (id, tenant_id, count_id, line_no, bin_id, item_id, lot_id, system_qty)
				SELECT $1, $2, $3, coalesce(max(line_no), 0) + 1, $4, $5, $6, 0 FROM wms.count_lines WHERE count_id = $3`,
				lineID, id.TenantID, in.CountID, in.BinID, in.ItemID, in.LotID); err != nil {
				return err
			}
			if c.frozen && in.BinID != uuid.Nil {
				if _, err := tx.Exec(ctx, `UPDATE wms.bins SET frozen = true, updated_at = now() WHERE id = $1`, in.BinID); err != nil {
					return err
				}
			}
		case err == pgx.ErrNoRows:
			return apperr.NotFound("count line")
		case err != nil:
			return err
		}
		if in.Qty2 != nil {
			var dual bool
			if err := tx.QueryRow(ctx, `SELECT i.track_mode = 'dual' FROM wms.count_lines l JOIN inventory.items i ON i.id = l.item_id WHERE l.id = $1`, lineID).Scan(&dual); err != nil {
				return err
			}
			if !dual {
				return apperr.Validation("not_dual_unit", "this item is counted in one unit only: leave the second quantity out")
			}
		}
		variance := in.Qty.Sub(system)
		switch status {
		case "final":
			return apperr.Conflict("line_final", "this line was already counted twice")
		case "recount":
			status = "final"
			_, err = tx.Exec(ctx, `UPDATE wms.count_lines SET recount_qty = $2, recount_qty2 = $5, variance = $3, status = 'final', counted_by = $4, counted_at = now() WHERE id = $1`,
				lineID, in.Qty, variance, nullUUID(id.UserID), in.Qty2)
		default:
			status = "counted"
			if variance.Abs().GreaterThan(system.Mul(c.tolerance).Div(hundred)) {
				status = "recount"
			}
			_, err = tx.Exec(ctx, `UPDATE wms.count_lines SET counted_qty = $2, counted_qty2 = $6, variance = $3, status = $4, counted_by = $5, counted_at = now() WHERE id = $1`,
				lineID, in.Qty, variance, status, nullUUID(id.UserID), in.Qty2)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE wms.counts c SET status = CASE WHEN EXISTS (SELECT 1 FROM wms.count_lines l WHERE l.count_id = c.id AND l.status IN ('pending','recount'))
			                                     THEN 'counting' ELSE 'review' END, updated_at = now(), version = version + 1
			WHERE c.id = $1`, in.CountID)
		if err != nil {
			return err
		}
		return record(ctx, tx, "wms.count", in.CountID, audit.ActionUpdate, map[string]any{"line_id": lineID, "qty": in.Qty, "qty2": in.Qty2, "status": status}, "")
	})
	return status, err
}

// CountPosting is the result of posting a count.
type CountPosting struct {
	JournalID uuid.UUID   `json:"journal_id"` // uuid.Nil when nothing had a value
	Adjusted  int         `json:"adjusted"`   // lines with a variance
	GainQty   dec.Decimal `json:"gain_qty"`
	LossQty   dec.Decimal `json:"loss_qty"`
	GainValue dec.Decimal `json:"gain_value"` // Dr Inventory / Cr Inventory Gain
	LossValue dec.Decimal `json:"loss_value"` // Dr Loss - Shrinkage / Cr Inventory
	// Dual-unit lines counted in both measures (ADR-0023): weight found beyond what the piece
	// variance explains. When the weight is the stock unit it is valued and posted to Weight
	// Variance; when it is only the second measure it moves without value.
	WeightLines     int         `json:"weight_lines"`
	WeightGainValue dec.Decimal `json:"weight_gain_value"` // Dr Inventory / Cr Weight Variance
	WeightLossValue dec.Decimal `json:"weight_loss_value"` // Dr Weight Variance / Cr Inventory
}

// PostCount books the variances of a finished count: surplus comes in at the current average cost
// (Dr Inventory, Cr Inventory Gain), shortage goes out at cost (Dr Loss - Theft and Shrinkage,
// Cr Inventory). Bin stock is set to what was counted and the bins are released.
//
// A dual-unit line counted in both measures (pieces and weight) is split in two (ADR-0023): the
// piece variance at the line's own weight per piece is a gain or loss as above; the weight found
// beyond that is a weight variance. When the item is stocked by weight, that weight is valued
// (from the pool, or at the average cost for a gain) and posted to Weight Variance; when the
// weight is the item's second measure only qty2 moves, without value. Either way the line's
// second measure becomes what was counted, the lot's average is recomputed and the variance is
// recorded in inventory.weight_variances.
func (s *Service) PostCount(ctx context.Context, countID uuid.UUID, date time.Time) (CountPosting, error) {
	var out CountPosting
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		c, err := lockCount(ctx, tx, countID)
		if err != nil {
			return err
		}
		if c.status != "counting" && c.status != "review" {
			return apperr.Conflict("count_not_open", "this count is %s", c.status)
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM wms.count_lines WHERE count_id = $1 AND status IN ('pending','recount')`, countID).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return apperr.Conflict("count_incomplete", "%d line(s) still have to be counted", open)
		}
		type line struct {
			id, bin, item, lot uuid.UUID
			sys, cnt, sys2     dec.Decimal
			cnt2               *dec.Decimal // second measure counted; nil when only the stock quantity was
		}
		rows, err := tx.Query(ctx, `
			SELECT id, bin_id, item_id, lot_id, system_qty, coalesce(recount_qty, counted_qty), system_qty2, q2
			FROM (SELECT l.*, CASE WHEN l.recount_qty IS NOT NULL THEN l.recount_qty2 ELSE l.counted_qty2 END AS q2 FROM wms.count_lines l WHERE l.count_id = $1) x
			WHERE coalesce(recount_qty, counted_qty) <> system_qty OR (q2 IS NOT NULL AND q2 <> system_qty2)
			ORDER BY line_no`, countID)
		if err != nil {
			return err
		}
		var lines []line
		for rows.Next() {
			var l line
			if err := rows.Scan(&l.id, &l.bin, &l.item, &l.lot, &l.sys, &l.cnt, &l.sys2, &l.cnt2); err != nil {
				rows.Close()
				return err
			}
			lines = append(lines, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var journal []acct.Line
		for _, l := range lines {
			item, err := inventory.GetItem(ctx, tx, l.item)
			if err != nil {
				return err
			}
			var b Bin
			if l.bin != uuid.Nil {
				// Not stockBin: the bin is frozen by this very count.
				if b, err = GetBin(ctx, tx, l.bin); err != nil {
					return err
				}
			}
			base := inventory.Move{Date: date, ItemID: l.item, LotID: l.lot, WarehouseID: c.warehouseID, State: inventory.StateAvailable,
				SourceType: "wms.count", SourceID: countID, SourceLineID: l.id, BinsHandled: true}
			// adjust books qty (with qty2) as a count gain or loss and returns its value, signed.
			adjust := func(qty, qty2 dec.Decimal) (dec.Decimal, error) {
				if qty.IsZero() {
					return dec.Zero, nil
				}
				move := base
				move.Qty, move.Qty2 = qty, qty2
				if qty.IsPositive() {
					cost, err := inventory.AvgCost(ctx, tx, c.companyID, item, l.lot)
					if err != nil {
						return dec.Zero, err
					}
					v := dec.Money(qty.Mul(cost))
					move.MoveType, move.Value = "adjust_in", &v
					if _, err := inventory.Post(ctx, tx, c.companyID, []inventory.Move{move}); err != nil {
						return dec.Zero, err
					}
					out.GainQty, out.GainValue = out.GainQty.Add(qty), out.GainValue.Add(v)
					if v.IsPositive() {
						journal = append(journal, acct.Dr(acct.RoleInventory, v).WithItem(item.ID, item.CategoryID), acct.Cr(acct.RoleInventoryGain, v).WithItem(item.ID, item.CategoryID))
					}
					return v, nil
				}
				move.MoveType = "adjust_out"
				posted, err := inventory.Post(ctx, tx, c.companyID, []inventory.Move{move})
				if err != nil {
					return dec.Zero, err
				}
				v := posted[0].Cost()
				out.LossQty, out.LossValue = out.LossQty.Add(qty.Neg()), out.LossValue.Add(v)
				if v.IsPositive() {
					journal = append(journal, acct.Dr(acct.RoleLossShrinkage, v).WithItem(item.ID, item.CategoryID), acct.Cr(acct.RoleInventory, v).WithItem(item.ID, item.CategoryID))
				}
				return v.Neg(), nil
			}

			variance := l.cnt.Sub(l.sys)
			qty2 := dec.Qty(variance.Mul(item.StdQty2PerQty)) // the second measure at the standard ratio
			var value dec.Decimal                             // signed like the variance
			var weightDiff, weightValue *dec.Decimal
			if l.cnt2 == nil || !item.Dual() {
				if value, err = adjust(variance, qty2); err != nil {
					return err
				}
			} else {
				w, err := countWeightVariance(ctx, tx, c.companyID, item, l.lot, l.sys, l.cnt, l.sys2, *l.cnt2, adjust, base, &journal)
				if err != nil {
					return err
				}
				value, qty2, weightDiff, weightValue = w.value, w.qty2, &w.diff, &w.signedValue
				if w.posted {
					out.WeightLines++
					if w.signedValue.IsPositive() {
						out.WeightGainValue = out.WeightGainValue.Add(w.signedValue)
					} else {
						out.WeightLossValue = out.WeightLossValue.Add(w.signedValue.Neg())
					}
					if _, err := tx.Exec(ctx, `
						INSERT INTO inventory.weight_variances (id, tenant_id, company_id, doc_date, item_id, lot_id, source_type, source_id, source_line_id,
							expected_qty2, actual_qty2, diff_qty2, value)
						VALUES ($1, $2, $3, $4, $5, $6, 'wms.count', $7, $8, $9, $10, $11, $12)`,
						ids.New(), id.TenantID, c.companyID, date, item.ID, l.lot, countID, l.id, w.expected, w.actual, w.diff, w.signedValue.Abs()); err != nil {
						return err
					}
				}
			}
			if l.bin != uuid.Nil {
				if err := binAdd(ctx, tx, c.companyID, b, l.item, l.lot, "available", variance, qty2); err != nil {
					return err
				}
			}
			if item.Dual() && l.lot != uuid.Nil {
				if _, err := tx.Exec(ctx, `
					UPDATE inventory.lots lt SET avg_qty2_per_qty = coalesce((
						SELECT round(sum(b.qty2) / nullif(sum(b.qty), 0), 10) FROM inventory.stock_balances b
						WHERE b.lot_id = lt.id AND b.qty > 0), lt.avg_qty2_per_qty)
					WHERE lt.id = $1`, l.lot); err != nil {
					return err
				}
			}
			if err := assertBinned(ctx, tx, c.companyID, c.warehouseID, l.item, l.lot, "available"); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE wms.count_lines SET variance = $2, variance_value = $3, variance_qty2 = $4, weight_variance = $5, weight_variance_value = $6
				WHERE id = $1`, l.id, variance, value, qty2, weightDiff, weightValue); err != nil {
				return err
			}
			out.Adjusted++
		}
		if len(journal) > 0 {
			if out.JournalID, err = acct.Post(ctx, tx, acct.Journal{CompanyID: c.companyID, Date: date, SourceType: "wms.count", SourceID: countID,
				Memo: "Stock count variances", Lines: journal}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.count_lines SET status = 'final' WHERE count_id = $1`, countID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.counts SET status = 'posted', posted_at = now(), posted_by = $2, updated_at = now(), version = version + 1 WHERE id = $1`,
			countID, nullUUID(id.UserID)); err != nil {
			return err
		}
		if err := setCountFreeze(ctx, tx, countID, c.warehouseID, c.kind, false); err != nil {
			return err
		}
		return record(ctx, tx, "wms.count", countID, audit.ActionPost, out, EventCountPosted)
	})
	return out, err
}

// CancelCount abandons a count that was not posted and releases its bins.
func (s *Service) CancelCount(ctx context.Context, countID uuid.UUID) error {
	return s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		c, err := lockCount(ctx, tx, countID)
		if err != nil {
			return err
		}
		if c.status == "posted" || c.status == "cancelled" {
			return apperr.Conflict("count_not_open", "this count is %s", c.status)
		}
		if _, err := tx.Exec(ctx, `UPDATE wms.counts SET status = 'cancelled', updated_at = now(), version = version + 1 WHERE id = $1`, countID); err != nil {
			return err
		}
		if err := setCountFreeze(ctx, tx, countID, c.warehouseID, c.kind, false); err != nil {
			return err
		}
		return record(ctx, tx, "wms.count", countID, audit.ActionCancel, nil, "")
	})
}
