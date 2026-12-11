package acct

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// SourceManualJournal is the source type of journals entered by an accountant.
const SourceManualJournal = "acct.manual_journal"

// ManualLine is one line of a manual or opening journal, addressed by account code or id.
// A line on a control account (AR, AP, Loans Receivable) needs a party; it also writes the party's
// ledger row and an open item, so the sub-ledger keeps matching the control account.
type ManualLine struct {
	AccountCode string      `json:"account_code"`
	AccountID   uuid.UUID   `json:"account_id"`
	Debit       dec.Decimal `json:"debit"`
	Credit      dec.Decimal `json:"credit"`
	PartyID     uuid.UUID   `json:"party_id"`
	DueDate     *Date       `json:"due_date"`
	Memo        string      `json:"memo"`
}

// ManualJournalInput is a journal entered by an accountant.
type ManualJournalInput struct {
	CompanyID uuid.UUID    `json:"-"`
	Date      time.Time    `json:"-"`
	DocDate   Date         `json:"doc_date"`
	Kind      string       `json:"kind"` // manual (default) or opening
	Memo      string       `json:"memo"`
	Lines     []ManualLine `json:"lines"`
}

// systemRoles are accounts kept by their own sub-ledgers: stock value must equal the stock ledger
// and advances must equal the advance open items. Manual journals may not touch them.
var systemRoles = map[string]string{
	RoleInventory:        "use a stock adjustment",
	RoleWIP:              "use a work order",
	RoleCustomerAdvances: "use Receive Payment",
	RoleVendorAdvances:   "use Pay Vendor",
}

// controlSides maps the role of a control account to its side of the party ledger.
var controlSides = map[string]string{RoleAR: SideAR, RoleAP: SideAP, RoleLoansReceivable: SideLoan}

type manualAccount struct {
	id      uuid.UUID
	code    string
	control bool
	side    string
}

// PostManualJournal posts a manual or opening journal.
func (s *Service) PostManualJournal(ctx context.Context, in ManualJournalInput) (uuid.UUID, error) {
	var journalID uuid.UUID
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		journalID, err = PostManualJournalTx(ctx, tx, in)
		return err
	})
	return journalID, err
}

// PostManualJournalTx posts a manual or opening journal inside the caller's transaction, with its
// party ledger rows and open items, an audit row and an acct.journal.posted event.
func PostManualJournalTx(ctx context.Context, tx pgx.Tx, in ManualJournalInput) (uuid.UUID, error) {
	kind := in.Kind
	if kind == "" {
		kind = "manual"
	}
	if kind != "manual" && kind != "opening" {
		return uuid.Nil, apperr.Validation("bad_kind", "a manual journal has kind manual or opening")
	}
	date := in.Date
	if date.IsZero() {
		date = in.DocDate.Time
	}
	if date.IsZero() {
		return uuid.Nil, apperr.Validation("date_required", "the journal needs a date")
	}
	if len(in.Lines) < 2 {
		return uuid.Nil, apperr.Validation("journal_too_short", "a journal needs at least two lines")
	}
	accounts, err := manualAccounts(ctx, tx, in.CompanyID, in.Lines)
	if err != nil {
		return uuid.Nil, err
	}
	sourceID := ids.New()
	lines := make([]Line, 0, len(in.Lines))
	for i, l := range in.Lines {
		a := accounts[i]
		if a.control && l.PartyID == uuid.Nil {
			return uuid.Nil, apperr.Validation("party_required", "line %d is on control account %s and needs a party", i+1, a.code)
		}
		if l.PartyID != uuid.Nil {
			if err := checkParty(ctx, tx, in.CompanyID, l.PartyID); err != nil {
				return uuid.Nil, err
			}
		}
		lines = append(lines, Line{AccountID: a.id, Debit: l.Debit, Credit: l.Credit, PartyID: l.PartyID, Memo: l.Memo})
	}
	journalID, err := Post(ctx, tx, Journal{
		CompanyID: in.CompanyID, Date: date, Kind: kind, SourceType: SourceManualJournal, SourceID: sourceID, Memo: in.Memo, Lines: lines,
	})
	if err != nil {
		return uuid.Nil, err
	}
	if journalID == uuid.Nil {
		return uuid.Nil, apperr.Validation("empty_journal", "the journal has no amounts")
	}
	var docNo string
	if err := tx.QueryRow(ctx, `SELECT doc_no FROM acct.journals WHERE id = $1`, journalID).Scan(&docNo); err != nil {
		return uuid.Nil, err
	}
	for i, l := range in.Lines {
		a := accounts[i]
		if !a.control {
			continue
		}
		due := date
		if l.DueDate != nil && !l.DueDate.IsZero() {
			due = l.DueDate.Time
		}
		debit, credit := signedSides(dec.Money(l.Debit), dec.Money(l.Credit))
		if err := subledgerEntry(ctx, tx, in.CompanyID, l.PartyID, a.side, date, due, sourceID, docNo, memoOr(l.Memo, in.Memo, "Journal entry"), debit, credit, journalID); err != nil {
			return uuid.Nil, err
		}
	}
	after := map[string]any{"journal_id": journalID, "doc_no": docNo, "kind": kind, "date": date.Format(dateLayout), "memo": in.Memo, "lines": in.Lines}
	if err := audit.Write(ctx, tx, "acct.journal", journalID, audit.ActionPost, nil, after); err != nil {
		return uuid.Nil, err
	}
	if err := events.Emit(ctx, tx, EventJournalPosted, "acct.journal", journalID, map[string]any{
		"journal_id": journalID, "company_id": in.CompanyID, "doc_no": docNo, "kind": kind, "source_type": SourceManualJournal,
	}); err != nil {
		return uuid.Nil, err
	}
	return journalID, nil
}

