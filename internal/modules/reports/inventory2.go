package reports

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Inventory reports of doc 13 §3.2 beyond the stock reports of stock.go: stock ledger, aging, ABC,
// turnover, adjustments, transfers, lot traceability and weight variance.

// firstMoveDate is the date of the earliest stock move of an item (of one lot when lotID is set),
// nil when it has none. Range queries on inventory.stock_moves are bounded below by it, so the
// planner prunes the monthly partitions from before the item existed (KNOWN-ISSUES #7). The lookup
// itself is a min() over stock_moves_item_ix: one index probe per partition, a few milliseconds.
func firstMoveDate(ctx context.Context, tx pgx.Tx, companyID, itemID, lotID uuid.UUID) (*time.Time, error) {
	var d *time.Time
	err := tx.QueryRow(ctx, `
		SELECT min(move_date) FROM inventory.stock_moves
		WHERE company_id = $1 AND item_id = $2 AND ($3::uuid IS NULL OR lot_id = $3)`, companyID, itemID, nullUUID(lotID)).Scan(&d)
	return d, err
}

// ---------------------------------------------------------------------------------------------
// Stock ledger: the movement card of one item with its running balance (doc 13 §2.2)

// LedgerFilter selects the stock ledger. ItemID is required.
type LedgerFilter struct {
	CompanyID   uuid.UUID
	ItemID      uuid.UUID
	LotID       uuid.UUID
	WarehouseID uuid.UUID
	Range       Range
}

// LedgerRow is one stock move with the balance after it.
type LedgerRow struct {
	Date          string       `json:"date"`
	Seq           int64        `json:"seq"`
	MoveType      string       `json:"move_type"`
	SourceType    string       `json:"source_type"`
	SourceID      uuid.UUID    `json:"source_id"`
	DocNo         string       `json:"doc_no"`
	PartyName     *string      `json:"party_name"`
	WarehouseCode string       `json:"warehouse_code"`
	LotNo         *string      `json:"lot_no"`
	State         string       `json:"state"`
	Qty           dec.Decimal  `json:"qty"`
	Qty2          dec.Decimal  `json:"qty2"`
	UnitCost      *dec.Decimal `json:"unit_cost"`
	Value         *dec.Decimal `json:"value"`
	BalanceQty    dec.Decimal  `json:"balance_qty"`
	BalanceValue  *dec.Decimal `json:"balance_value"` // company-wide ledgers only

	date time.Time
	balV dec.Decimal
}

// LedgerTotals frame the ledger: opening balance, movements in the range and closing balance.
type LedgerTotals struct {
	ItemID       uuid.UUID    `json:"item_id"`
	Code         string       `json:"code"`
	Name         string       `json:"name"`
	BaseUomCode  string       `json:"base_uom_code"`
	From         string       `json:"from"`
	To           string       `json:"to"`
	Moves        int64        `json:"moves"`
	OpeningQty   dec.Decimal  `json:"opening_qty"`
	OpeningValue *dec.Decimal `json:"opening_value"`
	InQty        dec.Decimal  `json:"in_qty"`
	OutQty       dec.Decimal  `json:"out_qty"`
	ClosingQty   dec.Decimal  `json:"closing_qty"`
	ClosingValue *dec.Decimal `json:"closing_value"`
}

// ledgerCursor carries the running balance after the last row, so a page never re-reads the
// moves before it.
type ledgerCursor struct {
	D time.Time   `json:"d"`
	S int64       `json:"s"`
	Q dec.Decimal `json:"q"`
	V dec.Decimal `json:"v"`
}

// ledgerFilterSQL is shared by the opening, the moves and the totals: $1 company, $2 item,
// $3 lot or NULL, $4 warehouse or NULL, $5 the caller's warehouses or NULL.
const ledgerFilterSQL = `m.company_id = $1 AND m.item_id = $2 AND ($3::uuid IS NULL OR m.lot_id = $3)
	  AND ($4::uuid IS NULL OR m.warehouse_id = $4) AND ($5::uuid[] IS NULL OR m.warehouse_id = ANY($5))`

const ledgerMovesSQL = `
	SELECT m.move_date, m.seq, m.move_type, m.source_type, m.source_id, ` + docNoExpr + `, pa.name, w.code,
	       CASE WHEN m.lot_id <> ` + nilLot + ` THEN l.lot_no END, m.state, m.qty, m.qty2, m.unit_cost, m.value, m.pool_neutral
	FROM inventory.stock_moves m
	JOIN core.warehouses w ON w.id = m.warehouse_id
	LEFT JOIN inventory.lots l ON l.id = m.lot_id
	` + docJoins + `
	WHERE ` + ledgerFilterSQL + `
	  AND m.move_date >= $6 AND m.move_date <= $7
	  AND (NOT $8 OR (m.move_date, m.seq) > ($9, $10))
	ORDER BY m.move_date, m.seq
	LIMIT $11`

