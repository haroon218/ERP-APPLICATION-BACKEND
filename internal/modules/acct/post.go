// Package acct is the accounting module: chart of accounts, journal posting, party sub-ledgers,
// open items, payments and expenses. Every other module posts to the general ledger through Post.
package acct

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Line is one journal line. Give exactly one of Role, AccountID or AccountCode.
type Line struct {
	Role        string    // resolved through acct.account_roles (category override, then company default)
	AccountID   uuid.UUID // explicit account
	AccountCode string    // explicit account by code
	CategoryID  uuid.UUID // item category, for role overrides
	Debit       dec.Decimal
	Credit      dec.Decimal
	PartyID     uuid.UUID
	ItemID      uuid.UUID
	Memo        string
}

// Journal is a balanced set of lines caused by one source document.
type Journal struct {
	CompanyID  uuid.UUID
	Date       time.Time
	Kind       string // auto (default), manual, reversal, opening, closing
	SourceType string
	SourceID   uuid.UUID
	Memo       string
	Reverses   uuid.UUID
	Lines      []Line
}

// Dr builds a debit line for a role.
func Dr(role string, amount dec.Decimal) Line { return Line{Role: role, Debit: amount} }

// Cr builds a credit line for a role.
func Cr(role string, amount dec.Decimal) Line { return Line{Role: role, Credit: amount} }

// WithParty returns the line with a party set.
func (l Line) WithParty(id uuid.UUID) Line { l.PartyID = id; return l }

// WithItem returns the line with an item and its category set.
func (l Line) WithItem(itemID, categoryID uuid.UUID) Line {
	l.ItemID, l.CategoryID = itemID, categoryID
	return l
}

// WithMemo returns the line with a memo.
func (l Line) WithMemo(m string) Line { l.Memo = m; return l }

// Post writes a journal and its lines and updates the period balances, inside the caller's
// transaction. Zero-amount lines are dropped. It fails when the journal does not balance; the
// database re-checks this at commit with a deferred constraint trigger.
// A journal whose lines are all zero is skipped and uuid.Nil is returned.
func Post(ctx context.Context, tx pgx.Tx, j Journal) (uuid.UUID, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return uuid.Nil, tenancy.ErrNoIdentity
	}
	lines := make([]Line, 0, len(j.Lines))
	debit, credit := dec.Zero, dec.Zero
	for _, l := range j.Lines {
		l.Debit, l.Credit = dec.Money(l.Debit), dec.Money(l.Credit)
		if l.Debit.IsNegative() || l.Credit.IsNegative() {
			// A negative debit is a credit and the other way round.
			l.Debit, l.Credit = l.Credit.Neg(), l.Debit.Neg()
		}
		if l.Debit.IsZero() && l.Credit.IsZero() {
			continue
		}
		if !l.Debit.IsZero() && !l.Credit.IsZero() {
			return uuid.Nil, fmt.Errorf("acct: line has both debit and credit")
		}
		debit, credit = debit.Add(l.Debit), credit.Add(l.Credit)
		lines = append(lines, l)
	}
	if len(lines) == 0 {
		return uuid.Nil, nil
	}
	if !debit.Equal(credit) {
		return uuid.Nil, apperr.Validation("journal_unbalanced", "journal for %s is not balanced: debit %s, credit %s", j.SourceType, debit, credit)
	}
	if len(lines) < 2 {
		return uuid.Nil, apperr.Validation("journal_too_short", "a journal needs at least two lines")
	}
	tenancy.MarkPosting(ctx, j.SourceType) // posting duration metric (erp_posting_duration_seconds)
	if err := checkPeriodOpen(ctx, tx, j.CompanyID, j.Date); err != nil {
		return uuid.Nil, err
	}
	res, err := newResolver(ctx, tx, j.CompanyID)
	if err != nil {
		return uuid.Nil, err
	}
	kind := j.Kind
	if kind == "" {
		kind = "auto"
	}
	docNo, err := numbering.Next(ctx, tx, j.CompanyID, "acct.journal", "JV")
	if err != nil {
		return uuid.Nil, err
	}
	journalID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.journals (id, tenant_id, company_id, doc_no, doc_date, kind, source_type, source_id, memo, reverses_journal_id, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		journalID, id.TenantID, j.CompanyID, docNo, j.Date, kind, j.SourceType, j.SourceID, j.Memo, nullUUID(j.Reverses), nullUUID(id.UserID)); err != nil {
		return uuid.Nil, fmt.Errorf("acct: insert journal: %w", err)
	}
	if err := insertLines(ctx, tx, id.TenantID, j, journalID, lines, res); err != nil {
		return uuid.Nil, err
	}
	return journalID, nil
}

