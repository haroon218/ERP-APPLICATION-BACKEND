package reports

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Role-based home dashboards (doc 15 §3, doc 16 GET /dashboards/{role}): the owner's is
// dashboard.go; these are the cashier's, the storekeeper's and the accountant's. Each shows only
// what that person needs, as tiles that drill into a report the caller may run with the same
// filter. They reuse the report permission of the role (reports.pos.view, reports.inventory.view,
// reports.acct.view), so the default roles see their own dashboard and nobody needs a new
// permission (ADR-0026).

// Tile is one figure of a role dashboard.
type Tile struct {
	Key   string      `json:"key"`
	Label string      `json:"label"`
	Kind  string      `json:"kind"` // count, money, pct
	Value dec.Decimal `json:"value"`
	// Note is the tile's second line, e.g. "2 late".
	Note string `json:"note,omitempty"`
	// Alert marks a figure that needs attention (late, short, overdue, a failed check).
	Alert bool `json:"alert,omitempty"`
	// Drill is the report the tile opens, with its filters; absent when the caller may not run it.
	Drill *Drill `json:"drill,omitempty"`
}

// drillIf is a drill to report with params, or nil when the caller may not run that report.
func drillIf(ctx context.Context, report string, params map[string]string) *Drill {
	r, ok := catalog[report]
	if !ok || !can(ctx, r.Permission) {
		return nil
	}
	return &Drill{Report: report, Params: params}
}

func countTile(key, label string, n int64) Tile {
	return Tile{Key: key, Label: label, Kind: "count", Value: dec.I(n)}
}

func moneyTile(key, label string, v dec.Decimal) Tile {
	return Tile{Key: key, Label: label, Kind: "money", Value: v}
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.FormatInt(n, 10) + " " + many
}

// dashboardDate reads ?date= (default today).
func dashboardDate(p Params, key string) (time.Time, error) {
	d, err := p.date(key)
	if err != nil {
		return d, err
	}
	return asOfOrToday(d), nil
}

// ---------------------------------------------------------------------------------------------
// Cashier

// CashierDashboard is the cashier's day: the X report of their open shift and their own sales,
// returns, voids and held carts of the day.
type CashierDashboard struct {
	Role string `json:"role"`
	Date string `json:"date"`
	// Shift is the X report of the caller's open shift; null when they have none open.
	Shift *pos.Report `json:"shift"`
	Tiles []Tile      `json:"tiles"`
}