// StockLedger lists every move of one item in date order with the running quantity and value.
// The opening balance is the sum of the moves before the range, read from stock_moves_item_ix and
// bounded by the item's first move. The running value is the item's cost-pool value and is shown
// for the whole company only (with a warehouse filter the quantity is the warehouse's).
func (s *Service) StockLedger(ctx context.Context, f LedgerFilter, pg PageReq) (Page[LedgerRow], error) {
	var out Page[LedgerRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	if f.ItemID == uuid.Nil {
		return out, apperr.Validation("item_required", "Choose an item for the stock ledger.")
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return out, err
	}
	var cur ledgerCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	showCost := costVisible(ctx)
	scope := scopeWarehouses(ctx)
	companyWide := f.WarehouseID == uuid.Nil && scope == nil
	t := LedgerTotals{ItemID: f.ItemID, From: ymd(rg.From), To: ymd(rg.To)}
	var openV dec.Decimal
	var rangeValue dec.Decimal
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT i.code, i.name, u.code FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id
			WHERE i.id = $1 AND i.company_id = $2`, f.ItemID, co).Scan(&t.Code, &t.Name, &t.BaseUomCode)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("The item")
		}
		if err != nil {
			return err
		}
		first, err := firstMoveDate(ctx, tx, co, f.ItemID, f.LotID)
		if err != nil || first == nil {
			return err
		}
		args := []any{co, f.ItemID, nullUUID(f.LotID), nullUUID(f.WarehouseID), scope}
		balQ, balV := cur.Q, cur.V
		if !after && first.Before(rg.From) {
			if err := tx.QueryRow(ctx, `
				SELECT coalesce(sum(m.qty), 0), coalesce(sum(m.value) FILTER (WHERE NOT m.pool_neutral), 0)
				FROM inventory.stock_moves m
				WHERE `+ledgerFilterSQL+` AND m.move_date >= $6 AND m.move_date < $7`,
				append(args, *first, rg.From)...).Scan(&balQ, &balV); err != nil {
				return err
			}
		}
		if !after {
			t.OpeningQty, openV = balQ, balV
		}
		lo := rg.From
		if first.After(lo) {
			lo = *first
		}
		rows, err := tx.Query(ctx, ledgerMovesSQL, append(args, lo, rg.To, after, cur.D, cur.S, limit+1)...)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (LedgerRow, error) {
			var x LedgerRow
			var unit, value dec.Decimal
			var neutral bool
			if err := r.Scan(&x.date, &x.Seq, &x.MoveType, &x.SourceType, &x.SourceID, &x.DocNo, &x.PartyName, &x.WarehouseCode,
				&x.LotNo, &x.State, &x.Qty, &x.Qty2, &unit, &value, &neutral); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			balQ = balQ.Add(x.Qty)
			if !neutral {
				balV = balV.Add(value)
			}
			x.BalanceQty, x.balV = balQ, balV
			if showCost {
				x.UnitCost, x.Value = &unit, &value
				if companyWide {
					v := balV
					x.BalanceValue = &v
				}
			}
			return x, nil
		})
		if err != nil || after {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT count(*), coalesce(sum(m.qty) FILTER (WHERE m.qty > 0), 0), coalesce(-sum(m.qty) FILTER (WHERE m.qty < 0), 0),
			       coalesce(sum(m.value) FILTER (WHERE NOT m.pool_neutral), 0)
			FROM inventory.stock_moves m
			WHERE `+ledgerFilterSQL+` AND m.move_date >= $6 AND m.move_date <= $7`,
			append(args, lo, rg.To)...).Scan(&t.Moves, &t.InQty, &t.OutQty, &rangeValue)
	})
	if err != nil {
		return out, err
	}
	if out.Items == nil {
		out.Items = []LedgerRow{}
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x LedgerRow) any {
		return ledgerCursor{D: x.date, S: x.Seq, Q: x.BalanceQty, V: x.balV}
	})
	if !after {
		t.ClosingQty = t.OpeningQty.Add(t.InQty).Sub(t.OutQty)
		if showCost && companyWide {
			ov, cv := openV, openV.Add(rangeValue)
			t.OpeningValue, t.ClosingValue = &ov, &cv
		}
		out.Totals = t
	}
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Stock aging

// AgingFilter selects the aging report. Edges are the upper ends of the age buckets in days
// (default 30, 60, 90, 180: buckets 0-30, 31-60, 61-90, 91-180 and 181+). AsOf is the date ages
// are counted to (default today); the stock is the stock now.
type AgingFilter struct {
	CompanyID  uuid.UUID
	AsOf       time.Time
	Edges      []int
	CategoryID uuid.UUID
	Query      string
}

// AgeBucket is the quantity and value of an item in one age band.
type AgeBucket struct {
	Label string       `json:"label"`
	Qty   dec.Decimal  `json:"qty"`
	Value *dec.Decimal `json:"value"`
}

// AgingRow is one item's stock by age.
type AgingRow struct {
	ItemID      uuid.UUID    `json:"item_id"`
	Code        string       `json:"code"`
	Name        string       `json:"name"`
	BaseUomCode string       `json:"base_uom_code"`
	Qty         dec.Decimal  `json:"qty"`
	Value       *dec.Decimal `json:"value"`
	OldestDate  *string      `json:"oldest_date"`
	Buckets     []AgeBucket  `json:"buckets"`
}

// AgingTotals name the buckets.
type AgingTotals struct {
	AsOf    string   `json:"as_of"`
	Buckets []string `json:"buckets"`
}

var defaultEdges = []int{30, 60, 90, 180}

func bucketLabels(edges []int) []string {
	out := make([]string, 0, len(edges)+1)
	lo := 0
	for _, e := range edges {
		out = append(out, fmt.Sprintf("%d-%d", lo, e))
		lo = e + 1
	}
	return append(out, fmt.Sprintf("%d+", lo))
}

func bucketOf(age int, edges []int) int {
	for i, e := range edges {
		if age <= e {
			return i
		}
	}
	return len(edges)
}

