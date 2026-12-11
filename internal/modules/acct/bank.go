package acct

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// BankAccount is a cash drawer, bank account or wallet: its GL account and its register details
// (docs/11-accounting.md §7.1). ID is the GL account's id.
type BankAccount struct {
	ID            uuid.UUID `json:"id"`
	AccountID     uuid.UUID `json:"account_id"`
	Code          string    `json:"code"`
	Name          string    `json:"name"`
	Kind          string    `json:"kind"` // cash, bank, wallet
	IsActive      bool      `json:"is_active"`
	BankName      string    `json:"bank_name,omitempty"`
	BranchName    string    `json:"branch_name,omitempty"`
	AccountTitle  string    `json:"account_title,omitempty"`
	AccountNumber string    `json:"account_number,omitempty"`
	IBAN          string    `json:"iban,omitempty"`
	// ReconcileFrom is where reconciliation starts; StatementOpeningBalance is the bank's balance
	// the day before it.
	ReconcileFrom           *Date        `json:"reconcile_from,omitempty"`
	StatementOpeningBalance *dec.Decimal `json:"statement_opening_balance,omitempty"`
	Notes                   string       `json:"notes,omitempty"`
	// Balance is the book balance today (debit − credit).
	Balance dec.Decimal `json:"balance"`
	// Version is the register row's version; 0 while the account has no register details yet.
	Version int `json:"version"`
}

// BankAccountInput creates a bank account (GL account + register row) or edits its register details.
// Code, Name and ParentID are used on create only; rename the GL account with PUT /acct/accounts/{id}.
type BankAccountInput struct {
	CompanyID               uuid.UUID    `json:"-"`
	Code                    string       `json:"code"`
	Name                    string       `json:"name"`
	ParentID                *uuid.UUID   `json:"parent_id,omitempty"`
	Kind                    string       `json:"kind"` // bank (default), cash, wallet
	BankName                string       `json:"bank_name"`
	BranchName              string       `json:"branch_name"`
	AccountTitle            string       `json:"account_title"`
	AccountNumber           string       `json:"account_number"`
	IBAN                    string       `json:"iban"`
	ReconcileFrom           *Date        `json:"reconcile_from"`
	StatementOpeningBalance *dec.Decimal `json:"statement_opening_balance"`
	Notes                   string       `json:"notes"`
	Version                 int          `json:"version"`
}

var bankKinds = map[string]string{"bank": "bank", "cash": "cash", "wallet": "bank"} // kind → GL subtype

const bankAccountSQL = `
SELECT a.id, a.code, a.name, a.subtype, a.is_active,
       EXISTS (SELECT 1 FROM acct.account_roles r WHERE r.account_id = a.id AND r.role = '` + RoleCardClearing + `') AS wallet,
       b.kind, coalesce(b.bank_name, ''), coalesce(b.branch_name, ''), coalesce(b.account_title, ''),
       coalesce(b.account_number, ''), coalesce(b.iban, ''), b.reconcile_from, b.statement_opening_balance,
       coalesce(b.notes, ''), coalesce(b.version, 0)
FROM acct.accounts a
LEFT JOIN acct.bank_accounts b ON b.id = a.id
WHERE a.company_id = $1 AND a.subtype IN ('cash', 'bank') AND NOT a.is_group`

func scanBankAccount(row pgx.Row) (BankAccount, error) {
	var (
		b       BankAccount
		subtype string
		wallet  bool
		kind    *string
		from    *time.Time
	)
	err := row.Scan(&b.ID, &b.Code, &b.Name, &subtype, &b.IsActive, &wallet, &kind, &b.BankName, &b.BranchName, &b.AccountTitle,
		&b.AccountNumber, &b.IBAN, &from, &b.StatementOpeningBalance, &b.Notes, &b.Version)
	b.AccountID = b.ID
	switch {
	case kind != nil:
		b.Kind = *kind
	case wallet:
		b.Kind = "wallet"
	default:
		b.Kind = subtype
	}
	if from != nil {
		d := DateOf(*from)
		b.ReconcileFrom = &d
	}
	return b, err
}