// signedSides normalises a line the way Post does: a negative debit is a credit.
func signedSides(debit, credit dec.Decimal) (dec.Decimal, dec.Decimal) {
	if debit.IsNegative() || credit.IsNegative() {
		return credit.Neg(), debit.Neg()
	}
	return debit, credit
}

func memoOr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// subledgerEntry writes the party ledger row and the open item for a journal line on a control
// account. For ar and loan an open item is debit − credit; for ap it is credit − debit (what we owe).
func subledgerEntry(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string, date, due time.Time, sourceID uuid.UUID, docNo, desc string, debit, credit dec.Decimal, journalID uuid.UUID) error {
	if err := AddPartyEntry(ctx, tx, PartyEntry{
		CompanyID: companyID, PartyID: partyID, Side: side, Date: date, DueDate: &due, SourceType: SourceManualJournal, SourceID: sourceID,
		DocNo: docNo, Description: desc, Debit: debit, Credit: credit, JournalID: journalID,
	}); err != nil {
		return err
	}
	amount := debit.Sub(credit)
	if side == SideAP {
		amount = amount.Neg()
	}
	if amount.IsZero() {
		return nil
	}
	_, err := AddOpenItem(ctx, tx, OpenItem{
		CompanyID: companyID, PartyID: partyID, Side: side, SourceType: SourceManualJournal, SourceID: sourceID,
		DocNo: docNo, Date: date, DueDate: due, Amount: amount,
	})
	return err
}

func manualAccounts(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, lines []ManualLine) ([]manualAccount, error) {
	out := make([]manualAccount, len(lines))
	for i, l := range lines {
		var (
			a      manualAccount
			active bool
			group  bool
			roles  []string
		)
		q := `SELECT a.id, a.code, a.is_control, a.is_active, a.is_group,
		             coalesce((SELECT array_agg(r.role) FROM acct.account_roles r WHERE r.account_id = a.id), '{}')
		      FROM acct.accounts a WHERE a.company_id = $1 AND `
		var row pgx.Row
		switch {
		case l.AccountID != uuid.Nil:
			row = tx.QueryRow(ctx, q+`a.id = $2`, companyID, l.AccountID)
		case l.AccountCode != "":
			row = tx.QueryRow(ctx, q+`a.code = $2`, companyID, l.AccountCode)
		default:
			return nil, apperr.Validation("account_required", "line %d has no account", i+1)
		}
		err := row.Scan(&a.id, &a.code, &a.control, &active, &group, &roles)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, apperr.Validation("account_not_found", "the account of line %d does not exist", i+1)
		}
		if err != nil {
			return nil, err
		}
		if !active || group {
			return nil, apperr.Validation("account_not_postable", "account %s is inactive or a group account", a.code)
		}
		for _, r := range roles {
			if how, ok := systemRoles[r]; ok {
				return nil, apperr.Validation("system_account", "account %s is kept by its own ledger; %s instead", a.code, how)
			}
			if side, ok := controlSides[r]; ok && a.control {
				a.side = side
			}
		}
		if a.control && a.side == "" {
			return nil, apperr.Validation("system_account", "control account %s has no party ledger and cannot take manual lines", a.code)
		}
		out[i] = a
	}
	return out, nil
}

