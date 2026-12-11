package acct

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Account is one account of the chart.
type Account struct {
	ID           uuid.UUID  `json:"id"`
	Code         string     `json:"code"`
	Name         string     `json:"name"`
	Type         string     `json:"type"`
	Subtype      string     `json:"subtype"`
	ParentID     *uuid.UUID `json:"parent_id,omitempty"`
	IsGroup      bool       `json:"is_group"`
	IsControl    bool       `json:"is_control"`
	CurrencyCode *string    `json:"currency_code,omitempty"`
	IsActive     bool       `json:"is_active"`
	Roles        []string   `json:"roles"`
	Version      int        `json:"version"`
}

const accountCols = `a.id, a.code, a.name, a.type, a.subtype, a.parent_id, a.is_group, a.is_control, a.currency_code, a.is_active, a.version,
	coalesce((SELECT array_agg(r.role ORDER BY r.role) FROM acct.account_roles r WHERE r.account_id = a.id AND r.category_id IS NULL), '{}')`

func scanAccount(row pgx.Row) (Account, error) {
	var a Account
	err := row.Scan(&a.ID, &a.Code, &a.Name, &a.Type, &a.Subtype, &a.ParentID, &a.IsGroup, &a.IsControl, &a.CurrencyCode, &a.IsActive, &a.Version, &a.Roles)
	return a, err
}

// AccountFilter narrows the account list. After is the last code of the previous page.
type AccountFilter struct {
	CompanyID uuid.UUID
	Type      string
	Q         string // code prefix or part of the name
	Active    *bool
	After     string
	Limit     int
}

// ListAccounts returns accounts ordered by code, one page at a time (keyset on code).
func (s *Service) ListAccounts(ctx context.Context, f AccountFilter) ([]Account, error) {
	if f.Limit <= 0 {
		f.Limit = 100
	}
	var out []Account
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+accountCols+`
			FROM acct.accounts a
			WHERE a.company_id = $1 AND a.code > $2
			  AND ($3 = '' OR a.type = $3)
			  AND ($4 = '' OR a.code LIKE $4 || '%' OR a.name ILIKE '%' || $4 || '%')
			  AND ($5::boolean IS NULL OR a.is_active = $5)
			ORDER BY a.code
			LIMIT $6`, f.CompanyID, f.After, f.Type, strings.TrimSpace(f.Q), f.Active, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// GetAccount returns one account of the company.
func (s *Service) GetAccount(ctx context.Context, companyID, accountID uuid.UUID) (Account, error) {
	var a Account
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		a, err = getAccount(ctx, tx, companyID, accountID)
		return err
	})
	return a, err
}

