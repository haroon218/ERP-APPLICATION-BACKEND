package inventory

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// The value of a balance row is its share of its cost pool: qty × pool value ÷ pool quantity.
// For an item costed by lot the pool is the lot's; otherwise it is the item's single pool.
const balanceValueSQL = `round(coalesce(b.qty * p.value / nullif(p.qty, 0), 0), 4)`

const balancePoolJoin = `
	LEFT JOIN inventory.cost_pools p ON p.company_id = b.company_id AND p.item_id = b.item_id
		AND p.lot_id = CASE WHEN i.cost_by_lot THEN b.lot_id ELSE '00000000-0000-0000-0000-000000000000'::uuid END`

// StockRow is the stock of one item, summed over lots and states.
type StockRow struct {
	ItemID       uuid.UUID    `json:"item_id"`
	Code         string       `json:"code"`
	Name         string       `json:"name"`
	Uom          string       `json:"uom"`
	Qty          dec.Decimal  `json:"qty"`       // on hand, all states
	Reserved     dec.Decimal  `json:"reserved"`  // held for documents
	Available    dec.Decimal  `json:"available"` // available state minus reserved
	Qty2         dec.Decimal  `json:"qty2"`
	Value        dec.Decimal  `json:"value"`
	AvgCost      dec.Decimal  `json:"avg_cost"`
	ReorderLevel *dec.Decimal `json:"reorder_level"`
	Display      string       `json:"display"` // quantity in mixed units, e.g. "9 bag + 15.5 kg"
}

// StockFilter narrows the stock list.
type StockFilter struct {
	CompanyID   uuid.UUID
	WarehouseID uuid.UUID
	CategoryID  uuid.UUID
	Query       string
	InStockOnly bool
	Limit       int
	Cursor      string
}

