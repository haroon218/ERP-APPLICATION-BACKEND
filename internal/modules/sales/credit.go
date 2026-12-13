package sales

import (
	"context"
	"fmt"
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

// ---------- Receive payment ----------

// ReceiptInput is money received from a customer (the Receive Payment screen).
type ReceiptInput struct {
	CompanyID  uuid.UUID   `json:"company_id"`
	CustomerID uuid.UUID   `json:"customer_id"`
	Date       time.Time   `json:"-"`
	DocDate    string      `json:"date"`
	Method     string      `json:"method"`
	Amount     dec.Decimal `json:"amount"`
	Reference  string      `json:"reference"`
	Notes      string      `json:"notes"`
	// Allocations is optional: without it the oldest due bill is settled first and anything left
	// over stays on the account as an advance that the next sale uses.
	Allocations []acct.Allocation `json:"allocations"`
}

func (s *Service) company(ctx context.Context, companyID uuid.UUID) uuid.UUID {
	if companyID != uuid.Nil {
		return companyID
	}
	who, _ := tenancy.From(ctx)
	return who.CompanyID
}

func inputDate(t time.Time, str string) (time.Time, error) {
	if t.IsZero() && str != "" {
		d, err := parseDate(str)
		if err != nil {
			return t, err
		}
		t = d
	}
	return docDate(t), nil
}

// ReceivePayment records a customer payment: Dr Cash/Bank, Cr Accounts Receivable.
func (s *Service) ReceivePayment(ctx context.Context, in ReceiptInput) (acct.PaymentResult, error) {
	var out acct.PaymentResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := loadParty(ctx, tx, in.CompanyID, in.CustomerID); err != nil {
			return err
		}
		var err error
		out, err = acct.PostPayment(ctx, tx, acct.PaymentInput{
			CompanyID: in.CompanyID, Date: date, Direction: "in", PartyID: in.CustomerID, Method: in.Method, Amount: in.Amount,
			Reference: in.Reference, Notes: in.Notes, Allocations: in.Allocations,
		})
		if err != nil {
			return err
		}
		if err := syncInstallments(ctx, tx, in.CompanyID, in.CustomerID); err != nil {
			return err
		}
		return s.emit(ctx, tx, "sales.payment.received", map[string]any{
			"payment_id": out.ID, "company_id": in.CompanyID, "customer_id": in.CustomerID, "amount": in.Amount.String(),
		})
	})
	return out, err
}

func init() {
	// A receipt taken on the accounting screens (POST /acct/receipts) settles installment open items
	// too: keep the plans in step whichever screen took the money.
	acct.RegisterSettlementHook("sales.installments", func(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string) error {
		if side != acct.SideAR {
			return nil
		}
		return syncInstallments(ctx, tx, companyID, partyID)
	})
}

