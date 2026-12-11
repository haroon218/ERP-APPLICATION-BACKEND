package acct

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Financial statements (docs/13-reports-catalog.md §2.4–2.7). Whole months are read from
// acct.gl_period_balances; the partial months at either end of a range are added from
// acct.journal_lines, whose monthly partitions are pruned by the date bounds.

var (
	beginning = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	farFuture = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
)

type drcr struct{ debit, credit dec.Decimal }

func (x drcr) net() dec.Decimal { return x.debit.Sub(x.credit) }

// rangeTotalsSQL sums debit and credit per account over [from, to]: $2..$3 whole months from the
// summary table, [$4, $2) and [$3, $5] from the lines.
const rangeTotalsSQL = `
SELECT account_id, coalesce(sum(debit), 0), coalesce(sum(credit), 0) FROM (
  SELECT account_id, debit, credit FROM acct.gl_period_balances
   WHERE company_id = $1 AND period_start >= $2 AND period_start < $3 %[1]s
  UNION ALL
  SELECT account_id, debit, credit FROM acct.journal_lines
   WHERE company_id = $1 AND doc_date >= $4 AND doc_date < $2 %[1]s
  UNION ALL
  SELECT account_id, debit, credit FROM acct.journal_lines
   WHERE company_id = $1 AND doc_date >= $3 AND doc_date <= $5 %[1]s
) x
GROUP BY account_id`

// rangeBounds splits [from, to] into whole months [fullStart, fullEnd) and the partial edges.
func rangeBounds(from, to time.Time) (fullStart, fullEnd time.Time) {
	fullStart = monthStart(from)
	if from.Day() != 1 {
		fullStart = fullStart.AddDate(0, 1, 0)
	}
	fullEnd = monthStart(to.AddDate(0, 0, 1))
	if !fullStart.Before(fullEnd) {
		// No whole month inside: read everything from the lines.
		next := to.AddDate(0, 0, 1)
		return next, next
	}
	return fullStart, fullEnd
}

// rangeTotals returns debit and credit per account over [from, to] (inclusive). accountIDs, when
// given, limits the accounts read.
func rangeTotals(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, from, to time.Time, accountIDs []uuid.UUID) (map[uuid.UUID]drcr, error) {
	out := map[uuid.UUID]drcr{}
	if to.Before(from) {
		return out, nil
	}
	fullStart, fullEnd := rangeBounds(from, to)
	filter := ""
	args := []any{companyID, fullStart, fullEnd, from, to}
	if accountIDs != nil {
		filter = "AND account_id = ANY($6)"
		args = append(args, accountIDs)
	}
	rows, err := tx.Query(ctx, fmt.Sprintf(rangeTotalsSQL, filter), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var x drcr
		if err := rows.Scan(&id, &x.debit, &x.credit); err != nil {
			return nil, err
		}
		out[id] = x
	}
	return out, rows.Err()
}

type accountInfo struct {
	ID      uuid.UUID
	Code    string
	Name    string
	Type    string
	Subtype string
	Roles   []string
}

func loadAccounts(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (map[uuid.UUID]accountInfo, error) {
	rows, err := tx.Query(ctx, `
		SELECT a.id, a.code, a.name, a.type, a.subtype,
		       coalesce((SELECT array_agg(r.role) FROM acct.account_roles r WHERE r.account_id = a.id AND r.category_id IS NULL), '{}')
		FROM acct.accounts a WHERE a.company_id = $1 AND NOT a.is_group`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]accountInfo{}
	for rows.Next() {
		var a accountInfo
		if err := rows.Scan(&a.ID, &a.Code, &a.Name, &a.Type, &a.Subtype, &a.Roles); err != nil {
			return nil, err
		}
		out[a.ID] = a
	}
	return out, rows.Err()
}

// FiscalYearStart returns the first day of the fiscal year that contains d: the core.fiscal_years
// row when one exists, else the company's fiscal_year_start_month.
func FiscalYearStart(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, d time.Time) (time.Time, error) {
	var start time.Time
	err := tx.QueryRow(ctx, `SELECT start_date FROM core.fiscal_years WHERE company_id = $1 AND $2::date BETWEEN start_date AND end_date ORDER BY start_date DESC LIMIT 1`, companyID, d).Scan(&start)
	if err == nil {
		return start, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return start, err
	}
	month := 1
	if err := tx.QueryRow(ctx, `SELECT fiscal_year_start_month FROM core.companies WHERE id = $1`, companyID).Scan(&month); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return start, err
	}
	year := d.Year()
	if int(d.Month()) < month {
		year--
	}
	return time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC), nil
}

