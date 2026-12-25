package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Profit reports of doc 13 §3.12 beyond the sales module's (profit by product, customer and
// invoice) and the sales summaries (sales.by_branch already carries cost, profit and margin):
// profit by bundle, by vendor and by salesperson (with commission), the monthly trend, the loss
// report and the stock cost reconciliation. They need sales.profit.view; the loss report and the
// cost reconciliation also need inventory.cost.view.

// ProfitFilter selects sales dated in Range. ItemID, VendorID and SalespersonID narrow the
// report they apply to.
type ProfitFilter struct {
	CompanyID     uuid.UUID
	Range         Range
	ItemID        uuid.UUID
	VendorID      uuid.UUID
	SalespersonID uuid.UUID
}

func (f *ProfitFilter) prepare(ctx context.Context, perms ...string) (uuid.UUID, error) {
	for _, p := range append([]string{PermProfitView}, perms...) {
		if !can(ctx, p) {
			return uuid.Nil, apperr.Forbidden("forbidden", "You do not have permission %s.", p)
		}
	}
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return co, err
	}
	f.Range, err = defaultRange(f.Range)
	return co, err
}

func marginOf(profit, revenue dec.Decimal) *dec.Decimal { return pctOf(profit, revenue) }

// soldLines are posted invoice lines of the range: $1 company, $2 from, $3 to, $5 warehouses.
const soldLines = `
	FROM sales.invoice_lines l
	JOIN sales.invoices v ON v.id = l.invoice_id AND v.doc_date = l.doc_date
	WHERE l.company_id = $1 AND l.doc_date >= $2 AND l.doc_date <= $3 AND v.status = 'posted'
	  AND ($5::uuid[] IS NULL OR v.warehouse_id = ANY($5))`

// ---------------------------------------------------------------------------------------------
// Profit by bundle

// BundleProfitRow is one kit or combo: what it sold for, what it cost split into components,
// packing and labor, and the profit. Returns are taken off. A combo's split is exact (its
// components are recorded on the sale); a kit's is estimated from the cost mix of its assemblies
// up to the end of the range.
type BundleProfitRow struct {
	ItemID        uuid.UUID    `json:"item_id"`
	Code          string       `json:"code"`
	Name          string       `json:"name"`
	ItemType      string       `json:"item_type"` // kit or combo
	Qty           dec.Decimal  `json:"qty"`
	Revenue       dec.Decimal  `json:"revenue"` // net of returns
	ComponentCost dec.Decimal  `json:"component_cost"`
	Packing       dec.Decimal  `json:"packing"`
	Labor         dec.Decimal  `json:"labor"` // labor and other charges
	Cost          dec.Decimal  `json:"cost"`
	Profit        dec.Decimal  `json:"profit"`
	MarginPct     *dec.Decimal `json:"margin_pct"`
	Estimated     bool         `json:"estimated"`
}

// ProfitTotals sum a profit report.
type ProfitTotals struct {
	Rows      int64        `json:"rows"`
	Revenue   dec.Decimal  `json:"revenue"`
	Cost      dec.Decimal  `json:"cost"`
	Profit    dec.Decimal  `json:"profit"`
	MarginPct *dec.Decimal `json:"margin_pct"`
}