func getBankAccount(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (BankAccount, error) {
	b, err := scanBankAccount(tx.QueryRow(ctx, bankAccountSQL+` AND a.id = $2`, companyID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return b, apperr.NotFound("The bank account")
	}
	if err != nil {
		return b, err
	}
	err = tx.QueryRow(ctx, `SELECT coalesce(sum(debit - credit), 0) FROM acct.gl_period_balances WHERE company_id = $1 AND account_id = $2`,
		companyID, id).Scan(&b.Balance)
	return b, err
}

// ListBankAccounts returns every cash, bank and wallet account with its register details and book
// balance, active ones first, by code.
func (s *Service) ListBankAccounts(ctx context.Context, companyID uuid.UUID, includeInactive bool) ([]BankAccount, error) {
	out := []BankAccount{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		q := bankAccountSQL
		if !includeInactive {
			q += ` AND a.is_active`
		}
		rows, err := tx.Query(ctx, q+` ORDER BY a.is_active DESC, a.code`, companyID)
		if err != nil {
			return err
		}
		byID := map[uuid.UUID]int{}
		var accIDs []uuid.UUID
		for rows.Next() {
			b, err := scanBankAccount(rows)
			if err != nil {
				rows.Close()
				return err
			}
			byID[b.ID] = len(out)
			accIDs = append(accIDs, b.ID)
			out = append(out, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(accIDs) == 0 {
			return nil
		}
		totals, err := rangeTotals(ctx, tx, companyID, beginning, farFuture, accIDs)
		if err != nil {
			return err
		}
		for id, x := range totals {
			out[byID[id]].Balance = x.net()
		}
		return nil
	})
	return out, err
}

// GetBankAccount returns one cash, bank or wallet account.
func (s *Service) GetBankAccount(ctx context.Context, companyID, id uuid.UUID) (BankAccount, error) {
	var out BankAccount
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getBankAccount(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

func (in *BankAccountInput) normalize() {
	in.Code, in.Name = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name)
	in.BankName, in.BranchName = strings.TrimSpace(in.BankName), strings.TrimSpace(in.BranchName)
	in.AccountTitle, in.AccountNumber = strings.TrimSpace(in.AccountTitle), strings.TrimSpace(in.AccountNumber)
	in.IBAN = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(in.IBAN), " ", ""))
	if in.Kind == "" {
		in.Kind = "bank"
	}
	if in.StatementOpeningBalance != nil {
		v := dec.Money(*in.StatementOpeningBalance)
		in.StatementOpeningBalance = &v
	}
}

func (in BankAccountInput) reconcileFrom() *time.Time {
	if in.ReconcileFrom == nil || in.ReconcileFrom.IsZero() {
		return nil
	}
	t := in.ReconcileFrom.Time
	return &t
}

// CreateBankAccount adds a cash, bank or wallet account to the chart (type asset, subtype cash or
// bank) with its register details, in one transaction.
func (s *Service) CreateBankAccount(ctx context.Context, in BankAccountInput) (BankAccount, error) {
	in.normalize()
	fields := map[string]string{}
	if in.Code == "" {
		fields["code"] = "required"
	}
	if in.Name == "" {
		fields["name"] = "required"
	}
	subtype, ok := bankKinds[in.Kind]
	if !ok {
		fields["kind"] = "must be bank, cash or wallet"
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_bank_account", "The bank account is not valid.")
		e.Fields = fields
		return BankAccount{}, e
	}
	var out BankAccount
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if in.ParentID != nil {
			if err := checkParent(ctx, tx, in.CompanyID, *in.ParentID, "asset", uuid.Nil); err != nil {
				return err
			}
		}
		id := ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, parent_id, type, subtype)
			VALUES ($1, $2, $3, $4, $5, $6, 'asset', $7)`,
			id, who.TenantID, in.CompanyID, in.Code, in.Name, in.ParentID, subtype); err != nil {
			var pe *pgconn.PgError
			if errors.As(err, &pe) && pe.Code == "23505" {
				e := apperr.Conflict("duplicate_code", "An account with code %s already exists.", in.Code)
				e.Fields = map[string]string{"code": "already used"}
				return e
			}
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.bank_accounts (id, tenant_id, company_id, kind, bank_name, branch_name, account_title, account_number, iban,
			                                reconcile_from, statement_opening_balance, notes)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			id, who.TenantID, in.CompanyID, in.Kind, nullStr(in.BankName), nullStr(in.BranchName), nullStr(in.AccountTitle),
			nullStr(in.AccountNumber), nullStr(in.IBAN), in.reconcileFrom(), in.StatementOpeningBalance, nullStr(in.Notes)); err != nil {
			return err
		}
		var err error
		if out, err = getBankAccount(ctx, tx, in.CompanyID, id); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "acct.bank_account", id, audit.ActionCreate, nil, out); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventAccountChanged, "acct.account", id, map[string]any{"account_id": id, "code": out.Code, "action": "create"})
	})
	return out, err
}

// UpdateBankAccount sets the register details of a cash, bank or wallet account; the first call
// creates them (version 0), later calls need the current version.
func (s *Service) UpdateBankAccount(ctx context.Context, id uuid.UUID, in BankAccountInput) (BankAccount, error) {
	in.normalize()
	if _, ok := bankKinds[in.Kind]; !ok {
		e := apperr.Validation("invalid_bank_account", "The bank account is not valid.")
		e.Fields = map[string]string{"kind": "must be bank, cash or wallet"}
		return BankAccount{}, e
	}
	var out BankAccount
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if _, err := tx.Exec(ctx, `SELECT 1 FROM acct.bank_accounts WHERE id = $1 FOR UPDATE`, id); err != nil {
			return err
		}
		before, err := getBankAccount(ctx, tx, in.CompanyID, id)
		if err != nil {
			return err
		}
		if in.Version != before.Version {
			return apperr.Conflict("version_conflict", "The bank account was changed by someone else. Reload it and try again.")
		}
		if before.Version == 0 {
			_, err = tx.Exec(ctx, `
				INSERT INTO acct.bank_accounts (id, tenant_id, company_id, kind, bank_name, branch_name, account_title, account_number, iban,
				                                reconcile_from, statement_opening_balance, notes)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
				id, who.TenantID, in.CompanyID, in.Kind, nullStr(in.BankName), nullStr(in.BranchName), nullStr(in.AccountTitle),
				nullStr(in.AccountNumber), nullStr(in.IBAN), in.reconcileFrom(), in.StatementOpeningBalance, nullStr(in.Notes))
		} else {
			_, err = tx.Exec(ctx, `
				UPDATE acct.bank_accounts SET kind = $2, bank_name = $3, branch_name = $4, account_title = $5, account_number = $6, iban = $7,
				       reconcile_from = $8, statement_opening_balance = $9, notes = $10, updated_at = now(), version = version + 1
				WHERE id = $1`,
				id, in.Kind, nullStr(in.BankName), nullStr(in.BranchName), nullStr(in.AccountTitle), nullStr(in.AccountNumber), nullStr(in.IBAN),
				in.reconcileFrom(), in.StatementOpeningBalance, nullStr(in.Notes))
		}
		if err != nil {
			return err
		}
		if out, err = getBankAccount(ctx, tx, in.CompanyID, id); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "acct.bank_account", id, audit.ActionUpdate, before, out)
	})
	return out, err
}