func checkParty(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.parties WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`, partyID, companyID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return apperr.Validation("party_not_found", "the party does not exist")
	}
	return nil
}

// ExpenseLine is one expense account and amount.
type ExpenseLine struct {
	AccountCode string      `json:"account_code"`
	AccountID   uuid.UUID   `json:"account_id"`
	Amount      dec.Decimal `json:"amount"`
	Memo        string      `json:"memo"`
}

// ExpenseInput is a simple expense voucher paid from cash or bank (rent, utilities, salaries).
type ExpenseInput struct {
	CompanyID uuid.UUID     `json:"-"`
	Date      time.Time     `json:"-"`
	DocDate   Date          `json:"doc_date"`
	Method    string        `json:"method"` // cash or bank
	AccountID uuid.UUID     `json:"account_id"`
	PartyID   uuid.UUID     `json:"party_id"`
	Notes     string        `json:"notes"`
	Lines     []ExpenseLine `json:"lines"`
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
		var err error
		out, err = RecordExpenseTx(ctx, tx, in)
		return err
	})
	return out, err
}

// RecordExpenseTx posts an expense voucher inside the caller's transaction. Expense lines must be on
// income-statement accounts that no sub-ledger owns.
func RecordExpenseTx(ctx context.Context, tx pgx.Tx, in ExpenseInput) (ExpenseResult, error) {
	var out ExpenseResult
	id, _ := tenancy.From(ctx)
	date := in.Date
	if date.IsZero() {
		date = in.DocDate.Time
	}
	if date.IsZero() {
		return out, apperr.Validation("date_required", "the expense needs a date")
	}
	if len(in.Lines) == 0 {
		return out, apperr.Validation("no_lines", "an expense needs at least one line")
	}
	var paidFrom uuid.UUID
	if in.AccountID != uuid.Nil {
		if err := checkMoneyAccount(ctx, tx, in.CompanyID, in.AccountID); err != nil {
			return out, err
		}
		paidFrom = in.AccountID
	} else {
		role, err := MethodRole(in.Method)
		if err != nil {
			return out, err
		}
		if paidFrom, err = AccountForRole(ctx, tx, in.CompanyID, role); err != nil {
			return out, err
		}
	}
	if in.PartyID != uuid.Nil {
		if err := checkParty(ctx, tx, in.CompanyID, in.PartyID); err != nil {
			return out, err
		}
	}
	total := dec.Zero
	accountIDs := make([]uuid.UUID, len(in.Lines))
	for i, l := range in.Lines {
		if !dec.Money(l.Amount).IsPositive() {
			return out, apperr.Validation("bad_amount", "expense amounts must be greater than zero")
		}
		total = total.Add(dec.Money(l.Amount))
		accountID, err := expenseAccount(ctx, tx, in.CompanyID, l)
		if err != nil {
			return out, err
		}
		accountIDs[i] = accountID
	}
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, "acct.expense", "EXP")
	if err != nil {
		return out, err
	}
	expenseID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.expenses (id, tenant_id, company_id, doc_no, doc_date, paid_from_account_id, party_id, total, notes, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		expenseID, id.TenantID, in.CompanyID, docNo, date, paidFrom, nullUUID(in.PartyID), total, nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
		return out, err
	}
	var lines []Line
	for i, l := range in.Lines {
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.expense_lines (id, tenant_id, expense_id, line_no, account_id, amount, memo)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ids.New(), id.TenantID, expenseID, i+1, accountIDs[i], dec.Money(l.Amount), nullStr(l.Memo)); err != nil {
			return out, err
		}
		lines = append(lines, Line{AccountID: accountIDs[i], Debit: l.Amount, Memo: l.Memo})
	}
	lines = append(lines, Line{AccountID: paidFrom, Credit: total})
	journalID, err := Post(ctx, tx, Journal{CompanyID: in.CompanyID, Date: date, SourceType: "acct.expense", SourceID: expenseID, Memo: memoOr(in.Notes, "Expense "+docNo), Lines: lines})
	if err != nil {
		return out, err
	}
	out = ExpenseResult{ID: expenseID, DocNo: docNo, Total: total, JournalID: journalID}
	if err := audit.Write(ctx, tx, "acct.expense", expenseID, audit.ActionPost, nil, map[string]any{
		"doc_no": docNo, "date": date.Format(dateLayout), "total": total, "paid_from": paidFrom, "lines": in.Lines,
	}); err != nil {
		return out, err
	}
	return out, events.Emit(ctx, tx, EventExpensePosted, "acct.expense", expenseID, map[string]any{
		"expense_id": expenseID, "company_id": in.CompanyID, "doc_no": docNo, "total": total.String(),
	})
}

// expenseAccount resolves an expense line's account: an active posting income-statement account
// (normally an expense) that is not kept by a sub-ledger.
func expenseAccount(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, l ExpenseLine) (uuid.UUID, error) {
	accs, err := manualAccounts(ctx, tx, companyID, []ManualLine{{AccountCode: l.AccountCode, AccountID: l.AccountID}})
	if err != nil {
		return uuid.Nil, err
	}
	if accs[0].control {
		return uuid.Nil, apperr.Validation("not_an_expense_account", "account %s is a control account", accs[0].code)
	}
	var typ string
	if err := tx.QueryRow(ctx, `SELECT type FROM acct.accounts WHERE id = $1`, accs[0].id).Scan(&typ); err != nil {
		return uuid.Nil, err
	}
	if typ != "expense" && typ != "asset" {
		return uuid.Nil, apperr.Validation("not_an_expense_account", "account %s is a %s account", accs[0].code, typ)
	}
	return accs[0].id, nil
}
