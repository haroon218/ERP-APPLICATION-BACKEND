package reports

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Consolidated reports (doc 13 acct.consolidated and exec.consolidated) run one report over several
// companies of the tenant and show one column per company plus a total.
//
// Every company is read in its own transaction under an identity built for that company: the
// caller's permissions and branch/warehouse scope in that company (auth.Service.Resolve), exactly
// as if they had switched to it. A company the caller cannot open, or where they lack the report's
// permission, is left out (or refused, when it was asked for by id). Amounts are added as they are:
// all companies must share one base currency, and inter-company balances are not eliminated
// (ADR-0019).

// PermConsolidated is needed (in the active company) to open a consolidated report.
const PermConsolidated = "reports.consolidated.view"

// maxConsolidatedCompanies bounds one consolidated run.
const maxConsolidatedCompanies = 50

// ConsolidatedCompany is one column of a consolidated report.
type ConsolidatedCompany struct {
	ID       uuid.UUID `json:"id"`
	Code     string    `json:"code"`
	Name     string    `json:"name"`
	Currency string    `json:"currency"`
}

// ConsolidatedRow is one line: a value per company (in Companies order) and the total. A value is
// null when the caller may not see it in that company (cost without inventory.cost.view, profit
// without sales.profit.view); the total is then null too.
type ConsolidatedRow struct {
	Key     string         `json:"key"`
	Label   string         `json:"label"`
	Section string         `json:"section,omitempty"`
	Values  []*dec.Decimal `json:"values"`
	Total   *dec.Decimal   `json:"total"`
}

// Consolidated is a consolidated report.
type Consolidated struct {
	Report    string                `json:"report"`
	From      string                `json:"from,omitempty"`
	To        string                `json:"to"`
	Currency  string                `json:"currency"`
	Companies []ConsolidatedCompany `json:"companies"`
	Rows      []ConsolidatedRow     `json:"rows"`
	Checks    []Check               `json:"checks,omitempty"`
}

// companyRun is one company of a consolidated run with the identity to read it under.
type companyRun struct {
	ConsolidatedCompany
	ctx context.Context
}

func (c companyRun) can(perm string) bool { return can(c.ctx, perm) }

