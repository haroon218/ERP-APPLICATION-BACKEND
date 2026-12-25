package reports

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Stock reports (doc 13 §4). Quantities are in the item's base unit. Values are the balance's share
// of its cost pool (qty × pool value ÷ pool qty), the same rule as the inventory module, and are
// hidden (null) for callers without inventory.cost.view.

const nilLot = "'00000000-0000-0000-0000-000000000000'::uuid"

// poolJoin joins the cost pool of a balance row b of item i.
const poolJoin = `
	LEFT JOIN inventory.cost_pools p ON p.company_id = i.company_id AND p.item_id = i.id
		AND p.lot_id = CASE WHEN i.cost_by_lot THEN b.lot_id ELSE ` + nilLot + ` END`

// altUomJoin finds the item's largest alternate unit, for "9 bag + 15.5 kg" display.
const altUomJoin = `
	LEFT JOIN LATERAL (
		SELECT au.code, iu.factor FROM inventory.item_uoms iu JOIN inventory.uoms au ON au.id = iu.uom_id
		WHERE iu.item_id = i.id AND iu.factor > 1 ORDER BY iu.factor DESC LIMIT 1) alt ON true`

// stockItemsOnly excludes items that never hold stock.
const stockItemsOnly = `i.item_type NOT IN ('service', 'combo', 'digital', 'non_inventory')`

// itemSearchSQL matches $5 (escaped for LIKE) against name (contains) and code (prefix), and $6
// (raw) against barcodes (exact). Every report that searches items uses $5 and $6 for this.
const itemSearchSQL = `($5 = '' OR i.name ILIKE '%' || $5 || '%' OR i.code ILIKE $5 || '%'
		OR EXISTS (SELECT 1 FROM inventory.item_barcodes ib WHERE ib.company_id = i.company_id AND ib.item_id = i.id AND ib.barcode = $6))`

// withTotals puts the grand-total window columns (first page) or placeholders into a report query.
func withTotals(sql, totals string) string { return strings.Replace(sql, "{{totals}}", totals, 1) }

func escapeLike(s string) string {
	s = strings.TrimSpace(s)
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func costVisible(ctx context.Context) bool { return can(ctx, PermCostView) }

func hide(ctx context.Context, perm string, v dec.Decimal) *dec.Decimal {
	if !can(ctx, perm) {
		return nil
	}
	return &v
}

func dateStr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.Format("2006-01-02")
	return &s
}

// codeCursor is the keyset of reports ordered by item code.
type codeCursor struct {
	Code string    `json:"c"`
	ID   uuid.UUID `json:"i"`
}

// ---------------------------------------------------------------------------------------------
// Stock on hand

// StockFilter narrows the stock on hand report.
type StockFilter struct {
	CompanyID    uuid.UUID
	Query        string
	WarehouseID  uuid.UUID
	CategoryID   uuid.UUID
	BelowReorder bool
	ShowZero     bool
}

// StockRow is the stock of one item in one warehouse and lot.
type StockRow struct {
	ItemID           uuid.UUID    `json:"item_id"`
	Code             string       `json:"code"`
	Name             string       `json:"name"`
	WarehouseID      uuid.UUID    `json:"warehouse_id"`
	WarehouseCode    string       `json:"warehouse_code"`
	WarehouseName    string       `json:"warehouse_name"`
	LotID            *uuid.UUID   `json:"lot_id"`
	LotNo            *string      `json:"lot_no"`
	ExpiryDate       *string      `json:"expiry_date"`
	BaseUomCode      string       `json:"base_uom_code"`
	SecondaryUomCode *string      `json:"secondary_uom_code"`
	Qty              dec.Decimal  `json:"qty"`
	Qty2             dec.Decimal  `json:"qty2"`
	Reserved         dec.Decimal  `json:"reserved"`
	QtyDisplay       string       `json:"qty_display"`
	AvgCost          *dec.Decimal `json:"avg_cost"`
	Value            *dec.Decimal `json:"value"`
	ReorderLevel     *dec.Decimal `json:"reorder_level"`
	Available        dec.Decimal  `json:"available"` // item level, all warehouses
	BelowReorder     bool         `json:"below_reorder"`
}

// StockTotals are the grand totals of the stock on hand report.
type StockTotals struct {
	Rows  int64        `json:"rows"`
	Value *dec.Decimal `json:"value"`
}

type stockCursor struct {
	Code string    `json:"c"`
	ID   uuid.UUID `json:"i"`
	WH   uuid.UUID `json:"w"`
	Lot  uuid.UUID `json:"l"`
}

