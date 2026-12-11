// Package reports runs the operational reports: owner dashboard, Item Story, stock, sales and
// purchase reports, CSV export and scheduled runs (docs/13-reports-catalog.md).
//
// Every report is one SQL statement (a fixed few for the dashboard and Item Story, never one per
// row), runs inside tenancy.WithTx so Row-Level Security applies, filters company_id explicitly so
// the composite indexes are used, and pages with a keyset cursor, never OFFSET. Financial
// statements (trial balance, P&L, balance sheet, GL, aging) live in the acct module.
package reports

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Permissions (catalog in internal/modules/core/permissions.go).
const (
	PermExec      = "reports.exec.view"
	PermInventory = "reports.inventory.view"
	PermSales     = "reports.sales.view"
	PermPurchase  = "reports.purchase.view"
	PermWMS       = "reports.wms.view"
	PermPOS       = "reports.pos.view"
	PermAudit     = "reports.audit.view"
	PermMfg       = "reports.mfg.view"
	PermHR        = "reports.hr.view"
	PermCredit    = "reports.credit.view"
	PermProfit    = "reports.profit.view"
	PermExport    = "reports.export"
	PermSchedule  = "reports.schedule"
	// Sensitive columns (doc 15): cost and value need inventory.cost.view, profit needs sales.profit.view.
	PermCostView   = "inventory.cost.view"
	PermProfitView = "sales.profit.view"
)

// Timeouts (doc 13 §1.1).
const (
	interactiveTimeout = "15s"
	exportTimeout      = "5min"
)

// Service runs the reports. Sales is used for the profit figures so they match the sales module's
// own profit reports exactly; it defaults to a sales service on the same pool.
type Service struct {
	Pool  *pgxpool.Pool
	Sales *sales.Service
	// Cache is the permission cache the consolidated reports resolve each company's permissions
	// through (the API's shared cache, so role changes invalidate it). Nil uses a private one.
	Cache cache.Cache
}

func (s *Service) sales() *sales.Service {
	if s.Sales != nil {
		return s.Sales
	}
	return &sales.Service{Pool: s.Pool}
}

var zeroUUID = uuid.Nil

// minDate is the start of time for "as of" balances.
var minDate = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)

type timeoutKey struct{}

// withTimeout makes every report query run under ctx use the given statement timeout (exports and
// scheduled runs use exportTimeout).
func withTimeout(ctx context.Context, timeout string) context.Context {
	return context.WithValue(ctx, timeoutKey{}, timeout)
}

// read runs fn in a tenant transaction with a statement timeout.
func (s *Service) read(ctx context.Context, timeout string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if t, ok := ctx.Value(timeoutKey{}).(string); ok {
		timeout = t
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '"+timeout+"'"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// company returns the company to report on: the given one, else the caller's active company.
func company(ctx context.Context, companyID uuid.UUID) (uuid.UUID, error) {
	if companyID != uuid.Nil {
		return companyID, nil
	}
	id, ok := tenancy.From(ctx)
	if !ok {
		return uuid.Nil, tenancy.ErrNoIdentity
	}
	if id.CompanyID == uuid.Nil {
		return uuid.Nil, apperr.Validation("company_required", "Send the active company in the X-Company-Id header.")
	}
	return id.CompanyID, nil
}

// can reports whether the caller holds a permission (in-process callers hold everything).
func can(ctx context.Context, perm string) bool {
	id, ok := tenancy.From(ctx)
	return ok && id.Can(perm)
}

func day(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func monthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// today is the current date (UTC). Tests may replace it.
var today = func() time.Time { return day(time.Now().UTC()) }

// Range is a closed date range [From, To].
type Range struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// defaultRange fills an empty range with the current month and validates it.
func defaultRange(r Range) (Range, error) {
	if r.To.IsZero() {
		if r.From.IsZero() {
			r.To = monthStart(today()).AddDate(0, 1, -1)
		} else {
			r.To = monthStart(r.From).AddDate(0, 1, -1)
		}
	}
	if r.From.IsZero() {
		r.From = monthStart(r.To)
	}
	r.From, r.To = day(r.From), day(r.To)
	if r.To.Before(r.From) {
		return r, apperr.Validation("invalid_range", "The end date is before the start date.")
	}
	if r.To.Sub(r.From) > 3700*24*time.Hour {
		return r, apperr.Validation("invalid_range", "The date range is longer than ten years.")
	}
	return r, nil
}

// glWindow splits [from, to] into whole months, read from acct.gl_period_balances, and the partial
// months at either end, read from acct.journal_lines with partition pruning.
type glWindow struct {
	glFrom, glToExcl time.Time // whole months: period_start in [glFrom, glToExcl)
	aFrom, aToExcl   time.Time // journal lines before the whole months
	bFrom, bTo       time.Time // journal lines after the whole months (inclusive)
}

func newGLWindow(from, to time.Time) glWindow {
	from, to = day(from), day(to)
	fullStart := from
	if from.Day() != 1 {
		fullStart = monthStart(from).AddDate(0, 1, 0)
	}
	fullEndExcl := monthStart(to)
	if to.AddDate(0, 0, 1).Day() == 1 { // to is the last day of its month
		fullEndExcl = to.AddDate(0, 0, 1)
	}
	if !fullStart.Before(fullEndExcl) {
		// No whole month: everything comes from journal lines.
		return glWindow{glFrom: from, glToExcl: from, aFrom: from, aToExcl: to.AddDate(0, 0, 1), bFrom: to.AddDate(0, 0, 1), bTo: to}
	}
	return glWindow{glFrom: fullStart, glToExcl: fullEndExcl, aFrom: from, aToExcl: fullStart, bFrom: fullEndExcl, bTo: to}
}

// accountNet is debit minus credit of every account of the company that moved in [from, to].
type accountNet struct {
	ID      uuid.UUID
	Code    string
	Type    string
	Subtype string
	Roles   []string
	Net     dec.Decimal
}

const glNetSQL = `
	WITH moved AS (
		SELECT account_id, sum(debit - credit) AS net FROM (
			SELECT account_id, debit, credit FROM acct.gl_period_balances
			WHERE company_id = $1 AND period_start >= $2 AND period_start < $3
			UNION ALL
			SELECT account_id, debit, credit FROM acct.journal_lines
			WHERE company_id = $1 AND doc_date >= $4 AND doc_date < $5
			UNION ALL
			SELECT account_id, debit, credit FROM acct.journal_lines
			WHERE company_id = $1 AND doc_date >= $6 AND doc_date <= $7
		) x GROUP BY account_id)
	SELECT a.id, a.code, a.type, a.subtype,
	       coalesce((SELECT array_agg(DISTINCT r.role) FROM acct.account_roles r WHERE r.company_id = a.company_id AND r.account_id = a.id), '{}'),
	       m.net
	FROM moved m JOIN acct.accounts a ON a.id = m.account_id
	WHERE a.company_id = $1`

// glNet returns the net movement of every account in [from, to]. Use from = minDate for balances as of to.
func glNet(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, from, to time.Time) ([]accountNet, error) {
	w := newGLWindow(from, to)
	rows, err := tx.Query(ctx, glNetSQL, companyID, w.glFrom, w.glToExcl, w.aFrom, w.aToExcl, w.bFrom, w.bTo)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (accountNet, error) {
		var a accountNet
		err := r.Scan(&a.ID, &a.Code, &a.Type, &a.Subtype, &a.Roles, &a.Net)
		return a, err
	})
}

func (a accountNet) hasRole(role string) bool {
	for _, r := range a.Roles {
		if r == role {
			return true
		}
	}
	return false
}

// ---- query parameters ----

// Params are report filters as strings (from a query string or a saved schedule).
type Params map[string]string

// ParamsFrom copies the first value of each query parameter.
func ParamsFrom(q url.Values) Params {
	p := Params{}
	for k, v := range q {
		if len(v) > 0 {
			p[k] = v[0]
		}
	}
	return p
}

func (p Params) str(key string) string { return strings.TrimSpace(p[key]) }

func (p Params) date(key string) (time.Time, error) {
	s := p.str(key)
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, apperr.Validation("invalid_query", "Parameter %q must be a date (YYYY-MM-DD).", key)
	}
	return t, nil
}

func (p Params) uuid(key string) (uuid.UUID, error) {
	s := p.str(key)
	if s == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, apperr.Validation("invalid_query", "Parameter %q must be a UUID.", key)
	}
	return id, nil
}

