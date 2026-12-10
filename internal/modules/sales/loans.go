package sales

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// LoanInput is cash lent to a customer (or any party). It is not a sale: no revenue, no stock.
type LoanInput struct {
	CompanyID uuid.UUID   `json:"company_id"`
	PartyID   uuid.UUID   `json:"party_id"`
	Date      time.Time   `json:"-"`
	DocDate   string      `json:"date"`
	Principal dec.Decimal `json:"principal"`
	Method    string      `json:"method"` // cash (default) or bank: where the money comes from
	// Installments splits the repayment into equal parts; Frequency is weekly or monthly (default).
	// Zero or one means a single repayment due on FirstDue (default: one month after the loan).
	Installments int       `json:"installments"`
	Frequency    string    `json:"frequency"`
	FirstDue     time.Time `json:"-"`
	FirstDueStr  string    `json:"first_due"`
	// Schedule gives custom due dates and amounts instead (must add up to the principal).
	Schedule []ScheduleLine `json:"schedule"`
	Notes    string         `json:"notes"`
}

// LoanInstallment is one scheduled repayment.
type LoanInstallment struct {
	No         int         `json:"installment_no"`
	DueDate    time.Time   `json:"due_date"`
	Amount     dec.Decimal `json:"amount"`
	Open       dec.Decimal `json:"open_amount"`
	OpenItemID uuid.UUID   `json:"open_item_id"`
	Paid       bool        `json:"paid"`
}

// LoanResult is a posted loan with its schedule.
type LoanResult struct {
	ID          uuid.UUID         `json:"id"`
	DocNo       string            `json:"doc_no"`
	PartyID     uuid.UUID         `json:"party_id"`
	Date        time.Time         `json:"doc_date"`
	Principal   dec.Decimal       `json:"principal"`
	Outstanding dec.Decimal       `json:"outstanding"`
	PaidCount   int               `json:"installments_paid"`
	JournalID   uuid.UUID         `json:"journal_id"`
	Schedule    []LoanInstallment `json:"schedule"`
}