// syncInstallments sets the stored status of a customer's installments from their open items: paid
// when nothing is open, partly paid when some of it is, and back to pending (overdue once a late
// fee was charged) when a settlement was undone and the whole amount is open again. Written-off
// installments are left alone. Only rows whose status changes are written.
func syncInstallments(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE sales.installments i
		SET status = CASE WHEN o.open_amount <= 0 THEN 'paid'
		                  WHEN o.open_amount < o.amount THEN 'partly_paid'
		                  WHEN i.late_fee_open_item_id IS NOT NULL THEN 'overdue'
		                  ELSE 'pending' END
		FROM acct.open_items o, sales.installment_plans p
		WHERE o.id = i.open_item_id AND p.id = i.plan_id AND p.company_id = $1 AND p.party_id = $2
		  AND i.status <> 'written_off'
		  AND (   (o.open_amount <= 0 AND i.status <> 'paid')
		       OR (o.open_amount > 0 AND o.open_amount < o.amount AND i.status <> 'partly_paid')
		       OR (o.open_amount >= o.amount AND i.status IN ('paid', 'partly_paid')))`, companyID, partyID)
	return err
}

// ---------- Khata (customer ledger) ----------

// KhataFilter selects a party's ledger. Side is ar (default) or loan. From/To are optional.
type KhataFilter struct {
	CompanyID uuid.UUID
	PartyID   uuid.UUID
	Side      string
	From      time.Time
	To        time.Time
}

// KhataRow is one ledger row with the balance after it.
type KhataRow struct {
	Date        time.Time   `json:"doc_date"`
	DueDate     *time.Time  `json:"due_date"`
	DocNo       string      `json:"doc_no"`
	SourceType  string      `json:"source_type"`
	SourceID    uuid.UUID   `json:"source_id"`
	Description string      `json:"description"`
	Debit       dec.Decimal `json:"debit"`
	Credit      dec.Decimal `json:"credit"`
	Balance     dec.Decimal `json:"balance"`
}

// Khata is a party's ledger for a period.
type Khata struct {
	PartyID     uuid.UUID   `json:"party_id"`
	Side        string      `json:"side"`
	Opening     dec.Decimal `json:"opening_balance"`
	Rows        []KhataRow  `json:"rows"`
	TotalDebit  dec.Decimal `json:"total_debit"`
	TotalCredit dec.Decimal `json:"total_credit"`
	Closing     dec.Decimal `json:"closing_balance"`
}

// Khata returns a customer's ledger with a running balance.
func (s *Service) Khata(ctx context.Context, f KhataFilter) (Khata, error) {
	f.CompanyID = s.company(ctx, f.CompanyID)
	if f.Side == "" {
		f.Side = acct.SideAR
	}
	out := Khata{PartyID: f.PartyID, Side: f.Side}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if !f.From.IsZero() {
			if err := tx.QueryRow(ctx, `
				SELECT coalesce(sum(debit - credit), 0) FROM acct.party_ledger
				WHERE company_id = $1 AND party_id = $2 AND side = $3 AND doc_date < $4`, f.CompanyID, f.PartyID, f.Side, f.From).Scan(&out.Opening); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `
			SELECT doc_date, due_date, doc_no, source_type, source_id, coalesce(description, ''), debit, credit
			FROM acct.party_ledger
			WHERE company_id = $1 AND party_id = $2 AND side = $3
			  AND ($4::date IS NULL OR doc_date >= $4) AND ($5::date IS NULL OR doc_date <= $5)
			ORDER BY doc_date, seq`, f.CompanyID, f.PartyID, f.Side, nullDate(f.From), nullDate(f.To))
		if err != nil {
			return err
		}
		defer rows.Close()
		bal := out.Opening
		for rows.Next() {
			var r KhataRow
			if err := rows.Scan(&r.Date, &r.DueDate, &r.DocNo, &r.SourceType, &r.SourceID, &r.Description, &r.Debit, &r.Credit); err != nil {
				return err
			}
			bal = bal.Add(r.Debit).Sub(r.Credit)
			r.Balance = bal
			out.TotalDebit, out.TotalCredit = out.TotalDebit.Add(r.Debit), out.TotalCredit.Add(r.Credit)
			out.Rows = append(out.Rows, r)
		}
		out.Closing = bal
		return rows.Err()
	})
	return out, err
}

// Outstanding is what a customer owes right now.
type Outstanding struct {
	PartyID         uuid.UUID      `json:"party_id"`
	Balance         dec.Decimal    `json:"balance"`      // trade balance (side ar)
	LoanBalance     dec.Decimal    `json:"loan_balance"` // cash lent and not yet repaid
	Overdue         dec.Decimal    `json:"overdue"`
	UnusedCredit    dec.Decimal    `json:"unused_credit"` // advances and credit notes not yet used
	CreditLimit     dec.Decimal    `json:"credit_limit"`
	AvailableCredit dec.Decimal    `json:"available_credit"`
	OpenItems       []acct.OpenRow `json:"open_items"`
	// LoanItems are the unpaid loan installments, oldest due first (empty without a loan balance).
	LoanItems []acct.OpenRow `json:"loan_items"`
}

// Outstanding returns a customer's balance, overdue amount, open bills and unpaid loan installments as of a date.
func (s *Service) Outstanding(ctx context.Context, companyID, partyID uuid.UUID, asOf time.Time) (Outstanding, error) {
	companyID = s.company(ctx, companyID)
	asOf = docDate(asOf)
	out := Outstanding{PartyID: partyID}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := loadCustomer(ctx, tx, companyID, partyID)
		if err != nil {
			return err
		}
		out.CreditLimit = c.CreditLimit
		if out.Balance, err = acct.PartyBalance(ctx, tx, companyID, partyID, acct.SideAR); err != nil {
			return err
		}
		if out.LoanBalance, err = acct.PartyBalance(ctx, tx, companyID, partyID, acct.SideLoan); err != nil {
			return err
		}
		if out.OpenItems, err = acct.ListOpenItems(ctx, tx, companyID, partyID, acct.SideAR, false); err != nil {
			return err
		}
		if !out.LoanBalance.IsZero() {
			if out.LoanItems, err = acct.ListOpenItems(ctx, tx, companyID, partyID, acct.SideLoan, false); err != nil {
				return err
			}
		}
		for _, o := range out.OpenItems {
			switch {
			case o.Open.IsNegative():
				out.UnusedCredit = out.UnusedCredit.Sub(o.Open)
			case o.DueDate.Before(asOf):
				out.Overdue = out.Overdue.Add(o.Open)
			}
		}
		if c.CreditLimit.IsPositive() {
			out.AvailableCredit = c.CreditLimit.Sub(out.Balance)
			if out.AvailableCredit.IsNegative() {
				out.AvailableCredit = dec.Zero
			}
		}
		return nil
	})
	return out, err
}

// ---------- Due and overdue list ----------

// DueFilter selects open bills. Side is ar (default) or loan.
type DueFilter struct {
	CompanyID   uuid.UUID
	PartyID     uuid.UUID // optional
	AsOf        time.Time
	OverdueOnly bool
	Side        string
}

// DueRow is one unpaid bill or installment.
type DueRow struct {
	PartyID       uuid.UUID   `json:"party_id"`
	PartyName     string      `json:"party_name"`
	OpenItemID    uuid.UUID   `json:"open_item_id"`
	SourceType    string      `json:"source_type"`
	SourceID      uuid.UUID   `json:"source_id"`
	DocNo         string      `json:"doc_no"`
	DocDate       time.Time   `json:"doc_date"`
	DueDate       time.Time   `json:"due_date"`
	InstallmentNo int         `json:"installment_no"`
	Amount        dec.Decimal `json:"amount"`
	Open          dec.Decimal `json:"open_amount"`
	DaysOverdue   int         `json:"days_overdue"` // 0 when not yet overdue
	Bucket        string      `json:"bucket"`       // not_due, 1-7, 8-30, 31-60, 61-90, 90+
}

// DueCustomer is the total a customer owes, split by how late it is.
type DueCustomer struct {
	PartyID        uuid.UUID   `json:"party_id"`
	PartyName      string      `json:"party_name"`
	Total          dec.Decimal `json:"total"`
	NotDue         dec.Decimal `json:"not_due"`
	Overdue        dec.Decimal `json:"overdue"`
	D1to7          dec.Decimal `json:"d1_7"`
	D8to30         dec.Decimal `json:"d8_30"`
	D31to60        dec.Decimal `json:"d31_60"`
	D61to90        dec.Decimal `json:"d61_90"`
	D90Plus        dec.Decimal `json:"d90_plus"`
	MaxDaysOverdue int         `json:"max_days_overdue"`
}

// DueList is the due / overdue report.
type DueList struct {
	AsOf      time.Time     `json:"as_of"`
	Rows      []DueRow      `json:"rows"`
	Customers []DueCustomer `json:"customers"`
	Total     dec.Decimal   `json:"total"`
}

func bucketFor(days int) string {
	switch {
	case days <= 0:
		return "not_due"
	case days <= 7:
		return "1-7"
	case days <= 30:
		return "8-30"
	case days <= 60:
		return "31-60"
	case days <= 90:
		return "61-90"
	}
	return "90+"
}

// DueList returns what customers still owe as of a date, with ageing buckets of 7, 30, 60 and 90+
// days overdue. A bill is overdue from the day after its due date. It works on what is open now,
// so use it for today or a future date (collection planning), not to rebuild a past position.
func (s *Service) DueList(ctx context.Context, f DueFilter) (DueList, error) {
	f.CompanyID = s.company(ctx, f.CompanyID)
	if f.Side == "" {
		f.Side = acct.SideAR
	}
	asOf := docDate(f.AsOf)
	out := DueList{AsOf: asOf}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT o.party_id, p.name, o.id, o.source_type, o.source_id, o.doc_no, o.doc_date, o.due_date, coalesce(o.installment_no, 0),
				o.amount, o.open_amount, ($3::date - o.due_date)::int
			FROM acct.open_items o JOIN core.parties p ON p.id = o.party_id
			WHERE o.company_id = $1 AND o.side = $2 AND o.open_amount > 0 AND o.doc_date <= $3
			  AND ($4::uuid IS NULL OR o.party_id = $4) AND (NOT $5 OR o.due_date < $3)
			ORDER BY p.name, o.party_id, o.due_date, o.doc_date, o.id`, f.CompanyID, f.Side, asOf, nullUUID(f.PartyID), f.OverdueOnly)
		if err != nil {
			return err
		}
		defer rows.Close()
		var cur *DueCustomer
		for rows.Next() {
			var r DueRow
			var days int
			if err := rows.Scan(&r.PartyID, &r.PartyName, &r.OpenItemID, &r.SourceType, &r.SourceID, &r.DocNo, &r.DocDate, &r.DueDate, &r.InstallmentNo,
				&r.Amount, &r.Open, &days); err != nil {
				return err
			}
			if days > 0 {
				r.DaysOverdue = days
			}
			r.Bucket = bucketFor(days)
			out.Rows = append(out.Rows, r)
			if cur == nil || cur.PartyID != r.PartyID {
				out.Customers = append(out.Customers, DueCustomer{PartyID: r.PartyID, PartyName: r.PartyName})
				cur = &out.Customers[len(out.Customers)-1]
			}
			cur.Total = cur.Total.Add(r.Open)
			if days > 0 {
				cur.Overdue = cur.Overdue.Add(r.Open)
			}
			if r.DaysOverdue > cur.MaxDaysOverdue {
				cur.MaxDaysOverdue = r.DaysOverdue
			}
			switch r.Bucket {
			case "not_due":
				cur.NotDue = cur.NotDue.Add(r.Open)
			case "1-7":
				cur.D1to7 = cur.D1to7.Add(r.Open)
			case "8-30":
				cur.D8to30 = cur.D8to30.Add(r.Open)
			case "31-60":
				cur.D31to60 = cur.D31to60.Add(r.Open)
			case "61-90":
				cur.D61to90 = cur.D61to90.Add(r.Open)
			default:
				cur.D90Plus = cur.D90Plus.Add(r.Open)
			}
			out.Total = out.Total.Add(r.Open)
		}
		return rows.Err()
	})
	return out, err
}