// insertLines writes all lines of a journal in one statement and adds them to the period balances
// in a second one, so a 5,000-line payroll journal costs two round trips instead of 10,000.
// Accounts are resolved before anything is written, in line order, so the first bad line is the one
// reported. line_no is the line's position in lines, starting at 1.
func insertLines(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, j Journal, journalID uuid.UUID, lines []Line, res *resolver) error {
	n := len(lines)
	var (
		lineIDs  = make([]uuid.UUID, n)
		accounts = make([]uuid.UUID, n)
		debits   = make([]string, n)
		credits  = make([]string, n)
		parties  = make([]*uuid.UUID, n)
		items    = make([]*uuid.UUID, n)
		memos    = make([]*string, n)
		totals   = map[uuid.UUID]*[2]dec.Decimal{}
	)
	for i, l := range lines {
		accountID, err := res.resolve(l)
		if err != nil {
			return err
		}
		lineIDs[i], accounts[i] = ids.New(), accountID
		debits[i], credits[i] = l.Debit.String(), l.Credit.String()
		parties[i], items[i], memos[i] = nullUUID(l.PartyID), nullUUID(l.ItemID), nullStr(l.Memo)
		t := totals[accountID]
		if t == nil {
			t = &[2]dec.Decimal{dec.Zero, dec.Zero}
			totals[accountID] = t
		}
		t[0], t[1] = t[0].Add(l.Debit), t[1].Add(l.Credit)
	}
	if _, err := tx.Exec(ctx, insertLinesSQL,
		tenantID, j.CompanyID, journalID, j.Date, lineIDs, accounts, debits, credits, parties, items, memos); err != nil {
		return fmt.Errorf("acct: insert journal lines: %w", err)
	}

	// One row per account: ON CONFLICT DO UPDATE may not touch the same row twice in a statement.
	// Accounts go in id order so concurrent postings lock balance rows in the same order.
	accIDs := make([]uuid.UUID, 0, len(totals))
	for acc := range totals {
		accIDs = append(accIDs, acc)
	}
	sort.Slice(accIDs, func(a, b int) bool { return bytes.Compare(accIDs[a][:], accIDs[b][:]) < 0 })
	sumDr, sumCr := make([]string, len(accIDs)), make([]string, len(accIDs))
	for i, acc := range accIDs {
		sumDr[i], sumCr[i] = totals[acc][0].String(), totals[acc][1].String()
	}
	periodStart := time.Date(j.Date.Year(), j.Date.Month(), 1, 0, 0, 0, 0, time.UTC)
	if _, err := tx.Exec(ctx, upsertPeriodSQL, tenantID, j.CompanyID, periodStart, accIDs, sumDr, sumCr); err != nil {
		return fmt.Errorf("acct: period balance: %w", err)
	}
	return nil
}

// checkPeriodOpen is the posting gate, one round trip before anything is written:
//   - it takes the company's posting lock in shared mode (postings never wait for each other; a
//     year-end close takes it exclusively, so it waits for postings in flight and holds new ones
//     until it commits, and no late line can slip into a year being closed);
//   - a date inside a closed fiscal period is refused with period_closed (the journal line guard,
//     core.assert_period_open, enforces the same rule in the database);
//   - a date inside a closed fiscal year is refused with year_closed (reopen the year first).
func checkPeriodOpen(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, date time.Time) error {
	// Two statements in one round trip: the check must run after the lock is granted, so that (in
	// READ COMMITTED) its snapshot sees a year close that committed while this posting waited.
	var periodClosed, yearClosed bool
	b := &pgx.Batch{}
	b.Queue(`SELECT pg_advisory_xact_lock_shared(hashtextextended('acct.post:' || $1::text, 0))`, companyID)
	b.Queue(`
		SELECT EXISTS (SELECT 1 FROM core.fiscal_periods
		               WHERE company_id = $1 AND $2::date BETWEEN start_date AND end_date AND status = 'closed'),
		       EXISTS (SELECT 1 FROM acct.year_closings
		               WHERE company_id = $1 AND status = 'closed' AND end_date >= $2::date AND start_date <= $2::date)`,
		companyID, date)
	br := tx.SendBatch(ctx, b)
	if _, err := br.Exec(); err != nil {
		_ = br.Close()
		return fmt.Errorf("acct: posting lock: %w", err)
	}
	if err := br.QueryRow().Scan(&periodClosed, &yearClosed); err != nil {
		_ = br.Close()
		return fmt.Errorf("acct: period check: %w", err)
	}
	if err := br.Close(); err != nil {
		return fmt.Errorf("acct: period check: %w", err)
	}
	if periodClosed {
		return apperr.Validation("period_closed", "the accounting period containing %s is closed", date.Format("2006-01-02"))
	}
	if yearClosed {
		return apperr.Validation("year_closed", "the fiscal year containing %s is closed; reopen it to post into it", date.Format("2006-01-02"))
	}
	return nil
}