func normalSide(typ string) string {
	if typ == "asset" || typ == "expense" {
		return "debit"
	}
	return "credit"
}

// ---------------------------------------------------------------- trial balance

// TBRow is one account of the trial balance. Opening and Closing are debit − credit.
type TBRow struct {
	AccountID     uuid.UUID   `json:"account_id"`
	Code          string      `json:"code"`
	Name          string      `json:"name"`
	Type          string      `json:"type"`
	Opening       dec.Decimal `json:"opening"`
	Debit         dec.Decimal `json:"debit"`
	Credit        dec.Decimal `json:"credit"`
	Closing       dec.Decimal `json:"closing"`
	ClosingDebit  dec.Decimal `json:"closing_debit"`
	ClosingCredit dec.Decimal `json:"closing_credit"`
}

// TBTotals are the column totals. Debit equals credit in a correct ledger.
type TBTotals struct {
	Debit         dec.Decimal `json:"debit"`
	Credit        dec.Decimal `json:"credit"`
	ClosingDebit  dec.Decimal `json:"closing_debit"`
	ClosingCredit dec.Decimal `json:"closing_credit"`
}

// TrialBalance lists every account with a balance or movement, as of a date.
type TrialBalance struct {
	From     Date     `json:"from"`
	AsOf     Date     `json:"as_of"`
	Rows     []TBRow  `json:"rows"`
	Totals   TBTotals `json:"totals"`
	Balanced bool     `json:"balanced"`
}

// TrialBalance returns opening balances before from, movements from..asOf and closing balances.
// A zero from means the start of the fiscal year that contains asOf.
func (s *Service) TrialBalance(ctx context.Context, companyID uuid.UUID, from, asOf time.Time) (TrialBalance, error) {
	asOf = orToday(asOf)
	var out TrialBalance
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if from.IsZero() {
			if from, err = FiscalYearStart(ctx, tx, companyID, asOf); err != nil {
				return err
			}
		}
		if asOf.Before(from) {
			return apperr.Validation("bad_range", "as_of is before from")
		}
		out.From, out.AsOf = DateOf(from), DateOf(asOf)
		accts, err := loadAccounts(ctx, tx, companyID)
		if err != nil {
			return err
		}
		opening, err := rangeTotals(ctx, tx, companyID, beginning, from.AddDate(0, 0, -1), nil)
		if err != nil {
			return err
		}
		period, err := rangeTotals(ctx, tx, companyID, from, asOf, nil)
		if err != nil {
			return err
		}
		for id, a := range accts {
			o, p := opening[id], period[id]
			if o.debit.IsZero() && o.credit.IsZero() && p.debit.IsZero() && p.credit.IsZero() {
				continue
			}
			r := TBRow{AccountID: id, Code: a.Code, Name: a.Name, Type: a.Type, Opening: o.net(), Debit: p.debit, Credit: p.credit}
			r.Closing = r.Opening.Add(p.net())
			if r.Closing.IsNegative() {
				r.ClosingCredit = r.Closing.Neg()
			} else {
				r.ClosingDebit = r.Closing
			}
			out.Rows = append(out.Rows, r)
			out.Totals.Debit = out.Totals.Debit.Add(r.Debit)
			out.Totals.Credit = out.Totals.Credit.Add(r.Credit)
			out.Totals.ClosingDebit = out.Totals.ClosingDebit.Add(r.ClosingDebit)
			out.Totals.ClosingCredit = out.Totals.ClosingCredit.Add(r.ClosingCredit)
		}
		sort.Slice(out.Rows, func(i, j int) bool { return out.Rows[i].Code < out.Rows[j].Code })
		out.Balanced = out.Totals.Debit.Equal(out.Totals.Credit) && out.Totals.ClosingDebit.Equal(out.Totals.ClosingCredit)
		return nil
	})
	if out.Rows == nil {
		out.Rows = []TBRow{}
	}
	return out, err
}

// ---------------------------------------------------------------- profit and loss