const stockOnHandSQL = `
	SELECT i.id, i.code, i.name, b.warehouse_id, w.code, w.name, b.lot_id, l.lot_no, l.expiry_date,
	       u.code, u2.code, b.qty, b.qty2, coalesce(h.held, 0),
	       round(coalesce(b.qty * p.value / nullif(p.qty, 0), 0), 4) AS value,
	       i.reorder_level, coalesce(av.available, 0), coalesce(alt.code, ''), coalesce(alt.factor, 0), {{totals}}
	FROM inventory.items i
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN inventory.uoms u2 ON u2.id = i.secondary_uom_id
	CROSS JOIN LATERAL (
		SELECT sb.warehouse_id, sb.lot_id, sum(sb.qty) qty, sum(sb.qty2) qty2
		FROM inventory.stock_balances sb
		WHERE sb.company_id = i.company_id AND sb.item_id = i.id
		  AND ($2::uuid IS NULL OR sb.warehouse_id = $2)
		  AND ($3::uuid[] IS NULL OR sb.warehouse_id = ANY($3))
		GROUP BY sb.warehouse_id, sb.lot_id
		HAVING $4::bool OR sum(sb.qty) <> 0) b
	LEFT JOIN LATERAL (
		SELECT sum(r.qty) held FROM inventory.stock_reservations r
		WHERE r.company_id = i.company_id AND r.item_id = i.id AND r.warehouse_id = b.warehouse_id AND r.lot_id = b.lot_id AND r.released_at IS NULL AND (r.expires_at IS NULL OR r.expires_at > now())) h ON true
	JOIN core.warehouses w ON w.id = b.warehouse_id
	LEFT JOIN inventory.lots l ON l.id = b.lot_id` + poolJoin + `
	LEFT JOIN LATERAL (
		SELECT coalesce(sum(sb.qty), 0) - coalesce((SELECT sum(r.qty) FROM inventory.stock_reservations r
			WHERE r.company_id = i.company_id AND r.item_id = i.id AND r.released_at IS NULL AND (r.expires_at IS NULL OR r.expires_at > now())), 0) available FROM inventory.stock_balances sb
		WHERE sb.company_id = i.company_id AND sb.item_id = i.id AND sb.state = 'available') av ON true` + altUomJoin + `
	WHERE i.company_id = $1 AND i.deleted_at IS NULL
	  AND ` + itemSearchSQL + `
	  AND ($7::uuid IS NULL OR i.category_id = $7)
	  AND (NOT $8 OR (i.reorder_level IS NOT NULL AND coalesce(av.available, 0) <= i.reorder_level))
	  AND (NOT $9 OR (i.code, i.id, b.warehouse_id, b.lot_id) > ($10, $11, $12, $13))
	ORDER BY i.code, i.id, b.warehouse_id, b.lot_id
	LIMIT $14`