// CashierDashboardFor builds the caller's cashier dashboard for a day.
func (s *Service) CashierDashboardFor(ctx context.Context, date time.Time) (CashierDashboard, error) {
	out := CashierDashboard{Role: "cashier", Date: ymd(date), Tiles: []Tile{}}
	id, ok := tenancy.From(ctx)
	if !ok {
		return out, tenancy.ErrNoIdentity
	}
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return out, err
	}
	var receipts, returns, voids, held int64
	var sales, returned, voided dec.Decimal
	var shiftID *uuid.UUID
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT
			  (SELECT count(*) FROM sales.invoices v WHERE v.company_id = $1 AND v.doc_date = $2 AND v.created_by = $3 AND v.status = 'posted'),
			  (SELECT coalesce(sum(v.total), 0) FROM sales.invoices v WHERE v.company_id = $1 AND v.doc_date = $2 AND v.created_by = $3 AND v.status = 'posted'),
			  (SELECT count(*) FROM sales.sales_returns r WHERE r.company_id = $1 AND r.doc_date = $2 AND r.created_by = $3 AND r.status = 'posted'),
			  (SELECT coalesce(sum(r.total), 0) FROM sales.sales_returns r WHERE r.company_id = $1 AND r.doc_date = $2 AND r.created_by = $3 AND r.status = 'posted'),
			  (SELECT count(*) FROM sales.invoices v WHERE v.company_id = $1 AND v.doc_date = $2 AND v.cancelled_by = $3 AND v.status = 'cancelled'),
			  (SELECT coalesce(sum(v.total), 0) FROM sales.invoices v WHERE v.company_id = $1 AND v.doc_date = $2 AND v.cancelled_by = $3 AND v.status = 'cancelled'),
			  (SELECT count(*) FROM pos.held_carts h WHERE h.company_id = $1 AND h.created_by = $3 AND h.status = 'held'),
			  (SELECT sh.id FROM pos.shifts sh WHERE sh.company_id = $1 AND sh.opened_by = $3 AND sh.status = 'open' ORDER BY sh.opened_at DESC LIMIT 1)`,
			co, date, id.UserID).Scan(&receipts, &sales, &returns, &returned, &voids, &voided, &held, &shiftID)
	})
	if err != nil {
		return out, err
	}
	if shiftID != nil {
		x, err := pos.New(s.Pool).XReport(ctx, *shiftID)
		if err != nil {
			return out, err
		}
		out.Shift = &x
	}
	day := map[string]string{"from": ymd(date), "to": ymd(date), "user_id": id.UserID.String()}
	t := countTile("receipts", "Receipts today", receipts)
	t.Drill = drillIf(ctx, "pos.cashier_performance", day)
	out.Tiles = append(out.Tiles, t)
	t = moneyTile("sales", "Sales today", sales)
	t.Drill = drillIf(ctx, "pos.daily_summary", day)
	out.Tiles = append(out.Tiles, t)
	t = countTile("returns", "Returns today", returns)
	t.Note = returned.String()
	t.Drill = drillIf(ctx, "sales.returns", map[string]string{"from": ymd(date), "to": ymd(date)})
	out.Tiles = append(out.Tiles, t)
	t = countTile("voids", "Voids today", voids)
	t.Note, t.Alert = voided.String(), voids > 0
	t.Drill = drillIf(ctx, "pos.void_discount_audit", map[string]string{"from": ymd(date), "to": ymd(date), "user_id": id.UserID.String(), "action": "void"})
	out.Tiles = append(out.Tiles, t)
	out.Tiles = append(out.Tiles, countTile("held_carts", "Held carts", held))
	if out.Shift != nil {
		t = moneyTile("expected_cash", "Cash in drawer", out.Shift.ExpectedCash)
		t.Note = "Shift " + strconv.Itoa(out.Shift.ShiftNo) + " · " + out.Shift.TerminalCode
		t.Drill = &Drill{DocType: "pos.shift", DocID: out.Shift.ShiftID.String()}
		out.Tiles = append(out.Tiles, t)
	}
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Storekeeper

// WorkerTasks is one warehouse worker's task queue.
type WorkerTasks struct {
	UserID     uuid.UUID `json:"user_id"`
	Name       string    `json:"name"`
	Open       int64     `json:"open"`        // assigned, not started
	InProgress int64     `json:"in_progress"` // started
	DoneToday  int64     `json:"done_today"`
}

// StorekeeperDashboard is the warehouse dashboard of doc 08 §11: inbound, putaway, picking,
// dispatch, transfers, low and expiring stock, count accuracy and the task queue per worker.
type StorekeeperDashboard struct {
	Role        string        `json:"role"`
	Date        string        `json:"date"`
	WarehouseID *uuid.UUID    `json:"warehouse_id"`
	Tiles       []Tile        `json:"tiles"`
	Workers     []WorkerTasks `json:"workers"`
}

// $1 company, $2 date, $3 warehouse (or null), $4 warehouse scope (or null), $5 start of the day (UTC).
const storekeeperSQL = `
SELECT
  (SELECT count(*) FROM purchase.grns g WHERE g.company_id = $1 AND g.doc_date = $2 AND g.status NOT IN ('draft', 'cancelled')
     AND ($3::uuid IS NULL OR g.warehouse_id = $3) AND ($4::uuid[] IS NULL OR g.warehouse_id = ANY($4))),
  (SELECT count(*) FROM purchase.purchase_orders o JOIN purchase.purchase_order_lines l ON l.purchase_order_id = o.id
   WHERE o.company_id = $1 AND o.status IN ('approved', 'partially_received') AND l.qty > l.qty_received
     AND ($3::uuid IS NULL OR o.warehouse_id = $3) AND ($4::uuid[] IS NULL OR o.warehouse_id = ANY($4))),
  (SELECT count(*) FROM purchase.purchase_orders o JOIN purchase.purchase_order_lines l ON l.purchase_order_id = o.id
   WHERE o.company_id = $1 AND o.status IN ('approved', 'partially_received') AND l.qty > l.qty_received
     AND coalesce(l.expected_date, o.expected_date) < $2
     AND ($3::uuid IS NULL OR o.warehouse_id = $3) AND ($4::uuid[] IS NULL OR o.warehouse_id = ANY($4))),
  (SELECT count(*) FROM wms.tasks t WHERE t.company_id = $1 AND t.task_type = 'putaway' AND t.status IN ('open', 'assigned', 'in_progress')
     AND ($3::uuid IS NULL OR t.warehouse_id = $3) AND ($4::uuid[] IS NULL OR t.warehouse_id = ANY($4))),
  (SELECT count(*) FROM wms.tasks t WHERE t.company_id = $1 AND t.task_type = 'pick' AND t.status IN ('open', 'assigned', 'in_progress')
     AND ($3::uuid IS NULL OR t.warehouse_id = $3) AND ($4::uuid[] IS NULL OR t.warehouse_id = ANY($4))),
  (SELECT count(*) FROM wms.tasks t WHERE t.company_id = $1 AND t.task_type = 'pick' AND t.status = 'short'
     AND t.done_at >= $5::timestamptz AND t.done_at < $5::timestamptz + interval '1 day'
     AND ($3::uuid IS NULL OR t.warehouse_id = $3) AND ($4::uuid[] IS NULL OR t.warehouse_id = ANY($4))),
  (SELECT count(DISTINCT (k.source_type, k.source_id)) FROM wms.packages k WHERE k.company_id = $1 AND k.status = 'packed'
     AND ($3::uuid IS NULL OR k.warehouse_id = $3) AND ($4::uuid[] IS NULL OR k.warehouse_id = ANY($4))),
  (SELECT count(*) FROM inventory.transfers tr WHERE tr.company_id = $1 AND tr.status IN ('shipped', 'partially_received')
     AND ($3::uuid IS NULL OR tr.to_warehouse_id = $3) AND ($4::uuid[] IS NULL OR tr.to_warehouse_id = ANY($4))),
  (SELECT count(*) FROM (
     SELECT b.item_id FROM inventory.stock_balances b JOIN inventory.items i ON i.id = b.item_id
     WHERE b.company_id = $1 AND i.reorder_level IS NOT NULL
       AND ($3::uuid IS NULL OR b.warehouse_id = $3) AND ($4::uuid[] IS NULL OR b.warehouse_id = ANY($4))
     GROUP BY b.item_id, i.reorder_level HAVING sum(b.qty) < i.reorder_level) low),
  (SELECT count(DISTINCT b.lot_id) FROM inventory.stock_balances b JOIN inventory.lots lt ON lt.id = b.lot_id
     WHERE b.company_id = $1 AND b.qty > 0 AND lt.expiry_date IS NOT NULL AND lt.expiry_date <= $2::date + 30
       AND ($3::uuid IS NULL OR b.warehouse_id = $3) AND ($4::uuid[] IS NULL OR b.warehouse_id = ANY($4))),
  (SELECT count(*) FROM wms.counts c JOIN wms.count_lines cl ON cl.count_id = c.id
     WHERE c.company_id = $1 AND c.status <> 'cancelled' AND c.doc_date > $2::date - 30 AND c.doc_date <= $2 AND cl.variance IS NOT NULL
       AND ($3::uuid IS NULL OR c.warehouse_id = $3) AND ($4::uuid[] IS NULL OR c.warehouse_id = ANY($4))),
  (SELECT count(*) FROM wms.counts c JOIN wms.count_lines cl ON cl.count_id = c.id
     WHERE c.company_id = $1 AND c.status <> 'cancelled' AND c.doc_date > $2::date - 30 AND c.doc_date <= $2 AND cl.variance = 0
       AND ($3::uuid IS NULL OR c.warehouse_id = $3) AND ($4::uuid[] IS NULL OR c.warehouse_id = ANY($4)))`

// storekeeperWorkersSQL is the task queue per worker: open and started tasks by assignee, tasks
// finished on the day by who finished them. $1 company, $2 start of the day (UTC), $3 warehouse, $4 scope.
const storekeeperWorkersSQL = `
SELECT x.user_id, coalesce(u.full_name, ''), sum(x.open), sum(x.doing), sum(x.done)
FROM (
  SELECT t.assigned_to AS user_id, count(*) FILTER (WHERE t.status IN ('open', 'assigned')) AS open,
         count(*) FILTER (WHERE t.status = 'in_progress') AS doing, 0 AS done
  FROM wms.tasks t
  WHERE t.company_id = $1 AND t.assigned_to IS NOT NULL AND t.status IN ('open', 'assigned', 'in_progress')
    AND ($3::uuid IS NULL OR t.warehouse_id = $3) AND ($4::uuid[] IS NULL OR t.warehouse_id = ANY($4))
  GROUP BY t.assigned_to
  UNION ALL
  SELECT t.done_by, 0, 0, count(*)
  FROM wms.tasks t
  WHERE t.company_id = $1 AND t.done_by IS NOT NULL AND t.done_at >= $2::timestamptz AND t.done_at < $2::timestamptz + interval '1 day'
    AND ($3::uuid IS NULL OR t.warehouse_id = $3) AND ($4::uuid[] IS NULL OR t.warehouse_id = ANY($4))
  GROUP BY t.done_by) x