// bundleCTE: $4 item. g groups the lines by bundle; c splits combo components into packing and
// the rest by the item's virtual BOM; mix is the cost mix of kit assemblies up to $3.
const bundleCTE = `
	WITH l AS (
		SELECT l.id, l.doc_date, l.item_id, i.item_type, l.qty, l.line_total, l.cost_total, l.returned_qty, l.returned_amount, l.returned_cost
		FROM sales.invoice_lines l
		JOIN sales.invoices v ON v.id = l.invoice_id AND v.doc_date = l.doc_date
		JOIN inventory.items i ON i.id = l.item_id AND i.item_type IN ('kit', 'combo')
		WHERE l.company_id = $1 AND l.doc_date >= $2 AND l.doc_date <= $3 AND v.status = 'posted'
		  AND ($4::uuid IS NULL OR l.item_id = $4) AND ($5::uuid[] IS NULL OR v.warehouse_id = ANY($5))),
	g AS (
		SELECT l.item_id, max(l.item_type) AS item_type, sum(l.qty - l.returned_qty) AS qty, sum(l.line_total - l.returned_amount) AS revenue,
		       sum(l.cost_total) AS cost, sum(l.returned_cost) AS returned_cost
		FROM l GROUP BY l.item_id),
	c AS (
		SELECT l.item_id, coalesce(sum(c.cost) FILTER (WHERE NOT pk.packing), 0) AS comp, coalesce(sum(c.cost) FILTER (WHERE pk.packing), 0) AS pack
		FROM l
		JOIN sales.invoice_line_components c ON c.invoice_line_id = l.id AND c.invoice_doc_date = l.doc_date
		CROSS JOIN LATERAL (SELECT EXISTS (
			SELECT 1 FROM mfg.boms b JOIN mfg.bom_lines bl ON bl.bom_id = b.id
			WHERE b.item_id = l.item_id AND b.kind = 'virtual' AND b.is_default AND bl.component_item_id = c.item_id AND bl.is_packing AND NOT bl.is_byproduct) AS packing) pk
		GROUP BY l.item_id),
	mix AS (
		SELECT mo.item_id, sum(inp.comp) AS comp, sum(inp.pack + ch.pack) AS pack, sum(ch.labor + ch.other) AS labor
		FROM mfg.transformations t` + mainOutput + costBuildUp + `
		WHERE t.company_id = $1 AND t.kind = 'assemble' AND t.status = 'posted' AND t.doc_date <= $3
		  AND mo.item_id IN (SELECT g.item_id FROM g WHERE g.item_type = 'kit')
		GROUP BY mo.item_id)`

const bundleSQL = bundleCTE + `
	SELECT g.item_id, i.code, i.name, g.item_type, g.qty, g.revenue, g.cost, g.returned_cost,
	       c.comp, c.pack, mix.comp, mix.pack, mix.labor
	FROM g
	JOIN inventory.items i ON i.id = g.item_id
	LEFT JOIN c ON c.item_id = g.item_id
	LEFT JOIN mix ON mix.item_id = g.item_id
	WHERE NOT $6 OR (g.revenue, g.item_id) < ($7, $8)
	ORDER BY g.revenue DESC, g.item_id DESC
	LIMIT $9`