// LendCash records cash lent to a party: Dr Loans Receivable, Cr Cash/Bank. The loan lives on the
// party's ledger under side "loan", apart from the trade balance, and each scheduled repayment is
// an open item of its own.
func (s *Service) LendCash(ctx context.Context, in LoanInput) (LoanResult, error) {
	var out LoanResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	principal := dec.Money(in.Principal)
	if !principal.IsPositive() {
		return out, apperr.Validation("bad_amount", "the loan amount must be greater than zero")
	}
	if in.Method == "" {
		in.Method = "cash"
	}
	if in.Method != "cash" && in.Method != "bank" {
		return out, apperr.Validation("bad_payment_method", "a loan is paid out from cash or bank")
	}
	if in.Frequency == "" {
		in.Frequency = "monthly"
	}
	if in.Frequency != "weekly" && in.Frequency != "monthly" {
		return out, apperr.Validation("bad_schedule", "frequency must be weekly or monthly")
	}

	// Schedule.
	type inst struct {
		due    time.Time
		amount dec.Decimal
	}
	var sched []inst
	if len(in.Schedule) > 0 {
		sum := dec.Zero
		for i, l := range in.Schedule {
			due := l.DueDate
			if due.IsZero() {
				if due, err = parseDate(l.Due); err != nil {
					return out, err
				}
			}
			amt := dec.Money(l.Amount)
			if due.IsZero() || !amt.IsPositive() {
				return out, apperr.Validation("bad_schedule", "repayment %d needs a due date and an amount", i+1)
			}
			sched = append(sched, inst{dateOnly(due), amt})
			sum = sum.Add(amt)
		}
		if !sum.Equal(principal) {
			return out, apperr.Validation("bad_schedule", "the repayments add up to %s but %s is lent", sum.StringFixed(2), principal.StringFixed(2))
		}
	} else {
		count := in.Installments
		if count <= 0 {
			count = 1
		}
		if count > 360 {
			return out, apperr.Validation("bad_schedule", "at most 360 installments")
		}
		first := in.FirstDue
		if first.IsZero() && in.FirstDueStr != "" {
			if first, err = parseDate(in.FirstDueStr); err != nil {
				return out, err
			}
		}
		if first.IsZero() {
			if in.Frequency == "weekly" {
				first = date.AddDate(0, 0, 7)
			} else {
				first = addMonths(date, 1)
			}
		}
		first = dateOnly(first)
		each := principal.Div(dec.I(int64(count))).Truncate(2)
		left := principal
		for i := 0; i < count; i++ {
			due := addMonths(first, i)
			if in.Frequency == "weekly" {
				due = first.AddDate(0, 0, 7*i)
			}
			amt := each
			if i == count-1 {
				amt = left
			}
			if !amt.IsPositive() {
				return out, apperr.Validation("bad_schedule", "the amount is too small for %d installments", count)
			}
			sched = append(sched, inst{due, amt})
			left = left.Sub(amt)
		}
	}

	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, err := tenantID(ctx)
		if err != nil {
			return err
		}
		if _, err := loadParty(ctx, tx, in.CompanyID, in.PartyID); err != nil {
			return err
		}
		role, err := acct.MethodRole(in.Method)
		if err != nil {
			return err
		}
		moneyAccount, err := acct.AccountForRole(ctx, tx, in.CompanyID, role)
		if err != nil {
			return err
		}
		loanID := ids.New()
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, SrcLoan, "LN")
		if err != nil {
			return err
		}
		journalID, err := acct.Post(ctx, tx, acct.Journal{
			CompanyID: in.CompanyID, Date: date, SourceType: SrcLoan, SourceID: loanID, Memo: "Cash lent " + docNo,
			Lines: []acct.Line{acct.Dr(acct.RoleLoansReceivable, principal).WithParty(in.PartyID), {AccountID: moneyAccount, Credit: principal}},
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.loans (id, tenant_id, company_id, doc_no, doc_date, party_id, principal, method, paid_from_account_id, journal_id, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			loanID, tid, in.CompanyID, docNo, date, in.PartyID, principal, in.Method, moneyAccount, journalID, nullStr(in.Notes), userID(ctx)); err != nil {
			return err
		}
		lastDue := sched[len(sched)-1].due
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
			CompanyID: in.CompanyID, PartyID: in.PartyID, Side: acct.SideLoan, Date: date, DueDate: &lastDue, SourceType: SrcLoan, SourceID: loanID,
			DocNo: docNo, Description: "Cash lent (" + in.Method + ")", Debit: principal, JournalID: journalID,
		}); err != nil {
			return err
		}
		out = LoanResult{ID: loanID, DocNo: docNo, PartyID: in.PartyID, Date: date, Principal: principal, Outstanding: principal, JournalID: journalID}
		for i, sc := range sched {
			itemID, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{
				CompanyID: in.CompanyID, PartyID: in.PartyID, Side: acct.SideLoan, SourceType: SrcLoan, SourceID: loanID,
				DocNo: docNo, Date: date, DueDate: sc.due, Amount: sc.amount, InstallmentNo: i + 1,
			})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO sales.loan_schedule (id, tenant_id, loan_id, installment_no, due_date, amount, open_item_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				ids.New(), tid, loanID, i+1, sc.due, sc.amount, itemID); err != nil {
				return err
			}
			out.Schedule = append(out.Schedule, LoanInstallment{No: i + 1, DueDate: sc.due, Amount: sc.amount, Open: sc.amount, OpenItemID: itemID})
		}
		return s.emit(ctx, tx, "sales.loan.posted", map[string]any{
			"loan_id": loanID, "company_id": in.CompanyID, "party_id": in.PartyID, "principal": principal.String(),
		})
	})
	return out, err
}

// LoanRepaymentInput is a repayment of cash lent.
type LoanRepaymentInput struct {
	CompanyID uuid.UUID   `json:"company_id"`
	PartyID   uuid.UUID   `json:"party_id"`
	Date      time.Time   `json:"-"`
	DocDate   string      `json:"date"`
	Method    string      `json:"method"`
	Amount    dec.Decimal `json:"amount"`
	Reference string      `json:"reference"`
	Notes     string      `json:"notes"`
	// Allocations is optional: without it the oldest installment is settled first.
	Allocations []acct.Allocation `json:"allocations"`
}

// RepayLoan records a loan repayment: Dr Cash/Bank, Cr Loans Receivable. It may not exceed what is
// outstanding.
func (s *Service) RepayLoan(ctx context.Context, in LoanRepaymentInput) (acct.PaymentResult, error) {
	var out acct.PaymentResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := loadParty(ctx, tx, in.CompanyID, in.PartyID); err != nil {
			return err
		}
		var err error
		out, err = acct.PostPayment(ctx, tx, acct.PaymentInput{
			CompanyID: in.CompanyID, Date: date, Direction: "in", PartyID: in.PartyID, Method: in.Method, Amount: in.Amount,
			Purpose: "loan_repayment", Reference: in.Reference, Notes: in.Notes, Allocations: in.Allocations,
		})
		if err != nil {
			return err
		}
		return s.emit(ctx, tx, "sales.loan.repaid", map[string]any{
			"payment_id": out.ID, "company_id": in.CompanyID, "party_id": in.PartyID, "amount": in.Amount.String(),
		})
	})
	return out, err
}

