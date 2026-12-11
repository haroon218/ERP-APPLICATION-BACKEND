package acct

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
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
	"github.com/erp/erp/internal/shared/numbering"
)

// SourceCheque is the source type of journals posted by cheques (deposit, issue, bounce, stop).
const SourceCheque = "acct.cheque"

// Cheque is a cheque received from a customer (direction in) or issued to a vendor (out).
// docs/11-accounting.md §7.2:
//
//	in:  received → deposited (posts the receipt) → cleared | bounced;  received → cancelled
//	out: issued (posts the payment) → cleared | bounced;  issued → cancelled (stop payment)
type Cheque struct {
	ID              uuid.UUID    `json:"id"`
	DocNo           string       `json:"doc_no"`
	Direction       string       `json:"direction"`
	PartyID         uuid.UUID    `json:"party_id"`
	PartyName       string       `json:"party_name"`
	ChequeNo        string       `json:"cheque_no"`
	DrawnOn         string       `json:"drawn_on,omitempty"`
	Amount          dec.Decimal  `json:"amount"`
	DocDate         Date         `json:"doc_date"`
	ChequeDate      Date         `json:"cheque_date"`
	BankAccountID   *uuid.UUID   `json:"bank_account_id,omitempty"`
	Status          string       `json:"status"`
	PostDated       bool         `json:"post_dated"`
	PaymentID       *uuid.UUID   `json:"payment_id,omitempty"`
	JournalID       *uuid.UUID   `json:"journal_id,omitempty"`
	DepositDate     *Date        `json:"deposit_date,omitempty"`
	ClearedDate     *Date        `json:"cleared_date,omitempty"`
	StatementLineID *uuid.UUID   `json:"cleared_statement_line_id,omitempty"`
	ReturnedDate    *Date        `json:"returned_date,omitempty"`
	ReturnJournalID *uuid.UUID   `json:"return_journal_id,omitempty"`
	ReturnReason    string       `json:"return_reason,omitempty"`
	Allocations     []Allocation `json:"allocations,omitempty"`
	Reference       string       `json:"reference,omitempty"`
	Notes           string       `json:"notes,omitempty"`
	CreatedAt       time.Time    `json:"created_at"`
	Version         int          `json:"version"`
}

// ChequeInput records a received cheque or issues one.
type ChequeInput struct {
	CompanyID  uuid.UUID   `json:"-"`
	Direction  string      `json:"direction"` // in, out
	PartyID    uuid.UUID   `json:"party_id"`
	ChequeNo   string      `json:"cheque_no"`
	DrawnOn    string      `json:"drawn_on"` // the drawee bank of a received cheque
	Amount     dec.Decimal `json:"amount"`
	DocDate    Date        `json:"doc_date"`    // received or issued on; default today
	ChequeDate Date        `json:"cheque_date"` // the date written on the cheque; later than doc_date for a post-dated cheque
	// BankAccountID is our bank account: the one an issued cheque is drawn on (required for out),
	// or the one a received cheque will be deposited into (optional; the deposit can name it).
	BankAccountID *uuid.UUID `json:"bank_account_id"`
	// Allocations names the bills the cheque settles; empty settles the oldest first when it posts.
	Allocations []Allocation `json:"allocations"`
	Reference   string       `json:"reference"`
	Notes       string       `json:"notes"`
}

// ChequeAction is the body of a cheque transition (deposit, clear, bounce, cancel).
type ChequeAction struct {
	CompanyID     uuid.UUID  `json:"-"`
	ID            uuid.UUID  `json:"-"`
	Date          Date       `json:"date"` // default today
	BankAccountID *uuid.UUID `json:"bank_account_id"`
	Reason        string     `json:"reason"`
	// BankCharge is what the bank charged for the returned cheque (bounce only): Dr Bank Charges, Cr Bank.
	BankCharge dec.Decimal `json:"bank_charge"`
	Version    int         `json:"version"`
}

const chequeCols = `c.id, c.doc_no, c.direction, c.party_id, coalesce(p.name, ''), c.cheque_no, c.drawn_on, c.amount, c.doc_date, c.cheque_date,
	c.bank_account_id, c.status, c.payment_id, c.journal_id, c.deposit_date, c.cleared_date, c.cleared_statement_line_id, c.returned_date,
	c.return_journal_id, coalesce(c.return_reason, ''), c.allocations, coalesce(c.reference, ''), coalesce(c.notes, ''), c.created_at, c.version`

const chequeFrom = ` FROM acct.cheques c LEFT JOIN core.parties p ON p.id = c.party_id`