// StockOnHand lists stock per item, warehouse and lot, ordered by item code.
func (s *Service) StockOnHand(ctx context.Context, f StockFilter, pg PageReq) (Page[StockRow], error) {
	var out Page[StockRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	var cur stockCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	totals := "0::numeric, 0::bigint"
	if !after {
		totals = "sum(round(coalesce(b.qty * p.value / nullif(p.qty, 0), 0), 4)) OVER (), count(*) OVER ()"
	}
	limit := pg.limit()
	showCost := costVisible(ctx)
	var total dec.Decimal
	var count int64
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, withTotals(stockOnHandSQL, totals),
			co, nullUUID(f.WarehouseID), scopeWarehouses(ctx), f.ShowZero, escapeLike(f.Query), strings.TrimSpace(f.Query),
			nullUUID(f.CategoryID), f.BelowReorder, after, cur.Code, cur.ID, cur.WH, cur.Lot, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (StockRow, error) {
			var x StockRow
			var lotID uuid.UUID
			var expiry *time.Time
			var value dec.Decimal
			var altCode string
			var altFactor dec.Decimal
			if err := r.Scan(&x.ItemID, &x.Code, &x.Name, &x.WarehouseID, &x.WarehouseCode, &x.WarehouseName, &lotID, &x.LotNo, &expiry,
				&x.BaseUomCode, &x.SecondaryUomCode, &x.Qty, &x.Qty2, &x.Reserved, &value, &x.ReorderLevel, &x.Available,
				&altCode, &altFactor, &total, &count); err != nil {
				return x, err
			}
			x.LotID = nullUUID(lotID)
			x.ExpiryDate = dateStr(expiry)
			x.QtyDisplay = mixedUnits(x.Qty, x.BaseUomCode, altCode, altFactor)
			x.BelowReorder = x.ReorderLevel != nil && !x.Available.GreaterThan(*x.ReorderLevel)
			if showCost {
				v := value
				x.Value = &v
				if x.Qty.IsPositive() {
					c := dec.Cost(dec.Div(value, x.Qty))
					x.AvgCost = &c
				}
			}
			return x, nil
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x StockRow) any {
		lot := uuid.Nil
		if x.LotID != nil {
			lot = *x.LotID
		}
		return stockCursor{x.Code, x.ItemID, x.WarehouseID, lot}
	})
	if !after {
		t := StockTotals{Rows: count}
		if showCost {
			t.Value = &total
		}
		out.Totals = t
	}
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Stock valuation as of a date

// ValuationFilter selects the valuation report.
type ValuationFilter struct {
	CompanyID   uuid.UUID
	AsOf        time.Time // zero = today
	WarehouseID uuid.UUID
	CategoryID  uuid.UUID
	Query       string
	ShowZero    bool
}

// ValuationRow is the quantity and value of one item as of the date.
type ValuationRow struct {
	ItemID       uuid.UUID    `json:"item_id"`
	Code         string       `json:"code"`
	Name         string       `json:"name"`
	CategoryName *string      `json:"category_name"`
	BaseUomCode  string       `json:"base_uom_code"`
	Qty          dec.Decimal  `json:"qty"`
	AvgCost      *dec.Decimal `json:"avg_cost"`
	Value        *dec.Decimal `json:"value"`
}

// ValuationTotals compare the stock value with the inventory account of the general ledger.
type ValuationTotals struct {
	AsOf        string       `json:"as_of"`
	Items       int64        `json:"items"`
	Value       *dec.Decimal `json:"value"`
	GLInventory *dec.Decimal `json:"gl_inventory,omitempty"`
	Difference  *dec.Decimal `json:"difference,omitempty"`
	// Checks holds the doc 13 §4 check "stock value = GL inventory" on an unfiltered, company-wide
	// valuation. A failed check is returned with ok=false, never dropped.
	Checks []Check `json:"checks,omitempty"`
}

// The value as of a date is the current pool value minus the value of every move after the date,
// so the report reads only the moves after the date (partition pruning), never the whole history.
// Pool-neutral moves (transfers, approvals) do not change the company's value. With a warehouse
// filter the quantity is the warehouse's and the value is that quantity at the item's average cost
// on the date.
const valuationSQL = `
	WITH after AS (
		SELECT item_id,
		       sum(qty) FILTER (WHERE $3::uuid IS NULL OR warehouse_id = $3) AS qty,
		       sum(CASE WHEN pool_neutral THEN 0 ELSE qty END) AS pool_qty,
		       sum(CASE WHEN pool_neutral THEN 0 ELSE value END) AS pool_value
		FROM inventory.stock_moves
		WHERE company_id = $1 AND move_date > $2
		GROUP BY item_id),
	pools AS (
		SELECT item_id, sum(qty) qty, sum(value) value FROM inventory.cost_pools WHERE company_id = $1 GROUP BY item_id),
	bal AS (
		SELECT item_id, sum(qty) qty FROM inventory.stock_balances
		WHERE company_id = $1 AND ($3::uuid IS NULL OR warehouse_id = $3) AND ($4::uuid[] IS NULL OR warehouse_id = ANY($4))
		GROUP BY item_id),
	v AS (
		SELECT i.id, i.code, i.name, c.name AS category, u.code AS uom,
		       coalesce(bal.qty, 0) - coalesce(a.qty, 0) AS qty,
		       coalesce(pools.qty, 0) - coalesce(a.pool_qty, 0) AS pool_qty,
		       coalesce(pools.value, 0) - coalesce(a.pool_value, 0) AS pool_value
		FROM inventory.items i
		JOIN inventory.uoms u ON u.id = i.base_uom_id
		LEFT JOIN inventory.item_categories c ON c.id = i.category_id
		LEFT JOIN after a ON a.item_id = i.id
		LEFT JOIN pools ON pools.item_id = i.id
		LEFT JOIN bal ON bal.item_id = i.id
		WHERE i.company_id = $1 AND i.deleted_at IS NULL AND ` + stockItemsOnly + `
		  AND ` + itemSearchSQL + `
		  AND ($7::uuid IS NULL OR i.category_id = $7)),
	w AS (
		SELECT id, code, name, category, uom, qty,
		       CASE WHEN $3::uuid IS NULL AND $4::uuid[] IS NULL THEN pool_value
		            ELSE round(coalesce(qty * pool_value / nullif(pool_qty, 0), 0), 4) END AS value
		FROM v WHERE $8::bool OR qty <> 0 OR pool_value <> 0)
	SELECT id, code, name, category, uom, qty, value, {{totals}}
	FROM w
	WHERE NOT $9 OR (code, id) > ($10, $11)
	ORDER BY code, id
	LIMIT $12`

// StockValuation values the stock of every item as of a date.
func (s *Service) StockValuation(ctx context.Context, f ValuationFilter, pg PageReq) (Page[ValuationRow], error) {
	var out Page[ValuationRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	asOf := day(f.AsOf)
	if f.AsOf.IsZero() {
		asOf = today()
	}
	var cur codeCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	totals := "0::numeric, 0::bigint"
	if !after {
		totals = "sum(value) OVER (), count(*) OVER ()"
	}
	limit := pg.limit()
	showCost := costVisible(ctx)
	var total dec.Decimal
	var count int64
	var gl *dec.Decimal
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, withTotals(valuationSQL, totals),
			co, asOf, nullUUID(f.WarehouseID), scopeWarehouses(ctx), escapeLike(f.Query), strings.TrimSpace(f.Query),
			nullUUID(f.CategoryID), f.ShowZero, after, cur.Code, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ValuationRow, error) {
			var x ValuationRow
			var value dec.Decimal
			if err := r.Scan(&x.ItemID, &x.Code, &x.Name, &x.CategoryName, &x.BaseUomCode, &x.Qty, &value, &total, &count); err != nil {
				return x, err
			}
			if showCost {
				x.Value = &value
				if x.Qty.IsPositive() {
					c := dec.Cost(dec.Div(value, x.Qty))
					x.AvgCost = &c
				}
			}
			return x, nil
		})
		if err != nil || after || !showCost || f.WarehouseID != uuid.Nil || f.CategoryID != uuid.Nil || f.Query != "" || scopeWarehouses(ctx) != nil {
			return err
		}
		// Whole-company valuation: compare with the inventory accounts of the ledger.
		nets, err := glNet(ctx, tx, co, minDate, asOf)
		if err != nil {
			return err
		}
		g := dec.Zero
		for _, a := range nets {
			if a.hasRole(acct.RoleInventory) || a.Subtype == "inventory" {
				g = g.Add(a.Net)
			}
		}
		gl = &g
		return nil
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x ValuationRow) any { return codeCursor{x.Code, x.ItemID} })
	if !after {
		t := ValuationTotals{AsOf: asOf.Format("2006-01-02"), Items: count}
		if showCost {
			t.Value = &total
			if gl != nil {
				d := total.Sub(*gl)
				t.GLInventory, t.Difference = gl, &d
				t.Checks = []Check{newCheck("stock_value_equals_gl", "Stock value", total, *gl)}
			}
		}
		out.Totals = t
	}
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Stock movement summary