// ---------- Reminders ----------

// ReminderInput logs a collection follow-up (a call, a message, a visit).
type ReminderInput struct {
	CompanyID       uuid.UUID `json:"company_id"`
	PartyID         uuid.UUID `json:"party_id"`
	OpenItemID      uuid.UUID `json:"open_item_id"`
	Channel         string    `json:"channel"` // call (default), whatsapp, sms, email, visit
	Note            string    `json:"note"`
	NextFollowUp    time.Time `json:"-"`
	NextFollowUpStr string    `json:"next_follow_up"`
}

// Reminder is a logged follow-up.
type Reminder struct {
	ID           uuid.UUID  `json:"id"`
	PartyID      uuid.UUID  `json:"party_id"`
	OpenItemID   uuid.UUID  `json:"open_item_id"`
	Channel      string     `json:"channel"`
	Note         string     `json:"note"`
	NextFollowUp *time.Time `json:"next_follow_up"`
	CreatedAt    time.Time  `json:"created_at"`
	CreatedBy    uuid.UUID  `json:"created_by"`
}

// AddReminder logs a follow-up with a customer about money owed.
func (s *Service) AddReminder(ctx context.Context, in ReminderInput) (uuid.UUID, error) {
	in.CompanyID = s.company(ctx, in.CompanyID)
	if in.Channel == "" {
		in.Channel = "call"
	}
	switch in.Channel {
	case "call", "whatsapp", "sms", "email", "visit":
	default:
		return uuid.Nil, apperr.Validation("bad_channel", "reminder channel must be call, whatsapp, sms, email or visit")
	}
	if in.NextFollowUp.IsZero() && in.NextFollowUpStr != "" {
		d, err := parseDate(in.NextFollowUpStr)
		if err != nil {
			return uuid.Nil, err
		}
		in.NextFollowUp = d
	}
	id := ids.New()
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, err := tenantID(ctx)
		if err != nil {
			return err
		}
		if _, err := loadParty(ctx, tx, in.CompanyID, in.PartyID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO sales.reminders (id, tenant_id, company_id, party_id, open_item_id, channel, note, next_follow_up, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			id, tid, in.CompanyID, in.PartyID, nullUUID(in.OpenItemID), in.Channel, nullStr(in.Note), nullDate(in.NextFollowUp), userID(ctx))
		if err != nil {
			return err
		}
		return s.emit(ctx, tx, "sales.reminder.logged", map[string]any{"reminder_id": id, "company_id": in.CompanyID, "party_id": in.PartyID, "channel": in.Channel})
	})
	return id, err
}