func optDate(t *time.Time) *Date {
	if t == nil {
		return nil
	}
	d := DateOf(*t)
	return &d
}

func scanCheque(row pgx.Row) (Cheque, error) {
	var (
		c                          Cheque
		docDate, chqDate           time.Time
		deposit, cleared, returned *time.Time
		allocs                     []byte
	)
	err := row.Scan(&c.ID, &c.DocNo, &c.Direction, &c.PartyID, &c.PartyName, &c.ChequeNo, &c.DrawnOn, &c.Amount, &docDate, &chqDate,
		&c.BankAccountID, &c.Status, &c.PaymentID, &c.JournalID, &deposit, &cleared, &c.StatementLineID, &returned,
		&c.ReturnJournalID, &c.ReturnReason, &allocs, &c.Reference, &c.Notes, &c.CreatedAt, &c.Version)
	if err != nil {
		return c, err
	}
	c.DocDate, c.ChequeDate = DateOf(docDate), DateOf(chqDate)
	c.DepositDate, c.ClearedDate, c.ReturnedDate = optDate(deposit), optDate(cleared), optDate(returned)
	c.PostDated = chqDate.After(docDate)
	if len(allocs) > 0 {
		if err := json.Unmarshal(allocs, &c.Allocations); err != nil {
			return c, err
		}
	}
	return c, nil
}

func getCheque(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID, lock bool) (Cheque, error) {
	q := `SELECT ` + chequeCols + chequeFrom + ` WHERE c.id = $1 AND c.company_id = $2`
	if lock {
		q += ` FOR UPDATE OF c`
	}
	c, err := scanCheque(tx.QueryRow(ctx, q, id, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return c, apperr.NotFound("The cheque")
	}
	return c, err
}

// GetCheque returns one cheque.
func (s *Service) GetCheque(ctx context.Context, companyID, id uuid.UUID) (Cheque, error) {
	var out Cheque
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = getCheque(ctx, tx, companyID, id, false)
		return err
	})
	return out, err
}

func orTodayDate(d Date) time.Time {
	if d.IsZero() {
		return DateOf(time.Now()).Time
	}
	return d.Time
}