// GetLoan returns a loan with its schedule and what is still outstanding.
func (s *Service) GetLoan(ctx context.Context, loanID uuid.UUID) (LoanResult, error) {
	var out LoanResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT id, doc_no, party_id, doc_date, principal, coalesce(journal_id, `+zeroUUID+`) FROM sales.loans WHERE id = $1`, loanID).
			Scan(&out.ID, &out.DocNo, &out.PartyID, &out.Date, &out.Principal, &out.JournalID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("loan")
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT ls.installment_no, ls.due_date, ls.amount, o.open_amount, ls.open_item_id
			FROM sales.loan_schedule ls JOIN acct.open_items o ON o.id = ls.open_item_id
			WHERE ls.loan_id = $1 ORDER BY ls.installment_no`, loanID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var i LoanInstallment
			if err := rows.Scan(&i.No, &i.DueDate, &i.Amount, &i.Open, &i.OpenItemID); err != nil {
				return err
			}
			i.Paid = i.Open.IsZero()
			if i.Paid {
				out.PaidCount++
			}
			out.Outstanding = out.Outstanding.Add(i.Open)
			out.Schedule = append(out.Schedule, i)
		}
		return rows.Err()
	})
	return out, err
}

// LoanSummaryRow is one party in the "Money lent and recovered" report.
type LoanSummaryRow struct {
	PartyID     uuid.UUID   `json:"party_id"`
	PartyName   string      `json:"party_name"`
	Lent        dec.Decimal `json:"lent"`
	Recovered   dec.Decimal `json:"recovered"`
	Outstanding dec.Decimal `json:"outstanding"`
	Overdue     dec.Decimal `json:"overdue"`
}

// LoanSummary is the "Money lent and recovered" report.
type LoanSummary struct {
	Rows        []LoanSummaryRow `json:"rows"`
	Lent        dec.Decimal      `json:"lent"`
	Recovered   dec.Decimal      `json:"recovered"`
	Outstanding dec.Decimal      `json:"outstanding"`
}

// LoanSummary returns, per party, the cash lent, recovered and still outstanding. From/To filter the
// lent and recovered columns by date (zero = no bound); outstanding and overdue are as of asOf.
func (s *Service) LoanSummary(ctx context.Context, companyID uuid.UUID, from, to, asOf time.Time) (LoanSummary, error) {
	companyID = s.company(ctx, companyID)
	asOf = docDate(asOf)
	var out LoanSummary
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT l.party_id, p.name,
				coalesce(sum(l.debit) FILTER (WHERE ($2::date IS NULL OR l.doc_date >= $2) AND ($3::date IS NULL OR l.doc_date <= $3)), 0),
				coalesce(sum(l.credit) FILTER (WHERE ($2::date IS NULL OR l.doc_date >= $2) AND ($3::date IS NULL OR l.doc_date <= $3)), 0),
				coalesce(sum(l.debit - l.credit), 0),
				coalesce((SELECT sum(o.open_amount) FROM acct.open_items o
				          WHERE o.company_id = $1 AND o.party_id = l.party_id AND o.side = 'loan' AND o.open_amount > 0 AND o.due_date < $4), 0)
			FROM acct.party_ledger l JOIN core.parties p ON p.id = l.party_id
			WHERE l.company_id = $1 AND l.side = 'loan'
			GROUP BY l.party_id, p.name ORDER BY p.name, l.party_id`, companyID, nullDate(from), nullDate(to), asOf)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r LoanSummaryRow
			if err := rows.Scan(&r.PartyID, &r.PartyName, &r.Lent, &r.Recovered, &r.Outstanding, &r.Overdue); err != nil {
				return err
			}
			out.Rows = append(out.Rows, r)
			out.Lent, out.Recovered, out.Outstanding = out.Lent.Add(r.Lent), out.Recovered.Add(r.Recovered), out.Outstanding.Add(r.Outstanding)
		}
		return rows.Err()
	})
	return out, err
}