// ListReminders returns the follow-ups logged for a customer, newest first.
func (s *Service) ListReminders(ctx context.Context, companyID, partyID uuid.UUID) ([]Reminder, error) {
	companyID = s.company(ctx, companyID)
	var out []Reminder
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, party_id, coalesce(open_item_id, `+zeroUUID+`), channel, coalesce(note, ''), next_follow_up, created_at, coalesce(created_by, `+zeroUUID+`)
			FROM sales.reminders WHERE company_id = $1 AND party_id = $2 ORDER BY created_at DESC, id DESC LIMIT 500`, companyID, partyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r Reminder
			if err := rows.Scan(&r.ID, &r.PartyID, &r.OpenItemID, &r.Channel, &r.Note, &r.NextFollowUp, &r.CreatedAt, &r.CreatedBy); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// ---------- Bad debt write-off ----------

// WriteOffInput writes off money a customer will not pay.
type WriteOffInput struct {
	CompanyID  uuid.UUID `json:"company_id"`
	CustomerID uuid.UUID `json:"customer_id"`
	Date       time.Time `json:"-"`
	DocDate    string    `json:"date"`
	// Amount zero writes off everything open (or everything open on OpenItemIDs).
	Amount      dec.Decimal `json:"amount"`
	OpenItemIDs []uuid.UUID `json:"open_item_ids"`
	Reason      string      `json:"reason"`
}

// WriteOffResult is a posted write-off.
type WriteOffResult struct {
	ID        uuid.UUID   `json:"id"`
	DocNo     string      `json:"doc_no"`
	Amount    dec.Decimal `json:"amount"`
	JournalID uuid.UUID   `json:"journal_id"`
	Balance   dec.Decimal `json:"party_balance"`
}

// WriteOff books a bad debt: Dr Bad Debts, Cr Accounts Receivable, oldest bill first.
func (s *Service) WriteOff(ctx context.Context, in WriteOffInput) (WriteOffResult, error) {
	var out WriteOffResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	date, err := inputDate(in.Date, in.DocDate)
	if err != nil {
		return out, err
	}
	if in.Amount.IsNegative() {
		return out, apperr.Validation("bad_amount", "the write-off amount cannot be negative")
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := loadParty(ctx, tx, in.CompanyID, in.CustomerID); err != nil {
			return err
		}
		open, err := acct.ListOpenItems(ctx, tx, in.CompanyID, in.CustomerID, acct.SideAR, true)
		if err != nil {
			return err
		}
		only := map[uuid.UUID]bool{}
		for _, id := range in.OpenItemIDs {
			only[id] = true
		}
		available := dec.Zero
		var pick []acct.OpenRow
		for _, o := range open {
			if !o.Open.IsPositive() || (len(only) > 0 && !only[o.ID]) {
				continue
			}
			pick = append(pick, o)
			available = available.Add(o.Open)
		}
		amount := dec.Money(in.Amount)
		if amount.IsZero() {
			amount = available
		}
		if !amount.IsPositive() {
			return apperr.Validation("nothing_to_write_off", "this customer has nothing open to write off")
		}
		if amount.GreaterThan(available) {
			return apperr.Validation("over_write_off", "only %s is open; %s cannot be written off", available.StringFixed(2), amount.StringFixed(2))
		}
		left := amount
		var cleared []uuid.UUID
		for _, o := range pick {
			if !left.IsPositive() {
				break
			}
			a := minDec(left, o.Open)
			if err := acct.ReduceOpenItem(ctx, tx, o.ID, a); err != nil {
				return err
			}
			if a.Equal(o.Open) {
				cleared = append(cleared, o.ID)
			}
			left = left.Sub(a)
		}
		out.ID = ids.New()
		if out.DocNo, err = numbering.Next(ctx, tx, in.CompanyID, SrcWriteOff, "WO"); err != nil {
			return err
		}
		memo := "Bad debt write-off " + out.DocNo
		if in.Reason != "" {
			memo += ": " + in.Reason
		}
		if out.JournalID, err = acct.Post(ctx, tx, acct.Journal{
			CompanyID: in.CompanyID, Date: date, SourceType: SrcWriteOff, SourceID: out.ID, Memo: memo,
			Lines: []acct.Line{acct.Dr(acct.RoleBadDebt, amount).WithParty(in.CustomerID), acct.Cr(acct.RoleAR, amount).WithParty(in.CustomerID)},
		}); err != nil {
			return err
		}
		if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
			CompanyID: in.CompanyID, PartyID: in.CustomerID, Side: acct.SideAR, Date: date, SourceType: SrcWriteOff, SourceID: out.ID,
			DocNo: out.DocNo, Description: "Bad debt written off", Credit: amount, JournalID: out.JournalID,
		}); err != nil {
			return err
		}
		if len(cleared) > 0 {
			if _, err := tx.Exec(ctx, `UPDATE sales.installments SET status = 'written_off' WHERE open_item_id = ANY($1) AND status <> 'paid'`, cleared); err != nil {
				return err
			}
		}
		out.Amount = amount
		if out.Balance, err = acct.PartyBalance(ctx, tx, in.CompanyID, in.CustomerID, acct.SideAR); err != nil {
			return err
		}
		return s.emit(ctx, tx, "sales.bad_debt.written_off", map[string]any{
			"write_off_id": out.ID, "company_id": in.CompanyID, "customer_id": in.CustomerID, "amount": amount.String(),
		})
	})
	return out, err
}

// ---------- Installments ----------

// ScheduleLine is one installment of a custom plan.
type ScheduleLine struct {
	DueDate time.Time   `json:"-"`
	Due     string      `json:"due_date"`
	Amount  dec.Decimal `json:"amount"`
}

// InstallmentInput splits what is still open on an invoice into installments.
type InstallmentInput struct {
	CompanyID uuid.UUID `json:"company_id"`
	InvoiceID uuid.UUID `json:"invoice_id"`
	// Frequency is weekly, monthly (default) or custom (give Schedule).
	Frequency string `json:"frequency"`
	Count     int    `json:"count"`
	// FirstDue defaults to one week / one month after the invoice date.
	FirstDue    time.Time      `json:"-"`
	FirstDueStr string         `json:"first_due"`
	Schedule    []ScheduleLine `json:"schedule"`
	// LateFee is a flat fee charged once on each installment that goes overdue.
	LateFee dec.Decimal `json:"late_fee"`
}

// Installment is one installment of a plan.
type Installment struct {
	ID             uuid.UUID   `json:"id"`
	No             int         `json:"installment_no"`
	DueDate        time.Time   `json:"due_date"`
	Amount         dec.Decimal `json:"amount"`
	Open           dec.Decimal `json:"open_amount"`
	OpenItemID     uuid.UUID   `json:"open_item_id"`
	Status         string      `json:"status"` // pending, partly_paid, paid, overdue, written_off
	LateFeeCharged bool        `json:"late_fee_charged"`
}

// PlanResult is an installment plan with its installments.
type PlanResult struct {
	ID           uuid.UUID     `json:"id"`
	InvoiceID    uuid.UUID     `json:"invoice_id"`
	PartyID      uuid.UUID     `json:"party_id"`
	Total        dec.Decimal   `json:"total"`
	LateFee      dec.Decimal   `json:"late_fee"`
	Installments []Installment `json:"installments"`
}

// CreateInstallmentPlan turns the unpaid part of an invoice into installments. Each installment is
// its own open item with its own due date, so payments settle the oldest one first and the due list
// shows each one when it falls due.
func (s *Service) CreateInstallmentPlan(ctx context.Context, in InstallmentInput) (PlanResult, error) {
	var out PlanResult
	in.CompanyID = s.company(ctx, in.CompanyID)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.createPlanTx(ctx, tx, in)
		return err
	})
	return out, err
}

func (s *Service) createPlanTx(ctx context.Context, tx pgx.Tx, in InstallmentInput) (PlanResult, error) {
	var out PlanResult
	tid, err := tenantID(ctx)
	if err != nil {
		return out, err
	}
	if in.Frequency == "" {
		in.Frequency = "monthly"
		if len(in.Schedule) > 0 {
			in.Frequency = "custom"
		}
	}
	if in.LateFee.IsNegative() {
		return out, apperr.Validation("bad_late_fee", "the late fee cannot be negative")
	}
	var docNo, status string
	var invDate time.Time
	var customerID *uuid.UUID
	if invDate, err = invoiceDate(ctx, tx, in.InvoiceID); err != nil {
		return out, err
	}
	err = tx.QueryRow(ctx, `SELECT doc_no, doc_date, status, customer_id FROM sales.invoices WHERE id = $1 AND company_id = $2 AND doc_date = $3 FOR UPDATE`,
		in.InvoiceID, in.CompanyID, invDate).
		Scan(&docNo, &invDate, &status, &customerID)
	if err == pgx.ErrNoRows {
		return out, apperr.NotFound("invoice")
	}
	if err != nil {
		return out, err
	}
	if status != "posted" || customerID == nil {
		return out, apperr.Validation("no_plan_possible", "an installment plan needs a posted invoice with a customer")
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM sales.installment_plans WHERE invoice_id = $1`, in.InvoiceID).Scan(&n); err != nil {
		return out, err
	}
	if n > 0 {
		return out, apperr.Conflict("plan_exists", "invoice %s already has an installment plan", docNo)
	}
	var openID uuid.UUID
	var remaining dec.Decimal
	err = tx.QueryRow(ctx, `
		SELECT id, open_amount FROM acct.open_items
		WHERE source_type = $1 AND source_id = $2 AND side = 'ar' AND installment_no IS NULL AND open_amount > 0 FOR UPDATE`, SrcInvoice, in.InvoiceID).
		Scan(&openID, &remaining)
	if err == pgx.ErrNoRows {
		return out, apperr.Validation("nothing_on_credit", "invoice %s has nothing left on credit", docNo)
	}
	if err != nil {
		return out, err
	}

	// Build the schedule.
	type inst struct {
		due    time.Time
		amount dec.Decimal
	}
	var sched []inst
	switch in.Frequency {
	case "custom":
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
				return out, apperr.Validation("bad_schedule", "installment %d needs a due date and an amount", i+1)
			}
			if i > 0 && dateOnly(due).Before(sched[i-1].due) {
				return out, apperr.Validation("bad_schedule", "installments must be in date order")
			}
			sched = append(sched, inst{dateOnly(due), amt})
			sum = sum.Add(amt)
		}
		if len(sched) == 0 || !sum.Equal(remaining) {
			return out, apperr.Validation("bad_schedule", "the installments add up to %s but %s is on credit", sum.StringFixed(2), remaining.StringFixed(2))
		}
	case "weekly", "monthly":
		if in.Count <= 0 || in.Count > 360 {
			return out, apperr.Validation("bad_schedule", "give the number of installments (1 to 360)")
		}
		first := in.FirstDue
		if first.IsZero() && in.FirstDueStr != "" {
			if first, err = parseDate(in.FirstDueStr); err != nil {
				return out, err
			}
		}
		if first.IsZero() {
			if in.Frequency == "weekly" {
				first = invDate.AddDate(0, 0, 7)
			} else {
				first = addMonths(invDate, 1)
			}
		}
		first = dateOnly(first)
		each := remaining.Div(dec.I(int64(in.Count))).Truncate(2)
		left := remaining
		for i := 0; i < in.Count; i++ {
			due := addMonths(first, i)
			if in.Frequency == "weekly" {
				due = first.AddDate(0, 0, 7*i)
			}
			amt := each
			if i == in.Count-1 {
				amt = left // the last installment takes the rounding remainder
			}
			if !amt.IsPositive() {
				return out, apperr.Validation("bad_schedule", "the amount is too small for %d installments", in.Count)
			}
			sched = append(sched, inst{due, amt})
			left = left.Sub(amt)
		}
	default:
		return out, apperr.Validation("bad_schedule", "frequency must be weekly, monthly or custom")
	}

	// Replace the single open item by one per installment.
	if err := acct.ReduceOpenItem(ctx, tx, openID, remaining); err != nil {
		return out, err
	}
	out = PlanResult{ID: ids.New(), InvoiceID: in.InvoiceID, PartyID: *customerID, Total: remaining, LateFee: dec.Money(in.LateFee)}
	if _, err := tx.Exec(ctx, `
		INSERT INTO sales.installment_plans (id, tenant_id, company_id, invoice_id, party_id, doc_no, frequency, count, total, late_fee, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		out.ID, tid, in.CompanyID, in.InvoiceID, *customerID, docNo, in.Frequency, len(sched), remaining, out.LateFee, userID(ctx)); err != nil {
		return out, err
	}
	for i, sc := range sched {
		itemID, err := acct.AddOpenItem(ctx, tx, acct.OpenItem{
			CompanyID: in.CompanyID, PartyID: *customerID, Side: acct.SideAR, SourceType: SrcInvoice, SourceID: in.InvoiceID,
			DocNo: docNo, Date: invDate, DueDate: sc.due, Amount: sc.amount, InstallmentNo: i + 1,
		})
		if err != nil {
			return out, err
		}
		instID := ids.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.installments (id, tenant_id, company_id, plan_id, installment_no, due_date, amount, open_item_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, instID, tid, in.CompanyID, out.ID, i+1, sc.due, sc.amount, itemID); err != nil {
			return out, err
		}
		out.Installments = append(out.Installments, Installment{ID: instID, No: i + 1, DueDate: sc.due, Amount: sc.amount, Open: sc.amount, OpenItemID: itemID, Status: "pending"})
	}
	if _, err := tx.Exec(ctx, `UPDATE sales.invoices SET due_date = $2, updated_at = now() WHERE id = $1 AND doc_date = $3`, in.InvoiceID, sched[len(sched)-1].due, invDate); err != nil {
		return out, err
	}
	err = s.emit(ctx, tx, "sales.installments.planned", map[string]any{
		"plan_id": out.ID, "invoice_id": in.InvoiceID, "company_id": in.CompanyID, "count": len(sched), "total": remaining.String(),
	})
	return out, err
}

// Installments returns the installments of an invoice's plan with their status as of a date.
func (s *Service) Installments(ctx context.Context, invoiceID uuid.UUID, asOf time.Time) (PlanResult, error) {
	var out PlanResult
	asOf = docDate(asOf)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT id, invoice_id, party_id, total, late_fee FROM sales.installment_plans WHERE invoice_id = $1`, invoiceID).
			Scan(&out.ID, &out.InvoiceID, &out.PartyID, &out.Total, &out.LateFee)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("installment plan")
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT i.id, i.installment_no, i.due_date, i.amount, o.open_amount, i.open_item_id, i.status, i.late_fee_open_item_id IS NOT NULL
			FROM sales.installments i JOIN acct.open_items o ON o.id = i.open_item_id
			WHERE i.plan_id = $1 ORDER BY i.installment_no`, out.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var i Installment
			if err := rows.Scan(&i.ID, &i.No, &i.DueDate, &i.Amount, &i.Open, &i.OpenItemID, &i.Status, &i.LateFeeCharged); err != nil {
				return err
			}
			switch {
			case i.Status == "written_off":
			case i.Open.IsZero():
				i.Status = "paid"
			case i.DueDate.Before(asOf):
				i.Status = "overdue"
			case i.Open.LessThan(i.Amount):
				i.Status = "partly_paid"
			default:
				i.Status = "pending"
			}
			out.Installments = append(out.Installments, i)
		}
		return rows.Err()
	})
	return out, err
}

// LateFeeResult is a late fee that was charged.
type LateFeeResult struct {
	InstallmentID uuid.UUID   `json:"installment_id"`
	OpenItemID    uuid.UUID   `json:"open_item_id"`
	Amount        dec.Decimal `json:"amount"`
	JournalID     uuid.UUID   `json:"journal_id"`
}

// ChargeLateFee charges the plan's late fee on one overdue installment: Dr Accounts Receivable,
// Cr Late Fee Income. An installment is never charged twice.
func (s *Service) ChargeLateFee(ctx context.Context, installmentID uuid.UUID, date time.Time) (LateFeeResult, error) {
	var out LateFeeResult
	date = docDate(date)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.chargeLateFeeTx(ctx, tx, installmentID, date)
		return err
	})
	return out, err
}

func (s *Service) chargeLateFeeTx(ctx context.Context, tx pgx.Tx, installmentID uuid.UUID, date time.Time) (LateFeeResult, error) {
	out := LateFeeResult{InstallmentID: installmentID}
	var planID, openItemID uuid.UUID
	var feeItem *uuid.UUID
	var due time.Time
	var no int
	err := tx.QueryRow(ctx, `SELECT plan_id, open_item_id, late_fee_open_item_id, due_date, installment_no FROM sales.installments WHERE id = $1 FOR UPDATE`, installmentID).
		Scan(&planID, &openItemID, &feeItem, &due, &no)
	if err == pgx.ErrNoRows {
		return out, apperr.NotFound("installment")
	}
	if err != nil {
		return out, err
	}
	if feeItem != nil {
		return out, apperr.Conflict("late_fee_already_charged", "the late fee for this installment was already charged")
	}
	var companyID, partyID uuid.UUID
	var fee, open dec.Decimal
	var docNo string
	if err := tx.QueryRow(ctx, `SELECT company_id, party_id, late_fee, doc_no FROM sales.installment_plans WHERE id = $1`, planID).Scan(&companyID, &partyID, &fee, &docNo); err != nil {
		return out, err
	}
	if err := tx.QueryRow(ctx, `SELECT open_amount FROM acct.open_items WHERE id = $1 FOR UPDATE`, openItemID).Scan(&open); err != nil {
		return out, err
	}
	switch {
	case !fee.IsPositive():
		return out, apperr.Validation("no_late_fee", "this installment plan has no late fee")
	case !open.IsPositive():
		return out, apperr.Validation("installment_paid", "this installment is already paid")
	case !due.Before(date):
		return out, apperr.Validation("not_overdue", "this installment is not overdue yet")
	}
	feeDoc := fmt.Sprintf("%s-LF%d", docNo, no)
	if out.JournalID, err = acct.Post(ctx, tx, acct.Journal{
		CompanyID: companyID, Date: date, SourceType: SrcInstallment, SourceID: installmentID, Memo: "Late fee " + feeDoc,
		Lines: []acct.Line{acct.Dr(acct.RoleAR, fee).WithParty(partyID), acct.Cr(acct.RoleLateFeeIncome, fee).WithParty(partyID)},
	}); err != nil {
		return out, err
	}
	if err := acct.AddPartyEntry(ctx, tx, acct.PartyEntry{
		CompanyID: companyID, PartyID: partyID, Side: acct.SideAR, Date: date, DueDate: &date, SourceType: SrcInstallment, SourceID: installmentID,
		DocNo: feeDoc, Description: fmt.Sprintf("Late fee, installment %d", no), Debit: fee, JournalID: out.JournalID,
	}); err != nil {
		return out, err
	}
	if out.OpenItemID, err = acct.AddOpenItem(ctx, tx, acct.OpenItem{
		CompanyID: companyID, PartyID: partyID, Side: acct.SideAR, SourceType: SrcInstallment, SourceID: installmentID,
		DocNo: feeDoc, Date: date, DueDate: date, Amount: fee,
	}); err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `UPDATE sales.installments SET late_fee_open_item_id = $2, status = 'overdue' WHERE id = $1`, installmentID, out.OpenItemID); err != nil {
		return out, err
	}
	out.Amount = fee
	err = s.emit(ctx, tx, "sales.late_fee.charged", map[string]any{
		"installment_id": installmentID, "company_id": companyID, "party_id": partyID, "amount": fee.String(),
	})
	return out, err
}

// ChargeLateFees charges the late fee on every overdue installment of the company that has not been
// charged yet (the daily job). It returns the fees charged.
func (s *Service) ChargeLateFees(ctx context.Context, companyID uuid.UUID, asOf time.Time) ([]LateFeeResult, error) {
	companyID = s.company(ctx, companyID)
	asOf = docDate(asOf)
	var out []LateFeeResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT i.id FROM sales.installments i
			JOIN sales.installment_plans p ON p.id = i.plan_id
			JOIN acct.open_items o ON o.id = i.open_item_id
			WHERE i.company_id = $1 AND i.due_date < $2 AND i.late_fee_open_item_id IS NULL AND i.status NOT IN ('paid', 'written_off')
			  AND p.late_fee > 0 AND o.open_amount > 0
			ORDER BY i.due_date, i.id`, companyID, asOf)
		if err != nil {
			return err
		}
		var due []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			due = append(due, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range due {
			r, err := s.chargeLateFeeTx(ctx, tx, id, asOf)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return nil
	})
	return out, err
}
