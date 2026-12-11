package reports

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/dec"
)

// Catalog entries for the financial statements. The statements are the acct module's
// (GET /acct/reports/*, docs/13 §3.8); these entries only list them on the Reports page and
// flatten them into rows so they export (CSV, XLSX) and schedule like every other report. Each
// entry's Path is the acct endpoint the page opens.

// PermAcct is the acct module's report permission (acct.PermReportsView).
const PermAcct = "reports.acct.view"

func (s *Service) ledger() *acct.Service { return &acct.Service{Pool: s.Pool} }

// StatementRow is one line of a flattened statement: an account line, a section total or a
// summary figure (gross profit, net profit, totals).
type StatementRow struct {
	Section string      `json:"section"`
	Kind    string      `json:"kind"` // line, total or summary
	Code    string      `json:"code"`
	Name    string      `json:"name"`
	Amount  dec.Decimal `json:"amount"`
}

func sectionRows(group string, sec acct.Section) []StatementRow {
	title := sec.Title
	if group != "" {
		title = group + " / " + sec.Title
	}
	out := make([]StatementRow, 0, len(sec.Lines)+1)
	for _, l := range sec.Lines {
		out = append(out, StatementRow{Section: title, Kind: "line", Code: l.Code, Name: l.Name, Amount: l.Amount})
	}
	return append(out, StatementRow{Section: title, Kind: "total", Name: "Total " + sec.Title, Amount: sec.Total})
}

func summaryRow(name string, v dec.Decimal) StatementRow {
	return StatementRow{Section: "Summary", Kind: "summary", Name: name, Amount: v}
}

// onePage returns rows as the only page of a report that is computed whole.
func onePage[T any](pg PageReq, rows []T, totals any) Page[T] {
	if pg.Cursor != "" {
		return Page[T]{Items: []T{}}
	}
	if rows == nil {
		rows = []T{}
	}
	return Page[T]{Items: rows, Totals: totals}
}

// TrialBalanceTotals are the column totals of the trial balance.
type TrialBalanceTotals struct {
	acct.TBTotals
	From     string `json:"from"`
	AsOf     string `json:"as_of"`
	Balanced bool   `json:"balanced"`
}

// AcctTrialBalance is the trial balance (from defaults to the start of the fiscal year).
func (s *Service) AcctTrialBalance(ctx context.Context, p Params, pg PageReq) (Page[acct.TBRow], error) {
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return Page[acct.TBRow]{}, err
	}
	from, err := p.date("from")
	if err != nil {
		return Page[acct.TBRow]{}, err
	}
	asOf, err := asOfParam(p)
	if err != nil {
		return Page[acct.TBRow]{}, err
	}
	tb, err := s.ledger().TrialBalance(ctx, co, from, asOf)
	if err != nil {
		return Page[acct.TBRow]{}, err
	}
	return onePage(pg, tb.Rows, TrialBalanceTotals{TBTotals: tb.Totals, From: ymd(tb.From.Time), AsOf: ymd(tb.AsOf.Time), Balanced: tb.Balanced}), nil
}

// asOfParam reads as_of, or to when as_of is not given.
func asOfParam(p Params) (time.Time, error) {
	if p.str("as_of") != "" {
		return p.date("as_of")
	}
	return p.date("to")
}

// AcctProfitLoss is the income statement for the range, flattened.
func (s *Service) AcctProfitLoss(ctx context.Context, p Params, pg PageReq) (Page[StatementRow], error) {
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return Page[StatementRow]{}, err
	}
	rg, err := p.rangeOf()
	if err != nil {
		return Page[StatementRow]{}, err
	}
	if rg, err = defaultRange(rg); err != nil {
		return Page[StatementRow]{}, err
	}
	pl, err := s.ledger().ProfitLoss(ctx, co, rg.From, rg.To)
	if err != nil {
		return Page[StatementRow]{}, err
	}
	var rows []StatementRow
	for _, sec := range pl.Sections {
		rows = append(rows, sectionRows("", sec)...)
	}
	rows = append(rows,
		summaryRow("Net sales", pl.NetSales), summaryRow("Cost of sales", pl.CostOfSales), summaryRow("Gross profit", pl.GrossProfit),
		summaryRow("Other income", pl.OtherIncome), summaryRow("Inventory losses", pl.InventoryLosses), summaryRow("Expenses", pl.Expenses),
		summaryRow("Net profit", pl.NetProfit))
	return onePage(pg, rows, pl), nil
}

// BalanceSheetTotals are the balance sheet's totals and its balance check.
type BalanceSheetTotals struct {
	AsOf             string      `json:"as_of"`
	TotalAssets      dec.Decimal `json:"total_assets"`
	TotalLiabilities dec.Decimal `json:"total_liabilities"`
	TotalEquity      dec.Decimal `json:"total_equity"`
	Difference       dec.Decimal `json:"difference"`
	Balanced         bool        `json:"balanced"`
}

// AcctBalanceSheet is the balance sheet as of a date, flattened.
func (s *Service) AcctBalanceSheet(ctx context.Context, p Params, pg PageReq) (Page[StatementRow], error) {
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return Page[StatementRow]{}, err
	}
	asOf, err := asOfParam(p)
	if err != nil {
		return Page[StatementRow]{}, err
	}
	bs, err := s.ledger().BalanceSheet(ctx, co, asOf)
	if err != nil {
		return Page[StatementRow]{}, err
	}
	var rows []StatementRow
	for _, sec := range bs.Assets {
		rows = append(rows, sectionRows("Assets", sec)...)
	}
	for _, sec := range bs.Liabilities {
		rows = append(rows, sectionRows("Liabilities", sec)...)
	}
	rows = append(rows, sectionRows("Equity", bs.Equity)...)
	rows = append(rows, summaryRow("Profit for the year", bs.ProfitForYear), summaryRow("Unclosed prior years' profit", bs.UnclosedPriorProfit),
		summaryRow("Total assets", bs.TotalAssets), summaryRow("Total liabilities", bs.TotalLiabilities), summaryRow("Total equity", bs.TotalEquity),
		summaryRow("Difference", bs.Difference))
	return onePage(pg, rows, BalanceSheetTotals{AsOf: ymd(bs.AsOf.Time), TotalAssets: bs.TotalAssets, TotalLiabilities: bs.TotalLiabilities,
		TotalEquity: bs.TotalEquity, Difference: bs.Difference, Balanced: bs.Balanced}), nil
}

