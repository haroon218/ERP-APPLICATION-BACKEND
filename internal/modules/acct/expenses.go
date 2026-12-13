package acct

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// SourceExpense is the journal source type of an expense voucher.
const SourceExpense = "acct.expense"

// EventExpenseCancelled is emitted when an expense is cancelled with a reversal journal.
const EventExpenseCancelled = "acct.expense.cancelled"

// ExpenseRow is one expense in the expense list (Accounts → Expenses).
type ExpenseRow struct {
	ID           uuid.UUID   `json:"id"`
	DocNo        string      `json:"doc_no"`
	Date         Date        `json:"doc_date"`
	PaidFromID   uuid.UUID   `json:"paid_from_account_id"`
	PaidFromCode string      `json:"paid_from_code"`
	PaidFrom     string      `json:"paid_from"`
	PartyID      *uuid.UUID  `json:"party_id"`
	PartyName    *string     `json:"party_name"`
	Total        dec.Decimal `json:"total"`
	Status       string      `json:"status"`
	Notes        *string     `json:"notes"`
	// Accounts names the expense heads of the lines in line order, e.g. "Rent, Utilities".
	Accounts  string    `json:"accounts"`
	CreatedAt time.Time `json:"created_at"`
}

// ExpenseLineRow is one line of an expense with its account.
type ExpenseLineRow struct {
	LineNo      int         `json:"line_no"`
	AccountID   uuid.UUID   `json:"account_id"`
	AccountCode string      `json:"account_code"`
	AccountName string      `json:"account_name"`
	Amount      dec.Decimal `json:"amount"`
	Memo        *string     `json:"memo"`
}

// ExpenseDetail is an expense with its lines, its journal and, once cancelled, the reversal.
type ExpenseDetail struct {
	ExpenseRow
	JournalID         *uuid.UUID       `json:"journal_id"`
	ReversalJournalID *uuid.UUID       `json:"reversal_journal_id"`
	CancelledAt       *time.Time       `json:"cancelled_at"`
	CancelReason      *string          `json:"cancel_reason"`
	Lines             []ExpenseLineRow `json:"lines"`
}

// ExpenseFilter narrows the expense list. Zero values mean no filter.
type ExpenseFilter struct {
	CompanyID uuid.UUID
	From, To  time.Time
	Status    string
	AccountID uuid.UUID // expenses with a line on this account
	Q         string    // part of the number or the notes
	After     *ExpenseCursor
	Limit     int
}

// ExpenseCursor is the keyset position of the expense list (newest first).
type ExpenseCursor struct {
	Date string    `json:"d"`
	ID   uuid.UUID `json:"id"`
}

const expenseCols = `e.id, e.doc_no, e.doc_date, e.paid_from_account_id, pa.code, pa.name, e.party_id, p.name, e.total, e.status, e.notes,
       coalesce((SELECT string_agg(a.name, ', ' ORDER BY l.line_no) FROM acct.expense_lines l JOIN acct.accounts a ON a.id = l.account_id
                 WHERE l.expense_id = e.id), ''),
       e.created_at`

const expenseFrom = `
FROM acct.expenses e
JOIN acct.accounts pa ON pa.id = e.paid_from_account_id
LEFT JOIN core.parties p ON p.id = e.party_id`