// StatementLine is one account in a statement section. Amount is shown with the section's natural
// sign: income positive when credited, expenses positive when debited.
type StatementLine struct {
	AccountID uuid.UUID   `json:"account_id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Amount    dec.Decimal `json:"amount"`
}

// Section is a group of statement lines with its total.
type Section struct {
	Key   string          `json:"key"`
	Title string          `json:"title"`
	Lines []StatementLine `json:"lines"`
	Total dec.Decimal     `json:"total"`
}

// ProfitLoss is the income statement for a period.
type ProfitLoss struct {
	From     Date      `json:"from"`
	To       Date      `json:"to"`
	Sections []Section `json:"sections"`
	// Revenue − returns and discounts = net sales; − cost of sales = gross profit;
	// + other income − inventory losses − operating expenses = net profit.
	Revenue          dec.Decimal `json:"revenue"`
	ReturnsDiscounts dec.Decimal `json:"returns_discounts"` // negative
	NetSales         dec.Decimal `json:"net_sales"`
	CostOfSales      dec.Decimal `json:"cost_of_sales"`
	GrossProfit      dec.Decimal `json:"gross_profit"`
	OtherIncome      dec.Decimal `json:"other_income"`
	InventoryLosses  dec.Decimal `json:"inventory_losses"`
	Expenses         dec.Decimal `json:"expenses"`
	NetProfit        dec.Decimal `json:"net_profit"`
}

var plSections = []struct{ key, title, typ string }{
	{"revenue", "Revenue", "income"},
	{"revenue_contra", "Returns and discounts", "income"},
	{"cogs", "Cost of sales", "expense"},
	{"other_income", "Other income", "income"},
	{"inventory_loss", "Inventory losses", "expense"},
	{"operating", "Operating expenses", "expense"},
}

func plSectionKey(a accountInfo) string {
	switch a.Subtype {
	case "revenue", "revenue_contra", "other_income", "cogs", "inventory_loss":
		return a.Subtype
	}
	if a.Type == "income" {
		return "other_income"
	}
	return "operating"
}

// ProfitLoss returns the income statement for [from, to].
func (s *Service) ProfitLoss(ctx context.Context, companyID uuid.UUID, from, to time.Time) (ProfitLoss, error) {
	to = orToday(to)
	if from.IsZero() {
		from = monthStart(to)
	}
	var out ProfitLoss
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = profitLoss(ctx, tx, companyID, from, to)
		return err
	})
	return out, err
}

func profitLoss(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, from, to time.Time) (ProfitLoss, error) {
	out := ProfitLoss{From: DateOf(from), To: DateOf(to)}
	if to.Before(from) {
		return out, apperr.Validation("bad_range", "to is before from")
	}
	accts, err := loadAccounts(ctx, tx, companyID)
	if err != nil {
		return out, err
	}
	totals, err := rangeTotals(ctx, tx, companyID, from, to, nil)
	if err != nil {
		return out, err
	}
	// A year-end closing journal (and its reversal on reopen) is not income or expense of the
	// year: leave it out, so a closed year still shows its profit (docs/11 §10).
	closing, err := closingTotals(ctx, tx, companyID, from, to)
	if err != nil {
		return out, err
	}
	for id, c := range closing {
		x := totals[id]
		totals[id] = drcr{debit: x.debit.Sub(c.debit), credit: x.credit.Sub(c.credit)}
	}
	byKey := map[string]*Section{}
	for _, d := range plSections {
		out.Sections = append(out.Sections, Section{Key: d.key, Title: d.title, Lines: []StatementLine{}})
	}
	for i := range out.Sections {
		byKey[out.Sections[i].Key] = &out.Sections[i]
	}
	for id, x := range totals {
		a, ok := accts[id]
		if !ok || (a.Type != "income" && a.Type != "expense") {
			continue
		}
		amt := x.net() // expense: debit − credit
		if a.Type == "income" {
			amt = amt.Neg()
		}
		if amt.IsZero() {
			continue
		}
		sec := byKey[plSectionKey(a)]
		sec.Lines = append(sec.Lines, StatementLine{AccountID: id, Code: a.Code, Name: a.Name, Amount: amt})
		sec.Total = sec.Total.Add(amt)
	}
	for i := range out.Sections {
		sort.Slice(out.Sections[i].Lines, func(a, b int) bool { return out.Sections[i].Lines[a].Code < out.Sections[i].Lines[b].Code })
	}
	out.Revenue = byKey["revenue"].Total
	out.ReturnsDiscounts = byKey["revenue_contra"].Total
	out.NetSales = out.Revenue.Add(out.ReturnsDiscounts)
	out.CostOfSales = byKey["cogs"].Total
	out.GrossProfit = out.NetSales.Sub(out.CostOfSales)
	out.OtherIncome = byKey["other_income"].Total
	out.InventoryLosses = byKey["inventory_loss"].Total
	out.Expenses = byKey["operating"].Total
	out.NetProfit = out.GrossProfit.Add(out.OtherIncome).Sub(out.InventoryLosses).Sub(out.Expenses)
	return out, nil
}

// ---------------------------------------------------------------- balance sheet

// BalanceSheet is the statement of financial position as of a date.
type BalanceSheet struct {
	AsOf            Date      `json:"as_of"`
	FiscalYearStart Date      `json:"fiscal_year_start"`
	Assets          []Section `json:"assets"`
	Liabilities     []Section `json:"liabilities"`
	Equity          Section   `json:"equity"`
	// ProfitForYear is income − expenses from the fiscal year start to as_of; UnclosedPriorProfit is
	// the same for earlier years whose closing journal is not posted yet. Both are in Equity.
	ProfitForYear       dec.Decimal `json:"profit_for_year"`
	UnclosedPriorProfit dec.Decimal `json:"unclosed_prior_profit"`
	TotalAssets         dec.Decimal `json:"total_assets"`
	TotalLiabilities    dec.Decimal `json:"total_liabilities"`
	TotalEquity         dec.Decimal `json:"total_equity"`
	Difference          dec.Decimal `json:"difference"` // assets − liabilities − equity; zero when it balances
	Balanced            bool        `json:"balanced"`
}

var assetSections = []struct{ key, title string }{
	{"cash", "Cash"}, {"bank", "Bank and card clearing"}, {"receivable", "Receivables"},
	{"inventory", "Inventory"}, {"other", "Other current assets"}, {"fixed", "Fixed assets"},
}

var liabilitySections = []struct{ key, title string }{
	{"payable", "Payables"}, {"tax", "Taxes"}, {"other", "Other liabilities"},
}

// BalanceSheet returns assets, liabilities and equity as of a date, with the year's profit in equity.
func (s *Service) BalanceSheet(ctx context.Context, companyID uuid.UUID, asOf time.Time) (BalanceSheet, error) {
	asOf = orToday(asOf)
	out := BalanceSheet{AsOf: DateOf(asOf), Equity: Section{Key: "equity", Title: "Equity", Lines: []StatementLine{}}}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		fy, err := FiscalYearStart(ctx, tx, companyID, asOf)
		if err != nil {
			return err
		}
		out.FiscalYearStart = DateOf(fy)
		accts, err := loadAccounts(ctx, tx, companyID)
		if err != nil {
			return err
		}
		all, err := rangeTotals(ctx, tx, companyID, beginning, asOf, nil)
		if err != nil {
			return err
		}
		year, err := rangeTotals(ctx, tx, companyID, fy, asOf, nil)
		if err != nil {
			return err
		}
		build := func(defs []struct{ key, title string }) ([]Section, map[string]*Section) {
			secs := make([]Section, len(defs))
			idx := map[string]*Section{}
			for i, d := range defs {
				secs[i] = Section{Key: d.key, Title: d.title, Lines: []StatementLine{}}
			}
			for i := range secs {
				idx[secs[i].Key] = &secs[i]
			}
			return secs, idx
		}
		var aIdx, lIdx map[string]*Section
		out.Assets, aIdx = build(assetSections)
		out.Liabilities, lIdx = build(liabilitySections)
		allProfit, yearProfit := dec.Zero, dec.Zero
		for id, x := range all {
			a, ok := accts[id]
			if !ok {
				continue
			}
			switch a.Type {
			case "income", "expense":
				allProfit = allProfit.Sub(x.net())
				yearProfit = yearProfit.Sub(year[id].net())
				continue
			}
			amt := x.net()
			if a.Type != "asset" {
				amt = amt.Neg()
			}
			if amt.IsZero() {
				continue
			}
			line := StatementLine{AccountID: id, Code: a.Code, Name: a.Name, Amount: amt}
			var sec *Section
			switch a.Type {
			case "asset":
				if sec = aIdx[a.Subtype]; sec == nil {
					sec = aIdx["other"]
				}
			case "liability":
				if sec = lIdx[a.Subtype]; sec == nil {
					sec = lIdx["other"]
				}
			default:
				sec = &out.Equity
			}
			sec.Lines = append(sec.Lines, line)
			sec.Total = sec.Total.Add(amt)
		}
		out.ProfitForYear = yearProfit
		out.UnclosedPriorProfit = allProfit.Sub(yearProfit)
		if !out.UnclosedPriorProfit.IsZero() {
			out.Equity.Lines = append(out.Equity.Lines, StatementLine{Code: "", Name: "Retained earnings – earlier years not closed", Amount: out.UnclosedPriorProfit})
			out.Equity.Total = out.Equity.Total.Add(out.UnclosedPriorProfit)
		}
		out.Equity.Lines = append(out.Equity.Lines, StatementLine{Code: "", Name: "Profit for the year", Amount: yearProfit})
		out.Equity.Total = out.Equity.Total.Add(yearProfit)
		for _, secs := range [][]Section{out.Assets, out.Liabilities, {out.Equity}} {
			for i := range secs {
				sort.SliceStable(secs[i].Lines, func(a, b int) bool {
					la, lb := secs[i].Lines[a], secs[i].Lines[b]
					if (la.Code == "") != (lb.Code == "") {
						return lb.Code == "" // synthetic lines last
					}
					return la.Code < lb.Code
				})
			}
		}
		for _, sec := range out.Assets {
			out.TotalAssets = out.TotalAssets.Add(sec.Total)
		}
		for _, sec := range out.Liabilities {
			out.TotalLiabilities = out.TotalLiabilities.Add(sec.Total)
		}
		out.TotalEquity = out.Equity.Total
		out.Difference = out.TotalAssets.Sub(out.TotalLiabilities).Sub(out.TotalEquity)
		out.Balanced = out.Difference.IsZero()
		return nil
	})
	return out, err
}

// ---------------------------------------------------------------- general ledger and cash book

// GLRow is one posted line of an account with the running balance (debit − credit).
type GLRow struct {
	LineID     uuid.UUID   `json:"line_id"`
	JournalID  uuid.UUID   `json:"journal_id"`
	DocNo      string      `json:"doc_no"`
	Date       Date        `json:"date"`
	Kind       string      `json:"kind"`
	SourceType string      `json:"source_type"`
	SourceID   uuid.UUID   `json:"source_id"`
	Memo       string      `json:"memo"`
	PartyID    *uuid.UUID  `json:"party_id,omitempty"`
	PartyName  *string     `json:"party_name,omitempty"`
	Debit      dec.Decimal `json:"debit"`
	Credit     dec.Decimal `json:"credit"`
	Balance    dec.Decimal `json:"balance"`
}

// GLCursor is the keyset position in an account's lines.
type GLCursor struct {
	Date string    `json:"d"`
	ID   uuid.UUID `json:"id"`
}

// GLAccount identifies the account of a ledger.
type GLAccount struct {
	ID            uuid.UUID `json:"id"`
	Code          string    `json:"code"`
	Name          string    `json:"name"`
	Type          string    `json:"type"`
	NormalBalance string    `json:"normal_balance"` // debit or credit
}

// GeneralLedger is one page of an account's ledger. Balances are debit − credit.
type GeneralLedger struct {
	Account        GLAccount   `json:"account"`
	From           Date        `json:"from"`
	To             Date        `json:"to"`
	OpeningBalance dec.Decimal `json:"opening_balance"` // before the range
	PageOpening    dec.Decimal `json:"page_opening"`    // before the first row of this page
	PeriodDebit    dec.Decimal `json:"period_debit"`
	PeriodCredit   dec.Decimal `json:"period_credit"`
	ClosingBalance dec.Decimal `json:"closing_balance"` // at the end of the range
	Items          []GLRow     `json:"items"`
	NextCursor     string      `json:"next_cursor,omitempty"`
	Truncated      bool        `json:"truncated,omitempty"`
	next           *GLCursor
}

// Next returns the keyset position after this page, or nil on the last page.
func (g GeneralLedger) Next() *GLCursor { return g.next }

// glPageSQL is one page of an account's lines after a (doc_date, id) position.
const glPageSQL = `
SELECT l.id, l.journal_id, j.doc_no, l.doc_date, j.kind, j.source_type, j.source_id,
       coalesce(l.memo, j.memo, ''), l.party_id, p.name, l.debit, l.credit
FROM acct.journal_lines l
JOIN acct.journals j ON j.id = l.journal_id
LEFT JOIN core.parties p ON p.id = l.party_id
WHERE l.company_id = $1 AND l.account_id = $2 AND l.doc_date BETWEEN $3 AND $4
  AND (l.doc_date, l.id) > ($5, $6)
ORDER BY l.doc_date, l.id
LIMIT $7`

// glPageOpeningSQL sums an account's lines from the range start up to a cursor position.
const glPageOpeningSQL = `
SELECT coalesce(sum(debit - credit), 0) FROM acct.journal_lines
WHERE company_id = $1 AND account_id = $2 AND doc_date >= $3 AND doc_date <= $4 AND (doc_date, id) <= ($4, $5)`

// GLFilter selects a page of an account's ledger.
type GLFilter struct {
	CompanyID uuid.UUID
	AccountID uuid.UUID
	From, To  time.Time
	After     *GLCursor
	Limit     int
}

// GeneralLedger returns an account's lines in date order with running balances.
func (s *Service) GeneralLedger(ctx context.Context, f GLFilter) (GeneralLedger, error) {
	var out GeneralLedger
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = generalLedger(ctx, tx, f)
		return err
	})
	return out, err
}

func generalLedger(ctx context.Context, tx pgx.Tx, f GLFilter) (GeneralLedger, error) {
	var out GeneralLedger
	if f.Limit <= 0 {
		f.Limit = 200
	}
	if f.AccountID == uuid.Nil {
		e := apperr.Validation("account_required", "Choose the account.")
		e.Fields = map[string]string{"account_id": "required"}
		return out, e
	}
	err := tx.QueryRow(ctx, `SELECT id, code, name, type FROM acct.accounts WHERE id = $1 AND company_id = $2`, f.AccountID, f.CompanyID).
		Scan(&out.Account.ID, &out.Account.Code, &out.Account.Name, &out.Account.Type)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, apperr.NotFound("The account")
	}
	if err != nil {
		return out, err
	}
	out.Account.NormalBalance = normalSide(out.Account.Type)
	from, to := f.From, f.To
	if to.IsZero() {
		to = DateOf(time.Now()).Time
	}
	if from.IsZero() {
		if from, err = FiscalYearStart(ctx, tx, f.CompanyID, to); err != nil {
			return out, err
		}
	}
	if to.Before(from) {
		return out, apperr.Validation("bad_range", "to is before from")
	}
	out.From, out.To = DateOf(from), DateOf(to)
	ids := []uuid.UUID{f.AccountID}
	opening, err := rangeTotals(ctx, tx, f.CompanyID, beginning, from.AddDate(0, 0, -1), ids)
	if err != nil {
		return out, err
	}
	period, err := rangeTotals(ctx, tx, f.CompanyID, from, to, ids)
	if err != nil {
		return out, err
	}
	out.OpeningBalance = opening[f.AccountID].net()
	out.PeriodDebit, out.PeriodCredit = period[f.AccountID].debit, period[f.AccountID].credit
	out.ClosingBalance = out.OpeningBalance.Add(period[f.AccountID].net())

	afterDate, afterID := from.AddDate(0, 0, -1), uuid.Max
	out.PageOpening = out.OpeningBalance
	if f.After != nil {
		d, err := ParseDate(f.After.Date)
		if err != nil {
			return out, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
		}
		afterDate, afterID = d.Time, f.After.ID
		var before dec.Decimal
		if err := tx.QueryRow(ctx, glPageOpeningSQL, f.CompanyID, f.AccountID, from, afterDate, afterID).Scan(&before); err != nil {
			return out, err
		}
		out.PageOpening = out.OpeningBalance.Add(before)
	}
	rows, err := tx.Query(ctx, glPageSQL, f.CompanyID, f.AccountID, from, to, afterDate, afterID, f.Limit)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	bal := out.PageOpening
	var last GLCursor
	for rows.Next() {
		var r GLRow
		var d time.Time
		if err := rows.Scan(&r.LineID, &r.JournalID, &r.DocNo, &d, &r.Kind, &r.SourceType, &r.SourceID, &r.Memo, &r.PartyID, &r.PartyName, &r.Debit, &r.Credit); err != nil {
			return out, err
		}
		r.Date = DateOf(d)
		bal = bal.Add(r.Debit).Sub(r.Credit)
		r.Balance = bal
		last = GLCursor{Date: d.Format(dateLayout), ID: r.LineID}
		out.Items = append(out.Items, r)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(out.Items) == f.Limit {
		c := last
		out.next = &c
	}
	if out.Items == nil {
		out.Items = []GLRow{}
	}
	return out, nil
}

// CashBookAccount is one cash or bank account in the cash book.
type CashBookAccount struct {
	GeneralLedger
	Kind string `json:"kind"` // cash, bank, wallet
}

// CashBook is money in and out of every cash and bank account over a period.
type CashBook struct {
	From     Date              `json:"from"`
	To       Date              `json:"to"`
	Accounts []CashBookAccount `json:"accounts"`
	Opening  dec.Decimal       `json:"opening"`
	Receipts dec.Decimal       `json:"receipts"`
	Payments dec.Decimal       `json:"payments"`
	Closing  dec.Decimal       `json:"closing"`
}

// CashBook returns, per cash and bank account (or just accountID), the opening balance, the lines
// of the period (at most linesPerAccount, then Truncated is set; use the general ledger to page
// through all of them), receipts, payments and the closing balance.
func (s *Service) CashBook(ctx context.Context, companyID, accountID uuid.UUID, from, to time.Time, linesPerAccount int) (CashBook, error) {
	to = orToday(to)
	out := CashBook{From: DateOf(from), To: DateOf(to), Accounts: []CashBookAccount{}}
	if linesPerAccount <= 0 {
		linesPerAccount = 1000
	}
	money, err := s.ListMoneyAccounts(ctx, companyID)
	if err != nil {
		return out, err
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if from.IsZero() {
			fy, err := FiscalYearStart(ctx, tx, companyID, to)
			if err != nil {
				return err
			}
			from = fy
			out.From = DateOf(fy)
		}
		found := accountID == uuid.Nil
		for _, m := range money {
			if accountID != uuid.Nil && m.AccountID != accountID {
				continue
			}
			found = true
			gl, err := generalLedger(ctx, tx, GLFilter{CompanyID: companyID, AccountID: m.AccountID, From: from, To: to, Limit: linesPerAccount})
			if err != nil {
				return err
			}
			if gl.next != nil {
				gl.Truncated, gl.next = true, nil
			}
			out.Accounts = append(out.Accounts, CashBookAccount{GeneralLedger: gl, Kind: m.Kind})
			out.Opening = out.Opening.Add(gl.OpeningBalance)
			out.Receipts = out.Receipts.Add(gl.PeriodDebit)
			out.Payments = out.Payments.Add(gl.PeriodCredit)
			out.Closing = out.Closing.Add(gl.ClosingBalance)
		}
		if !found {
			return apperr.Validation("not_a_money_account", "the account is not an active cash or bank account")
		}
		return nil
	})
	return out, err
}

// ---------------------------------------------------------------- aging

// AgingRow is one party's open balance split by how long it is past due. Buckets hold documents
// still owed; Credits holds advances and credit notes (negative). Total = buckets + credits.
type AgingRow struct {
	PartyID   uuid.UUID   `json:"party_id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Phone     *string     `json:"phone,omitempty"`
	NotDue    dec.Decimal `json:"not_due"`
	D1to30    dec.Decimal `json:"d1_30"`
	D31to60   dec.Decimal `json:"d31_60"`
	D61to90   dec.Decimal `json:"d61_90"`
	Over90    dec.Decimal `json:"d90_plus"`
	Credits   dec.Decimal `json:"credits"`
	Total     dec.Decimal `json:"total"`
	OldestDue *Date       `json:"oldest_due,omitempty"`
}