// RegisterRow is a book line of a bank account with its reconciliation state.
type RegisterRow struct {
	GLRow
	// Cleared is true when the line is matched to a statement line, or dated before reconcile_from.
	Cleared         bool       `json:"cleared"`
	ClearedDate     *Date      `json:"cleared_date,omitempty"`
	StatementLineID *uuid.UUID `json:"statement_line_id,omitempty"`
	ChequeID        *uuid.UUID `json:"cheque_id,omitempty"`
	ChequeNo        string     `json:"cheque_no,omitempty"`
}

// BankRegister is one page of a bank account's book lines (the bank's GL, with clearing status).
type BankRegister struct {
	GeneralLedger
	Items []RegisterRow `json:"items"`
}

// BankRegister returns a page of a cash, bank or wallet account's lines with running balances,
// whether each is cleared on a statement, and the cheque behind it.
func (s *Service) BankRegister(ctx context.Context, f GLFilter) (BankRegister, error) {
	var out BankRegister
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		ba, err := getBankAccount(ctx, tx, f.CompanyID, f.AccountID)
		if err != nil {
			return err
		}
		gl, err := generalLedger(ctx, tx, f)
		if err != nil {
			return err
		}
		out.GeneralLedger = gl
		out.Items = make([]RegisterRow, len(gl.Items))
		lineIDs := make([]uuid.UUID, len(gl.Items))
		journalIDs := make([]uuid.UUID, len(gl.Items))
		idx := map[uuid.UUID]int{}
		for i, r := range gl.Items {
			out.Items[i] = RegisterRow{GLRow: r}
			if ba.ReconcileFrom != nil && r.Date.Time.Before(ba.ReconcileFrom.Time) {
				out.Items[i].Cleared = true
			}
			lineIDs[i], journalIDs[i] = r.LineID, r.JournalID
			idx[r.LineID] = i
		}
		out.GeneralLedger.Items = nil
		if len(lineIDs) == 0 {
			return nil
		}
		rows, err := tx.Query(ctx, `SELECT id, matched_line_id, txn_date FROM acct.bank_statement_lines
			WHERE bank_account_id = $1 AND matched_line_id = ANY($2)`, f.AccountID, lineIDs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sid, lid uuid.UUID
			var d time.Time
			if err := rows.Scan(&sid, &lid, &d); err != nil {
				rows.Close()
				return err
			}
			r := &out.Items[idx[lid]]
			cd := DateOf(d)
			r.Cleared, r.ClearedDate, r.StatementLineID = true, &cd, &sid
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT id, cheque_no, journal_id FROM acct.cheques WHERE company_id = $1 AND journal_id = ANY($2)`, f.CompanyID, journalIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		cheques := map[uuid.UUID]struct {
			id uuid.UUID
			no string
		}{}
		for rows.Next() {
			var cid, jid uuid.UUID
			var no string
			if err := rows.Scan(&cid, &no, &jid); err != nil {
				return err
			}
			cheques[jid] = struct {
				id uuid.UUID
				no string
			}{cid, no}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range out.Items {
			if c, ok := cheques[out.Items[i].JournalID]; ok {
				id := c.id
				out.Items[i].ChequeID, out.Items[i].ChequeNo = &id, c.no
			}
		}
		return nil
	})
	return out, err
}