func getAccount(ctx context.Context, tx pgx.Tx, companyID, accountID uuid.UUID) (Account, error) {
	a, err := scanAccount(tx.QueryRow(ctx, `SELECT `+accountCols+` FROM acct.accounts a WHERE a.id = $1 AND a.company_id = $2`, accountID, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return a, apperr.NotFound("The account")
	}
	return a, err
}

// AccountInput creates or edits an account. Code and type are fixed once the account exists.
type AccountInput struct {
	CompanyID    uuid.UUID  `json:"-"`
	Code         string     `json:"code"`
	Name         string     `json:"name"`
	Type         string     `json:"type"`
	Subtype      string     `json:"subtype"`
	ParentID     *uuid.UUID `json:"parent_id"`
	IsGroup      bool       `json:"is_group"`
	CurrencyCode *string    `json:"currency_code"`
	IsActive     *bool      `json:"is_active"`
	Version      int        `json:"version"`
}

var accountTypes = map[string]bool{"asset": true, "liability": true, "equity": true, "income": true, "expense": true}

// accountSubtypes lists the subtypes the reports understand, per type.
var accountSubtypes = map[string]map[string]bool{
	"asset":     {"cash": true, "bank": true, "receivable": true, "inventory": true, "fixed": true, "other": true},
	"liability": {"payable": true, "tax": true, "other": true},
	"equity":    {"capital": true, "retained": true, "other": true},
	"income":    {"revenue": true, "revenue_contra": true, "other_income": true},
	"expense":   {"cogs": true, "inventory_loss": true, "operating": true, "other": true},
}

// CreateAccount adds an account to the chart. Control accounts are created only by the seed.
func (s *Service) CreateAccount(ctx context.Context, in AccountInput) (Account, error) {
	in.Code, in.Name = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name)
	fields := map[string]string{}
	if in.Code == "" {
		fields["code"] = "required"
	}
	if in.Name == "" {
		fields["name"] = "required"
	}
	if !accountTypes[in.Type] {
		fields["type"] = "must be asset, liability, equity, income or expense"
	}
	if in.Subtype == "" {
		in.Subtype = "other"
		if in.Type == "expense" {
			in.Subtype = "operating"
		} else if in.Type == "income" {
			in.Subtype = "other_income"
		}
	}
	if accountTypes[in.Type] && !accountSubtypes[in.Type][in.Subtype] {
		fields["subtype"] = "not a subtype of " + in.Type
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_account", "The account is not valid.")
		e.Fields = fields
		return Account{}, e
	}
	var out Account
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if in.ParentID != nil {
			if err := checkParent(ctx, tx, in.CompanyID, *in.ParentID, in.Type, uuid.Nil); err != nil {
				return err
			}
		}
		id := ids.New()
		active := in.IsActive == nil || *in.IsActive
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, parent_id, type, subtype, is_group, currency_code, is_active)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			id, who.TenantID, in.CompanyID, in.Code, in.Name, in.ParentID, in.Type, in.Subtype, in.IsGroup, in.CurrencyCode, active); err != nil {
			var pe *pgconn.PgError
			if errors.As(err, &pe) && pe.Code == "23505" {
				e := apperr.Conflict("duplicate_code", "An account with code %s already exists.", in.Code)
				e.Fields = map[string]string{"code": "already used"}
				return e
			}
			return err
		}
		var err error
		if out, err = getAccount(ctx, tx, in.CompanyID, id); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "acct.account", id, audit.ActionCreate, nil, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventAccountChanged, "acct.account", id, map[string]any{"account_id": id, "code": out.Code, "action": "create"})
	})
	return out, err
}