// The age of stock: FIFO and FEFO pools keep cost layers (received date, quantity and value left),
// read through the partial index cost_layers_open_ix. Average-cost pools have no layers: their
// quantity is allocated to the latest receipts backwards (the stock still there is the stock that
// came in last) and valued at the pool's average cost. Receipts are moves that add quantity to the
// pool: purchases, production, opening stock, gains and customer returns.
const agingSQL = `
	WITH page AS (
		SELECT i.id, i.code, i.name, u.code AS uom, sum(cp.qty) AS qty, sum(cp.value) AS value
		FROM inventory.items i
		JOIN inventory.uoms u ON u.id = i.base_uom_id
		JOIN inventory.cost_pools cp ON cp.company_id = i.company_id AND cp.item_id = i.id AND cp.qty > 0
		WHERE i.company_id = $1 AND i.deleted_at IS NULL
		  AND ($2::uuid IS NULL OR i.category_id = $2)
		  AND ($3 = '' OR i.name ILIKE '%' || $3 || '%' OR i.code ILIKE $3 || '%')
		  AND (NOT $4 OR (i.code, i.id) > ($5, $6))
		GROUP BY i.id, i.code, i.name, u.code
		ORDER BY i.code, i.id
		LIMIT $7),
	pools AS (
		SELECT cp.id, cp.item_id, cp.lot_id, cp.qty, cp.value
		FROM inventory.cost_pools cp JOIN page ON page.id = cp.item_id
		WHERE cp.company_id = $1 AND cp.qty > 0)
	SELECT page.id, page.code, page.name, page.uom, page.qty, page.value, x.pool_id, x.pool_qty, x.pool_value, x.d, x.q, x.v
	FROM page
	LEFT JOIN (
		SELECT p.item_id, p.id AS pool_id, p.qty AS pool_qty, p.value AS pool_value, cl.received_date AS d, cl.qty_left AS q, cl.value_left AS v, cl.seq AS k
		FROM pools p JOIN inventory.cost_layers cl ON cl.cost_pool_id = p.id AND cl.qty_left > 0
		UNION ALL
		SELECT p.item_id, p.id, p.qty, p.value, r.move_date, least(r.qty, p.qty - (r.cum - r.qty)), NULL, r.seq
		FROM pools p
		CROSS JOIN LATERAL (
			SELECT m.move_date, m.seq, m.qty, sum(m.qty) OVER (ORDER BY m.move_date DESC, m.seq DESC) AS cum
			FROM inventory.stock_moves m
			WHERE m.company_id = $1 AND m.item_id = p.item_id AND m.qty > 0 AND NOT m.pool_neutral
			  AND (p.lot_id = ` + nilLot + ` OR m.lot_id = p.lot_id)) r
		WHERE r.cum - r.qty < p.qty
		  AND NOT EXISTS (SELECT 1 FROM inventory.cost_layers cl WHERE cl.cost_pool_id = p.id AND cl.qty_left > 0)
	) x ON x.item_id = page.id
	ORDER BY page.code, page.id, x.pool_id, x.d DESC, x.k DESC`