// MovementFilter selects the movement summary.
type MovementFilter struct {
	CompanyID   uuid.UUID
	Range       Range
	WarehouseID uuid.UUID
	CategoryID  uuid.UUID
	Query       string
}

// MovementRow is the opening, movements by kind and closing of one item in the period.
// Opening + In − Out = Closing, in quantity and in value.
type MovementRow struct {
	ItemID       uuid.UUID    `json:"item_id"`
	Code         string       `json:"code"`
	Name         string       `json:"name"`
	BaseUomCode  string       `json:"base_uom_code"`
	OpeningQty   dec.Decimal  `json:"opening_qty"`
	PurchasedQty dec.Decimal  `json:"purchased_qty"` // purchases net of purchase returns
	ProducedQty  dec.Decimal  `json:"produced_qty"`
	SoldQty      dec.Decimal  `json:"sold_qty"` // sales net of sales returns
	ConsumedQty  dec.Decimal  `json:"consumed_qty"`
	TransferQty  dec.Decimal  `json:"transfer_qty"` // net transfers (warehouse filter only)
	AdjustedQty  dec.Decimal  `json:"adjusted_qty"` // adjustments, counts, waste, opening entries (net)
	InQty        dec.Decimal  `json:"in_qty"`
	OutQty       dec.Decimal  `json:"out_qty"`
	ClosingQty   dec.Decimal  `json:"closing_qty"`
	OpeningValue *dec.Decimal `json:"opening_value"`
	InValue      *dec.Decimal `json:"in_value"`
	OutValue     *dec.Decimal `json:"out_value"`
	ClosingValue *dec.Decimal `json:"closing_value"`
}