// UpdateAccount edits name, subtype, parent, currency and the active flag. The code and type are
// fixed; an account mapped to a role cannot be deactivated.
func (s *Service) UpdateAccount(ctx context.Context, accountID uuid.UUID, in AccountInput) (Account, error) {
	var out Account
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		before, err := getAccount(ctx, tx, in.CompanyID, accountID)
		if err != nil {
			return err
		}
		if in.Version != before.Version {
			return apperr.Conflict("version_conflict", "The account was changed by someone else. Reload it and try again.")
		}
		if in.Code != "" && in.Code != before.Code {
			return apperr.Validation("code_fixed", "The account code cannot be changed.")
		}
		if in.Type != "" && in.Type != before.Type {
			return apperr.Validation("type_fixed", "The account type cannot be changed.")
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = before.Name
		}
		subtype := in.Subtype
		if subtype == "" {
			subtype = before.Subtype
		}
		if !accountSubtypes[before.Type][subtype] {
			e := apperr.Validation("invalid_account", "The account is not valid.")
			e.Fields = map[string]string{"subtype": "not a subtype of " + before.Type}
			return e
		}
		if before.IsControl && subtype != before.Subtype {
			return apperr.Validation("control_account", "The subtype of a control account cannot be changed.")
		}
		active := before.IsActive
		if in.IsActive != nil {
			active = *in.IsActive
		}
		if !active && before.IsActive && len(before.Roles) > 0 {
			return apperr.Conflict("account_in_use", "The account is mapped to the role %q; map the role to another account first.", before.Roles[0])
		}
		if in.ParentID != nil {
			if err := checkParent(ctx, tx, in.CompanyID, *in.ParentID, before.Type, accountID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.accounts SET name = $3, subtype = $4, parent_id = $5, currency_code = $6, is_active = $7,
			       version = version + 1, updated_at = now()
			WHERE id = $1 AND company_id = $2`,
			accountID, in.CompanyID, name, subtype, in.ParentID, in.CurrencyCode, active); err != nil {
			return err
		}
		if out, err = getAccount(ctx, tx, in.CompanyID, accountID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "acct.account", accountID, audit.ActionUpdate, before, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventAccountChanged, "acct.account", accountID, map[string]any{"account_id": accountID, "code": out.Code, "action": "update"})
	})
	return out, err
}

func checkParent(ctx context.Context, tx pgx.Tx, companyID, parentID uuid.UUID, typ string, self uuid.UUID) error {
	if parentID == self {
		return apperr.Validation("bad_parent", "An account cannot be its own parent.")
	}
	var ptype string
	var group bool
	err := tx.QueryRow(ctx, `SELECT type, is_group FROM acct.accounts WHERE id = $1 AND company_id = $2`, parentID, companyID).Scan(&ptype, &group)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.Validation("bad_parent", "The parent account does not exist.")
	}
	if err != nil {
		return err
	}
	if !group || ptype != typ {
		return apperr.Validation("bad_parent", "The parent must be a group account of the same type.")
	}
	return nil
}

// RoleMapping is one role → account mapping (company default or item-category override).
type RoleMapping struct {
	Role        string     `json:"role"`
	CategoryID  *uuid.UUID `json:"category_id,omitempty"`
	AccountID   uuid.UUID  `json:"account_id"`
	AccountCode string     `json:"account_code"`
	AccountName string     `json:"account_name"`
}

// ListAccountRoles returns every role mapping of the company, ordered by role.
func (s *Service) ListAccountRoles(ctx context.Context, companyID uuid.UUID) ([]RoleMapping, error) {
	var out []RoleMapping
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT r.role, r.category_id, a.id, a.code, a.name
			FROM acct.account_roles r JOIN acct.accounts a ON a.id = r.account_id
			WHERE r.company_id = $1
			ORDER BY r.role, r.category_id NULLS FIRST`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m RoleMapping
			if err := rows.Scan(&m.Role, &m.CategoryID, &m.AccountID, &m.AccountCode, &m.AccountName); err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

// MoneyAccount is a cash drawer, bank account or wallet that payments can use.
type MoneyAccount struct {
	ID        uuid.UUID `json:"id"`
	AccountID uuid.UUID `json:"account_id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"` // cash, bank, wallet
}

// ListMoneyAccounts returns the active cash and bank accounts. The kind comes from the bank-account
// register when the account has details there; otherwise it is the GL subtype, and the card and
// wallet clearing account has kind wallet. The id is the account id.
func (s *Service) ListMoneyAccounts(ctx context.Context, companyID uuid.UUID) ([]MoneyAccount, error) {
	var out []MoneyAccount
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT a.id, a.code, a.name, a.subtype,
			       EXISTS (SELECT 1 FROM acct.account_roles r WHERE r.account_id = a.id AND r.role = $2),
			       (SELECT b.kind FROM acct.bank_accounts b WHERE b.id = a.id)
			FROM acct.accounts a
			WHERE a.company_id = $1 AND a.subtype IN ('cash','bank') AND a.is_active AND NOT a.is_group
			ORDER BY a.code`, companyID, RoleCardClearing)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m MoneyAccount
			var wallet bool
			var kind *string
			if err := rows.Scan(&m.AccountID, &m.Code, &m.Name, &m.Kind, &wallet, &kind); err != nil {
				return err
			}
			m.ID = m.AccountID
			switch {
			case kind != nil:
				m.Kind = *kind
			case wallet:
				m.Kind = "wallet"
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}