// lockPosting takes the company's posting lock exclusively (see checkPeriodOpen).
func lockPosting(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('acct.post:' || $1::text, 0))`, companyID)
	return err
}

// insertLinesSQL writes every line of a journal in one statement; line_no is the array position.
// Row triggers (the line guard) still fire for every row of an INSERT … SELECT. COPY is not an
// option: PostgreSQL refuses COPY FROM on a table with row-level security.
const insertLinesSQL = `
	INSERT INTO acct.journal_lines (id, tenant_id, company_id, journal_id, doc_date, line_no, account_id, debit, credit, party_id, item_id, memo)
	SELECT l.id, $1, $2, $3, $4, l.n, l.account_id, l.debit, l.credit, l.party_id, l.item_id, l.memo
	FROM unnest($5::uuid[], $6::uuid[], $7::numeric[], $8::numeric[], $9::uuid[], $10::uuid[], $11::text[])
	     WITH ORDINALITY AS l(id, account_id, debit, credit, party_id, item_id, memo, n)
	ORDER BY l.n`

// upsertPeriodSQL adds one row per account to the month's period balances.
const upsertPeriodSQL = `
	INSERT INTO acct.gl_period_balances (tenant_id, company_id, account_id, period_start, debit, credit)
	SELECT $1, $2, b.account_id, $3, b.debit, b.credit
	FROM unnest($4::uuid[], $5::numeric[], $6::numeric[]) WITH ORDINALITY AS b(account_id, debit, credit, n)
	ORDER BY b.n
	ON CONFLICT (tenant_id, company_id, account_id, period_start, branch_id)
	DO UPDATE SET debit = acct.gl_period_balances.debit + EXCLUDED.debit,
	              credit = acct.gl_period_balances.credit + EXCLUDED.credit`

// resolver maps roles and codes to account ids for one company.
type resolver struct {
	roles map[string]uuid.UUID // key: role or role|category
	codes map[string]uuid.UUID
}

func newResolver(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) (*resolver, error) {
	r := &resolver{roles: map[string]uuid.UUID{}, codes: map[string]uuid.UUID{}}
	rows, err := tx.Query(ctx, `SELECT role, category_id, account_id FROM acct.account_roles WHERE company_id = $1`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var role string
		var cat *uuid.UUID
		var acc uuid.UUID
		if err := rows.Scan(&role, &cat, &acc); err != nil {
			return nil, err
		}
		if cat != nil {
			r.roles[role+"|"+cat.String()] = acc
		} else {
			r.roles[role] = acc
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows2, err := tx.Query(ctx, `SELECT code, id FROM acct.accounts WHERE company_id = $1 AND is_active AND NOT is_group`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows2.Close()
	for rows2.Next() {
		var code string
		var acc uuid.UUID
		if err := rows2.Scan(&code, &acc); err != nil {
			return nil, err
		}
		r.codes[code] = acc
	}
	return r, rows2.Err()
}

func (r *resolver) resolve(l Line) (uuid.UUID, error) {
	switch {
	case l.AccountID != uuid.Nil:
		return l.AccountID, nil
	case l.AccountCode != "":
		if acc, ok := r.codes[l.AccountCode]; ok {
			return acc, nil
		}
		return uuid.Nil, apperr.Validation("account_not_found", "account %s does not exist", l.AccountCode)
	case l.Role != "":
		if l.CategoryID != uuid.Nil {
			if acc, ok := r.roles[l.Role+"|"+l.CategoryID.String()]; ok {
				return acc, nil
			}
		}
		if acc, ok := r.roles[l.Role]; ok {
			return acc, nil
		}
		return uuid.Nil, apperr.Validation("account_role_unmapped", "no account is mapped to role %q for this company", l.Role)
	}
	return uuid.Nil, fmt.Errorf("acct: journal line has no account")
}

// AccountForRole returns the company-level account mapped to a role.
func AccountForRole(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, role string) (uuid.UUID, error) {
	var acc uuid.UUID
	err := tx.QueryRow(ctx, `SELECT account_id FROM acct.account_roles WHERE company_id = $1 AND role = $2 AND category_id IS NULL`, companyID, role).Scan(&acc)
	if err == pgx.ErrNoRows {
		return uuid.Nil, apperr.Validation("account_role_unmapped", "no account is mapped to role %q for this company", role)
	}
	return acc, err
}

// AccountByCode returns an account id by its code.
func AccountByCode(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, code string) (uuid.UUID, error) {
	var acc uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM acct.accounts WHERE company_id = $1 AND code = $2`, companyID, code).Scan(&acc)
	if err == pgx.ErrNoRows {
		return uuid.Nil, apperr.Validation("account_not_found", "account %s does not exist", code)
	}
	return acc, err
}

// MethodRole maps a payment method to the account role that holds the money.
func MethodRole(method string) (string, error) {
	switch method {
	case "cash", "":
		return RoleCash, nil
	case "bank", "cheque":
		return RoleBank, nil
	case "card", "wallet":
		return RoleCardClearing, nil
	}
	return "", apperr.Validation("bad_payment_method", "unknown payment method %q", method)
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