// AgingTotals are the bucket totals of all parties, with the GL check.
type AgingTotals struct {
	NotDue  dec.Decimal `json:"not_due"`
	D1to30  dec.Decimal `json:"d1_30"`
	D31to60 dec.Decimal `json:"d31_60"`
	D61to90 dec.Decimal `json:"d61_90"`
	Over90  dec.Decimal `json:"d90_plus"`
	Credits dec.Decimal `json:"credits"`
	Total   dec.Decimal `json:"total"`
	// GLBalance is the control account net of advances (AR: 1300 + 2120, AP: 2100 + 1320) as of the
	// date, signed like Total; Difference is Total − GLBalance and is zero when the sub-ledger agrees.
	GLBalance  dec.Decimal `json:"gl_balance"`
	Difference dec.Decimal `json:"difference"`
}

// Aging is one page of an AR or AP aging report, largest balance first.
type Aging struct {
	Side   string      `json:"side"`
	AsOf   Date        `json:"as_of"`
	Items  []AgingRow  `json:"items"`
	Totals AgingTotals `json:"totals"`
	// Past is set when as_of is before today: open amounts are today's, so settlements made after
	// as_of are not added back.
	Past       bool   `json:"past"`
	NextCursor string `json:"next_cursor,omitempty"`
	next       *AgingCursor
}