// CreateCheque records a cheque. A received cheque waits (status received) until it is deposited;
// an issued cheque posts the payment at once, dated the later of doc_date and cheque_date (a
// post-dated cheque leaves the bank on its date), and has status issued.
func (s *Service) CreateCheque(ctx context.Context, in ChequeInput) (Cheque, error) {
	var out Cheque
	in.ChequeNo, in.DrawnOn = strings.TrimSpace(in.ChequeNo), strings.TrimSpace(in.DrawnOn)
	in.Amount = dec.Money(in.Amount)
	docDate := orTodayDate(in.DocDate)
	fields := map[string]string{}
	if in.Direction != "in" && in.Direction != "out" {
		fields["direction"] = "must be in or out"
	}
	if in.PartyID == uuid.Nil {
		fields["party_id"] = "required"
	}
	if in.ChequeNo == "" {
		fields["cheque_no"] = "required"
	}
	if !in.Amount.IsPositive() {
		fields["amount"] = "must be greater than zero"
	}
	if in.ChequeDate.IsZero() {
		fields["cheque_date"] = "required"
	}
	if in.Direction == "out" && in.BankAccountID == nil {
		fields["bank_account_id"] = "required for an issued cheque"
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_cheque", "The cheque is not valid.")
		e.Fields = fields
		return out, e
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if err := checkParty(ctx, tx, in.CompanyID, in.PartyID); err != nil {
			return err
		}
		if in.BankAccountID != nil {
			if err := checkMoneyAccount(ctx, tx, in.CompanyID, *in.BankAccountID); err != nil {
				return err
			}
		}
		prefix := "CHR"
		if in.Direction == "out" {
			prefix = "CHI"
		}
		docNo, err := numbering.Next(ctx, tx, in.CompanyID, "acct.cheque."+in.Direction, prefix)
		if err != nil {
			return err
		}
		var allocs []byte
		if len(in.Allocations) > 0 {
			if allocs, err = json.Marshal(in.Allocations); err != nil {
				return err
			}
		}
		id := ids.New()
		status := "received"
		if in.Direction == "out" {
			status = "issued"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.cheques (id, tenant_id, company_id, doc_no, direction, party_id, cheque_no, drawn_on, amount, doc_date, cheque_date,
			                          bank_account_id, status, allocations, reference, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
			id, who.TenantID, in.CompanyID, docNo, in.Direction, in.PartyID, in.ChequeNo, in.DrawnOn, in.Amount, docDate, in.ChequeDate.Time,
			in.BankAccountID, status, allocs, nullStr(in.Reference), nullStr(in.Notes), nullUUID(who.UserID)); err != nil {
			var pe *pgconn.PgError
			if errors.As(err, &pe) && pe.Code == "23505" {
				e := apperr.Conflict("duplicate_cheque", "Cheque %s is already recorded.", in.ChequeNo)
				e.Fields = map[string]string{"cheque_no": "already recorded"}
				return e
			}
			return err
		}
		if in.Direction == "out" {
			date := docDate
			if in.ChequeDate.Time.After(date) {
				date = in.ChequeDate.Time
			}
			res, err := PostPayment(ctx, tx, PaymentInput{
				CompanyID: in.CompanyID, Date: date, Direction: "out", PartyID: in.PartyID, Method: "cheque", AccountID: *in.BankAccountID,
				Amount: in.Amount, Reference: "Cheque " + in.ChequeNo, Notes: in.Notes, Allocations: in.Allocations,
				SourceType: SourceCheque, SourceID: id,
			})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE acct.cheques SET payment_id = $2, journal_id = $3 WHERE id = $1`, id, res.ID, nullUUID(res.JournalID)); err != nil {
				return err
			}
		}
		if out, err = getCheque(ctx, tx, in.CompanyID, id, false); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "acct.cheque", id, audit.ActionCreate, nil, out); err != nil {
			return err
		}
		return emitCheque(ctx, tx, out, "")
	})
	return out, err
}

func emitCheque(ctx context.Context, tx pgx.Tx, c Cheque, from string) error {
	return events.Emit(ctx, tx, EventChequeChanged, "acct.cheque", c.ID, map[string]any{
		"cheque_id": c.ID, "doc_no": c.DocNo, "direction": c.Direction, "party_id": c.PartyID, "amount": c.Amount,
		"status": c.Status, "previous_status": from, "journal_id": c.JournalID, "return_journal_id": c.ReturnJournalID})
}

// chequeTransition runs fn on the locked cheque after checking its version (when given) and that its
// status is one of from; it writes the audit row and the event.
func (s *Service) chequeTransition(ctx context.Context, a ChequeAction, action string, from []string, fn func(ctx context.Context, tx pgx.Tx, c Cheque, date time.Time) error) (Cheque, error) {
	var out Cheque
	date := orTodayDate(a.Date)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		before, err := getCheque(ctx, tx, a.CompanyID, a.ID, true)
		if err != nil {
			return err
		}
		if a.Version != 0 && a.Version != before.Version {
			return apperr.Conflict("version_conflict", "The cheque was changed by someone else. Reload it and try again.")
		}
		ok := false
		for _, st := range from {
			ok = ok || before.Status == st
		}
		if !ok {
			return apperr.Conflict("bad_cheque_status", "Cheque %s is %s; it cannot be changed that way.", before.ChequeNo, before.Status)
		}
		if date.Before(before.DocDate.Time) {
			e := apperr.Validation("bad_date", "The date is before the cheque was recorded (%s).", before.DocDate.Format(dateLayout))
			e.Fields = map[string]string{"date": "before " + before.DocDate.Format(dateLayout)}
			return e
		}
		if err := fn(ctx, tx, before, date); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE acct.cheques SET updated_at = now(), version = version + 1 WHERE id = $1`, a.ID); err != nil {
			return err
		}
		if out, err = getCheque(ctx, tx, a.CompanyID, a.ID, false); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, "acct.cheque", a.ID, action, before, out); err != nil {
			return err
		}
		return emitCheque(ctx, tx, out, before.Status)
	})
	return out, err
}