// GLTotals are an account ledger's opening, movements and closing.
type GLTotals struct {
	Account        acct.GLAccount `json:"account"`
	OpeningBalance dec.Decimal    `json:"opening_balance"`
	PeriodDebit    dec.Decimal    `json:"period_debit"`
	PeriodCredit   dec.Decimal    `json:"period_credit"`
	ClosingBalance dec.Decimal    `json:"closing_balance"`
}

// AcctGeneralLedger is one account's lines with running balances (account_id is required). It
// pages with the acct module's own cursor.
func (s *Service) AcctGeneralLedger(ctx context.Context, p Params, pg PageReq) (Page[acct.GLRow], error) {
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return Page[acct.GLRow]{}, err
	}
	f := acct.GLFilter{CompanyID: co, Limit: pg.limit()}
	if f.AccountID, err = p.uuid("account_id"); err != nil {
		return Page[acct.GLRow]{}, err
	}
	rg, err := p.rangeOf()
	if err != nil {
		return Page[acct.GLRow]{}, err
	}
	f.From, f.To = rg.From, rg.To
	var cur acct.GLCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[acct.GLRow]{}, err
	}
	if after {
		f.After = &cur
	}
	g, err := s.ledger().GeneralLedger(ctx, f)
	if err != nil {
		return Page[acct.GLRow]{}, err
	}
	out := Page[acct.GLRow]{Items: g.Items}
	if out.Items == nil {
		out.Items = []acct.GLRow{}
	}
	if n := g.Next(); n != nil {
		out.NextCursor = httpx.EncodeCursor(*n)
	}
	if !after {
		out.Totals = GLTotals{Account: g.Account, OpeningBalance: g.OpeningBalance, PeriodDebit: g.PeriodDebit, PeriodCredit: g.PeriodCredit,
			ClosingBalance: g.ClosingBalance}
	}
	return out, nil
}

// CashBookRow is one line of the cash book with its account.
type CashBookRow struct {
	AccountCode string `json:"account_code"`
	AccountName string `json:"account_name"`
	Kind        string `json:"kind"` // cash, bank, wallet
	acct.GLRow
}

// CashBookTotals are the cash book's opening, receipts, payments and closing, and which accounts
// were cut at the line limit (page through those with acct.general_ledger).
type CashBookTotals struct {
	Opening   dec.Decimal `json:"opening"`
	Receipts  dec.Decimal `json:"receipts"`
	Payments  dec.Decimal `json:"payments"`
	Closing   dec.Decimal `json:"closing"`
	Truncated []string    `json:"truncated,omitempty"`
}

// AcctCashBook is money in and out of every cash and bank account (or account_id), one page of at
// most 5,000 lines per account.
func (s *Service) AcctCashBook(ctx context.Context, p Params, pg PageReq) (Page[CashBookRow], error) {
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return Page[CashBookRow]{}, err
	}
	accountID, err := p.uuid("account_id")
	if err != nil {
		return Page[CashBookRow]{}, err
	}
	rg, err := p.rangeOf()
	if err != nil {
		return Page[CashBookRow]{}, err
	}
	if rg, err = defaultRange(rg); err != nil {
		return Page[CashBookRow]{}, err
	}
	cb, err := s.ledger().CashBook(ctx, co, accountID, rg.From, rg.To, 5000)
	if err != nil {
		return Page[CashBookRow]{}, err
	}
	var rows []CashBookRow
	t := CashBookTotals{Opening: cb.Opening, Receipts: cb.Receipts, Payments: cb.Payments, Closing: cb.Closing}
	for _, a := range cb.Accounts {
		for _, l := range a.Items {
			rows = append(rows, CashBookRow{AccountCode: a.Account.Code, AccountName: a.Account.Name, Kind: a.Kind, GLRow: l})
		}
		if a.Truncated {
			t.Truncated = append(t.Truncated, a.Account.Code)
		}
	}
	return onePage(pg, rows, t), nil
}

// AcctAging is the receivables (side ar) or payables (side ap) aging by party, largest balance
// first, with the ledger check in its totals.
func (s *Service) AcctAging(ctx context.Context, side string, p Params, pg PageReq) (Page[acct.AgingRow], error) {
	co, err := company(ctx, uuid.Nil)
	if err != nil {
		return Page[acct.AgingRow]{}, err
	}
	f := acct.AgingFilter{CompanyID: co, Side: side, Limit: pg.limit()}
	if f.AsOf, err = asOfParam(p); err != nil {
		return Page[acct.AgingRow]{}, err
	}
	var cur acct.AgingCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[acct.AgingRow]{}, err
	}
	if after {
		f.After = &cur
	}
	a, err := s.ledger().AgingReport(ctx, f)
	if err != nil {
		return Page[acct.AgingRow]{}, err
	}
	out := Page[acct.AgingRow]{Items: a.Items}
	if out.Items == nil {
		out.Items = []acct.AgingRow{}
	}
	if n := a.Next(); n != nil {
		out.NextCursor = httpx.EncodeCursor(*n)
	}
	if !after {
		out.Totals = a.Totals
	}
	return out, nil
}