// StockSummary lists stock on hand per item, ordered by item name, with keyset pagination.
func (s *Service) StockSummary(ctx context.Context, f StockFilter) (Page[StockRow], error) {
	var page Page[StockRow]
	var cur itemCursor
	if err := decodeCursor(f.Cursor, &cur); err != nil {
		return page, err
	}
	limit := clampLimit(f.Limit)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT i.id, i.code, i.name, u.code, coalesce(s.qty, 0), coalesce(h.held, 0), coalesce(s.available, 0) - coalesce(h.held, 0), coalesce(s.qty2, 0),
			       coalesce(s.value, 0), i.reorder_level
			FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id
			LEFT JOIN LATERAL (
				SELECT sum(b.qty) qty, sum(b.qty2) qty2,
				       sum(b.qty) FILTER (WHERE b.state = 'available') available,
				       sum(`+balanceValueSQL+`) value
				FROM inventory.stock_balances b `+balancePoolJoin+`
				WHERE b.company_id = i.company_id AND b.item_id = i.id AND ($2::uuid IS NULL OR b.warehouse_id = $2)
			) s ON true
			LEFT JOIN LATERAL (
				-- What orders and work orders hold; those rows are not in stock_balances.reserved_qty.
				SELECT sum(r.qty) held FROM inventory.stock_reservations r
				WHERE r.company_id = i.company_id AND r.item_id = i.id AND ($2::uuid IS NULL OR r.warehouse_id = $2)
				  AND r.released_at IS NULL AND (r.expires_at IS NULL OR r.expires_at > now())
			) h ON true
			WHERE i.company_id = $1 AND i.deleted_at IS NULL
			  AND i.item_type NOT IN ('service', 'combo', 'digital', 'non_inventory')
			  AND ($3::uuid IS NULL OR i.category_id = $3)
			  AND ($4 = '' OR i.name ILIKE '%' || $4 || '%' OR i.code ILIKE $4 || '%')
			  AND (NOT $5 OR coalesce(s.qty, 0) <> 0)
			  AND ($6 = '' OR (i.name, i.id) > ($6, $7))
			ORDER BY i.name, i.id LIMIT $8`,
			f.CompanyID, nullUUID(f.WarehouseID), nullUUID(f.CategoryID), escapeLike(f.Query), f.InStockOnly, cur.Name, cur.ID, limit+1)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r StockRow
			if err := rows.Scan(&r.ItemID, &r.Code, &r.Name, &r.Uom, &r.Qty, &r.Reserved, &r.Available, &r.Qty2, &r.Value, &r.ReorderLevel); err != nil {
				rows.Close()
				return err
			}
			if r.Qty.IsPositive() {
				r.AvgCost = dec.Cost(dec.Div(r.Value, r.Qty))
			}
			page.Items = append(page.Items, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(page.Items) > limit {
			page.Items = page.Items[:limit]
			last := page.Items[limit-1]
			page.NextCursor = encodeCursor(itemCursor{last.Name, last.ItemID})
		}
		for i := range page.Items {
			r := &page.Items[i]
			if r.Display, err = MixedUnits(ctx, tx, Item{ID: r.ItemID, BaseUomCode: r.Uom}, r.Qty); err != nil {
				return err
			}
		}
		return nil
	})
	return page, err
}

// StockDetailRow is the stock of an item in one warehouse, lot and state.
type StockDetailRow struct {
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	Warehouse   string      `json:"warehouse"`
	LotID       uuid.UUID   `json:"lot_id"`
	LotNo       *string     `json:"lot_no"`
	ExpiryDate  *time.Time  `json:"expiry_date"`
	State       string      `json:"state"`
	Qty         dec.Decimal `json:"qty"`
	Qty2        dec.Decimal `json:"qty2"`
	Reserved    dec.Decimal `json:"reserved"`
	Value       dec.Decimal `json:"value"`
	Display     string      `json:"display"`
	InUnit      dec.Decimal `json:"in_unit"` // the quantity in the unit asked for
}

// StockDetail lists where the stock of an item is: by warehouse, lot and state, with its value.
// When uomID is set, InUnit gives each quantity in that unit.
func (s *Service) StockDetail(ctx context.Context, companyID, itemID, uomID uuid.UUID) ([]StockDetailRow, error) {
	var out []StockDetailRow
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		it, err := GetItem(ctx, tx, itemID)
		if err != nil {
			return err
		}
		factor, err := Factor(ctx, tx, it, uomID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT b.warehouse_id, w.name, b.lot_id, l.lot_no, l.expiry_date, b.state, b.qty, b.qty2, b.reserved_qty, `+balanceValueSQL+`
			FROM inventory.stock_balances b
			JOIN inventory.items i ON i.id = b.item_id
			JOIN core.warehouses w ON w.id = b.warehouse_id
			LEFT JOIN inventory.lots l ON l.id = b.lot_id `+balancePoolJoin+`
			WHERE b.company_id = $1 AND b.item_id = $2 AND (b.qty <> 0 OR b.qty2 <> 0)
			ORDER BY w.name, l.expiry_date NULLS LAST, l.lot_no, b.state`, companyID, itemID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r StockDetailRow
			if err := rows.Scan(&r.WarehouseID, &r.Warehouse, &r.LotID, &r.LotNo, &r.ExpiryDate, &r.State, &r.Qty, &r.Qty2, &r.Reserved, &r.Value); err != nil {
				rows.Close()
				return err
			}
			r.InUnit = dec.Qty(dec.Div(r.Qty, factor))
			out = append(out, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range out {
			if out[i].Display, err = MixedUnits(ctx, tx, it, out[i].Qty); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// LedgerRow is one line of the item movement card.
type LedgerRow struct {
	Seq         int64       `json:"seq"`
	ID          uuid.UUID   `json:"id"`
	Date        time.Time   `json:"move_date"`
	PostedAt    time.Time   `json:"posted_at"`
	MoveType    string      `json:"move_type"`
	SourceType  string      `json:"source_type"`
	SourceID    uuid.UUID   `json:"source_id"`
	WarehouseID uuid.UUID   `json:"warehouse_id"`
	LotID       uuid.UUID   `json:"lot_id"`
	State       string      `json:"state"`
	Qty         dec.Decimal `json:"qty"`
	Qty2        dec.Decimal `json:"qty2"`
	UnitCost    dec.Decimal `json:"unit_cost"`
	Value       dec.Decimal `json:"value"`
	Balance     dec.Decimal `json:"balance"`       // running quantity after this move
	BalanceVal  dec.Decimal `json:"balance_value"` // running stock value after this move
}

// LedgerFilter selects the moves of one item.
type LedgerFilter struct {
	CompanyID   uuid.UUID
	ItemID      uuid.UUID
	WarehouseID uuid.UUID // optional: the card of one warehouse
	Limit       int
	Cursor      string
}

type seqCursor struct {
	Seq int64 `json:"s"`
}

// StockLedger is the item movement card: every move of an item in posting order with the running
// quantity and value after each one. Pagination is by sequence, oldest first; the running balance
// is computed over the whole history, so it is right on every page. The running value is only
// meaningful without a warehouse filter (value lives in the item's cost pool, not per warehouse).
func (s *Service) StockLedger(ctx context.Context, f LedgerFilter) (Page[LedgerRow], error) {
	var page Page[LedgerRow]
	var cur seqCursor
	if err := decodeCursor(f.Cursor, &cur); err != nil {
		return page, err
	}
	if f.ItemID == uuid.Nil {
		return page, apperr.Validation("item_required", "choose an item")
	}
	limit := clampLimit(f.Limit)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT * FROM (
				SELECT m.seq, m.id, m.move_date, m.posted_at, m.move_type, m.source_type, m.source_id, m.warehouse_id, m.lot_id, m.state,
				       m.qty, m.qty2, m.unit_cost, m.value,
				       sum(m.qty) OVER w, sum(CASE WHEN m.pool_neutral THEN 0 ELSE m.value END) OVER w
				FROM inventory.stock_moves m
				WHERE m.company_id = $1 AND m.item_id = $2 AND ($3::uuid IS NULL OR m.warehouse_id = $3)
				WINDOW w AS (ORDER BY m.seq)
			) x WHERE x.seq > $4 ORDER BY x.seq LIMIT $5`,
			f.CompanyID, f.ItemID, nullUUID(f.WarehouseID), cur.Seq, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r LedgerRow
			if err := rows.Scan(&r.Seq, &r.ID, &r.Date, &r.PostedAt, &r.MoveType, &r.SourceType, &r.SourceID, &r.WarehouseID, &r.LotID, &r.State,
				&r.Qty, &r.Qty2, &r.UnitCost, &r.Value, &r.Balance, &r.BalanceVal); err != nil {
				return err
			}
			page.Items = append(page.Items, r)
		}
		return rows.Err()
	})
	if err != nil {
		return page, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor = encodeCursor(seqCursor{page.Items[limit-1].Seq})
	}
	return page, nil
}

// ExpiryRow is a lot in stock that expires soon (or already has).
type ExpiryRow struct {
	ItemID     uuid.UUID   `json:"item_id"`
	ItemName   string      `json:"item_name"`
	LotID      uuid.UUID   `json:"lot_id"`
	LotNo      string      `json:"lot_no"`
	ExpiryDate time.Time   `json:"expiry_date"`
	DaysLeft   int         `json:"days_left"` // negative: already expired
	Qty        dec.Decimal `json:"qty"`
	Value      dec.Decimal `json:"value"`
}

// ExpiryList lists the lots that are in stock and expire on or before asOf + withinDays,
// earliest first. Expired lots are included (negative DaysLeft).
func (s *Service) ExpiryList(ctx context.Context, companyID uuid.UUID, asOf time.Time, withinDays int) ([]ExpiryRow, error) {
	var out []ExpiryRow
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT i.id, i.name, l.id, l.lot_no, l.expiry_date, (l.expiry_date - $2::date), sum(b.qty), sum(`+balanceValueSQL+`)
			FROM inventory.lots l
			JOIN inventory.items i ON i.id = l.item_id
			JOIN inventory.stock_balances b ON b.lot_id = l.id AND b.item_id = l.item_id `+balancePoolJoin+`
			WHERE l.company_id = $1 AND l.expiry_date IS NOT NULL AND l.expiry_date <= $2::date + $3::int
			GROUP BY i.id, i.name, l.id, l.lot_no, l.expiry_date
			HAVING sum(b.qty) > 0
			ORDER BY l.expiry_date, i.name, l.lot_no`, companyID, asOf, withinDays)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ExpiryRow
			if err := rows.Scan(&r.ItemID, &r.ItemName, &r.LotID, &r.LotNo, &r.ExpiryDate, &r.DaysLeft, &r.Qty, &r.Value); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// ReorderRow is an item at or below its reorder level.
type ReorderRow struct {
	ItemID       uuid.UUID    `json:"item_id"`
	Code         string       `json:"code"`
	Name         string       `json:"name"`
	Uom          string       `json:"uom"`
	OnHand       dec.Decimal  `json:"on_hand"`
	ReorderLevel dec.Decimal  `json:"reorder_level"`
	MaxQty       *dec.Decimal `json:"max_qty"`
	SuggestedQty dec.Decimal  `json:"suggested_qty"`
	VendorID     *uuid.UUID   `json:"vendor_id"` // the item's preferred vendor
	VendorName   *string      `json:"vendor_name"`
	LastPrice    *dec.Decimal `json:"last_price"`
}

// ReorderReport lists the items whose available stock (all warehouses) is at or below the reorder
// level. The suggested quantity fills the stock up to the item's maximum; without a maximum, up to
// twice the reorder level. The preferred vendor of the item is suggested.
func ReorderReport(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) ([]ReorderRow, error) {
	rows, err := tx.Query(ctx, `
		SELECT i.id, i.code, i.name, u.code, s.on_hand, i.reorder_level, i.max_qty, coalesce(v.party_id, lb.vendor_id), pa.name, coalesce(v.last_price, lb.unit_price)
		FROM inventory.items i
		JOIN inventory.uoms u ON u.id = i.base_uom_id
		CROSS JOIN LATERAL (
			SELECT coalesce(sum(b.qty), 0) on_hand FROM inventory.stock_balances b
			WHERE b.company_id = i.company_id AND b.item_id = i.id AND b.state = 'available') s
		LEFT JOIN LATERAL (
			SELECT iv.party_id, iv.last_price FROM inventory.item_vendors iv
			WHERE iv.item_id = i.id ORDER BY iv.is_preferred DESC, iv.last_price NULLS LAST LIMIT 1) v ON true
		LEFT JOIN LATERAL ( -- no vendor set on the item: the vendor it was last bought from (as the stock.reorder report does)
			SELECT vb.vendor_id, (bl.unit_price / nullif(bl.uom_factor, 0))::numeric(20,4) AS unit_price
			FROM purchase.vendor_bill_lines bl
			JOIN purchase.vendor_bills vb ON vb.id = bl.vendor_bill_id AND vb.status = 'posted'
			WHERE v.party_id IS NULL AND bl.company_id = i.company_id AND bl.item_id = i.id
			ORDER BY vb.doc_date DESC, bl.id DESC LIMIT 1) lb ON true
		LEFT JOIN core.parties pa ON pa.id = coalesce(v.party_id, lb.vendor_id)
		WHERE i.company_id = $1 AND i.deleted_at IS NULL AND i.status = 'active' AND i.reorder_level IS NOT NULL
		  AND i.item_type NOT IN ('service', 'combo', 'digital', 'non_inventory')
		  AND s.on_hand <= i.reorder_level
		ORDER BY i.name, i.id`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReorderRow
	for rows.Next() {
		var r ReorderRow
		if err := rows.Scan(&r.ItemID, &r.Code, &r.Name, &r.Uom, &r.OnHand, &r.ReorderLevel, &r.MaxQty, &r.VendorID, &r.VendorName, &r.LastPrice); err != nil {
			return nil, err
		}
		target := r.ReorderLevel.Mul(dec.I(2))
		if r.MaxQty != nil && r.MaxQty.GreaterThan(r.ReorderLevel) {
			target = *r.MaxQty
		}
		r.SuggestedQty = target.Sub(r.OnHand)
		if !r.SuggestedQty.IsPositive() {
			r.SuggestedQty = dec.Zero
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReorderList runs ReorderReport in its own transaction.
func (s *Service) ReorderList(ctx context.Context, companyID uuid.UUID) ([]ReorderRow, error) {
	var out []ReorderRow
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = ReorderReport(ctx, tx, companyID)
		return err
	})
	return out, err
}

// GenerateReorderSuggestions refreshes the open reorder suggestions from the reorder report and
// writes one low-stock notification (kind "inventory.stock.low") for each item that is newly low.
// Open suggestions of items that are no longer low are dismissed. It returns the number of new
// suggestions. Run it from a scheduled job or after stock goes out.
func (s *Service) GenerateReorderSuggestions(ctx context.Context, companyID uuid.UUID) (int, error) {
	created := 0
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		low, err := ReorderReport(ctx, tx, companyID)
		if err != nil {
			return err
		}
		lowIDs := make([]uuid.UUID, len(low))
		for i, r := range low {
			lowIDs[i] = r.ItemID
			tag, err := tx.Exec(ctx, `
				UPDATE inventory.reorder_suggestions SET on_hand = $3, reorder_level = $4, suggested_qty = $5, vendor_id = $6, updated_at = now()
				WHERE company_id = $1 AND item_id = $2 AND status = 'open'`, companyID, r.ItemID, r.OnHand, r.ReorderLevel, r.SuggestedQty, r.VendorID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				continue
			}
			sugID := ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO inventory.reorder_suggestions (id, tenant_id, company_id, item_id, on_hand, reorder_level, suggested_qty, vendor_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, sugID, id.TenantID, companyID, r.ItemID, r.OnHand, r.ReorderLevel, r.SuggestedQty, r.VendorID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO core.notifications (id, tenant_id, company_id, kind, title, body, entity, entity_id)
				VALUES ($1, $2, $3, 'inventory.stock.low', $4, $5, 'inventory.item', $6)`,
				ids.New(), id.TenantID, companyID, "Low stock: "+r.Name,
				fmt.Sprintf("%s %s on hand, reorder level %s. Suggested order: %s %s.", r.OnHand.String(), r.Uom, r.ReorderLevel.String(), r.SuggestedQty.String(), r.Uom),
				r.ItemID); err != nil {
				return err
			}
			if err := events.Emit(ctx, tx, EventStockLow, "inventory.item", r.ItemID, map[string]any{
				"item_id": r.ItemID, "on_hand": r.OnHand, "reorder_level": r.ReorderLevel, "suggested_qty": r.SuggestedQty, "vendor_id": r.VendorID}); err != nil {
				return err
			}
			created++
		}
		_, err = tx.Exec(ctx, `
			UPDATE inventory.reorder_suggestions SET status = 'dismissed', updated_at = now()
			WHERE company_id = $1 AND status = 'open' AND NOT (item_id = ANY($2))`, companyID, lowIDs)
		return err
	})
	return created, err
}

// SnapshotDaily stores the quantity and value of every item per warehouse for a date
// (inventory.daily_stock_snapshot), replacing an earlier snapshot of the same date. It is the job
// function behind stock-over-time reports; run it once a day after business hours.
func SnapshotDaily(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, date time.Time) (int64, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return 0, tenancy.ErrNoIdentity
	}
	if _, err := tx.Exec(ctx, `DELETE FROM inventory.daily_stock_snapshot WHERE company_id = $1 AND snapshot_date = $2`, companyID, date); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO inventory.daily_stock_snapshot (tenant_id, company_id, snapshot_date, item_id, warehouse_id, qty, value)
		SELECT $1, b.company_id, $3, b.item_id, b.warehouse_id, sum(b.qty), sum(`+balanceValueSQL+`)
		FROM inventory.stock_balances b JOIN inventory.items i ON i.id = b.item_id `+balancePoolJoin+`
		WHERE b.company_id = $2
		GROUP BY b.company_id, b.item_id, b.warehouse_id
		HAVING sum(b.qty) <> 0`, id.TenantID, companyID, date)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