// Without a warehouse filter the report is the company's cost pools: pool-neutral moves (transfers,
// approvals) are left out and the closing comes from the pools. With a warehouse filter every move
// of that warehouse counts and the closing comes from the warehouse's balances.
// Closing = now − moves after the period; opening = closing − in + out. Only moves from the start of
// the period onwards are read.
const movementSQL = `
	WITH m AS (
		SELECT item_id, move_date, move_type, qty,
		       CASE WHEN $4::uuid IS NULL THEN (CASE WHEN pool_neutral THEN 0 ELSE value END) ELSE value END AS value
		FROM inventory.stock_moves
		WHERE company_id = $1 AND move_date >= $2
		  AND ($4::uuid IS NULL OR warehouse_id = $4)
		  AND ($4::uuid IS NOT NULL OR NOT pool_neutral)),
	agg AS (
		SELECT item_id,
		       sum(qty) FILTER (WHERE move_date <= $3 AND move_type IN ('purchase','purchase_return')) AS purchased,
		       sum(qty) FILTER (WHERE move_date <= $3 AND move_type = 'produce') AS produced,
		       -sum(qty) FILTER (WHERE move_date <= $3 AND move_type IN ('sale','sale_return')) AS sold,
		       -sum(qty) FILTER (WHERE move_date <= $3 AND move_type = 'consume') AS consumed,
		       sum(qty) FILTER (WHERE move_date <= $3 AND move_type IN ('transfer_in','transfer_out')) AS transfer,
		       sum(qty) FILTER (WHERE move_date <= $3 AND move_type NOT IN ('purchase','purchase_return','produce','sale','sale_return','consume','transfer_in','transfer_out')) AS adjusted,
		       sum(qty) FILTER (WHERE move_date <= $3 AND qty > 0) AS in_qty,
		       -sum(qty) FILTER (WHERE move_date <= $3 AND qty < 0) AS out_qty,
		       sum(value) FILTER (WHERE move_date <= $3 AND value > 0) AS in_value,
		       -sum(value) FILTER (WHERE move_date <= $3 AND value < 0) AS out_value,
		       sum(qty) FILTER (WHERE move_date > $3) AS after_qty,
		       sum(value) FILTER (WHERE move_date > $3) AS after_value,
		       bool_or(move_date <= $3) AS moved
		FROM m GROUP BY item_id),
	now AS (
		SELECT i.id AS item_id, sum(b.qty) AS qty, sum(round(coalesce(b.qty * p.value / nullif(p.qty, 0), 0), 4)) AS value
		FROM inventory.stock_balances b JOIN inventory.items i ON i.id = b.item_id` + poolJoin + `
		WHERE b.company_id = $1 AND $4::uuid IS NOT NULL AND b.warehouse_id = $4
		GROUP BY i.id
		UNION ALL
		SELECT item_id, sum(qty), sum(value) FROM inventory.cost_pools
		WHERE company_id = $1 AND $4::uuid IS NULL
		GROUP BY item_id),
	r AS (
		SELECT i.id, i.code, i.name, u.code AS uom,
		       coalesce(g.purchased, 0) purchased, coalesce(g.produced, 0) produced, coalesce(g.sold, 0) sold,
		       coalesce(g.consumed, 0) consumed, coalesce(g.transfer, 0) transfer, coalesce(g.adjusted, 0) adjusted,
		       coalesce(g.in_qty, 0) in_qty, coalesce(g.out_qty, 0) out_qty,
		       coalesce(g.in_value, 0) in_value, coalesce(g.out_value, 0) out_value,
		       coalesce(n.qty, 0) - coalesce(g.after_qty, 0) AS closing_qty,
		       coalesce(n.value, 0) - coalesce(g.after_value, 0) AS closing_value,
		       coalesce(g.moved, false) AS moved
		FROM inventory.items i
		JOIN inventory.uoms u ON u.id = i.base_uom_id
		LEFT JOIN agg g ON g.item_id = i.id
		LEFT JOIN now n ON n.item_id = i.id
		WHERE i.company_id = $1 AND i.deleted_at IS NULL AND ` + stockItemsOnly + `
		  AND ` + itemSearchSQL + `
		  AND ($7::uuid IS NULL OR i.category_id = $7)
		  AND (g.item_id IS NOT NULL OR n.item_id IS NOT NULL))
	SELECT id, code, name, uom, closing_qty - in_qty + out_qty, purchased, produced, sold, consumed, transfer, adjusted,
	       in_qty, out_qty, closing_qty, closing_value - in_value + out_value, in_value, out_value, closing_value
	FROM r
	WHERE (moved OR closing_qty <> 0 OR closing_value <> 0)
	  AND (NOT $8 OR (code, id) > ($9, $10))
	ORDER BY code, id
	LIMIT $11`

// StockMovement summarises each item's movements in a period.
func (s *Service) StockMovement(ctx context.Context, f MovementFilter, pg PageReq) (Page[MovementRow], error) {
	var out Page[MovementRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return out, err
	}
	if f.WarehouseID != uuid.Nil {
		if wh := scopeWarehouses(ctx); wh != nil && !containsUUID(wh, f.WarehouseID) {
			return out, apperr.Forbidden("warehouse_scope", "You cannot see this warehouse.")
		}
	} else if scopeWarehouses(ctx) != nil {
		return out, apperr.Validation("warehouse_required", "Choose one of your warehouses.")
	}
	var cur codeCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	showCost := costVisible(ctx)
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, movementSQL, co, rg.From, rg.To, nullUUID(f.WarehouseID), escapeLike(f.Query), strings.TrimSpace(f.Query),
			nullUUID(f.CategoryID), after, cur.Code, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (MovementRow, error) {
			var x MovementRow
			var ov, iv, outv, cv dec.Decimal
			if err := r.Scan(&x.ItemID, &x.Code, &x.Name, &x.BaseUomCode, &x.OpeningQty, &x.PurchasedQty, &x.ProducedQty, &x.SoldQty,
				&x.ConsumedQty, &x.TransferQty, &x.AdjustedQty, &x.InQty, &x.OutQty, &x.ClosingQty, &ov, &iv, &outv, &cv); err != nil {
				return x, err
			}
			if showCost {
				x.OpeningValue, x.InValue, x.OutValue, x.ClosingValue = &ov, &iv, &outv, &cv
			}
			return x, nil
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x MovementRow) any { return codeCursor{x.Code, x.ItemID} })
	return out, nil
}