// Next returns the keyset position after this page, or nil on the last page.
func (a Aging) Next() *AgingCursor { return a.next }

// AgingCursor is the keyset position (total descending, party id descending).
type AgingCursor struct {
	Total dec.Decimal `json:"t"`
	ID    uuid.UUID   `json:"id"`
}

// AgingFilter selects an aging page.
type AgingFilter struct {
	CompanyID uuid.UUID
	Side      string // ar or ap
	AsOf      time.Time
	After     *AgingCursor
	Limit     int
}

const agingBuckets = `
	coalesce(sum(o.open_amount) FILTER (WHERE o.open_amount > 0 AND o.due_date >= $3::date), 0),
	coalesce(sum(o.open_amount) FILTER (WHERE o.open_amount > 0 AND $3::date - o.due_date BETWEEN 1 AND 30), 0),
	coalesce(sum(o.open_amount) FILTER (WHERE o.open_amount > 0 AND $3::date - o.due_date BETWEEN 31 AND 60), 0),
	coalesce(sum(o.open_amount) FILTER (WHERE o.open_amount > 0 AND $3::date - o.due_date BETWEEN 61 AND 90), 0),
	coalesce(sum(o.open_amount) FILTER (WHERE o.open_amount > 0 AND $3::date - o.due_date > 90), 0),
	coalesce(sum(o.open_amount) FILTER (WHERE o.open_amount < 0), 0),
	coalesce(sum(o.open_amount), 0)`