func scanExpense(row pgx.Row, e *ExpenseRow, extra ...any) error {
	var d time.Time
	dest := append([]any{&e.ID, &e.DocNo, &d, &e.PaidFromID, &e.PaidFromCode, &e.PaidFrom, &e.PartyID, &e.PartyName, &e.Total, &e.Status, &e.Notes, &e.Accounts, &e.CreatedAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		return err
	}
	e.Date = DateOf(d)
	return nil
}

// ListExpenses returns a company's expenses newest first, keyset on (doc_date, id).
func (s *Service) ListExpenses(ctx context.Context, f ExpenseFilter) ([]ExpenseRow, error) {
	out := []ExpenseRow{}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Status != "" && f.Status != "posted" && f.Status != "cancelled" {
		return out, apperr.Validation("invalid_query", "status must be posted or cancelled")
	}
	from, to := f.From, f.To
	if from.IsZero() {
		from = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if to.IsZero() {
		to = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	}
	afterDate, afterID := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC), uuid.Max
	if f.After != nil {
		d, err := ParseDate(f.After.Date)
		if err != nil {
			return out, apperr.Validation("invalid_cursor", "The cursor is not valid. Start again from the first page.")
		}
		afterDate, afterID = d.Time, f.After.ID
	}
	var account *uuid.UUID
	if f.AccountID != uuid.Nil {
		account = &f.AccountID
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+expenseCols+expenseFrom+`
			WHERE e.company_id = $1 AND e.doc_date BETWEEN $2 AND $3
			  AND ($4 = '' OR e.status = $4)
			  AND ($5::uuid IS NULL OR EXISTS (SELECT 1 FROM acct.expense_lines l WHERE l.expense_id = e.id AND l.account_id = $5))
			  AND ($6 = '' OR e.doc_no ILIKE '%' || $6 || '%' OR e.notes ILIKE '%' || $6 || '%')
			  AND (e.doc_date, e.id) < ($7, $8)
			ORDER BY e.doc_date DESC, e.id DESC
			LIMIT $9`,
			f.CompanyID, from, to, f.Status, account, f.Q, afterDate, afterID, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e ExpenseRow
			if err := scanExpense(rows, &e); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// GetExpense returns one expense with its lines and journals.
func (s *Service) GetExpense(ctx context.Context, companyID, expenseID uuid.UUID) (ExpenseDetail, error) {
	var out ExpenseDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getExpense(ctx, tx, companyID, expenseID)
		return err
	})
	return out, err
}

func getExpense(ctx context.Context, tx pgx.Tx, companyID, expenseID uuid.UUID) (ExpenseDetail, error) {
	var out ExpenseDetail
	err := scanExpense(tx.QueryRow(ctx, `SELECT `+expenseCols+`, e.cancelled_at, e.cancel_reason,
			(SELECT j.id FROM acct.journals j WHERE j.tenant_id = e.tenant_id AND j.source_type = '`+SourceExpense+`' AND j.source_id = e.id AND j.kind <> 'reversal' ORDER BY j.created_at LIMIT 1),
			(SELECT j.id FROM acct.journals j WHERE j.tenant_id = e.tenant_id AND j.source_type = '`+SourceExpense+`' AND j.source_id = e.id AND j.kind = 'reversal' ORDER BY j.created_at LIMIT 1)`+
		expenseFrom+` WHERE e.company_id = $1 AND e.id = $2`, companyID, expenseID),
		&out.ExpenseRow, &out.CancelledAt, &out.CancelReason, &out.JournalID, &out.ReversalJournalID)
	if err == pgx.ErrNoRows {
		return out, apperr.NotFound("expense")
	}
	if err != nil {
		return out, err
	}
	rows, err := tx.Query(ctx, `
		SELECT l.line_no, l.account_id, a.code, a.name, l.amount, l.memo
		FROM acct.expense_lines l JOIN acct.accounts a ON a.id = l.account_id
		WHERE l.expense_id = $1 ORDER BY l.line_no`, expenseID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Lines = []ExpenseLineRow{}
	for rows.Next() {
		var l ExpenseLineRow
		if err := rows.Scan(&l.LineNo, &l.AccountID, &l.AccountCode, &l.AccountName, &l.Amount, &l.Memo); err != nil {
			return out, err
		}
		out.Lines = append(out.Lines, l)
	}
	return out, rows.Err()
}

// CancelExpenseInput cancels a posted expense.
type CancelExpenseInput struct {
	CompanyID uuid.UUID `json:"-"`
	ExpenseID uuid.UUID `json:"-"`
	Reason    string    `json:"reason"`
	// DocDate dates the reversal; empty = the expense's own date.
	DocDate Date `json:"doc_date"`
}

// CancelExpense cancels a posted expense with a reversal journal (the same lines, debit and credit
// swapped). Posted documents are never deleted; the expense keeps its number with status cancelled.
func (s *Service) CancelExpense(ctx context.Context, in CancelExpenseInput) (ExpenseDetail, error) {
	var out ExpenseDetail
	if in.Reason == "" {
		return out, apperr.Validation("reason_required", "say why the expense is cancelled")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		cur, err := getExpense(ctx, tx, in.CompanyID, in.ExpenseID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM acct.expenses WHERE id = $1 FOR UPDATE`, in.ExpenseID); err != nil {
			return err
		}
		if cur.Status != "posted" {
			return apperr.Conflict("not_posted", "Expense %s is %s.", cur.DocNo, cur.Status)
		}
		if cur.JournalID == nil {
			return apperr.Conflict("no_journal", "Expense %s has no journal to reverse.", cur.DocNo)
		}
		var onStatement bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.bank_statement_lines WHERE matched_journal_id = $1)`, *cur.JournalID).Scan(&onStatement); err != nil {
			return err
		}
		if onStatement {
			return apperr.Conflict("matched_to_statement", "Expense %s is matched to a bank statement line; unmatch the line first.", cur.DocNo)
		}
		date := in.DocDate.Time
		if date.IsZero() {
			date = cur.Date.Time
		}
		if date.Before(cur.Date.Time) {
			return apperr.Validation("bad_date", "a cancellation cannot be dated before the expense")
		}
		rows, err := tx.Query(ctx, `
			SELECT l.account_id, l.debit, l.credit, l.memo FROM acct.journal_lines l
			WHERE l.tenant_id = $1 AND l.journal_id = $2 AND l.doc_date = $3 ORDER BY l.line_no`, id.TenantID, *cur.JournalID, cur.Date.Time)
		if err != nil {
			return err
		}
		var lines []Line
		for rows.Next() {
			var accountID uuid.UUID
			var debit, credit dec.Decimal
			var memo *string
			if err := rows.Scan(&accountID, &debit, &credit, &memo); err != nil {
				rows.Close()
				return err
			}
			lines = append(lines, Line{AccountID: accountID, Debit: credit, Credit: debit, Memo: derefStr(memo)})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		revID, err := Post(ctx, tx, Journal{
			CompanyID: in.CompanyID, Date: date, Kind: "reversal", SourceType: SourceExpense, SourceID: cur.ID,
			Memo: "Cancelled " + cur.DocNo + ": " + in.Reason, Reverses: *cur.JournalID, Lines: lines,
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.expenses SET status = 'cancelled', cancelled_at = now(), cancelled_by = $2, cancel_reason = $3, version = version + 1
			WHERE id = $1`, cur.ID, nullUUID(id.UserID), in.Reason); err != nil {
			return err
		}
		if out, err = getExpense(ctx, tx, in.CompanyID, cur.ID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, SourceExpense, cur.ID, audit.ActionCancel, map[string]any{"status": "posted"},
			map[string]any{"status": "cancelled", "reason": in.Reason, "reversal_journal_id": revID}); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventExpenseCancelled, SourceExpense, cur.ID, map[string]any{
			"expense_id": cur.ID, "company_id": in.CompanyID, "doc_no": cur.DocNo, "reversal_journal_id": revID,
		})
	})
	return out, err
}