func containsUUID(list []uuid.UUID, id uuid.UUID) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------------------------
// Expiry

// ExpiryFilter selects lots in stock that expire within Days of AsOf.
type ExpiryFilter struct {
	CompanyID      uuid.UUID
	AsOf           time.Time // zero = today
	Days           int       // default 30
	WarehouseID    uuid.UUID
	IncludeExpired bool
}

// ExpiryRow is a lot in stock in one warehouse.
type ExpiryRow struct {
	LotID         uuid.UUID    `json:"lot_id"`
	LotNo         string       `json:"lot_no"`
	ItemID        uuid.UUID    `json:"item_id"`
	Code          string       `json:"code"`
	Name          string       `json:"name"`
	WarehouseID   uuid.UUID    `json:"warehouse_id"`
	WarehouseName string       `json:"warehouse_name"`
	ExpiryDate    string       `json:"expiry_date"`
	DaysLeft      int          `json:"days_left"` // negative when already expired
	Status        string       `json:"status"`    // expired | expiring
	BaseUomCode   string       `json:"base_uom_code"`
	Qty           dec.Decimal  `json:"qty"`
	Value         *dec.Decimal `json:"value"`
}

type expiryCursor struct {
	Date time.Time `json:"d"`
	Lot  uuid.UUID `json:"l"`
	WH   uuid.UUID `json:"w"`
}

const expirySQL = `
	SELECT l.id, l.lot_no, i.id, i.code, i.name, b.warehouse_id, w.name, l.expiry_date, u.code,
	       b.qty, round(coalesce(b.qty * p.value / nullif(p.qty, 0), 0), 4)
	FROM inventory.lots l
	JOIN inventory.items i ON i.id = l.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	CROSS JOIN LATERAL (
		SELECT sb.warehouse_id, sb.lot_id, sum(sb.qty) qty FROM inventory.stock_balances sb
		WHERE sb.company_id = l.company_id AND sb.item_id = l.item_id AND sb.lot_id = l.id
		  AND ($4::uuid IS NULL OR sb.warehouse_id = $4)
		  AND ($5::uuid[] IS NULL OR sb.warehouse_id = ANY($5))
		GROUP BY sb.warehouse_id, sb.lot_id HAVING sum(sb.qty) > 0) b
	JOIN core.warehouses w ON w.id = b.warehouse_id` + poolJoin + `
	WHERE l.company_id = $1 AND l.expiry_date IS NOT NULL AND l.expiry_date <= $3
	  AND ($6 OR l.expiry_date >= $2)
	  AND (NOT $7 OR (l.expiry_date, l.id, b.warehouse_id) > ($8, $9, $10))
	ORDER BY l.expiry_date, l.id, b.warehouse_id
	LIMIT $11`

// Expiry lists lots in stock that expire within the window, soonest first.
func (s *Service) Expiry(ctx context.Context, f ExpiryFilter, pg PageReq) (Page[ExpiryRow], error) {
	var out Page[ExpiryRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	asOf := day(f.AsOf)
	if f.AsOf.IsZero() {
		asOf = today()
	}
	if f.Days <= 0 {
		f.Days = 30
	}
	var cur expiryCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	showCost := costVisible(ctx)
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, expirySQL, co, asOf, asOf.AddDate(0, 0, f.Days), nullUUID(f.WarehouseID), scopeWarehouses(ctx),
			f.IncludeExpired, after, cur.Date, cur.Lot, cur.WH, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ExpiryRow, error) {
			var x ExpiryRow
			var exp time.Time
			var value dec.Decimal
			if err := r.Scan(&x.LotID, &x.LotNo, &x.ItemID, &x.Code, &x.Name, &x.WarehouseID, &x.WarehouseName, &exp, &x.BaseUomCode,
				&x.Qty, &value); err != nil {
				return x, err
			}
			x.ExpiryDate = exp.Format("2006-01-02")
			x.DaysLeft = int(day(exp).Sub(asOf).Hours() / 24)
			x.Status = "expiring"
			if x.DaysLeft < 0 {
				x.Status = "expired"
			}
			if showCost {
				x.Value = &value
			}
			return x, nil
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x ExpiryRow) any {
		d, _ := time.Parse("2006-01-02", x.ExpiryDate)
		return expiryCursor{d, x.LotID, x.WarehouseID}
	})
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Slow and dead stock

// SlowFilter selects items with stock that sells slowly or not at all.
type SlowFilter struct {
	CompanyID   uuid.UUID
	AsOf        time.Time // zero = today
	Days        int       // look-back window for sales, default 90
	CoverDays   int       // stock lasting longer than this at the recent sales rate is slow, default 90
	WarehouseID uuid.UUID
	CategoryID  uuid.UUID
}

