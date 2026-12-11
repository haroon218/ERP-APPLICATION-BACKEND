package reports

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/shared/dec"
)

// Reconciliation checks of a report run (doc 13 §4). Reports that compute a check with their
// totals (stock valuation, GRNI, WIP, vendor payables, cost reconciliation) keep doing so; the
// engine lifts those into Page.Checks and adds the checks of the reports whose figures come from
// the acct module or the sales module:
//
//	debits_equal_credits                  trial balance: closing debits = closing credits
//	assets_equal_liabilities_plus_equity  balance sheet: assets = liabilities + equity
//	receivables_equal_gl / payables_equal_gl  aging: open items = control accounts (as of today)
//	profit_equals_gl                      profit reports: invoice profit − returns = P&L gross profit
//
// A failed check is returned with ok=false, never dropped.

// checksOf returns the checks of one run of report id (first page only).
func (s *Service) checksOf(ctx context.Context, id string, p Params, totals any) ([]Check, error) {
	out := append([]Check(nil), totalsChecks(totals)...)
	switch t := totals.(type) {
	case TrialBalanceTotals:
		out = append(out, balanceCheck("debits_equal_credits", "Closing debits equal closing credits", t.ClosingDebit, t.ClosingCredit))
	case BalanceSheetTotals:
		out = append(out, balanceCheck("assets_equal_liabilities_plus_equity", "Assets equal liabilities plus equity",
			t.TotalAssets, t.TotalLiabilities.Add(t.TotalEquity)))
	case acct.AgingTotals:
		if c, ok := agingCheck(id, p, t); ok {
			out = append(out, c)
		}
	}
	switch id {
	case "profit.by_product", "profit.by_customer", "profit.by_invoice":
		c, ok, err := s.profitCheck(ctx, p)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, c)
		}
	}
	return out, nil
}

// agingCheck compares the aging total with its control accounts. Aging is built from today's open
// amounts, so a past as-of date is not checked (settlements made since are not added back).
func agingCheck(id string, p Params, t acct.AgingTotals) (Check, bool) {
	asOf, err := asOfParam(p)
	if err != nil || (!asOf.IsZero() && day(asOf).Before(today())) {
		return Check{}, false
	}
	name, what := "receivables_equal_gl", "Receivables"
	if id == "acct.ap_aging" {
		name, what = "payables_equal_gl", "Payables"
	}
	return newCheck(name, what, t.Total, t.GLBalance), true
}

// profitCheckSQL is the profit the sales documents of the period hold: the profit of the posted
// invoice lines dated in it, less the profit given back by the returns posted in it, less the late
// cost corrections dated in it. It must equal the P&L's gross profit for the same period.
const profitCheckSQL = `
SELECT
  (SELECT coalesce(sum(l.line_total - l.cost_total), 0)
   FROM sales.invoice_lines l
   JOIN sales.invoices v ON v.id = l.invoice_id AND v.doc_date = l.doc_date
   WHERE v.company_id = $1 AND l.company_id = $1 AND v.status = 'posted'
     AND v.doc_date >= $2 AND v.doc_date <= $3 AND l.doc_date >= $2 AND l.doc_date <= $3)
- (SELECT coalesce(sum(rl.line_total - rl.cost_total), 0)
   FROM sales.sales_return_lines rl
   JOIN sales.sales_returns r ON r.id = rl.sales_return_id
   WHERE r.company_id = $1 AND rl.company_id = $1 AND r.status = 'posted' AND r.doc_date >= $2 AND r.doc_date <= $3)
- (SELECT coalesce(sum(a.amount), 0)
   FROM sales.profit_adjustments a
   WHERE a.company_id = $1 AND a.doc_date >= $2 AND a.doc_date <= $3)`

// profitCheck runs profit_equals_gl for an unfiltered profit report (a customer or item filter
// shows part of the profit, which the ledger cannot be compared with).
func (s *Service) profitCheck(ctx context.Context, p Params) (Check, bool, error) {
	f, err := profitFilterFrom(p)
	if err != nil || f.CustomerID != uuid.Nil || f.ItemID != uuid.Nil {
		return Check{}, false, err
	}
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return Check{}, false, err
	}
	var docs dec.Decimal
	if err := s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, profitCheckSQL, co, f.From, f.To).Scan(&docs)
	}); err != nil {
		return Check{}, false, err
	}
	pl, err := s.ledger().ProfitLoss(ctx, co, f.From, f.To)
	if err != nil {
		return Check{}, false, err
	}
	return newCheck("profit_equals_gl", "Sales profit less returns", docs, pl.GrossProfit), true, nil
}