func (p Params) boolean(key string) bool {
	switch strings.ToLower(p.str(key)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (p Params) integer(key string, def, min, max int) (int, error) {
	s := p.str(key)
	if s == "" {
		return def, nil
	}
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil || n < min || n > max {
		return 0, apperr.Validation("invalid_query", "Parameter %q must be a whole number from %d to %d.", key, min, max)
	}
	return n, nil
}

// rangeOf reads from/to, resolving a relative "range" (this_month, last_month, last_7_days,
// last_30_days, yesterday, today, this_year) against today.
func (p Params) rangeOf() (Range, error) {
	if rel := p.str("range"); rel != "" {
		r, err := relativeRange(rel, today())
		if err != nil {
			return r, err
		}
		return defaultRange(r)
	}
	from, err := p.date("from")
	if err != nil {
		return Range{}, err
	}
	to, err := p.date("to")
	if err != nil {
		return Range{}, err
	}
	return defaultRange(Range{From: from, To: to})
}

func relativeRange(name string, now time.Time) (Range, error) {
	now = day(now)
	switch name {
	case "today":
		return Range{From: now, To: now}, nil
	case "yesterday":
		y := now.AddDate(0, 0, -1)
		return Range{From: y, To: y}, nil
	case "last_7_days":
		return Range{From: now.AddDate(0, 0, -6), To: now}, nil
	case "last_30_days":
		return Range{From: now.AddDate(0, 0, -29), To: now}, nil
	case "this_month":
		return Range{From: monthStart(now), To: monthStart(now).AddDate(0, 1, -1)}, nil
	case "last_month":
		m := monthStart(now).AddDate(0, -1, 0)
		return Range{From: m, To: m.AddDate(0, 1, -1)}, nil
	case "this_year":
		return Range{From: time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC), To: time.Date(now.Year(), 12, 31, 0, 0, 0, 0, time.UTC)}, nil
	}
	return Range{}, apperr.Validation("invalid_query", "Unknown range %q.", name)
}

func nullUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// mixedUnits renders a base quantity in the item's largest alternate unit plus the rest,
// e.g. 240.5 kg with a 25 kg bag → "9 bag + 15.5 kg" (same rule as inventory.MixedUnits).
func mixedUnits(qty dec.Decimal, baseCode, altCode string, altFactor dec.Decimal) string {
	if altCode == "" || !altFactor.GreaterThan(dec.I(1)) || qty.Abs().LessThan(altFactor) {
		return fmt.Sprintf("%s %s", qty.String(), baseCode)
	}
	neg := qty.IsNegative()
	q := qty.Abs()
	whole := q.Div(altFactor).Floor()
	rest := q.Sub(whole.Mul(altFactor))
	sign := ""
	if neg {
		sign = "-"
	}
	if rest.IsZero() {
		return fmt.Sprintf("%s%s %s", sign, whole.String(), altCode)
	}
	return fmt.Sprintf("%s%s %s + %s %s", sign, whole.String(), altCode, rest.String(), baseCode)
}
