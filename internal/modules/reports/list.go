package reports

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Shared pieces of the list reports: the keyset page runner, the common cursors and the
// reconciliation checks shown in report footers.

// Check is a reconciliation check of a report footer (doc 13 §4): a figure of the report (Actual)
// that must equal another figure, usually a general ledger balance (Expected). Difference is
// Actual − Expected. A failed check is returned with ok=false and never left out, so the screen
// can show its red banner.
type Check struct {
	Name       string      `json:"name"`
	OK         bool        `json:"ok"`
	Expected   dec.Decimal `json:"expected"`
	Actual     dec.Decimal `json:"actual"`
	Difference dec.Decimal `json:"difference"`
	Message    string      `json:"message"`
}

func newCheck(name, what string, report, ledger dec.Decimal) Check {
	diff := report.Sub(ledger)
	c := Check{Name: name, OK: diff.IsZero(), Actual: report, Expected: ledger, Difference: diff}
	if c.OK {
		c.Message = what + " agrees with the general ledger."
	} else {
		c.Message = fmt.Sprintf("%s differs from the general ledger by %s. Run the invariant checks before relying on this report.", what, diff.String())
	}
	return c
}

// roleBalance is the debit-minus-credit balance of every account holding a role, over all dates
// (whole months live in acct.gl_period_balances, which posting keeps up to date).
func roleBalance(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, role string) (dec.Decimal, error) {
	var v dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(b.debit - b.credit), 0) FROM acct.gl_period_balances b
		WHERE b.company_id = $1
		  AND b.account_id IN (SELECT r.account_id FROM acct.account_roles r WHERE r.company_id = $1 AND r.role = $2)`,
		companyID, role).Scan(&v)
	return v, err
}

// listQuery runs one keyset page. The last parameter of sql is the row limit (one more row than
// the page is read to know whether there is a next page). totals, when set, runs on the first page
// only, in the same transaction.
func listQuery[T any](ctx context.Context, s *Service, pg PageReq, sql string, args []any,
	scan func(r pgx.CollectableRow) (T, error), key func(T) any,
	totals func(ctx context.Context, tx pgx.Tx) (any, error)) (Page[T], error) {
	var out Page[T]
	limit := pg.limit()
	var items []T
	err := s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, append(args, limit+1)...)
		if err != nil {
			return err
		}
		if items, err = pgx.CollectRows(rows, scan); err != nil {
			return err
		}
		if totals != nil && pg.first() {
			t, err := totals(ctx, tx)
			if err != nil {
				return err
			}
			out.Totals = t
		}
		return nil
	})
	if err != nil {
		return Page[T]{}, err
	}
	out.Items, out.NextCursor = paginate(items, limit, key)
	return out, nil
}

// dateCursor is the keyset (date, document id, line number) of document-line reports.
type dateCursor struct {
	D  time.Time `json:"d"`
	ID uuid.UUID `json:"i"`
	N  int       `json:"n"`
}

// eventCursor is the keyset (timestamp, id, key) of event reports.
type eventCursor struct {
	T  time.Time `json:"t"`
	ID uuid.UUID `json:"i"`
	K  string    `json:"k"`
}

// groupCursor is the keyset (name, id, key) of reports grouped by a person or party.
type groupCursor struct {
	N  string    `json:"n"`
	ID uuid.UUID `json:"i"`
	K  string    `json:"k"`
}

func ymd(t time.Time) string { return t.Format("2006-01-02") }

func ymdp(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := ymd(*t)
	return &s
}

// pct is a×100÷b to two places, nil when b is zero.
func pctOf(a, b dec.Decimal) *dec.Decimal {
	if b.IsZero() {
		return nil
	}
	v := dec.Div(a.Mul(dec.I(100)), b).Round(2)
	return &v
}

// costOnly returns v for callers who may see cost and value, else nil.
func costOnly(ctx context.Context, v dec.Decimal) *dec.Decimal { return hide(ctx, PermCostView, v) }

// endOfDay is the first instant after date d, for timestamp ranges [from, to+1).
func endOfDay(d time.Time) time.Time { return day(d).AddDate(0, 0, 1) }

func tstr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// replaceOnce replaces the one occurrence of old in s; it panics at start-up when old is missing,
// so a query template that no longer matches cannot slip through.
func replaceOnce(s, old, repl string) string {
	if strings.Count(s, old) != 1 {
		panic("reports: query template has no single " + old)
	}
	return strings.Replace(s, old, repl, 1)
}
