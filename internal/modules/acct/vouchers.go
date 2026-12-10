package acct

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// ManualLine is one line of a manual or opening journal, addressed by account code.
type ManualLine struct {
	AccountCode string      `json:"account_code"`
	Debit       dec.Decimal `json:"debit"`
	Credit      dec.Decimal `json:"credit"`
	PartyID     uuid.UUID   `json:"party_id"`
	Memo        string      `json:"memo"`
}

// ManualJournalInput is a journal entered by an accountant.
type ManualJournalInput struct {
	CompanyID uuid.UUID
	Date      time.Time
	Kind      string // manual (default) or opening
	Memo      string
	Lines     []ManualLine
}

// PostManualJournal posts a manual or opening journal.
func (s *Service) PostManualJournal(ctx context.Context, in ManualJournalInput) (uuid.UUID, error) {
	var journalID uuid.UUID
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		kind := in.Kind
		if kind == "" {
			kind = "manual"
		}
		lines := make([]Line, 0, len(in.Lines))
		for _, l := range in.Lines {
			lines = append(lines, Line{AccountCode: l.AccountCode, Debit: l.Debit, Credit: l.Credit, PartyID: l.PartyID, Memo: l.Memo})
		}
		var err error
		journalID, err = Post(ctx, tx, Journal{
			CompanyID: in.CompanyID, Date: in.Date, Kind: kind, SourceType: "acct.manual_journal", SourceID: ids.New(), Memo: in.Memo, Lines: lines,
		})
		if err == nil && journalID == uuid.Nil {
			return apperr.Validation("empty_journal", "the journal has no amounts")
		}
		return err
	})
	return journalID, err
}

// ExpenseLine is one expense account and amount.
type ExpenseLine struct {
	AccountCode string      `json:"account_code"`
	Amount      dec.Decimal `json:"amount"`
	Memo        string      `json:"memo"`
}

// ExpenseInput is a simple expense voucher paid from cash or bank (rent, utilities, salaries).
type ExpenseInput struct {
	CompanyID uuid.UUID
	Date      time.Time
	Method    string // cash or bank
	Notes     string
	Lines     []ExpenseLine
}

// ExpenseResult identifies a posted expense.
type ExpenseResult struct {
	ID        uuid.UUID   `json:"id"`
	DocNo     string      `json:"doc_no"`
	Total     dec.Decimal `json:"total"`
	JournalID uuid.UUID   `json:"journal_id"`
}

// RecordExpense posts Dr Expense accounts / Cr Cash or Bank.
func (s *Service) RecordExpense(ctx context.Context, in ExpenseInput) (ExpenseResult, error) {
	var out ExpenseResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if len(in.Lines) == 0 {
			return apperr.Validation("no_lines", "an expense needs at least one line")
		}
		role, err := MethodRole(in.Method)
		if err != nil {
			return err
		}
		paidFrom, err := AccountForRole(ctx, tx, in.CompanyID, role)
		if err != nil {
			return err
		}
		total := dec.Zero
		for _, l := range in.Lines {
			if !l.Amount.IsPositive() {
				return apperr.Validation("bad_amount", "expense amounts must be greater than zero")
			}
			total = total.Add(dec.Money(l.Amount))
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "acct.expense", "EXP")
		if err != nil {
			return err
		}
		expenseID := ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.expenses (id, tenant_id, company_id, doc_no, doc_date, paid_from_account_id, total, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			expenseID, id.TenantID, in.CompanyID, docNo, in.Date, paidFrom, total, nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
			return err
		}
		var lines []Line
		for i, l := range in.Lines {
			accountID, err := AccountByCode(ctx, tx, in.CompanyID, l.AccountCode)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO acct.expense_lines (id, tenant_id, expense_id, line_no, account_id, amount, memo)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				ids.New(), id.TenantID, expenseID, i+1, accountID, dec.Money(l.Amount), nullStr(l.Memo)); err != nil {
				return err
			}
			lines = append(lines, Line{AccountID: accountID, Debit: l.Amount, Memo: l.Memo})
		}
		lines = append(lines, Line{AccountID: paidFrom, Credit: total})
		journalID, err := Post(ctx, tx, Journal{CompanyID: in.CompanyID, Date: in.Date, SourceType: "acct.expense", SourceID: expenseID, Memo: "Expense " + docNo, Lines: lines})
		if err != nil {
			return err
		}
		out = ExpenseResult{ID: expenseID, DocNo: docNo, Total: total, JournalID: journalID}
		return nil
	})
	return out, err
}