// SlowRow is an item whose stock did not sell (dead) or would last longer than CoverDays (slow).
type SlowRow struct {
	ItemID        uuid.UUID    `json:"item_id"`
	Code          string       `json:"code"`
	Name          string       `json:"name"`
	BaseUomCode   string       `json:"base_uom_code"`
	Qty           dec.Decimal  `json:"qty"`
	Value         *dec.Decimal `json:"value"`
	SoldQty       dec.Decimal  `json:"sold_qty"` // in the look-back window, net of returns
	LastSaleDate  *string      `json:"last_sale_date"`
	DaysSinceSale *int         `json:"days_since_sale"`
	DaysOfCover   *dec.Decimal `json:"days_of_cover"`
	Class         string       `json:"class"` // dead | slow
}

const slowSQL = `
	WITH sold AS (
		SELECT item_id, sum(qty) qty FROM sales.daily_sales_summary
		WHERE company_id = $1 AND sale_date > $2::date - $3::int AND sale_date <= $2
		GROUP BY item_id),
	r AS (
		SELECT i.id, i.code, i.name, u.code AS uom, st.qty, st.value, coalesce(sold.qty, 0) AS sold_qty, ls.last_sale,
		       CASE WHEN coalesce(sold.qty, 0) > 0 THEN round(st.qty * $3::int / sold.qty, 1) END AS cover
		FROM inventory.items i
		JOIN inventory.uoms u ON u.id = i.base_uom_id
		CROSS JOIN LATERAL (
			SELECT sum(b.qty) qty, sum(round(coalesce(b.qty * p.value / nullif(p.qty, 0), 0), 4)) value
			FROM inventory.stock_balances b` + poolJoin + `
			WHERE b.company_id = i.company_id AND b.item_id = i.id
			  AND ($5::uuid IS NULL OR b.warehouse_id = $5) AND ($6::uuid[] IS NULL OR b.warehouse_id = ANY($6))) st
		LEFT JOIN sold ON sold.item_id = i.id
		LEFT JOIN LATERAL (
			SELECT max(il.doc_date) last_sale FROM sales.invoice_lines il
			WHERE il.company_id = i.company_id AND il.item_id = i.id AND il.doc_date <= $2) ls ON true
		WHERE i.company_id = $1 AND i.deleted_at IS NULL AND ` + stockItemsOnly + `
		  AND ($7::uuid IS NULL OR i.category_id = $7)
		  AND st.qty > 0)
	SELECT id, code, name, uom, qty, value, sold_qty, last_sale, cover,
	       CASE WHEN sold_qty <= 0 THEN 'dead' ELSE 'slow' END
	FROM r
	WHERE (sold_qty <= 0 OR cover > $4::int)
	  AND (NOT $8 OR (code, id) > ($9, $10))
	ORDER BY code, id
	LIMIT $11`