// consolidatedCompanies returns the companies to report on: the requested ones (all must be
// visible) or every company of the tenant the caller may open with all the need permissions.
func (s *Service) consolidatedCompanies(ctx context.Context, requested []uuid.UUID, need ...string) ([]companyRun, error) {
	who, ok := tenancy.From(ctx)
	if !ok {
		return nil, tenancy.ErrNoIdentity
	}
	if !can(ctx, PermConsolidated) {
		return nil, apperr.Forbidden("forbidden", "You do not have permission %s.", PermConsolidated)
	}
	if len(requested) > maxConsolidatedCompanies {
		return nil, apperr.Validation("too_many_companies", "At most %d companies at once.", maxConsolidatedCompanies)
	}
	var all []ConsolidatedCompany
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: who.TenantID, UserID: who.UserID, Permissions: who.Permissions})
	err := s.read(tctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, code, name, base_currency FROM core.companies WHERE deleted_at IS NULL ORDER BY code, id LIMIT 1000`)
		if err != nil {
			return err
		}
		all, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ConsolidatedCompany, error) {
			var c ConsolidatedCompany
			err := r.Scan(&c.ID, &c.Code, &c.Name, &c.Currency)
			c.Currency = strings.TrimSpace(c.Currency)
			return c, err
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	want := map[uuid.UUID]bool{}
	for _, id := range requested {
		want[id] = true
	}
	found := 0
	var authz *auth.Service
	if who.Permissions != nil {
		c := s.Cache
		if c == nil {
			c = cache.NewMemory(64)
		}
		authz = &auth.Service{Pool: s.Pool, Cache: c}
	}
	var out []companyRun
	for _, c := range all {
		if len(want) > 0 && !want[c.ID] {
			continue
		}
		found++
		run := companyRun{ConsolidatedCompany: c}
		if authz == nil {
			// Trusted in-process caller: every company, unrestricted scope.
			run.ctx = tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: who.TenantID, CompanyID: c.ID, UserID: who.UserID})
		} else {
			az, err := authz.Resolve(ctx, who.TenantID, who.UserID, c.ID)
			if err != nil {
				return nil, err
			}
			allowed := az.Active && az.HasAccess
			cctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: who.TenantID, CompanyID: c.ID, UserID: who.UserID, Permissions: az.Permissions})
			for _, p := range need {
				allowed = allowed && can(cctx, p)
			}
			if !allowed {
				if len(want) > 0 {
					return nil, apperr.Forbidden("forbidden", "You cannot see company %s in this report.", c.Code)
				}
				continue
			}
			run.ctx = auth.WithScope(cctx, az.Scope)
		}
		out = append(out, run)
		if len(out) > maxConsolidatedCompanies {
			return nil, apperr.Validation("too_many_companies", "You can see more than %d companies; choose them with ?companies=.", maxConsolidatedCompanies)
		}
	}
	if found < len(want) {
		return nil, apperr.NotFound("A requested company")
	}
	if len(out) == 0 {
		return nil, apperr.Forbidden("forbidden", "There is no company you may see in this report.")
	}
	for _, c := range out[1:] {
		if c.Currency != out[0].Currency {
			return nil, apperr.Validation("mixed_currencies", "Companies %s (%s) and %s (%s) keep their books in different currencies; consolidate companies of one currency.",
				out[0].Code, out[0].Currency, c.Code, c.Currency)
		}
	}
	return out, nil
}

// matrix collects the rows of a consolidated report in insertion order.
type matrix struct {
	n     int
	order []string
	rows  map[string]*ConsolidatedRow
}

func newMatrix(n int) *matrix { return &matrix{n: n, rows: map[string]*ConsolidatedRow{}} }

func (m *matrix) row(key, label, section string) *ConsolidatedRow {
	r, ok := m.rows[key]
	if !ok {
		r = &ConsolidatedRow{Key: key, Label: label, Section: section, Values: make([]*dec.Decimal, m.n)}
		for i := range r.Values {
			z := dec.Zero
			r.Values[i] = &z
		}
		m.rows[key] = r
		m.order = append(m.order, key)
	}
	return r
}

// set puts v (nil = hidden) in column i.
func (m *matrix) set(key, label, section string, i int, v *dec.Decimal) {
	r := m.row(key, label, section)
	r.Values[i] = v
}

// add adds v to column i.
func (m *matrix) add(key, label, section string, i int, v dec.Decimal) {
	r := m.row(key, label, section)
	if r.Values[i] != nil {
		x := r.Values[i].Add(v)
		r.Values[i] = &x
	}
}

func (m *matrix) result() []ConsolidatedRow {
	out := make([]ConsolidatedRow, 0, len(m.order))
	for _, k := range m.order {
		r := m.rows[k]
		total := dec.Zero
		hidden := false
		for _, v := range r.Values {
			if v == nil {
				hidden = true
				break
			}
			total = total.Add(*v)
		}
		if !hidden {
			r.Total = &total
		}
		out = append(out, *r)
	}
	return out
}

func companyIDs(p Params) ([]uuid.UUID, error) {
	raw := p.str("companies")
	if raw == "" {
		return nil, nil
	}
	var out []uuid.UUID
	for _, s := range strings.Split(raw, ",") {
		id, err := uuid.Parse(strings.TrimSpace(s))
		if err != nil {
			return nil, apperr.Validation("invalid_query", "Parameter \"companies\" must be a comma-separated list of company ids.")
		}
		out = append(out, id)
	}
	return out, nil
}

func headerOf(runs []companyRun) []ConsolidatedCompany {
	out := make([]ConsolidatedCompany, len(runs))
	for i, r := range runs {
		out[i] = r.ConsolidatedCompany
	}
	return out
}

// ---- acct.consolidated ----

// ConsolidatedFinancials is acct.consolidated: the P&L for [from, to] and the balance sheet as of
// to per company (view "summary", the default), or the trial balance as of to by account code
// (view "trial_balance"; every company is seeded with the same chart, so codes line up).
// Needs reports.acct.view in every company.
func (s *Service) ConsolidatedFinancials(ctx context.Context, p Params) (Consolidated, error) {
	var out Consolidated
	ids, err := companyIDs(p)
	if err != nil {
		return out, err
	}
	rg, err := p.rangeOf()
	if err != nil {
		return out, err
	}
	view := p.str("view")
	if view == "" {
		view = "summary"
	}
	if view != "summary" && view != "trial_balance" {
		return out, apperr.Validation("invalid_query", "Parameter \"view\" must be summary or trial_balance.")
	}
	runs, err := s.consolidatedCompanies(ctx, ids, PermAcct)
	if err != nil {
		return out, err
	}
	out = Consolidated{Report: "acct.consolidated", From: rg.From.Format("2006-01-02"), To: rg.To.Format("2006-01-02"),
		Currency: runs[0].Currency, Companies: headerOf(runs)}
	m := newMatrix(len(runs))
	if view == "trial_balance" {
		out.From = ""
		if err := s.consolidatedTB(runs, m, rg); err != nil {
			return out, err
		}
		out.Rows = m.result()
		// Each company's trial balance sums to zero, so the total does too.
		for i, c := range runs {
			sum := dec.Zero
			for _, r := range out.Rows {
				sum = sum.Add(*r.Values[i])
			}
			out.Checks = append(out.Checks, balanceCheck("tb_balances:"+c.Code, c.Code+": debits equal credits", sum, dec.Zero))
		}
		return out, nil
	}
	const pl, bs = "Profit and loss", "Balance sheet"
	for i, c := range runs {
		var period, cum []accountNet
		err := s.read(c.ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			if period, err = glNet(ctx, tx, c.ID, rg.From, rg.To); err != nil {
				return err
			}
			cum, err = glNet(ctx, tx, c.ID, minDate, rg.To)
			return err
		})
		if err != nil {
			return out, err
		}
		var sales, other, cogs, exp dec.Decimal
		for _, a := range period {
			switch {
			case a.Type == "income" && (a.Subtype == "revenue" || a.Subtype == "revenue_contra"):
				sales = sales.Sub(a.Net)
			case a.Type == "income":
				other = other.Sub(a.Net)
			case a.Type == "expense" && a.Subtype == "cogs":
				cogs = cogs.Add(a.Net)
			case a.Type == "expense":
				exp = exp.Add(a.Net)
			}
		}
		gross := sales.Sub(cogs)
		net := gross.Add(other).Sub(exp)
		m.add("sales", "Sales", pl, i, sales)
		m.add("cogs", "Cost of goods sold", pl, i, cogs)
		m.add("gross_profit", "Gross profit", pl, i, gross)
		m.add("other_income", "Other income", pl, i, other)
		m.add("expenses", "Expenses", pl, i, exp)
		m.add("net_profit", "Net profit", pl, i, net)

		var assets, liab, equity, earnings, cashBank, ar, ap, inv dec.Decimal
		for _, a := range cum {
			switch a.Type {
			case "asset":
				assets = assets.Add(a.Net)
				if a.Subtype == "cash" || a.Subtype == "bank" {
					cashBank = cashBank.Add(a.Net)
				}
			case "liability":
				liab = liab.Sub(a.Net)
			case "equity":
				equity = equity.Sub(a.Net)
			case "income", "expense":
				earnings = earnings.Sub(a.Net) // profit not yet closed to retained earnings
			}
			if a.hasRole(acct.RoleAR) {
				ar = ar.Add(a.Net)
			}
			if a.hasRole(acct.RoleAP) {
				ap = ap.Sub(a.Net)
			}
			if a.hasRole(acct.RoleInventory) {
				inv = inv.Add(a.Net)
			}
		}
		m.add("assets", "Total assets", bs, i, assets)
		m.add("cash_bank", "Cash and bank", bs, i, cashBank)
		m.add("receivable", "Receivable", bs, i, ar)
		m.add("inventory", "Inventory (GL)", bs, i, inv)
		m.add("liabilities", "Total liabilities", bs, i, liab)
		m.add("payable", "Payable", bs, i, ap)
		m.add("equity", "Total equity (with unclosed profit)", bs, i, equity.Add(earnings))
		out.Checks = append(out.Checks, balanceCheck("bs_balances:"+c.Code, c.Code+": assets equal liabilities plus equity", assets, liab.Add(equity).Add(earnings)))
	}
	out.Rows = m.result()
	return out, nil
}

func balanceCheck(name, what string, a, b dec.Decimal) Check {
	diff := a.Sub(b)
	c := Check{Name: name, OK: diff.IsZero(), Actual: a, Expected: b, Difference: diff, Message: what + "."}
	if !c.OK {
		c.Message = what + " fails by " + diff.String() + ". Run the invariant checks before relying on this report."
	}
	return c
}

// consolidatedTB fills m with the balance of every account as of rg.To, by account code.
func (s *Service) consolidatedTB(runs []companyRun, m *matrix, rg Range) error {
	type acc struct{ code, name, typ string }
	byCode := map[string]acc{}
	nets := make([]map[string]dec.Decimal, len(runs))
	for i, c := range runs {
		nets[i] = map[string]dec.Decimal{}
		err := s.read(c.ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
			cum, err := glNet(ctx, tx, c.ID, minDate, rg.To)
			if err != nil {
				return err
			}
			idsMoved := make([]uuid.UUID, 0, len(cum))
			for _, a := range cum {
				nets[i][a.Code] = nets[i][a.Code].Add(a.Net)
				idsMoved = append(idsMoved, a.ID)
			}
			rows, err := tx.Query(ctx, `SELECT code, name, type FROM acct.accounts WHERE company_id = $1 AND id = ANY($2)`, c.ID, idsMoved)
			if err != nil {
				return err
			}
			list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (acc, error) {
				var a acc
				err := r.Scan(&a.code, &a.name, &a.typ)
				return a, err
			})
			for _, a := range list {
				if _, ok := byCode[a.code]; !ok {
					byCode[a.code] = a
				}
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	codes := make([]string, 0, len(byCode))
	for code := range byCode {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	for _, code := range codes {
		a := byCode[code]
		for i := range runs {
			if v, ok := nets[i][code]; ok {
				m.add(code, code+" "+a.name, a.typ, i, v)
			} else {
				m.row(code, code+" "+a.name, a.typ)
			}
		}
	}
	return nil
}

// ---- exec.consolidated ----

// ConsolidatedOperations is exec.consolidated: sales for [from, to] from the daily sales summary
// (within the caller's branches in each company) and the stock value now (within their
// warehouses), per company. Needs reports.sales.view and reports.inventory.view in every company;
// cost and stock value need inventory.cost.view and profit needs sales.profit.view in that company.
func (s *Service) ConsolidatedOperations(ctx context.Context, p Params) (Consolidated, error) {
	var out Consolidated
	ids, err := companyIDs(p)
	if err != nil {
		return out, err
	}
	rg, err := p.rangeOf()
	if err != nil {
		return out, err
	}
	runs, err := s.consolidatedCompanies(ctx, ids, PermSales, PermInventory)
	if err != nil {
		return out, err
	}
	out = Consolidated{Report: "exec.consolidated", From: rg.From.Format("2006-01-02"), To: rg.To.Format("2006-01-02"),
		Currency: runs[0].Currency, Companies: headerOf(runs)}
	m := newMatrix(len(runs))
	const salesSec, stockSec = "Sales", "Stock"
	for i, c := range runs {
		var revenue, cost, profit, stockValue dec.Decimal
		var lines, items int64
		err := s.read(c.ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `
				SELECT coalesce(sum(revenue), 0), coalesce(sum(cost), 0), coalesce(sum(profit), 0), count(*)
				FROM sales.daily_sales_summary
				WHERE company_id = $1 AND sale_date BETWEEN $2 AND $3 AND ($4::uuid[] IS NULL OR branch_id = ANY($4))`,
				c.ID, rg.From, rg.To, scopeBranches(ctx)).Scan(&revenue, &cost, &profit, &lines); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `
				SELECT coalesce(sum(round(coalesce(b.qty * p.value / nullif(p.qty, 0), 0), 4)), 0),
				       count(DISTINCT b.item_id) FILTER (WHERE b.qty <> 0)
				FROM (SELECT sb.item_id, sb.lot_id, sb.warehouse_id, sum(sb.qty) qty FROM inventory.stock_balances sb
				      WHERE sb.company_id = $1 AND ($2::uuid[] IS NULL OR sb.warehouse_id = ANY($2))
				      GROUP BY sb.item_id, sb.lot_id, sb.warehouse_id) b
				JOIN inventory.items i ON i.id = b.item_id AND i.deleted_at IS NULL
				LEFT JOIN inventory.cost_pools p ON p.company_id = i.company_id AND p.item_id = i.id
					AND p.lot_id = CASE WHEN i.cost_by_lot THEN b.lot_id ELSE `+nilLot+` END`,
				c.ID, scopeWarehouses(ctx)).Scan(&stockValue, &items)
		})
		if err != nil {
			return out, err
		}
		m.add("sales_revenue", "Sales (net of returns)", salesSec, i, revenue)
		if c.can(PermCostView) {
			m.add("sales_cost", "Cost of sales", salesSec, i, cost)
		} else {
			m.set("sales_cost", "Cost of sales", salesSec, i, nil)
		}
		if c.can(PermProfitView) {
			m.add("sales_profit", "Gross profit", salesSec, i, profit)
		} else {
			m.set("sales_profit", "Gross profit", salesSec, i, nil)
		}
		if c.can(PermCostView) {
			m.add("stock_value", "Stock value", stockSec, i, stockValue)
		} else {
			m.set("stock_value", "Stock value", stockSec, i, nil)
		}
		m.add("items_in_stock", "Items in stock", stockSec, i, dec.I(items))
	}
	out.Rows = m.result()
	return out, nil
}

// ---- HTTP ----

func (s *Service) mountConsolidated(r chi.Router) {
	r.Route("/consolidated", func(r chi.Router) {
		r.Use(auth.Require(PermConsolidated))
		r.Get("/financial", s.consolidatedHandler(s.ConsolidatedFinancials))
		r.Get("/operations", s.consolidatedHandler(s.ConsolidatedOperations))
	})
}

func (s *Service) consolidatedHandler(fn func(context.Context, Params) (Consolidated, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := fn(r.Context(), ParamsFrom(r.URL.Query()))
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		httpx.JSON(w, http.StatusOK, out)
	}
}
