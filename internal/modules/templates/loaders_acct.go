package templates

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/apperr"
)

// Loaders of accounting documents: payment receipts and vouchers, and party statements.

// paymentSide is the side of the party ledger a payment moves.
func paymentSide(direction, purpose string) string {
	switch {
	case purpose == "loan_repayment" || purpose == "loan_disbursement":
		return "loan"
	case direction == "out":
		return "ap"
	}
	return "ar"
}

// loadPayment reads a payment received (receipt) or made (voucher) with the documents it settled
// and the party's balance before and after it.
func loadPayment(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	p := Payment{DocType: DocPayment}
	var (
		companyID, partyID uuid.UUID
		branchID           *uuid.UUID
		purpose, method    string
		status             string
		allocs             []byte
	)
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, d.branch_id, d.doc_no, d.doc_date, d.direction, d.purpose, d.method, coalesce(d.reference, ''), d.amount,
		       d.unallocated_amount, d.status, coalesce(d.notes, ''), d.party_id, `+userSQL("d.collected_by")+`,
		       (SELECT coalesce(json_agg(json_build_object('doc_no', o.doc_no, 'doc_date', to_char(o.doc_date, 'YYYY-MM-DD"T00:00:00Z"'), 'amount', a.amount)
		                                  ORDER BY o.doc_date, o.doc_no), '[]')
		          FROM acct.payment_allocations a JOIN acct.open_items o ON o.id = a.open_item_id WHERE a.payment_id = d.id),
		       `+partySQL+`
		FROM acct.payments d
		LEFT JOIN core.parties p ON p.id = d.party_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branchID, &p.DocNo, &p.Date, &p.Direction, &purpose, &method, &p.Reference, &p.Amount,
			&p.Unallocated, &status, &p.Notes, &partyID, &p.CollectedBy, &allocs}, partyDest(&p.Party)...)...)
	if err != nil {
		return p, found(err, "The payment")
	}
	if err := json.Unmarshal(allocs, &p.Allocations); err != nil {
		return p, err
	}
	p.Method = methodLabel(method)
	p.Title = "Payment Receipt"
	if p.Direction == "out" {
		p.Title = "Payment Voucher"
	}
	if p.Header, err = docHeader(ctx, tx, companyID, uuidOf(branchID), status); err != nil {
		return p, err
	}
	p.AmountWords = AmountInWords(p.Amount, p.Company.Currency)
	if p.BalanceBefore, p.BalanceAfter, err = ledgerBalances(ctx, tx, companyID, partyID, paymentSide(p.Direction, purpose), id); err != nil {
		return p, err
	}
	p.Party.BalanceBefore, p.Party.BalanceAfter = p.BalanceBefore, p.BalanceAfter
	return p, nil
}

// MaxStatementRows bounds one printed statement; a longer one needs a shorter period.
const MaxStatementRows = 5000

// statementPeriod reads the period of a statement from the print parameters "from" and "to"
// (YYYY-MM-DD). The default is the 90 days up to today.
func statementPeriod(params map[string]string, today time.Time) (from, to time.Time, err error) {
	to = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	if s := params["to"]; s != "" {
		if to, err = time.Parse("2006-01-02", s); err != nil {
			e := apperr.Validation("bad_period", "to must be a date (YYYY-MM-DD)")
			e.Fields = map[string]string{"params.to": "YYYY-MM-DD"}
			return from, to, e
		}
	}
	from = to.AddDate(0, 0, -89)
	if s := params["from"]; s != "" {
		if from, err = time.Parse("2006-01-02", s); err != nil {
			e := apperr.Validation("bad_period", "from must be a date (YYYY-MM-DD)")
			e.Fields = map[string]string{"params.from": "YYYY-MM-DD"}
			return from, to, e
		}
	}
	if from.After(to) {
		return from, to, apperr.Validation("bad_period", "the statement period starts after it ends")
	}
	if to.Sub(from) > 3660*24*time.Hour {
		return from, to, apperr.Validation("bad_period", "a statement covers at most ten years")
	}
	return from, to, nil
}