// SlowStock lists dead stock (no sales in the window) and slow stock (more than CoverDays of cover).
func (s *Service) SlowStock(ctx context.Context, f SlowFilter, pg PageReq) (Page[SlowRow], error) {
	var out Page[SlowRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	asOf := day(f.AsOf)
	if f.AsOf.IsZero() {
		asOf = today()
	}
	if f.Days <= 0 {
		f.Days = 90
	}
	if f.CoverDays <= 0 {
		f.CoverDays = 90
	}
	var cur codeCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	showCost := costVisible(ctx)
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, slowSQL, co, asOf, f.Days, f.CoverDays, nullUUID(f.WarehouseID), scopeWarehouses(ctx),
			nullUUID(f.CategoryID), after, cur.Code, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (SlowRow, error) {
			var x SlowRow
			var value dec.Decimal
			var last *time.Time
			if err := r.Scan(&x.ItemID, &x.Code, &x.Name, &x.BaseUomCode, &x.Qty, &value, &x.SoldQty, &last, &x.DaysOfCover, &x.Class); err != nil {
				return x, err
			}
			if last != nil {
				x.LastSaleDate = dateStr(last)
				d := int(asOf.Sub(day(*last)).Hours() / 24)
				x.DaysSinceSale = &d
			}
			if showCost {
				x.Value = &value
			}
			return x, nil
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x SlowRow) any { return codeCursor{x.Code, x.ItemID} })
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Reorder suggestions

// ReorderFilter selects the reorder report.
type ReorderFilter struct {
	CompanyID  uuid.UUID
	CategoryID uuid.UUID
	VendorID   uuid.UUID
}

// ReorderRow is an item at or below its reorder level with a suggested order quantity.
type ReorderRow struct {
	ItemID       uuid.UUID    `json:"item_id"`
	Code         string       `json:"code"`
	Name         string       `json:"name"`
	BaseUomCode  string       `json:"base_uom_code"`
	Available    dec.Decimal  `json:"available"`
	ReorderLevel dec.Decimal  `json:"reorder_level"`
	MaxQty       *dec.Decimal `json:"max_qty"`
	Incoming     dec.Decimal  `json:"incoming"` // open purchase orders
	SuggestedQty dec.Decimal  `json:"suggested_qty"`
	VendorID     *uuid.UUID   `json:"vendor_id"`
	VendorName   *string      `json:"vendor_name"`
	LastPrice    *dec.Decimal `json:"last_price"`
	EstValue     *dec.Decimal `json:"est_value"`
}

// Suggested = (max_qty, else twice the reorder level) − available − incoming, never below zero.
// The vendor is the preferred vendor, else the vendor of the latest posted bill for the item.
const reorderSQL = `
	WITH incoming AS (
		SELECT pl.item_id, sum(greatest(pl.qty - pl.qty_received, 0)) qty
		FROM purchase.purchase_orders po JOIN purchase.purchase_order_lines pl ON pl.purchase_order_id = po.id
		WHERE po.company_id = $1 AND po.status IN ('approved', 'partially_received')
		GROUP BY pl.item_id)
	SELECT i.id, i.code, i.name, u.code, coalesce(av.available, 0), i.reorder_level, i.max_qty, coalesce(inc.qty, 0),
	       greatest(coalesce(i.max_qty, i.reorder_level * 2) - coalesce(av.available, 0) - coalesce(inc.qty, 0), 0),
	       coalesce(pv.party_id, lb.vendor_id), coalesce(pv.name, lb.name), coalesce(pv.last_price, lb.unit_price)
	FROM inventory.items i
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN LATERAL (
		SELECT coalesce(sum(b.qty), 0) - coalesce((SELECT sum(r.qty) FROM inventory.stock_reservations r
			WHERE r.company_id = i.company_id AND r.item_id = i.id AND r.released_at IS NULL AND (r.expires_at IS NULL OR r.expires_at > now())), 0) available FROM inventory.stock_balances b
		WHERE b.company_id = i.company_id AND b.item_id = i.id AND b.state = 'available') av ON true
	LEFT JOIN incoming inc ON inc.item_id = i.id
	LEFT JOIN LATERAL (
		SELECT iv.party_id, p.name, iv.last_price FROM inventory.item_vendors iv JOIN core.parties p ON p.id = iv.party_id
		WHERE iv.item_id = i.id ORDER BY iv.is_preferred DESC, iv.last_price NULLS LAST, iv.party_id LIMIT 1) pv ON true
	LEFT JOIN LATERAL (
		SELECT vb.vendor_id, p.name, bl.unit_price / nullif(bl.uom_factor, 0) AS unit_price
		FROM purchase.vendor_bill_lines bl
		JOIN purchase.vendor_bills vb ON vb.id = bl.vendor_bill_id AND vb.status = 'posted'
		JOIN core.parties p ON p.id = vb.vendor_id
		WHERE pv.party_id IS NULL AND bl.company_id = i.company_id AND bl.item_id = i.id
		ORDER BY vb.doc_date DESC, bl.id DESC LIMIT 1) lb ON true
	WHERE i.company_id = $1 AND i.deleted_at IS NULL AND i.status = 'active' AND ` + stockItemsOnly + `
	  AND i.reorder_level IS NOT NULL AND coalesce(av.available, 0) <= i.reorder_level
	  AND ($2::uuid IS NULL OR i.category_id = $2)
	  AND ($3::uuid IS NULL OR coalesce(pv.party_id, lb.vendor_id) = $3)
	  AND (NOT $4 OR (i.code, i.id) > ($5, $6))
	ORDER BY i.code, i.id
	LIMIT $7`

// Reorder lists items at or below their reorder level with the quantity to order.
func (s *Service) Reorder(ctx context.Context, f ReorderFilter, pg PageReq) (Page[ReorderRow], error) {
	var out Page[ReorderRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	var cur codeCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	showCost := costVisible(ctx)
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, reorderSQL, co, nullUUID(f.CategoryID), nullUUID(f.VendorID), after, cur.Code, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ReorderRow, error) {
			var x ReorderRow
			var price *dec.Decimal
			if err := r.Scan(&x.ItemID, &x.Code, &x.Name, &x.BaseUomCode, &x.Available, &x.ReorderLevel, &x.MaxQty, &x.Incoming,
				&x.SuggestedQty, &x.VendorID, &x.VendorName, &price); err != nil {
				return x, err
			}
			if price != nil && showCost {
				p := dec.Cost(*price)
				v := dec.Money(p.Mul(x.SuggestedQty))
				x.LastPrice, x.EstValue = &p, &v
			}
			return x, nil
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x ReorderRow) any { return codeCursor{x.Code, x.ItemID} })
	return out, nil
}
