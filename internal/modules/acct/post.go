// Package acct is the accounting module: chart of accounts, journal posting, party sub-ledgers,
// open items, payments and expenses. Every other module posts to the general ledger through Post.
package acct

import (
	"context"
	"fmt"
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
	periodStart := time.Date(j.Date.Year(), j.Date.Month(), 1, 0, 0, 0, 0, time.UTC)
	for i, l := range lines {
		accountID, err := res.resolve(l)
		if err != nil {
			return uuid.Nil, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.journal_lines (id, tenant_id, company_id, journal_id, doc_date, line_no, account_id, debit, credit, party_id, item_id, memo)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			ids.New(), id.TenantID, j.CompanyID, journalID, j.Date, i+1, accountID, l.Debit, l.Credit, nullUUID(l.PartyID), nullUUID(l.ItemID), nullStr(l.Memo)); err != nil {
			return uuid.Nil, fmt.Errorf("acct: insert journal line: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.gl_period_balances (tenant_id, company_id, account_id, period_start, debit, credit)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (tenant_id, company_id, account_id, period_start, branch_id)
			DO UPDATE SET debit = acct.gl_period_balances.debit + EXCLUDED.debit,
			              credit = acct.gl_period_balances.credit + EXCLUDED.credit`,
			id.TenantID, j.CompanyID, accountID, periodStart, l.Debit, l.Credit); err != nil {
			return uuid.Nil, fmt.Errorf("acct: period balance: %w", err)
		}
	}
	return journalID, nil
}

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