// ProfitByBundle lists kits and combos sold in the range, largest revenue first.
func (s *Service) ProfitByBundle(ctx context.Context, f ProfitFilter, pg PageReq) (Page[BundleProfitRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[BundleProfitRow]{}, err
	}
	var cur amountCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[BundleProfitRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.ItemID), scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, bundleSQL, append(append([]any{}, base...), after, cur.A, cur.ID),
		func(r pgx.CollectableRow) (BundleProfitRow, error) {
			var x BundleProfitRow
			var gross, returned dec.Decimal
			var cComp, cPack, mComp, mPack, mLabor *dec.Decimal
			if err := r.Scan(&x.ItemID, &x.Code, &x.Name, &x.ItemType, &x.Qty, &x.Revenue, &gross, &returned,
				&cComp, &cPack, &mComp, &mPack, &mLabor); err != nil {
				return x, err
			}
			x.Cost = gross.Sub(returned)
			x.Profit = x.Revenue.Sub(x.Cost)
			x.MarginPct = marginOf(x.Profit, x.Revenue)
			// Split the net cost in the proportions of the gross split.
			var comp, pack, total dec.Decimal
			switch {
			case cComp != nil: // combo: components recorded on the sale
				comp, pack, total = *cComp, *cPack, gross
			case mComp != nil: // kit: the mix of its assemblies
				comp, pack, total = *mComp, *mPack, mComp.Add(*mPack).Add(*mLabor)
				x.Estimated = true
			default: // a kit never assembled here (opening stock): all components
				comp, total = x.Cost, x.Cost
				x.Estimated = x.ItemType == "kit"
			}
			if total.IsZero() {
				x.ComponentCost = x.Cost
			} else {
				x.ComponentCost = dec.Money(dec.Div(x.Cost.Mul(comp), total))
				x.Packing = dec.Money(dec.Div(x.Cost.Mul(pack), total))
			}
			x.Labor = x.Cost.Sub(x.ComponentCost).Sub(x.Packing)
			return x, nil
		},
		func(x BundleProfitRow) any { return amountCursor{A: x.Revenue, ID: x.ItemID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t ProfitTotals
			err := tx.QueryRow(ctx, bundleCTE+`
				SELECT count(*), coalesce(sum(g.revenue), 0), coalesce(sum(g.cost - g.returned_cost), 0) FROM g`, base...).
				Scan(&t.Rows, &t.Revenue, &t.Cost)
			t.Profit = t.Revenue.Sub(t.Cost)
			t.MarginPct = marginOf(t.Profit, t.Revenue)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Profit by vendor

// VendorProfitRow is the profit on goods bought from one vendor. A sale of a single lot goes to the
// lot's vendor (exact); any other sale goes to the vendor the item was last bought from by the end
// of the range (estimated). EstimatedRevenue is the part of Revenue attributed that way.
type VendorProfitRow struct {
	VendorID         *uuid.UUID   `json:"vendor_id"`
	Code             *string      `json:"code"`
	Name             string       `json:"name"`
	Qty              dec.Decimal  `json:"qty"`
	Revenue          dec.Decimal  `json:"revenue"`
	Cost             dec.Decimal  `json:"cost"`
	Profit           dec.Decimal  `json:"profit"`
	MarginPct        *dec.Decimal `json:"margin_pct"`
	EstimatedRevenue dec.Decimal  `json:"estimated_revenue"`
	Estimated        bool         `json:"estimated"`

	key uuid.UUID
}

// VendorProfitTotals add the estimated share.
type VendorProfitTotals struct {
	ProfitTotals
	EstimatedRevenue dec.Decimal `json:"estimated_revenue"`
}

// vendorCTE: $4 vendor. a attributes each (item, lot) group of lines to a vendor.
const vendorCTE = `
	WITH l AS (
		SELECT l.item_id, l.lot_id, sum(l.qty - l.returned_qty) AS qty, sum(l.line_total - l.returned_amount) AS revenue,
		       sum(l.cost_total - l.returned_cost) AS cost` + soldLines + `
		GROUP BY l.item_id, l.lot_id),
	a AS (
		SELECT l.qty, l.revenue, l.cost, lo.vendor_id AS lot_vendor,
		       CASE WHEN lo.vendor_id IS NULL THEN (
		           SELECT m.party_id FROM inventory.stock_moves m
		           WHERE m.company_id = $1 AND m.item_id = l.item_id AND m.move_type = 'purchase' AND m.move_date <= $3 AND m.party_id IS NOT NULL
		           ORDER BY m.move_date DESC, m.seq DESC LIMIT 1) END AS last_vendor
		FROM l LEFT JOIN inventory.lots lo ON lo.id = l.lot_id),
	g AS (
		SELECT coalesce(a.lot_vendor, a.last_vendor, '00000000-0000-0000-0000-000000000000'::uuid) AS k,
		       sum(a.qty) AS qty, sum(a.revenue) AS revenue, sum(a.cost) AS cost,
		       coalesce(sum(a.revenue) FILTER (WHERE a.lot_vendor IS NULL), 0) AS est
		FROM a
		WHERE $4::uuid IS NULL OR coalesce(a.lot_vendor, a.last_vendor) = $4
		GROUP BY 1)`

const vendorProfitSQL = vendorCTE + `
	SELECT g.k, p.code, coalesce(p.name, 'Unknown vendor'), g.qty, g.revenue, g.cost, g.est
	FROM g LEFT JOIN core.parties p ON p.id = g.k
	WHERE NOT $6 OR (g.revenue, g.k) < ($7, $8)
	ORDER BY g.revenue DESC, g.k DESC
	LIMIT $9`

// ProfitByVendor lists profit by the vendor the goods came from, largest revenue first.
func (s *Service) ProfitByVendor(ctx context.Context, f ProfitFilter, pg PageReq) (Page[VendorProfitRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[VendorProfitRow]{}, err
	}
	var cur amountCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[VendorProfitRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.VendorID), scopeWarehouses(ctx)}
	return listQuery(ctx, s, pg, vendorProfitSQL, append(append([]any{}, base...), after, cur.A, cur.ID),
		func(r pgx.CollectableRow) (VendorProfitRow, error) {
			var x VendorProfitRow
			if err := r.Scan(&x.key, &x.Code, &x.Name, &x.Qty, &x.Revenue, &x.Cost, &x.EstimatedRevenue); err != nil {
				return x, err
			}
			if x.key != uuid.Nil {
				k := x.key
				x.VendorID = &k
			}
			x.Profit = x.Revenue.Sub(x.Cost)
			x.MarginPct, x.Estimated = marginOf(x.Profit, x.Revenue), !x.EstimatedRevenue.IsZero()
			return x, nil
		},
		func(x VendorProfitRow) any { return amountCursor{A: x.Revenue, ID: x.key} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t VendorProfitTotals
			err := tx.QueryRow(ctx, vendorCTE+`
				SELECT count(*), coalesce(sum(g.revenue), 0), coalesce(sum(g.cost), 0), coalesce(sum(g.est), 0) FROM g`, base...).
				Scan(&t.Rows, &t.Revenue, &t.Cost, &t.EstimatedRevenue)
			t.Profit = t.Revenue.Sub(t.Cost)
			t.MarginPct = marginOf(t.Profit, t.Revenue)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Profit by salesperson

// SalespersonProfitRow is one salesperson's sales, profit and commission (accrued or paid, not
// reversed) over the range. NetProfit is profit after commission.
type SalespersonProfitRow struct {
	SalespersonID *uuid.UUID   `json:"salesperson_id"`
	Name          string       `json:"name"`
	Qty           dec.Decimal  `json:"qty"`
	Revenue       dec.Decimal  `json:"revenue"`
	Cost          dec.Decimal  `json:"cost"`
	Profit        dec.Decimal  `json:"profit"`
	MarginPct     *dec.Decimal `json:"margin_pct"`
	Commission    dec.Decimal  `json:"commission"`
	NetProfit     dec.Decimal  `json:"net_profit"`

	key uuid.UUID
}

// SalespersonProfitTotals add commission.
type SalespersonProfitTotals struct {
	ProfitTotals
	Commission dec.Decimal `json:"commission"`
	NetProfit  dec.Decimal `json:"net_profit"`
}

// salespersonCTE: $4 salesperson, $5 branches in scope.
const salespersonCTE = `
	WITH s AS (
		SELECT d.salesperson_id AS k, sum(d.qty) AS qty, sum(d.revenue) AS revenue, sum(d.cost) AS cost, sum(d.profit) AS profit
		FROM sales.daily_sales_summary d
		WHERE d.company_id = $1 AND d.sale_date >= $2 AND d.sale_date <= $3 AND ($5::uuid[] IS NULL OR d.branch_id = ANY($5))
		GROUP BY 1),
	c AS (
		SELECT c.salesperson_id AS k, sum(c.amount) AS commission
		FROM sales.commissions c
		WHERE c.company_id = $1 AND c.doc_date >= $2 AND c.doc_date <= $3 AND c.status <> 'reversed'
		GROUP BY 1),
	g AS (
		SELECT coalesce(s.k, c.k) AS k, coalesce(s.qty, 0) AS qty, coalesce(s.revenue, 0) AS revenue, coalesce(s.cost, 0) AS cost,
		       coalesce(s.profit, 0) AS profit, coalesce(c.commission, 0) AS commission
		FROM s FULL JOIN c ON c.k = s.k
		WHERE $4::uuid IS NULL OR coalesce(s.k, c.k) = $4)`

const salespersonSQL = salespersonCTE + `
	SELECT g.k, CASE WHEN g.k = '00000000-0000-0000-0000-000000000000'::uuid THEN 'Unassigned' ELSE coalesce(u.full_name, '?') END,
	       g.qty, g.revenue, g.cost, g.profit, g.commission
	FROM g LEFT JOIN core.users u ON u.id = g.k
	WHERE NOT $6 OR (g.revenue, g.k) < ($7, $8)
	ORDER BY g.revenue DESC, g.k DESC
	LIMIT $9`

// ProfitBySalesperson lists salespeople with profit and commission, largest revenue first.
func (s *Service) ProfitBySalesperson(ctx context.Context, f ProfitFilter, pg PageReq) (Page[SalespersonProfitRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[SalespersonProfitRow]{}, err
	}
	var cur amountCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[SalespersonProfitRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.SalespersonID), scopeBranches(ctx)}
	return listQuery(ctx, s, pg, salespersonSQL, append(append([]any{}, base...), after, cur.A, cur.ID),
		func(r pgx.CollectableRow) (SalespersonProfitRow, error) {
			var x SalespersonProfitRow
			if err := r.Scan(&x.key, &x.Name, &x.Qty, &x.Revenue, &x.Cost, &x.Profit, &x.Commission); err != nil {
				return x, err
			}
			if x.key != uuid.Nil {
				k := x.key
				x.SalespersonID = &k
			}
			x.MarginPct, x.NetProfit = marginOf(x.Profit, x.Revenue), x.Profit.Sub(x.Commission)
			return x, nil
		},
		func(x SalespersonProfitRow) any { return amountCursor{A: x.Revenue, ID: x.key} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t SalespersonProfitTotals
			err := tx.QueryRow(ctx, salespersonCTE+`
				SELECT count(*), coalesce(sum(g.revenue), 0), coalesce(sum(g.cost), 0), coalesce(sum(g.profit), 0), coalesce(sum(g.commission), 0)
				FROM g`, base...).Scan(&t.Rows, &t.Revenue, &t.Cost, &t.Profit, &t.Commission)
			t.MarginPct, t.NetProfit = marginOf(t.Profit, t.Revenue), t.Profit.Sub(t.Commission)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Profit trend

// TrendRow is one month: sales, cost of sales and gross profit from the sales summary; expenses
// (expense accounts other than cost of sales) and net profit (income − expenses) from the ledger.
type TrendRow struct {
	Month       string       `json:"month"`
	Revenue     dec.Decimal  `json:"revenue"`
	Cost        dec.Decimal  `json:"cost"`
	GrossProfit dec.Decimal  `json:"gross_profit"`
	MarginPct   *dec.Decimal `json:"margin_pct"`
	Expenses    dec.Decimal  `json:"expenses"`
	NetProfit   dec.Decimal  `json:"net_profit"`
	NetPct      *dec.Decimal `json:"net_pct"`

	start time.Time
}

// TrendTotals sum the months.
type TrendTotals struct {
	Revenue     dec.Decimal  `json:"revenue"`
	Cost        dec.Decimal  `json:"cost"`
	GrossProfit dec.Decimal  `json:"gross_profit"`
	Expenses    dec.Decimal  `json:"expenses"`
	NetProfit   dec.Decimal  `json:"net_profit"`
	MarginPct   *dec.Decimal `json:"margin_pct"`
}

// trendCTE covers whole months [$2, $3]; $4 branches in scope.
const trendCTE = `
	WITH m AS (SELECT ms::date AS ms FROM generate_series($2::date, $3::date, interval '1 month') AS ms),
	s AS (
		SELECT date_trunc('month', d.sale_date)::date AS ms, sum(d.revenue) AS revenue, sum(d.cost) AS cost, sum(d.profit) AS profit
		FROM sales.daily_sales_summary d
		WHERE d.company_id = $1 AND d.sale_date >= $2 AND d.sale_date <= $3 AND ($4::uuid[] IS NULL OR d.branch_id = ANY($4))
		GROUP BY 1),
	gl AS (
		SELECT b.period_start AS ms,
		       coalesce(sum(b.debit - b.credit) FILTER (WHERE a.type = 'expense' AND a.subtype <> 'cogs'), 0) AS expenses,
		       coalesce(sum(b.credit - b.debit) FILTER (WHERE a.type IN ('income', 'expense')), 0) AS net
		FROM acct.gl_period_balances b JOIN acct.accounts a ON a.id = b.account_id
		WHERE b.company_id = $1 AND b.period_start >= $2 AND b.period_start <= $3 AND ($4::uuid[] IS NULL OR b.branch_id = ANY($4))
		GROUP BY 1),
	t AS (
		SELECT m.ms, coalesce(s.revenue, 0) AS revenue, coalesce(s.cost, 0) AS cost, coalesce(s.profit, 0) AS profit,
		       coalesce(gl.expenses, 0) AS expenses, coalesce(gl.net, 0) AS net
		FROM m LEFT JOIN s ON s.ms = m.ms LEFT JOIN gl ON gl.ms = m.ms)`

const trendSQL = trendCTE + `
	SELECT t.ms, t.revenue, t.cost, t.profit, t.expenses, t.net FROM t
	WHERE NOT $5 OR t.ms > $6
	ORDER BY t.ms
	LIMIT $7`

// ProfitTrend lists profit month by month. The range is widened to whole months.
func (s *Service) ProfitTrend(ctx context.Context, f ProfitFilter, pg PageReq) (Page[TrendRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[TrendRow]{}, err
	}
	from, to := monthStart(f.Range.From), monthStart(f.Range.To).AddDate(0, 1, -1)
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[TrendRow]{}, err
	}
	base := []any{co, from, to, scopeBranches(ctx)}
	return listQuery(ctx, s, pg, trendSQL, append(append([]any{}, base...), after, cur.D),
		func(r pgx.CollectableRow) (TrendRow, error) {
			var x TrendRow
			if err := r.Scan(&x.start, &x.Revenue, &x.Cost, &x.GrossProfit, &x.Expenses, &x.NetProfit); err != nil {
				return x, err
			}
			x.Month, x.MarginPct, x.NetPct = x.start.Format("2006-01"), marginOf(x.GrossProfit, x.Revenue), marginOf(x.NetProfit, x.Revenue)
			return x, nil
		},
		func(x TrendRow) any { return dateCursor{D: x.start} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t TrendTotals
			err := tx.QueryRow(ctx, trendCTE+`
				SELECT coalesce(sum(t.revenue), 0), coalesce(sum(t.cost), 0), coalesce(sum(t.profit), 0), coalesce(sum(t.expenses), 0),
				       coalesce(sum(t.net), 0) FROM t`, base...).Scan(&t.Revenue, &t.Cost, &t.GrossProfit, &t.Expenses, &t.NetProfit)
			t.MarginPct = marginOf(t.GrossProfit, t.Revenue)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Loss report

// Loss sources.
const (
	LossStock      = "stock"      // stock adjusted out or written off as waste
	LossProduction = "production" // production charges written off to loss
	LossSale       = "sale"       // sale lines below cost
	LossBadDebt    = "bad_debt"   // receivables written off
)

// LossRow is one loss: a stock move, a written-off production charge, a sale line below cost or a
// bad-debt journal line. Amount is positive for a loss (reversals are negative).
type LossRow struct {
	Date       string      `json:"date"`
	Source     string      `json:"source"`
	Kind       string      `json:"kind"`
	SourceType string      `json:"source_type"`
	SourceID   uuid.UUID   `json:"source_id"`
	DocNo      string      `json:"doc_no"`
	ItemID     *uuid.UUID  `json:"item_id"`
	Item       *string     `json:"item"`
	Party      *string     `json:"party"`
	Reason     string      `json:"reason"`
	Amount     dec.Decimal `json:"amount"`

	date time.Time
	key  string
}

// LossTotals sum the losses by source.
type LossTotals struct {
	Rows       int64       `json:"rows"`
	Stock      dec.Decimal `json:"stock"`
	Production dec.Decimal `json:"production"`
	Sale       dec.Decimal `json:"sale"`
	BadDebt    dec.Decimal `json:"bad_debt"`
	Total      dec.Decimal `json:"total"`
}

// lossCursor is the keyset (date, source, row key) of the loss report.
type lossCursor struct {
	D time.Time `json:"d"`
	S string    `json:"s"`
	K string    `json:"k"`
}

// lossUnion is the four sources: $1 company, $2 from, $3 to, $4 warehouses in scope (bad debts
// are left out when the caller sees only some warehouses), $5 source (” for all).
const lossUnion = `
	WITH x AS (
		SELECT m.move_date AS d, 'stock' AS src, m.move_type AS kind, m.source_type, m.source_id, ` + docNoExpr + ` AS doc_no,
		       m.item_id, i.name AS item, pa.name AS party, coalesce(rc.name, replace(m.move_type, '_', ' ')) AS reason,
		       -m.value AS amount, m.id::text AS k
		FROM inventory.stock_moves m
		JOIN inventory.items i ON i.id = m.item_id` + docJoins + `
		WHERE m.company_id = $1 AND m.move_date >= $2 AND m.move_date <= $3 AND m.move_type IN ('adjust_out', 'waste')
		  AND ($4::uuid[] IS NULL OR m.warehouse_id = ANY($4)) AND $5::text IN ('', 'stock')
		UNION ALL
		SELECT t.doc_date, 'production', c.charge_type, 'mfg.transformation', t.id, t.doc_no,
		       NULL::uuid, NULL::text, NULL::text, coalesce(c.description, replace(c.charge_type, '_', ' ')), c.amount, c.id::text
		FROM mfg.transformation_charges c
		JOIN mfg.transformations t ON t.id = c.transformation_id
		WHERE t.company_id = $1 AND t.doc_date >= $2 AND t.doc_date <= $3 AND t.status = 'posted' AND c.to_loss AND c.amount <> 0
		  AND ($4::uuid[] IS NULL OR t.warehouse_id = ANY($4)) AND $5 IN ('', 'production')
		UNION ALL
		SELECT l.doc_date, 'sale', 'below_cost', 'sales.invoice', v.id, v.doc_no,
		       l.item_id, i.name, p.name, 'Sold below cost', -(l.profit + coalesce(l.deal_share, 0)), l.id::text
		FROM sales.invoice_lines l
		JOIN sales.invoices v ON v.id = l.invoice_id AND v.doc_date = l.doc_date
		JOIN inventory.items i ON i.id = l.item_id
		LEFT JOIN core.parties p ON p.id = v.customer_id
		WHERE l.company_id = $1 AND l.doc_date >= $2 AND l.doc_date <= $3 AND v.status = 'posted' AND l.profit + coalesce(l.deal_share, 0) < 0
		  AND ($4::uuid[] IS NULL OR v.warehouse_id = ANY($4)) AND $5 IN ('', 'sale')
		UNION ALL
		SELECT jl.doc_date, 'bad_debt', j.kind, j.source_type, j.source_id, j.doc_no,
		       NULL::uuid, NULL::text, p.name, coalesce(jl.memo, j.memo, 'Bad debt'), jl.debit - jl.credit, jl.id::text
		FROM acct.journal_lines jl
		JOIN acct.journals j ON j.id = jl.journal_id
		LEFT JOIN core.parties p ON p.id = jl.party_id
		WHERE jl.company_id = $1 AND jl.doc_date >= $2 AND jl.doc_date <= $3
		  AND jl.account_id IN (SELECT r.account_id FROM acct.account_roles r WHERE r.company_id = $1 AND r.role = 'bad_debt')
		  AND $4::uuid[] IS NULL AND $5 IN ('', 'bad_debt'))`

const lossSQL = lossUnion + `
	SELECT x.d, x.src, x.kind, x.source_type, x.source_id, x.doc_no, x.item_id, x.item, x.party, x.reason, x.amount, x.k
	FROM x
	WHERE NOT $6 OR (x.d, x.src, x.k) > ($7, $8, $9)
	ORDER BY x.d, x.src, x.k
	LIMIT $10`

// Losses lists every loss of the range by date (inventory.cost.view as well).
func (s *Service) Losses(ctx context.Context, f ProfitFilter, source string, pg PageReq) (Page[LossRow], error) {
	switch source {
	case "", LossStock, LossProduction, LossSale, LossBadDebt:
	default:
		return Page[LossRow]{}, apperr.Validation("invalid_query", "Source must be stock, production, sale or bad_debt.")
	}
	co, err := f.prepare(ctx, PermCostView)
	if err != nil {
		return Page[LossRow]{}, err
	}
	var cur lossCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[LossRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, scopeWarehouses(ctx), source}
	return listQuery(ctx, s, pg, lossSQL, append(append([]any{}, base...), after, cur.D, cur.S, cur.K),
		func(r pgx.CollectableRow) (LossRow, error) {
			var x LossRow
			if err := r.Scan(&x.date, &x.Source, &x.Kind, &x.SourceType, &x.SourceID, &x.DocNo, &x.ItemID, &x.Item, &x.Party, &x.Reason,
				&x.Amount, &x.key); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			return x, nil
		},
		func(x LossRow) any { return lossCursor{D: x.date, S: x.Source, K: x.key} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t LossTotals
			err := tx.QueryRow(ctx, lossUnion+`
				SELECT count(*), coalesce(sum(x.amount) FILTER (WHERE x.src = 'stock'), 0), coalesce(sum(x.amount) FILTER (WHERE x.src = 'production'), 0),
				       coalesce(sum(x.amount) FILTER (WHERE x.src = 'sale'), 0), coalesce(sum(x.amount) FILTER (WHERE x.src = 'bad_debt'), 0)
				FROM x`, base...).Scan(&t.Rows, &t.Stock, &t.Production, &t.Sale, &t.BadDebt)
			t.Total = t.Stock.Add(t.Production).Add(t.Sale).Add(t.BadDebt)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Cost reconciliation

// ReconLine is one line of the stock cost reconciliation. Lines with InTotal add up to the closing
// stock value.
type ReconLine struct {
	Key     string      `json:"key"`
	Label   string      `json:"label"`
	Amount  dec.Decimal `json:"amount"`
	InTotal bool        `json:"in_total"`
}

// ReconTotals carry the closing value and, with every warehouse in scope, the check against the
// inventory accounts at the end of the range.
type ReconTotals struct {
	Opening dec.Decimal `json:"opening"`
	Closing dec.Decimal `json:"closing"`
	Checks  []Check     `json:"checks,omitempty"`
}

// reconMovesSQL rolls the stock ledger forward: $1 company, $2 from, $3 to, $4 warehouses.
const reconMovesSQL = `
	SELECT coalesce(sum(m.value) FILTER (WHERE m.move_date < $2), 0),
	       coalesce(sum(m.value) FILTER (WHERE m.move_date >= $2 AND (m.move_type IN ('purchase', 'purchase_return')
	                 OR (m.move_type = 'revalue' AND m.source_type LIKE 'purchase.%'))), 0),
	       coalesce(sum(m.value) FILTER (WHERE m.move_date >= $2 AND m.move_type = 'revalue' AND m.source_type = 'inventory.landed_cost'), 0),
	       coalesce(sum(m.value) FILTER (WHERE m.move_date >= $2 AND m.move_type IN ('produce', 'consume')), 0),
	       coalesce(sum(m.value) FILTER (WHERE m.move_date >= $2 AND m.move_type IN ('sale', 'sale_return')), 0),
	       coalesce(sum(m.value) FILTER (WHERE m.move_date >= $2 AND m.move_type IN ('adjust_out', 'waste', 'weight_variance')), 0),
	       coalesce(sum(m.value) FILTER (WHERE m.move_date >= $2 AND m.move_type = 'adjust_in'), 0),
	       coalesce(sum(m.value), 0)
	FROM inventory.stock_moves m
	WHERE m.company_id = $1 AND m.move_date <= $3 AND ($4::uuid[] IS NULL OR m.warehouse_id = ANY($4))`

// reconChargesSQL is what production added to stock value in the range (charges not written off).
const reconChargesSQL = `
	SELECT coalesce(sum(c.amount) FILTER (WHERE c.charge_type = 'labor'), 0), coalesce(sum(c.amount) FILTER (WHERE c.charge_type = 'packing'), 0),
	       coalesce(sum(c.amount) FILTER (WHERE c.charge_type = 'overhead'), 0)
	FROM mfg.transformation_charges c
	JOIN mfg.transformations t ON t.id = c.transformation_id
	WHERE t.company_id = $1 AND t.doc_date >= $2 AND t.doc_date <= $3 AND t.status = 'posted' AND NOT c.to_loss
	  AND ($4::uuid[] IS NULL OR t.warehouse_id = ANY($4))`

// CostReconciliation rolls stock value from the start to the end of the range: purchases, freight,
// labor, packing and overhead added in production, the rest of production (materials into work in
// progress, waste), cost of goods sold, losses, gains and other movements; then compares the
// closing value with the inventory accounts. One page.
func (s *Service) CostReconciliation(ctx context.Context, f ProfitFilter, pg PageReq) (Page[ReconLine], error) {
	co, err := f.prepare(ctx, PermCostView)
	if err != nil {
		return Page[ReconLine]{}, err
	}
	if pg.Cursor != "" {
		return Page[ReconLine]{Items: []ReconLine{}}, nil
	}
	whs := scopeWarehouses(ctx)
	var out Page[ReconLine]
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		var opening, purchases, freight, production, cogs, loss, gain, closing dec.Decimal
		if err := tx.QueryRow(ctx, reconMovesSQL, co, f.Range.From, f.Range.To, whs).
			Scan(&opening, &purchases, &freight, &production, &cogs, &loss, &gain, &closing); err != nil {
			return err
		}
		var labor, packing, overhead dec.Decimal
		if err := tx.QueryRow(ctx, reconChargesSQL, co, f.Range.From, f.Range.To, whs).Scan(&labor, &packing, &overhead); err != nil {
			return err
		}
		prodOther := production.Sub(labor).Sub(packing).Sub(overhead)
		other := closing.Sub(opening).Sub(purchases).Sub(freight).Sub(production).Sub(cogs).Sub(loss).Sub(gain)
		out.Items = []ReconLine{
			{"opening", "Opening stock value", opening, true},
			{"purchases", "Purchases less returns", purchases, true},
			{"freight", "Freight and landed costs", freight, true},
			{"labor", "Labor added in production", labor, true},
			{"packing", "Packing added in production", packing, true},
			{"overhead", "Overhead added in production", overhead, true},
			{"production_other", "Other production (materials into work in progress, waste, other charges)", prodOther, true},
			{"cogs", "Cost of goods sold less returns", cogs, true},
			{"loss", "Stock losses (adjustments out, waste)", loss, true},
			{"gain", "Stock gains (adjustments in)", gain, true},
			{"other", "Other movements (opening entries, revaluations)", other, true},
			{"closing", "Closing stock value", closing, false},
		}
		t := ReconTotals{Opening: opening, Closing: closing}
		if whs == nil {
			nets, err := glNet(ctx, tx, co, minDate, f.Range.To)
			if err != nil {
				return err
			}
			gl := dec.Zero
			for _, a := range nets {
				if a.hasRole("inventory") {
					gl = gl.Add(a.Net)
				}
			}
			c := newCheck("stock_value_equals_gl", "Closing stock value", closing, gl)
			out.Items = append(out.Items, ReconLine{"difference", "Difference from the inventory accounts", c.Difference, false})
			t.Checks = []Check{c}
		}
		out.Totals = t
		return nil
	})
	return out, err
}