// agingPageSQL is one page of parties, largest total first (keyset on total, party id).
// Open items are grouped and paged by party_id first; only the page's parties are then joined for
// their names (joining every open item to parties first cost ~3x at 13k open items).
const agingPageSQL = `
SELECT p.id, p.code, p.name, p.phone, a.not_due, a.d1_30, a.d31_60, a.d61_90, a.d90_plus, a.credits, a.total, a.oldest
FROM (
	SELECT o.party_id, ` + agingBuckets + `,
	       min(o.due_date) FILTER (WHERE o.open_amount > 0)
	FROM acct.open_items o
	WHERE o.company_id = $1 AND o.side = $2 AND o.open_amount <> 0 AND o.doc_date <= $3::date
	GROUP BY o.party_id
	HAVING sum(o.open_amount) < $4::numeric OR (sum(o.open_amount) = $4::numeric AND o.party_id < $5)
	ORDER BY sum(o.open_amount) DESC, o.party_id DESC
	LIMIT $6
) AS a(party_id, not_due, d1_30, d31_60, d61_90, d90_plus, credits, total, oldest)
JOIN core.parties p ON p.id = a.party_id
ORDER BY a.total DESC, a.party_id DESC`

const agingTotalsSQL = `
SELECT ` + agingBuckets + `
FROM acct.open_items o
WHERE o.company_id = $1 AND o.side = $2 AND o.open_amount <> 0 AND o.doc_date <= $3::date`