// loadStatement reads a party's statement of account (khata). The id is the party's; the print
// parameters give the period (from, to; default the last 90 days) and the side (ar, ap or loan;
// default ar for a customer, ap for a supplier). Balances are what the party owes (ar, loan) or
// what is owed to it (ap).
func loadStatement(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	s := Statement{DocType: DocStatement, Title: "Statement of Account"}
	params := Params(ctx)
	from, to, err := statementPeriod(params, time.Now())
	if err != nil {
		return s, err
	}
	s.Period = Period{From: from, To: to}
	var (
		companyID          uuid.UUID
		isCustomer, isVend bool
	)
	err = tx.QueryRow(ctx, `
		SELECT p.company_id, p.is_customer, p.is_vendor, `+partySQL+`
		FROM core.parties p
		WHERE p.id = $1 AND p.deleted_at IS NULL AND `+inScope("p"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &isCustomer, &isVend}, partyDest(&s.Party)...)...)
	if err != nil {
		return s, found(err, "The party")
	}
	side := params["side"]
	switch side {
	case "":
		side = "ar"
		if isVend && !isCustomer {
			side = "ap"
		}
	case "ar", "ap", "loan":
	default:
		e := apperr.Validation("bad_side", "side must be ar, ap or loan")
		e.Fields = map[string]string{"params.side": "ar, ap or loan"}
		return s, e
	}
	sign := decimal.NewFromInt(1)
	if side == "ap" {
		sign = sign.Neg()
	}

	var opening, debit, credit decimal.Decimal
	var count int
	a := &s.Aging
	err = tx.QueryRow(ctx, `
		SELECT coalesce(sum(l.debit - l.credit) FILTER (WHERE l.doc_date < $4::date), 0),
		       coalesce(sum(l.debit) FILTER (WHERE l.doc_date >= $4::date), 0),
		       coalesce(sum(l.credit) FILTER (WHERE l.doc_date >= $4::date), 0),
		       count(*) FILTER (WHERE l.doc_date >= $4::date),
		       ag.not_due, ag.d1_30, ag.d31_60, ag.d61_90, ag.d90_plus
		FROM (SELECT coalesce(sum(o.open_amount) FILTER (WHERE o.due_date >= $5::date), 0) AS not_due,
		             coalesce(sum(o.open_amount) FILTER (WHERE $5::date - o.due_date BETWEEN 1 AND 30), 0) AS d1_30,
		             coalesce(sum(o.open_amount) FILTER (WHERE $5::date - o.due_date BETWEEN 31 AND 60), 0) AS d31_60,
		             coalesce(sum(o.open_amount) FILTER (WHERE $5::date - o.due_date BETWEEN 61 AND 90), 0) AS d61_90,
		             coalesce(sum(o.open_amount) FILTER (WHERE $5::date - o.due_date > 90), 0) AS d90_plus
		      FROM acct.open_items o
		      WHERE o.company_id = $1 AND o.party_id = $2 AND o.side = $3 AND o.open_amount <> 0 AND o.doc_date <= $5::date) ag
		LEFT JOIN acct.party_ledger l ON l.company_id = $1 AND l.party_id = $2 AND l.side = $3 AND l.doc_date <= $5::date
		GROUP BY ag.not_due, ag.d1_30, ag.d31_60, ag.d61_90, ag.d90_plus`, companyID, id, side, from, to).
		Scan(&opening, &debit, &credit, &count, &a.NotDue, &a.D1_30, &a.D31_60, &a.D61_90, &a.D90Plus)
	if err != nil {
		return s, err
	}
	if count > MaxStatementRows {
		return s, apperr.Validation("statement_too_long", "the statement has %d entries; print a shorter period (at most %d entries)", count, MaxStatementRows)
	}
	s.OpeningBalance = opening.Mul(sign)
	s.TotalDebit, s.TotalCredit = debit, credit
	s.ClosingBalance = opening.Add(debit).Sub(credit).Mul(sign)
	s.Party.BalanceBefore, s.Party.BalanceAfter = s.OpeningBalance, s.ClosingBalance

	rows, err := tx.Query(ctx, `
		SELECT l.doc_date, l.doc_no, coalesce(l.description, ''), l.debit, l.credit
		FROM acct.party_ledger l
		WHERE l.company_id = $1 AND l.party_id = $2 AND l.side = $3 AND l.doc_date BETWEEN $4 AND $5
		ORDER BY l.doc_date, l.seq`, companyID, id, side, from, to)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	bal := opening
	s.Rows = make([]StatementRow, 0, count)
	for rows.Next() {
		var r StatementRow
		if err := rows.Scan(&r.Date, &r.DocNo, &r.Description, &r.Debit, &r.Credit); err != nil {
			return s, err
		}
		bal = bal.Add(r.Debit).Sub(r.Credit)
		r.Balance = bal.Mul(sign)
		s.Rows = append(s.Rows, r)
	}
	if err := rows.Err(); err != nil {
		return s, err
	}
	s.Header, err = docHeader(ctx, tx, companyID, uuid.Nil, "")
	return s, err
}