LEFT JOIN core.users u ON u.id = x.user_id
GROUP BY x.user_id, u.full_name
ORDER BY coalesce(u.full_name, ''), x.user_id
LIMIT 50`

// StorekeeperDashboardFor builds the warehouse dashboard for a day, of one warehouse or of every
// warehouse the caller may see.
func (s *Service) StorekeeperDashboardFor(ctx context.Context, date time.Time, warehouseID uuid.UUID) (StorekeeperDashboard, error) {
	out := StorekeeperDashboard{Role: "storekeeper", Date: ymd(date), WarehouseID: nullUUID(warehouseID), Tiles: []Tile{}, Workers: []WorkerTasks{}}
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return out, err
	}
	var grns, poLines, poLate, putaway, picks, short, dispatch, transfers, low, expiring, counted, exact int64
	// $5: the day starts at midnight UTC, the same clock as today(), whatever the session time zone.
	args := []any{co, date, nullUUID(warehouseID), scopeWarehouses(ctx), time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)}
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, storekeeperSQL, args...).Scan(&grns, &poLines, &poLate, &putaway, &picks, &short, &dispatch, &transfers,
			&low, &expiring, &counted, &exact); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, storekeeperWorkersSQL, args[0], args[4], args[2], args[3])
		if err != nil {
			return err
		}
		out.Workers, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (WorkerTasks, error) {
			var w WorkerTasks
			err := r.Scan(&w.UserID, &w.Name, &w.Open, &w.InProgress, &w.DoneToday)
			return w, err
		})
		if out.Workers == nil {
			out.Workers = []WorkerTasks{}
		}
		return err
	})
	if err != nil {
		return out, err
	}
	with := func(m map[string]string) map[string]string {
		if warehouseID != uuid.Nil {
			m["warehouse_id"] = warehouseID.String()
		}
		return m
	}
	onDay := func() map[string]string { return with(map[string]string{"from": ymd(date), "to": ymd(date)}) }

	t := countTile("receipts", "Goods received today", grns)
	t.Drill = drillIf(ctx, "wms.inbound_outbound", onDay())
	out.Tiles = append(out.Tiles, t)
	t = countTile("expected", "Order lines to receive", poLines)
	t.Note, t.Alert = plural(poLate, "late", "late"), poLate > 0
	t.Drill = drillIf(ctx, "purchase.pending_grn", map[string]string{"as_of": ymd(date)})
	out.Tiles = append(out.Tiles, t)
	t = countTile("putaway", "Putaway pending", putaway)
	t.Drill = drillIf(ctx, "wms.putaway_pending", with(map[string]string{}))
	out.Tiles = append(out.Tiles, t)
	t = countTile("to_pick", "Pick tasks open", picks)
	t.Note, t.Alert = plural(short, "short today", "short today"), short > 0
	t.Drill = drillIf(ctx, "wms.productivity", with(map[string]string{"from": ymd(date), "to": ymd(date), "task_type": "pick"}))
	out.Tiles = append(out.Tiles, t)
	t = countTile("to_dispatch", "Orders packed, not shipped", dispatch)
	t.Drill = drillIf(ctx, "wms.fulfillment_time", with(map[string]string{"from": ymd(date.AddDate(0, 0, -29)), "to": ymd(date)}))
	out.Tiles = append(out.Tiles, t)
	t = countTile("in_transit", "Transfers on the way in", transfers)
	t.Drill = drillIf(ctx, "inventory.transfers", map[string]string{"status": "shipped"})
	out.Tiles = append(out.Tiles, t)
	t = countTile("low_stock", "Items below reorder level", low)
	t.Alert = low > 0
	t.Drill = drillIf(ctx, "stock.on_hand", with(map[string]string{"below_reorder": "true"}))
	out.Tiles = append(out.Tiles, t)
	t = countTile("expiring", "Lots expiring in 30 days", expiring)
	t.Alert = expiring > 0
	t.Drill = drillIf(ctx, "stock.expiry", with(map[string]string{"as_of": ymd(date), "days": "30"}))
	out.Tiles = append(out.Tiles, t)
	t = Tile{Key: "count_accuracy", Label: "Count accuracy, last 30 days", Kind: "pct", Note: plural(counted, "line counted", "lines counted")}
	if p := pctOf(dec.I(exact), dec.I(counted)); p != nil {
		t.Value = *p
	}
	t.Drill = drillIf(ctx, "wms.count_variance", with(map[string]string{"from": ymd(date.AddDate(0, 0, -29)), "to": ymd(date)}))
	out.Tiles = append(out.Tiles, t)
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Accountant

// AccountantDashboard is the accountant's view: money, receivables and payables, the month's
// result and the reconciliation checks of doc 13 §4 (a failed one is an alert).
type AccountantDashboard struct {
	Role   string  `json:"role"`
	AsOf   string  `json:"as_of"`
	Tiles  []Tile  `json:"tiles"`
	Checks []Check `json:"checks"`
}

// AccountantDashboardFor builds the accountant's dashboard as of a date.
func (s *Service) AccountantDashboardFor(ctx context.Context, asOf time.Time) (AccountantDashboard, error) {
	out := AccountantDashboard{Role: "accountant", AsOf: ymd(asOf), Tiles: []Tile{}, Checks: []Check{}}
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return out, err
	}
	var cash, bank, ar, ap, netSales, netProfit, overdue, dueSoon dec.Decimal
	month := monthStart(asOf)
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		bal, err := glNet(ctx, tx, co, minDate, asOf)
		if err != nil {
			return err
		}
		for _, a := range bal {
			switch {
			case a.Type == "asset" && a.Subtype == "cash":
				cash = cash.Add(a.Net)
			case a.Type == "asset" && a.Subtype == "bank":
				bank = bank.Add(a.Net)
			}
			if a.hasRole(acct.RoleAR) {
				ar = ar.Add(a.Net)
			}
			if a.hasRole(acct.RoleAP) {
				ap = ap.Sub(a.Net)
			}
		}
		period, err := glNet(ctx, tx, co, month, asOf)
		if err != nil {
			return err
		}
		for _, a := range period {
			switch {
			case a.Type == "income" && (a.Subtype == "revenue" || a.Subtype == "revenue_contra"):
				netSales = netSales.Sub(a.Net)
				netProfit = netProfit.Sub(a.Net)
			case a.Type == "income":
				netProfit = netProfit.Sub(a.Net)
			case a.Type == "expense":
				netProfit = netProfit.Sub(a.Net)
			}
		}
		return tx.QueryRow(ctx, `
			SELECT coalesce(sum(o.open_amount) FILTER (WHERE o.side = 'ar' AND o.due_date < $2), 0),
			       coalesce(sum(o.open_amount) FILTER (WHERE o.side = 'ap' AND o.due_date <= $2::date + 7), 0)
			FROM acct.open_items o
			WHERE o.company_id = $1 AND o.side IN ('ar', 'ap') AND o.open_amount <> 0 AND o.doc_date <= $2`, co, asOf).Scan(&overdue, &dueSoon)
	})
	if err != nil {
		return out, err
	}
	asOfP := map[string]string{"as_of": ymd(asOf)}
	mtd := map[string]string{"from": ymd(month), "to": ymd(asOf)}
	add := func(t Tile, report string, params map[string]string) {
		t.Drill = drillIf(ctx, report, params)
		out.Tiles = append(out.Tiles, t)
	}
	add(moneyTile("cash", "Cash in hand", cash), "acct.cash_book", mtd)
	add(moneyTile("bank", "Bank balance", bank), "acct.cash_book", mtd)
	add(moneyTile("receivables", "Customers owe", ar), "acct.ar_aging", asOfP)
	t := moneyTile("overdue", "Overdue receivables", overdue)
	t.Alert = overdue.IsPositive()
	add(t, "credit.due_overdue", map[string]string{"as_of": ymd(asOf), "overdue_only": "true"})
	add(moneyTile("payables", "We owe vendors", ap), "acct.ap_aging", asOfP)
	t = moneyTile("payables_due", "Payables due in 7 days", dueSoon)
	add(t, "credit.vendor_payables", asOfP)
	add(moneyTile("net_sales", "Net sales this month", netSales), "acct.profit_and_loss", mtd)
	add(moneyTile("net_profit", "Net profit this month", netProfit), "acct.profit_and_loss", mtd)

	// The reconciliation checks, from the reports that answer them.
	for _, c := range []struct {
		report string
		params Params
	}{
		{"acct.trial_balance", Params{"as_of": ymd(asOf)}},
		{"acct.ar_aging", Params{"as_of": ymd(asOf)}},
		{"acct.ap_aging", Params{"as_of": ymd(asOf)}},
		{"stock.valuation", Params{"as_of": ymd(asOf)}},
	} {
		checks, err := s.reportChecks(ctx, c.report, c.params)
		if err != nil {
			return out, err
		}
		out.Checks = append(out.Checks, checks...)
	}
	failed := int64(0)
	for _, c := range out.Checks {
		if !c.OK {
			failed++
		}
	}
	t = countTile("checks_failed", "Reconciliation checks failing", failed)
	t.Note, t.Alert = plural(int64(len(out.Checks)), "check run", "checks run"), failed > 0
	out.Tiles = append(out.Tiles, t)
	return out, nil
}

// totaler is a page that can hand over its totals (every Page[T]).
type totaler interface{ totalsOf() any }

func (pg Page[T]) totalsOf() any { return pg.Totals }

// reportChecks runs the first page of a catalog report (one row) for its reconciliation checks.
// The dashboard's own permission covers it: the checks are figures, not the report's rows.
func (s *Service) reportChecks(ctx context.Context, id string, p Params) ([]Check, error) {
	r, err := lookup(id)
	if err != nil {
		return nil, err
	}
	pg, err := r.json(ctx, s, p, PageReq{Limit: 1})
	if err != nil {
		return nil, err
	}
	t, ok := pg.(totaler)
	if !ok {
		return nil, nil
	}
	return s.checksOf(ctx, id, p, t.totalsOf())
}

// ---- HTTP ----

func (s *Service) handleCashierDashboard(w http.ResponseWriter, r *http.Request) {
	date, err := dashboardDate(ParamsFrom(r.URL.Query()), "date")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.CashierDashboardFor(r.Context(), date)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleStorekeeperDashboard(w http.ResponseWriter, r *http.Request) {
	p := ParamsFrom(r.URL.Query())
	date, err := dashboardDate(p, "date")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	wh, err := p.uuid("warehouse_id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if sc := scopeWarehouses(r.Context()); wh != uuid.Nil && sc != nil && !containsUUID(sc, wh) {
		httpx.Error(w, r, apperr.Forbidden("forbidden", "You do not have access to this warehouse."))
		return
	}
	out, err := s.StorekeeperDashboardFor(r.Context(), date, wh)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (s *Service) handleAccountantDashboard(w http.ResponseWriter, r *http.Request) {
	asOf, err := dashboardDate(ParamsFrom(r.URL.Query()), "as_of")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	out, err := s.AccountantDashboardFor(r.Context(), asOf)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}