// AgingReport returns open receivables (side ar) or payables (side ap) by party and age bucket.
// Buckets count days past the due date: not due, 1–30, 31–60, 61–90, over 90.
func (s *Service) AgingReport(ctx context.Context, f AgingFilter) (Aging, error) {
	f.AsOf = orToday(f.AsOf)
	out := Aging{Side: f.Side, AsOf: DateOf(f.AsOf), Items: []AgingRow{}}
	if f.Side != SideAR && f.Side != SideAP {
		return out, apperr.Validation("invalid_query", "side must be ar or ap")
	}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	asOf := DateOf(f.AsOf).Time
	out.Past = asOf.Before(DateOf(time.Now()).Time)
	afterTotal, afterID := dec.S("99999999999999999999"), uuid.Max
	if f.After != nil {
		afterTotal, afterID = f.After.Total, f.After.ID
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, agingPageSQL, f.CompanyID, f.Side, asOf, afterTotal, afterID, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r AgingRow
			var oldest *time.Time
			if err := rows.Scan(&r.PartyID, &r.Code, &r.Name, &r.Phone, &r.NotDue, &r.D1to30, &r.D31to60, &r.D61to90, &r.Over90, &r.Credits, &r.Total, &oldest); err != nil {
				return err
			}
			if oldest != nil {
				d := DateOf(*oldest)
				r.OldestDue = &d
			}
			out.Items = append(out.Items, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if len(out.Items) == f.Limit {
			last := out.Items[len(out.Items)-1]
			out.next = &AgingCursor{Total: last.Total, ID: last.PartyID}
		}
		t := &out.Totals
		if err := tx.QueryRow(ctx, agingTotalsSQL, f.CompanyID, f.Side, asOf).
			Scan(&t.NotDue, &t.D1to30, &t.D31to60, &t.D61to90, &t.Over90, &t.Credits, &t.Total); err != nil {
			return err
		}
		control, advance := RoleAR, RoleCustomerAdvances
		if f.Side == SideAP {
			control, advance = RoleAP, RoleVendorAdvances
		}
		var accountIDs []uuid.UUID
		for _, role := range []string{control, advance} {
			id, err := AccountForRole(ctx, tx, f.CompanyID, role)
			if err != nil {
				return err
			}
			accountIDs = append(accountIDs, id)
		}
		gl, err := rangeTotals(ctx, tx, f.CompanyID, beginning, asOf, accountIDs)
		if err != nil {
			return err
		}
		for _, id := range accountIDs {
			t.GLBalance = t.GLBalance.Add(gl[id].net())
		}
		if f.Side == SideAP {
			t.GLBalance = t.GLBalance.Neg()
		}
		t.Difference = t.Total.Sub(t.GLBalance)
		return nil
	})
	return out, err
}