// DepositCheque deposits a received cheque: it posts the receipt (Dr Bank, Cr AR, any rest to
// Customer Advances) with the cheque's allocations, on the deposit date, which may not be before the
// cheque date.
func (s *Service) DepositCheque(ctx context.Context, a ChequeAction) (Cheque, error) {
	return s.chequeTransition(ctx, a, audit.ActionPost, []string{"received"}, func(ctx context.Context, tx pgx.Tx, c Cheque, date time.Time) error {
		if c.Direction != "in" {
			return apperr.Conflict("bad_cheque_status", "Only a received cheque is deposited.")
		}
		if date.Before(c.ChequeDate.Time) {
			e := apperr.Validation("cheque_not_due", "Cheque %s is dated %s; it can be deposited from that day.", c.ChequeNo, c.ChequeDate.Format(dateLayout))
			e.Fields = map[string]string{"date": "before the cheque date"}
			return e
		}
		bank := a.BankAccountID
		if bank == nil {
			bank = c.BankAccountID
		}
		if bank == nil {
			e := apperr.Validation("bank_account_required", "Choose the bank account the cheque is deposited into.")
			e.Fields = map[string]string{"bank_account_id": "required"}
			return e
		}
		res, err := PostPayment(ctx, tx, PaymentInput{
			CompanyID: a.CompanyID, Date: date, Direction: "in", PartyID: c.PartyID, Method: "cheque", AccountID: *bank,
			Amount: c.Amount, Reference: "Cheque " + c.ChequeNo, Notes: c.Notes, Allocations: c.Allocations,
			SourceType: SourceCheque, SourceID: c.ID,
		})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE acct.cheques SET status = 'deposited', bank_account_id = $2, deposit_date = $3, payment_id = $4, journal_id = $5 WHERE id = $1`,
			c.ID, *bank, date, res.ID, nullUUID(res.JournalID))
		return err
	})
}

// ClearCheque marks a deposited or issued cheque as cleared by the bank. Matching its book line to
// a statement line does the same.
func (s *Service) ClearCheque(ctx context.Context, a ChequeAction) (Cheque, error) {
	return s.chequeTransition(ctx, a, audit.ActionUpdate, []string{"deposited", "issued"}, func(ctx context.Context, tx pgx.Tx, c Cheque, date time.Time) error {
		_, err := tx.Exec(ctx, `UPDATE acct.cheques SET status = 'cleared', cleared_date = $2 WHERE id = $1`, c.ID, date)
		return err
	})
}

// BounceCheque records a cheque the bank returned unpaid. It posts the counter-entry and puts the
// amount back on the party's account as a new open item due at once:
//
//	in:  Dr AR (party) / Cr Bank          out: Dr Bank / Cr AP (party)
//
// plus, when the bank charged for it, Dr Bank Charges / Cr Bank.
func (s *Service) BounceCheque(ctx context.Context, a ChequeAction) (Cheque, error) {
	if a.Reason == "" {
		e := apperr.Validation("reason_required", "Say why the cheque was returned.")
		e.Fields = map[string]string{"reason": "required"}
		return Cheque{}, e
	}
	return s.chequeTransition(ctx, a, audit.ActionCancel, []string{"deposited", "issued", "cleared"}, func(ctx context.Context, tx pgx.Tx, c Cheque, date time.Time) error {
		return returnCheque(ctx, tx, c, date, a, "bounced")
	})
}

// CancelCheque cancels a cheque: a received cheque not yet deposited is simply cancelled (returned
// to the customer, nothing was posted); an issued cheque is stopped, which posts the same
// counter-entry as a bounce.
func (s *Service) CancelCheque(ctx context.Context, a ChequeAction) (Cheque, error) {
	if a.Reason == "" {
		e := apperr.Validation("reason_required", "Say why the cheque is cancelled.")
		e.Fields = map[string]string{"reason": "required"}
		return Cheque{}, e
	}
	return s.chequeTransition(ctx, a, audit.ActionCancel, []string{"received", "issued"}, func(ctx context.Context, tx pgx.Tx, c Cheque, date time.Time) error {
		if c.Status == "received" {
			_, err := tx.Exec(ctx, `UPDATE acct.cheques SET status = 'cancelled', return_reason = $2 WHERE id = $1`, c.ID, a.Reason)
			return err
		}
		a.BankCharge = dec.Zero
		return returnCheque(ctx, tx, c, date, a, "cancelled")
	})
}

func returnCheque(ctx context.Context, tx pgx.Tx, c Cheque, date time.Time, a ChequeAction, status string) error {
	if c.JournalID == nil || c.BankAccountID == nil {
		return apperr.Conflict("bad_cheque_status", "Cheque %s was never posted.", c.ChequeNo)
	}
	posted := c.DocDate.Time
	if c.DepositDate != nil {
		posted = c.DepositDate.Time
	} else if c.ChequeDate.Time.After(posted) {
		posted = c.ChequeDate.Time
	}
	if date.Before(posted) {
		e := apperr.Validation("bad_date", "The cheque was posted on %s; it cannot return before that.", posted.Format(dateLayout))
		e.Fields = map[string]string{"date": "before " + posted.Format(dateLayout)}
		return e
	}
	charge := dec.Money(a.BankCharge)
	if charge.IsNegative() {
		e := apperr.Validation("bad_amount", "The bank charge cannot be negative.")
		e.Fields = map[string]string{"bank_charge": "must not be negative"}
		return e
	}
	side, control := SideAR, RoleAR
	what := "Cheque " + c.ChequeNo + " returned: " + a.Reason
	if status == "cancelled" {
		what = "Cheque " + c.ChequeNo + " stopped: " + a.Reason
	}
	var lines []Line
	if c.Direction == "in" {
		lines = []Line{Dr(control, c.Amount).WithParty(c.PartyID).WithMemo(what), {AccountID: *c.BankAccountID, Credit: c.Amount, Memo: what}}
	} else {
		side, control = SideAP, RoleAP
		lines = []Line{{AccountID: *c.BankAccountID, Debit: c.Amount, Memo: what}, Cr(control, c.Amount).WithParty(c.PartyID).WithMemo(what)}
	}
	if charge.IsPositive() {
		lines = append(lines, Dr("bank_charges", charge).WithMemo("Charge for returned cheque "+c.ChequeNo),
			Line{AccountID: *c.BankAccountID, Credit: charge, Memo: "Charge for returned cheque " + c.ChequeNo})
	}
	journalID, err := Post(ctx, tx, Journal{CompanyID: a.CompanyID, Date: date, SourceType: SourceCheque, SourceID: c.ID,
		Memo: what, Lines: lines})
	if err != nil {
		return err
	}
	entry := PartyEntry{CompanyID: a.CompanyID, PartyID: c.PartyID, Side: side, Date: date, DueDate: &date, SourceType: SourceCheque,
		SourceID: c.ID, DocNo: c.DocNo, Description: what, JournalID: journalID}
	if c.Direction == "in" {
		entry.Debit = c.Amount
	} else {
		entry.Credit = c.Amount
	}
	if err := AddPartyEntry(ctx, tx, entry); err != nil {
		return err
	}
	if _, err := AddOpenItem(ctx, tx, OpenItem{CompanyID: entry.CompanyID, PartyID: c.PartyID, Side: side, SourceType: SourceCheque, SourceID: c.ID,
		DocNo: c.DocNo, Date: date, DueDate: date, Amount: c.Amount}); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE acct.cheques SET status = $2, returned_date = $3, return_journal_id = $4, return_reason = $5 WHERE id = $1`,
		c.ID, status, date, nullUUID(journalID), a.Reason)
	return err
}

// ChequeFilter selects cheques for the register. DueBy lists cheques dated on or before it that
// still wait (received, not deposited; or issued, not cleared).
type ChequeFilter struct {
	CompanyID uuid.UUID
	Direction string
	Status    string
	PartyID   uuid.UUID
	From, To  time.Time // cheque_date range
	DueBy     time.Time
	After     *ChequeCursor
	Limit     int
}

// ChequeCursor is the keyset position in the cheque register (cheque date, id).
type ChequeCursor struct {
	Date string    `json:"d"`
	ID   uuid.UUID `json:"id"`
}

// ListCheques returns the cheque register in cheque-date order.
func (s *Service) ListCheques(ctx context.Context, f ChequeFilter) ([]Cheque, error) {
	out := []Cheque{}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	if f.Direction != "" && f.Direction != "in" && f.Direction != "out" {
		return out, apperr.Validation("invalid_query", "direction must be in or out")
	}
	q := `SELECT ` + chequeCols + chequeFrom + ` WHERE c.company_id = $1`
	args := []any{f.CompanyID}
	add := func(cond string, v any) {
		args = append(args, v)
		q += " AND " + strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args)))
	}
	if f.Direction != "" {
		add("c.direction = ?", f.Direction)
	}
	if f.Status != "" {
		add("c.status = ?", f.Status)
	}
	if f.PartyID != uuid.Nil {
		add("c.party_id = ?", f.PartyID)
	}
	if !f.From.IsZero() {
		add("c.cheque_date >= ?", f.From)
	}
	if !f.To.IsZero() {
		add("c.cheque_date <= ?", f.To)
	}
	if !f.DueBy.IsZero() {
		add("c.cheque_date <= ? AND c.status IN ('received', 'issued')", f.DueBy)
	}
	if f.After != nil {
		d, err := ParseDate(f.After.Date)
		if err != nil {
			return out, apperr.Validation("invalid_cursor", "The cursor is not valid.")
		}
		args = append(args, d.Time, f.After.ID)
		q += " AND (c.cheque_date, c.id) > ($" + strconv.Itoa(len(args)-1) + ", $" + strconv.Itoa(len(args)) + ")"
	}
	args = append(args, f.Limit)
	q += " ORDER BY c.cheque_date, c.id LIMIT $" + strconv.Itoa(len(args))
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCheque(rows)
			if err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}