// StockAging spreads the stock of every item over age buckets.
func (s *Service) StockAging(ctx context.Context, f AgingFilter, pg PageReq) (Page[AgingRow], error) {
	var out Page[AgingRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	asOf := day(f.AsOf)
	if f.AsOf.IsZero() {
		asOf = today()
	}
	edges := f.Edges
	if len(edges) == 0 {
		edges = defaultEdges
	}
	for i, e := range edges {
		if e < 0 || (i > 0 && e <= edges[i-1]) {
			return out, apperr.Validation("invalid_query", "Age buckets must be increasing numbers of days.")
		}
	}
	labels := bucketLabels(edges)
	var cur codeCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	showCost := costVisible(ctx)

	type piece struct {
		pool      uuid.UUID
		poolQty   dec.Decimal
		poolValue dec.Decimal
		d         *time.Time
		q         *dec.Decimal
		v         *dec.Decimal
	}
	type item struct {
		row    AgingRow
		pieces []piece
	}
	var items []*item
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, agingSQL, co, nullUUID(f.CategoryID), escapeLike(f.Query), after, cur.Code, cur.ID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r AgingRow
			var value dec.Decimal
			var p piece
			var poolID *uuid.UUID
			var pq, pv *dec.Decimal
			if err := rows.Scan(&r.ItemID, &r.Code, &r.Name, &r.BaseUomCode, &r.Qty, &value, &poolID, &pq, &pv, &p.d, &p.q, &p.v); err != nil {
				return err
			}
			if len(items) == 0 || items[len(items)-1].row.ItemID != r.ItemID {
				r.Value = &value
				items = append(items, &item{row: r})
			}
			if poolID != nil {
				p.pool, p.poolQty, p.poolValue = *poolID, *pq, *pv
				it := items[len(items)-1]
				it.pieces = append(it.pieces, p)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return out, err
	}

	// Values: layers carry their own; average-cost pieces are valued at the pool average with the
	// rounding telescoped over the pool, so the buckets add up to the pool value exactly.
	rows := make([]AgingRow, 0, len(items))
	for _, it := range items {
		qty := make([]dec.Decimal, len(labels))
		val := make([]dec.Decimal, len(labels))
		var oldest *time.Time
		// Pools in the order read; remainders (stock no receipt explains) go to the oldest bucket.
		type poolState struct {
			qty, value, cumQ, cumV dec.Decimal
		}
		pools := map[uuid.UUID]*poolState{}
		var order []uuid.UUID
		for _, p := range it.pieces {
			ps, ok := pools[p.pool]
			if !ok {
				ps = &poolState{qty: p.poolQty, value: p.poolValue}
				pools[p.pool] = ps
				order = append(order, p.pool)
			}
			if p.q == nil || p.d == nil {
				continue
			}
			b := bucketOf(int(asOf.Sub(day(*p.d)).Hours()/24), edges)
			var v dec.Decimal
			if p.v != nil {
				v = *p.v
			} else {
				end := ps.cumQ.Add(*p.q)
				v = dec.Money(dec.Div(end.Mul(ps.value), ps.qty)).Sub(dec.Money(dec.Div(ps.cumQ.Mul(ps.value), ps.qty)))
			}
			ps.cumQ, ps.cumV = ps.cumQ.Add(*p.q), ps.cumV.Add(v)
			qty[b], val[b] = qty[b].Add(*p.q), val[b].Add(v)
			if oldest == nil || p.d.Before(*oldest) {
				d := *p.d
				oldest = &d
			}
		}
		last := len(labels) - 1
		for _, id := range order {
			ps := pools[id]
			if rq := ps.qty.Sub(ps.cumQ); rq.IsPositive() {
				qty[last] = qty[last].Add(rq)
			}
			if rv := ps.value.Sub(ps.cumV); !rv.IsZero() {
				val[last] = val[last].Add(rv)
			}
		}
		r := it.row
		r.OldestDate = ymdp(oldest)
		r.Buckets = make([]AgeBucket, len(labels))
		for i := range labels {
			r.Buckets[i] = AgeBucket{Label: labels[i], Qty: qty[i]}
			if showCost {
				v := val[i]
				r.Buckets[i].Value = &v
			}
		}
		if !showCost {
			r.Value = nil
		}
		rows = append(rows, r)
	}
	out.Items, out.NextCursor = paginate(rows, limit, func(x AgingRow) any { return codeCursor{x.Code, x.ItemID} })
	if !after {
		out.Totals = AgingTotals{AsOf: ymd(asOf), Buckets: labels}
	}
	return out, nil
}

// parseEdges reads "30,60,90,180".
func parseEdges(s string) ([]int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var out []int
	for _, part := range strings.Split(s, ",") {
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(part), "%d", &n); err != nil || n < 0 || n > 3650 {
			return nil, apperr.Validation("invalid_query", "Parameter \"buckets\" must be day counts such as 30,60,90,180.")
		}
		out = append(out, n)
	}
	if len(out) > 8 {
		return nil, apperr.Validation("invalid_query", "Use at most 8 age buckets.")
	}
	if !sort.IntsAreSorted(out) {
		return nil, apperr.Validation("invalid_query", "Age buckets must be increasing numbers of days.")
	}
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// ABC analysis

// ABCFilter selects the ABC report. Basis is "sales" (net sales value, from daily_sales_summary)
// or "consumption" (cost of stock sold and used in production, from stock_moves). Items whose
// cumulative share before them is under APct are class A, under BPct class B, the rest C.
type ABCFilter struct {
	CompanyID  uuid.UUID
	Range      Range
	Basis      string
	APct       int
	BPct       int
	CategoryID uuid.UUID
}

// ABCRow is one item ranked by value.
type ABCRow struct {
	ItemID   uuid.UUID    `json:"item_id"`
	Code     string       `json:"code"`
	Name     string       `json:"name"`
	Value    *dec.Decimal `json:"value"`
	SharePct dec.Decimal  `json:"share_pct"`
	CumPct   dec.Decimal  `json:"cum_pct"`
	Class    string       `json:"class"`

	value dec.Decimal
}

// ABCTotals count the classes.
type ABCTotals struct {
	Basis string       `json:"basis"`
	From  string       `json:"from"`
	To    string       `json:"to"`
	Items int64        `json:"items"`
	Value *dec.Decimal `json:"value"`
	A     int64        `json:"a"`
	B     int64        `json:"b"`
	C     int64        `json:"c"`
}

type abcCursor struct {
	V  dec.Decimal `json:"v"`
	ID uuid.UUID   `json:"i"`
}

const abcSalesSQL = `
		SELECT d.item_id, sum(d.revenue) AS value FROM sales.daily_sales_summary d
		WHERE d.company_id = $1 AND d.sale_date >= $2 AND d.sale_date <= $3
		GROUP BY d.item_id`

const abcConsumptionSQL = `
		SELECT m.item_id, -sum(m.value) AS value FROM inventory.stock_moves m
		WHERE m.company_id = $1 AND m.move_date >= $2 AND m.move_date <= $3
		  AND m.move_type IN ('sale', 'sale_return', 'consume') AND NOT m.pool_neutral
		GROUP BY m.item_id`

const abcSQL = `
	WITH v AS ({{basis}}),
	r AS (
		SELECT v.item_id, v.value, sum(v.value) OVER () AS total,
		       sum(v.value) OVER (ORDER BY v.value DESC, v.item_id DESC) AS cum
		FROM v JOIN inventory.items i ON i.id = v.item_id
		WHERE v.value > 0 AND ($4::uuid IS NULL OR i.category_id = $4)),
	c AS (
		SELECT r.*, CASE WHEN (r.cum - r.value) * 100 < $5 * r.total THEN 'A'
		                 WHEN (r.cum - r.value) * 100 < $6 * r.total THEN 'B' ELSE 'C' END AS class
		FROM r)
	SELECT i.id, i.code, i.name, c.value, c.total, c.cum, c.class,
	       count(*) OVER (), count(*) FILTER (WHERE c.class = 'A') OVER (), count(*) FILTER (WHERE c.class = 'B') OVER (),
	       count(*) FILTER (WHERE c.class = 'C') OVER ()
	FROM c JOIN inventory.items i ON i.id = c.item_id
	WHERE NOT $7 OR (c.value, c.item_id) < ($8, $9)
	ORDER BY c.value DESC, c.item_id DESC
	LIMIT $10`

// ABC ranks items by value in the period and classes them A, B and C.
func (s *Service) ABC(ctx context.Context, f ABCFilter, pg PageReq) (Page[ABCRow], error) {
	var out Page[ABCRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return out, err
	}
	basis := f.Basis
	src := abcSalesSQL
	switch basis {
	case "", "sales":
		basis = "sales"
	case "consumption":
		src = abcConsumptionSQL
	default:
		return out, apperr.Validation("invalid_query", "Basis must be sales or consumption.")
	}
	a, b := f.APct, f.BPct
	if a == 0 {
		a = 80
	}
	if b == 0 {
		b = 95
	}
	if a < 1 || b <= a || b > 100 {
		return out, apperr.Validation("invalid_query", "Class limits must satisfy 0 < A < B <= 100.")
	}
	var cur abcCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	// Consumption is a cost figure; sales value needs the sales report permission.
	showValue := basis == "sales" || costVisible(ctx)
	t := ABCTotals{Basis: basis, From: ymd(rg.From), To: ymd(rg.To)}
	var total dec.Decimal
	sql := strings.Replace(abcSQL, "{{basis}}", src, 1)
	out, err = listQuery(ctx, s, pg, sql,
		[]any{co, rg.From, rg.To, nullUUID(f.CategoryID), a, b, after, cur.V, cur.ID},
		func(r pgx.CollectableRow) (ABCRow, error) {
			var x ABCRow
			var cum dec.Decimal
			if err := r.Scan(&x.ItemID, &x.Code, &x.Name, &x.value, &total, &cum, &x.Class, &t.Items, &t.A, &t.B, &t.C); err != nil {
				return x, err
			}
			x.SharePct = dec.Div(x.value.Mul(dec.I(100)), total).Round(2)
			x.CumPct = dec.Div(cum.Mul(dec.I(100)), total).Round(2)
			if showValue {
				v := x.value
				x.Value = &v
			}
			return x, nil
		},
		func(x ABCRow) any { return abcCursor{x.value, x.ItemID} }, nil)
	if err != nil {
		return out, err
	}
	if !after {
		if showValue {
			t.Value = &total
		}
		out.Totals = t
	}
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Inventory turnover

// TurnoverFilter selects the turnover report.
type TurnoverFilter struct {
	CompanyID  uuid.UUID
	Range      Range
	CategoryID uuid.UUID
	Query      string
}

// TurnoverRow is one item's cost of goods used, average stock and turns in the period.
type TurnoverRow struct {
	ItemID     uuid.UUID    `json:"item_id"`
	Code       string       `json:"code"`
	Name       string       `json:"name"`
	COGS       *dec.Decimal `json:"cogs"`
	AvgValue   *dec.Decimal `json:"avg_stock_value"`
	Turns      *dec.Decimal `json:"turns"`
	DaysOnHand *dec.Decimal `json:"days_on_hand"`
}

// TurnoverTotals are the company's figures.
type TurnoverTotals struct {
	From          string       `json:"from"`
	To            string       `json:"to"`
	Days          int          `json:"days"`
	SnapshotDays  int64        `json:"snapshot_days"`
	COGS          *dec.Decimal `json:"cogs"`
	AvgValue      *dec.Decimal `json:"avg_stock_value"`
	Turns         *dec.Decimal `json:"turns"`
	DaysOnHand    *dec.Decimal `json:"days_on_hand"`
	SnapshotsNote string       `json:"note,omitempty"`
}

// Average stock value is the mean of the item's value over the days that have a nightly snapshot
// (inventory.daily_stock_snapshot, filled by the jobs registry); an item absent from a day's
// snapshot held nothing that day. Cost of goods used is the cost of sales net of returns plus
// consumption in production, from stock_moves.
const turnoverSQL = `
	WITH snap AS (
		SELECT count(DISTINCT snapshot_date) AS n FROM inventory.daily_stock_snapshot
		WHERE company_id = $1 AND snapshot_date >= $2 AND snapshot_date <= $3),
	sv AS (
		SELECT item_id, sum(value) AS total FROM inventory.daily_stock_snapshot
		WHERE company_id = $1 AND snapshot_date >= $2 AND snapshot_date <= $3
		GROUP BY item_id),
	used AS (
		SELECT item_id, -sum(value) AS cogs FROM inventory.stock_moves
		WHERE company_id = $1 AND move_date >= $2 AND move_date <= $3
		  AND move_type IN ('sale', 'sale_return', 'consume') AND NOT pool_neutral
		GROUP BY item_id),
	x AS (
		SELECT coalesce(sv.item_id, used.item_id) AS item_id,
		       round(coalesce(sv.total, 0) / nullif(snap.n, 0), 4) AS avg_value, coalesce(used.cogs, 0) AS cogs, snap.n
		FROM sv FULL JOIN used ON used.item_id = sv.item_id CROSS JOIN snap)
	SELECT i.id, i.code, i.name, x.cogs, coalesce(x.avg_value, 0), x.n,
	       sum(x.cogs) OVER (), sum(coalesce(x.avg_value, 0)) OVER ()
	FROM x JOIN inventory.items i ON i.id = x.item_id
	WHERE ($4::uuid IS NULL OR i.category_id = $4)
	  AND ($5 = '' OR i.name ILIKE '%' || $5 || '%' OR i.code ILIKE $5 || '%')
	  AND (NOT $6 OR (i.code, i.id) > ($7, $8))
	ORDER BY i.code, i.id
	LIMIT $9`

func turns(cogs, avg dec.Decimal, days int) (*dec.Decimal, *dec.Decimal) {
	if !avg.IsPositive() || !cogs.IsPositive() {
		return nil, nil
	}
	t := dec.Div(cogs, avg).Round(2)
	d := dec.Div(avg.Mul(dec.I(int64(days))), cogs).Round(1)
	return &t, &d
}

// Turnover lists cost of goods used, average stock value, turns and days on hand per item.
func (s *Service) Turnover(ctx context.Context, f TurnoverFilter, pg PageReq) (Page[TurnoverRow], error) {
	var out Page[TurnoverRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return out, err
	}
	days := int(rg.To.Sub(rg.From).Hours()/24) + 1
	var cur codeCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	showCost := costVisible(ctx)
	var n int64
	var sumCogs, sumAvg dec.Decimal
	out, err = listQuery(ctx, s, pg, turnoverSQL,
		[]any{co, rg.From, rg.To, nullUUID(f.CategoryID), escapeLike(f.Query), after, cur.Code, cur.ID},
		func(r pgx.CollectableRow) (TurnoverRow, error) {
			var x TurnoverRow
			var cogs, avg dec.Decimal
			if err := r.Scan(&x.ItemID, &x.Code, &x.Name, &cogs, &avg, &n, &sumCogs, &sumAvg); err != nil {
				return x, err
			}
			x.Turns, x.DaysOnHand = turns(cogs, avg, days)
			if showCost {
				x.COGS, x.AvgValue = &cogs, &avg
			}
			return x, nil
		},
		func(x TurnoverRow) any { return codeCursor{x.Code, x.ItemID} }, nil)
	if err != nil {
		return out, err
	}
	if !after {
		t := TurnoverTotals{From: ymd(rg.From), To: ymd(rg.To), Days: days, SnapshotDays: n}
		t.Turns, t.DaysOnHand = turns(sumCogs, sumAvg, days)
		if showCost {
			t.COGS, t.AvgValue = &sumCogs, &sumAvg
		}
		if n == 0 && len(out.Items) > 0 {
			t.SnapshotsNote = "No nightly stock snapshot exists in this period, so the average stock is not known yet."
		}
		out.Totals = t
	}
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Adjustments and write-offs

// AdjustmentFilter selects the adjustments report. Status "" means posted and cancelled documents.
type AdjustmentFilter struct {
	CompanyID   uuid.UUID
	Range       Range
	ReasonID    uuid.UUID
	UserID      uuid.UUID
	WarehouseID uuid.UUID
	Status      string
}

// AdjustmentRow is one adjustment line.
type AdjustmentRow struct {
	Date          string       `json:"date"`
	AdjustmentID  uuid.UUID    `json:"adjustment_id"`
	DocNo         string       `json:"doc_no"`
	Kind          string       `json:"kind"`
	Status        string       `json:"status"`
	WarehouseCode string       `json:"warehouse_code"`
	LineNo        int          `json:"line_no"`
	ItemID        uuid.UUID    `json:"item_id"`
	ItemCode      string       `json:"item_code"`
	ItemName      string       `json:"item_name"`
	LotNo         *string      `json:"lot_no"`
	QtyDelta      dec.Decimal  `json:"qty_delta"`
	Uom           string       `json:"uom"`
	Value         *dec.Decimal `json:"value"`
	Reason        *string      `json:"reason"`
	User          *string      `json:"user"`

	date time.Time
}

// AdjustmentTotals sum the posted lines.
type AdjustmentTotals struct {
	Lines     int64        `json:"lines"`
	GainValue *dec.Decimal `json:"gain_value"`
	LossValue *dec.Decimal `json:"loss_value"`
	NetValue  *dec.Decimal `json:"net_value"`
}

const adjustmentWhere = `
	WHERE a.company_id = $1 AND a.doc_date >= $2 AND a.doc_date <= $3
	  AND ($4::uuid IS NULL OR coalesce(l.reason_code_id, a.reason_code_id) = $4)
	  AND ($5::uuid IS NULL OR coalesce(a.posted_by, a.created_by) = $5)
	  AND ($6::uuid IS NULL OR a.warehouse_id = $6) AND ($7::uuid[] IS NULL OR a.warehouse_id = ANY($7))
	  AND (($8 = '' AND a.status IN ('posted', 'cancelled')) OR a.status = $8)`

const adjustmentsSQL = `
	SELECT a.doc_date, a.id, a.doc_no, a.kind, a.status, w.code, l.line_no, i.id, i.code, i.name,
	       CASE WHEN l.lot_id <> ` + nilLot + ` THEN lt.lot_no END, l.qty_delta, u.code, CASE WHEN l.qty_delta < 0 THEN -l.value ELSE l.value END,
	       coalesce(rl.name, rd.name), us.full_name
	FROM inventory.adjustments a
	JOIN inventory.adjustment_lines l ON l.adjustment_id = a.id
	JOIN core.warehouses w ON w.id = a.warehouse_id
	JOIN inventory.items i ON i.id = l.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
	LEFT JOIN inventory.reason_codes rl ON rl.id = l.reason_code_id
	LEFT JOIN inventory.reason_codes rd ON rd.id = a.reason_code_id
	LEFT JOIN core.users us ON us.id = coalesce(a.posted_by, a.created_by)` + adjustmentWhere + `
	  AND (NOT $9 OR (a.doc_date, a.id, l.line_no) > ($10, $11, $12))
	ORDER BY a.doc_date, a.id, l.line_no
	LIMIT $13`

// Adjustments lists adjustment and write-off lines with their reason and user.
func (s *Service) Adjustments(ctx context.Context, f AdjustmentFilter, pg PageReq) (Page[AdjustmentRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[AdjustmentRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[AdjustmentRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[AdjustmentRow]{}, err
	}
	showCost := costVisible(ctx)
	base := []any{co, rg.From, rg.To, nullUUID(f.ReasonID), nullUUID(f.UserID), nullUUID(f.WarehouseID), scopeWarehouses(ctx), f.Status}
	return listQuery(ctx, s, pg, adjustmentsSQL, append(append([]any{}, base...), after, cur.D, cur.ID, cur.N),
		func(r pgx.CollectableRow) (AdjustmentRow, error) {
			var x AdjustmentRow
			var value dec.Decimal
			if err := r.Scan(&x.date, &x.AdjustmentID, &x.DocNo, &x.Kind, &x.Status, &x.WarehouseCode, &x.LineNo, &x.ItemID, &x.ItemCode,
				&x.ItemName, &x.LotNo, &x.QtyDelta, &x.Uom, &value, &x.Reason, &x.User); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			if showCost {
				x.Value = &value
			}
			return x, nil
		},
		func(x AdjustmentRow) any { return dateCursor{x.date, x.AdjustmentID, x.LineNo} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t AdjustmentTotals
			var gain, loss dec.Decimal
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(l.value) FILTER (WHERE a.status = 'posted' AND l.qty_delta > 0), 0),
				       coalesce(sum(l.value) FILTER (WHERE a.status = 'posted' AND l.qty_delta < 0), 0)
				FROM inventory.adjustments a JOIN inventory.adjustment_lines l ON l.adjustment_id = a.id`+adjustmentWhere, base...).
				Scan(&t.Lines, &gain, &loss)
			if showCost {
				net := gain.Sub(loss)
				t.GainValue, t.LossValue, t.NetValue = &gain, &loss, &net
			}
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Transfers

// TransferFilter selects the transfers report. Status "open" means shipped or partially received.
type TransferFilter struct {
	CompanyID       uuid.UUID
	Range           Range
	Status          string
	FromWarehouseID uuid.UUID
	ToWarehouseID   uuid.UUID
}

// TransferRow is one transfer line.
type TransferRow struct {
	Date       string      `json:"date"`
	TransferID uuid.UUID   `json:"transfer_id"`
	DocNo      string      `json:"doc_no"`
	Status     string      `json:"status"`
	FromCode   string      `json:"from_warehouse"`
	ToCode     string      `json:"to_warehouse"`
	LineNo     int         `json:"line_no"`
	ItemID     uuid.UUID   `json:"item_id"`
	ItemCode   string      `json:"item_code"`
	ItemName   string      `json:"item_name"`
	LotNo      *string     `json:"lot_no"`
	Uom        string      `json:"uom"`
	Qty        dec.Decimal `json:"qty"`
	Received   dec.Decimal `json:"qty_received"`
	InTransit  dec.Decimal `json:"in_transit"`
	ShippedAt  *time.Time  `json:"shipped_at"`
	ReceivedAt *time.Time  `json:"received_at"`

	date time.Time
}

const transfersSQL = `
	SELECT t.doc_date, t.id, t.doc_no, t.status, fw.code, tw.code, l.line_no, i.id, i.code, i.name,
	       CASE WHEN l.lot_id <> ` + nilLot + ` THEN lt.lot_no END, u.code, l.qty, l.qty_received,
	       CASE WHEN t.status IN ('shipped', 'partially_received') THEN l.qty - l.qty_received ELSE 0 END,
	       t.shipped_at, t.received_at
	FROM inventory.transfers t
	JOIN inventory.transfer_lines l ON l.transfer_id = t.id
	JOIN core.warehouses fw ON fw.id = t.from_warehouse_id
	JOIN core.warehouses tw ON tw.id = t.to_warehouse_id
	JOIN inventory.items i ON i.id = l.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN inventory.lots lt ON lt.id = l.lot_id
	WHERE t.company_id = $1 AND t.doc_date >= $2 AND t.doc_date <= $3
	  AND ($4 = '' OR t.status = $4 OR ($4 = 'open' AND t.status IN ('shipped', 'partially_received')))
	  AND ($5::uuid IS NULL OR t.from_warehouse_id = $5) AND ($6::uuid IS NULL OR t.to_warehouse_id = $6)
	  AND ($7::uuid[] IS NULL OR t.from_warehouse_id = ANY($7) OR t.to_warehouse_id = ANY($7))
	  AND (NOT $8 OR (t.doc_date, t.id, l.line_no) > ($9, $10, $11))
	ORDER BY t.doc_date, t.id, l.line_no
	LIMIT $12`

// Transfers lists transfer lines with what is still in transit.
func (s *Service) Transfers(ctx context.Context, f TransferFilter, pg PageReq) (Page[TransferRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[TransferRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[TransferRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[TransferRow]{}, err
	}
	return listQuery(ctx, s, pg, transfersSQL,
		[]any{co, rg.From, rg.To, f.Status, nullUUID(f.FromWarehouseID), nullUUID(f.ToWarehouseID), scopeWarehouses(ctx), after, cur.D, cur.ID, cur.N},
		func(r pgx.CollectableRow) (TransferRow, error) {
			var x TransferRow
			err := r.Scan(&x.date, &x.TransferID, &x.DocNo, &x.Status, &x.FromCode, &x.ToCode, &x.LineNo, &x.ItemID, &x.ItemCode, &x.ItemName,
				&x.LotNo, &x.Uom, &x.Qty, &x.Received, &x.InTransit, &x.ShippedAt, &x.ReceivedAt)
			x.Date = ymd(x.date)
			return x, err
		},
		func(x TransferRow) any { return dateCursor{x.date, x.TransferID, x.LineNo} }, nil)
}

// ---------------------------------------------------------------------------------------------
// Lot traceability

// LotTraceFilter selects the trace. LotID is required; Direction is "backward" (what went into the
// lot, default) or "forward" (what the lot went into: a recall).
type LotTraceFilter struct {
	CompanyID uuid.UUID
	LotID     uuid.UUID
	Direction string
}

// LotTraceRow is one stock move of a lot of the trace. Level 0 is the lot asked for, level 1 the
// lots it was made from (backward) or made into (forward), and so on.
type LotTraceRow struct {
	Level      int          `json:"level"`
	ItemID     uuid.UUID    `json:"item_id"`
	ItemCode   string       `json:"item_code"`
	ItemName   string       `json:"item_name"`
	LotID      uuid.UUID    `json:"lot_id"`
	LotNo      string       `json:"lot_no"`
	Date       string       `json:"date"`
	MoveType   string       `json:"move_type"`
	SourceType string       `json:"source_type"`
	SourceID   uuid.UUID    `json:"source_id"`
	DocNo      string       `json:"doc_no"`
	PartyName  *string      `json:"party_name"`
	Qty        dec.Decimal  `json:"qty"`
	Uom        string       `json:"uom"`
	Value      *dec.Decimal `json:"value"`

	date time.Time
	seq  int64
}

type traceCursor struct {
	L   int       `json:"l"`
	Lot uuid.UUID `json:"o"`
	D   time.Time `json:"d"`
	S   int64     `json:"s"`
}

// The trail follows mfg.lot_genealogy of posted transformations (as mfg.TraceBackward does) with a
// recursive CTE, at most 20 levels and without cycles; it stops at items without lots, whose stock
// is one pool. Each lot of the trail is listed with its stock moves (stock_moves_lot_ix).
// {{from}} and {{to}} are "child"/"parent" (backward) or "parent"/"child" (forward).
const lotTraceSQL = `
	WITH RECURSIVE live AS (
		SELECT g.parent_item_id, g.parent_lot_id, g.child_item_id, g.child_lot_id
		FROM mfg.lot_genealogy g JOIN mfg.transformations t ON t.id = g.transformation_id
		WHERE g.company_id = $1 AND t.status = 'posted'),
	tr AS (
		SELECT $2::uuid AS item_id, $3::uuid AS lot_id, 0 AS depth, ARRAY[$3::uuid] AS path
		UNION ALL
		SELECT g.{{to}}_item_id, g.{{to}}_lot_id, tr.depth + 1, tr.path || g.{{to}}_lot_id
		FROM tr JOIN live g ON g.{{from}}_item_id = tr.item_id AND g.{{from}}_lot_id = tr.lot_id
		WHERE tr.depth < 20 AND g.{{to}}_lot_id <> ` + nilLot + ` AND NOT g.{{to}}_lot_id = ANY(tr.path)),
	nodes AS (SELECT item_id, lot_id, min(depth) AS level FROM tr GROUP BY item_id, lot_id)
	SELECT n.level, i.id, i.code, i.name, n.lot_id, coalesce(l.lot_no, ''), m.move_date, m.seq, m.move_type, m.source_type, m.source_id,
	       ` + docNoExpr + `, pa.name, m.qty, u.code, m.value
	FROM nodes n
	JOIN inventory.items i ON i.id = n.item_id
	JOIN inventory.uoms u ON u.id = i.base_uom_id
	LEFT JOIN inventory.lots l ON l.id = n.lot_id
	JOIN inventory.stock_moves m ON m.company_id = $1 AND m.lot_id = n.lot_id AND m.item_id = n.item_id AND NOT m.pool_neutral
	` + docJoins + `
	WHERE NOT $4 OR (n.level, n.lot_id, m.move_date, m.seq) > ($5, $6, $7, $8)
	ORDER BY n.level, n.lot_id, m.move_date, m.seq
	LIMIT $9`

// LotTrace lists the lots a lot came from or went into, with their documents and parties.
func (s *Service) LotTrace(ctx context.Context, f LotTraceFilter, pg PageReq) (Page[LotTraceRow], error) {
	var out Page[LotTraceRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	if f.LotID == uuid.Nil {
		return out, apperr.Validation("lot_required", "Choose a lot to trace.")
	}
	from, to := "child", "parent"
	switch f.Direction {
	case "", "backward":
	case "forward":
		from, to = "parent", "child"
	default:
		return out, apperr.Validation("invalid_query", "Direction must be backward or forward.")
	}
	var cur traceCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	var itemID uuid.UUID
	if err := s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT item_id FROM inventory.lots WHERE id = $1 AND company_id = $2`, f.LotID, co).Scan(&itemID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("The lot")
		}
		return err
	}); err != nil {
		return out, err
	}
	sql := strings.NewReplacer("{{from}}", from, "{{to}}", to).Replace(lotTraceSQL)
	showCost := costVisible(ctx)
	return listQuery(ctx, s, pg, sql, []any{co, itemID, f.LotID, after, cur.L, cur.Lot, cur.D, cur.S},
		func(r pgx.CollectableRow) (LotTraceRow, error) {
			var x LotTraceRow
			var value dec.Decimal
			if err := r.Scan(&x.Level, &x.ItemID, &x.ItemCode, &x.ItemName, &x.LotID, &x.LotNo, &x.date, &x.seq, &x.MoveType, &x.SourceType,
				&x.SourceID, &x.DocNo, &x.PartyName, &x.Qty, &x.Uom, &value); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			if showCost {
				x.Value = &value
			}
			return x, nil
		},
		func(x LotTraceRow) any { return traceCursor{x.Level, x.LotID, x.date, x.seq} }, nil)
}

// ---------------------------------------------------------------------------------------------
// Weight variance

// WeightVarianceFilter selects the weight variance report.
type WeightVarianceFilter struct {
	CompanyID uuid.UUID
	Range     Range
	ItemID    uuid.UUID
	LotID     uuid.UUID
}

// WeightVarianceRow is one weight correction or receipt difference of a dual-unit item.
type WeightVarianceRow struct {
	Date       string       `json:"date"`
	ID         uuid.UUID    `json:"id"`
	SourceType string       `json:"source_type"`
	SourceID   uuid.UUID    `json:"source_id"`
	DocNo      string       `json:"doc_no"`
	ItemID     uuid.UUID    `json:"item_id"`
	ItemCode   string       `json:"item_code"`
	ItemName   string       `json:"item_name"`
	LotNo      *string      `json:"lot_no"`
	Uom2       *string      `json:"uom2"`
	Expected   dec.Decimal  `json:"expected"`
	Actual     dec.Decimal  `json:"actual"`
	Diff       dec.Decimal  `json:"diff"`
	Value      *dec.Decimal `json:"value"`

	date time.Time
}

// WeightVarianceTotals sum the value posted to weight variance.
type WeightVarianceTotals struct {
	Rows  int64        `json:"rows"`
	Value *dec.Decimal `json:"value"`
}

const weightVarianceWhere = `
	WHERE wv.company_id = $1 AND wv.doc_date >= $2 AND wv.doc_date <= $3
	  AND ($4::uuid IS NULL OR wv.item_id = $4) AND ($5::uuid IS NULL OR wv.lot_id = $5)`

const weightVarianceSQL = `
	SELECT wv.doc_date, wv.id, wv.source_type, wv.source_id, coalesce(gr.doc_no, ad.doc_no, ''), i.id, i.code, i.name,
	       CASE WHEN wv.lot_id <> ` + nilLot + ` THEN lt.lot_no END, u2.code, wv.expected_qty2, wv.actual_qty2, wv.diff_qty2, wv.value
	FROM inventory.weight_variances wv
	JOIN inventory.items i ON i.id = wv.item_id
	LEFT JOIN inventory.uoms u2 ON u2.id = i.secondary_uom_id
	LEFT JOIN inventory.lots lt ON lt.id = wv.lot_id
	LEFT JOIN purchase.grns gr ON wv.source_type = 'purchase.grn' AND gr.id = wv.source_id
	LEFT JOIN inventory.adjustments ad ON wv.source_type = 'inventory.adjustment' AND ad.id = wv.source_id` + weightVarianceWhere + `
	  AND (NOT $6 OR (wv.doc_date, wv.id) > ($7, $8))
	ORDER BY wv.doc_date, wv.id
	LIMIT $9`

// WeightVariance lists expected against actual weight of dual-unit stock.
func (s *Service) WeightVariance(ctx context.Context, f WeightVarianceFilter, pg PageReq) (Page[WeightVarianceRow], error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return Page[WeightVarianceRow]{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return Page[WeightVarianceRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[WeightVarianceRow]{}, err
	}
	showCost := costVisible(ctx)
	base := []any{co, rg.From, rg.To, nullUUID(f.ItemID), nullUUID(f.LotID)}
	return listQuery(ctx, s, pg, weightVarianceSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (WeightVarianceRow, error) {
			var x WeightVarianceRow
			var value dec.Decimal
			if err := r.Scan(&x.date, &x.ID, &x.SourceType, &x.SourceID, &x.DocNo, &x.ItemID, &x.ItemCode, &x.ItemName, &x.LotNo, &x.Uom2,
				&x.Expected, &x.Actual, &x.Diff, &value); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			if showCost {
				x.Value = &value
			}
			return x, nil
		},
		func(x WeightVarianceRow) any { return dateCursor{D: x.date, ID: x.ID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t WeightVarianceTotals
			var v dec.Decimal
			err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(wv.value), 0) FROM inventory.weight_variances wv`+weightVarianceWhere, base...).Scan(&t.Rows, &v)
			t.Value = costOnly(ctx, v)
			return t, err
		})
}
