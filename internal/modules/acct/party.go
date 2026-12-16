package acct

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Sides of the party sub-ledger.
const (
	SideAR   = "ar"   // customers owe us (debit balance)
	SideAP   = "ap"   // we owe vendors (credit balance)
	SideLoan = "loan" // cash lent to a party (debit balance)
)

// PartyEntry is one row of a customer's or vendor's ledger (khata).
type PartyEntry struct {
	CompanyID   uuid.UUID
	PartyID     uuid.UUID
	Side        string
	Date        time.Time
	DueDate     *time.Time
	SourceType  string
	SourceID    uuid.UUID
	DocNo       string
	Description string
	Debit       dec.Decimal
	Credit      dec.Decimal
	JournalID   uuid.UUID
}

// AddPartyEntry appends a ledger row.
func AddPartyEntry(ctx context.Context, tx pgx.Tx, e PartyEntry) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	if e.Debit.IsZero() && e.Credit.IsZero() {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO acct.party_ledger (id, tenant_id, company_id, party_id, side, doc_date, due_date, source_type, source_id, doc_no, description, debit, credit, journal_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		ids.New(), id.TenantID, e.CompanyID, e.PartyID, e.Side, e.Date, e.DueDate, e.SourceType, e.SourceID, e.DocNo, nullStr(e.Description), dec.Money(e.Debit), dec.Money(e.Credit), e.JournalID)
	if err != nil {
		return fmt.Errorf("acct: party ledger: %w", err)
	}
	return nil
}

// OpenItem is a receivable or payable document that can still be settled.
// Amount is positive for something owed (an invoice) and negative for a credit the party holds
// (an advance or a credit note that exceeded the bill).
type OpenItem struct {
	CompanyID     uuid.UUID
	PartyID       uuid.UUID
	Side          string
	SourceType    string
	SourceID      uuid.UUID
	DocNo         string
	Date          time.Time
	DueDate       time.Time
	Amount        dec.Decimal
	InstallmentNo int
}

// AddOpenItem creates an open item and returns its id.
func AddOpenItem(ctx context.Context, tx pgx.Tx, o OpenItem) (uuid.UUID, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return uuid.Nil, tenancy.ErrNoIdentity
	}
	itemID := ids.New()
	var inst *int
	if o.InstallmentNo > 0 {
		inst = &o.InstallmentNo
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO acct.open_items (id, tenant_id, company_id, party_id, side, source_type, source_id, doc_no, doc_date, due_date, amount, open_amount, installment_no)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11, $12)`,
		itemID, id.TenantID, o.CompanyID, o.PartyID, o.Side, o.SourceType, o.SourceID, o.DocNo, o.Date, o.DueDate, dec.Money(o.Amount), inst)
	if err != nil {
		return uuid.Nil, fmt.Errorf("acct: open item: %w", err)
	}
	return itemID, nil
}

// ReduceOpenItem lowers the open amount of an item by amount (which may not exceed it).
func ReduceOpenItem(ctx context.Context, tx pgx.Tx, openItemID uuid.UUID, amount dec.Decimal) error {
	tag, err := tx.Exec(ctx, `
		UPDATE acct.open_items SET open_amount = open_amount - $2, updated_at = now()
		WHERE id = $1 AND ((open_amount >= $2 AND $2 >= 0) OR (open_amount <= $2 AND $2 <= 0))`, openItemID, dec.Money(amount))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Conflict("over_allocation", "the amount is more than what is still open on the bill")
	}
	return nil
}

// OpenRow is an open item as shown on the Receive Payment screen.
type OpenRow struct {
	ID         uuid.UUID   `json:"id"`
	SourceType string      `json:"source_type"`
	SourceID   uuid.UUID   `json:"source_id"`
	DocNo      string      `json:"doc_no"`
	Date       time.Time   `json:"doc_date"`
	DueDate    time.Time   `json:"due_date"`
	Amount     dec.Decimal `json:"amount"`
	Open       dec.Decimal `json:"open_amount"`
	// InstallmentNo numbers the installments of a loan or an installment plan (0 for a plain bill).
	InstallmentNo int `json:"installment_no,omitempty"`
}

// ListOpenItems returns a party's unsettled items, oldest due first, locking them when lock is set.
func ListOpenItems(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string, lock bool) ([]OpenRow, error) {
	q := `SELECT id, source_type, source_id, doc_no, doc_date, due_date, amount, open_amount, coalesce(installment_no, 0)
	      FROM acct.open_items
	      WHERE company_id = $1 AND party_id = $2 AND side = $3 AND open_amount <> 0
	      ORDER BY due_date, doc_date, id`
	if lock {
		q += ` FOR UPDATE`
	}
	rows, err := tx.Query(ctx, q, companyID, partyID, side)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenRow
	for rows.Next() {
		var r OpenRow
		if err := rows.Scan(&r.ID, &r.SourceType, &r.SourceID, &r.DocNo, &r.Date, &r.DueDate, &r.Amount, &r.Open, &r.InstallmentNo); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PartyBalance returns debit minus credit for a party on one side of the ledger.
// For ar and loan a positive number is what the party owes us; for ap a negative number is what we owe.
func PartyBalance(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string) (dec.Decimal, error) {
	var bal dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(debit - credit), 0) FROM acct.party_ledger
		WHERE company_id = $1 AND party_id = $2 AND side = $3`, companyID, partyID, side).Scan(&bal)
	return bal, err
}

// Allocation settles part of one open item.
type Allocation struct {
	OpenItemID uuid.UUID   `json:"open_item_id"`
	Amount     dec.Decimal `json:"amount"`
}

// PaymentInput describes money received from or paid to a party.
type PaymentInput struct {
	CompanyID uuid.UUID
	Date      time.Time
	// Direction is "in" (customer pays us, loan repaid) or "out" (we pay a vendor).
	Direction string
	PartyID   uuid.UUID
	Method    string // cash, bank, card, cheque, wallet
	// AccountID optionally names the cash, bank or wallet account that receives or pays the money.
	// When empty the account mapped to the method's role is used (cash → Cash in Hand, and so on).
	AccountID uuid.UUID
	Amount    dec.Decimal
	// Purpose is settlement (default) or loan_repayment.
	Purpose   string
	Reference string
	Notes     string
	// Allocations is optional. When empty the amount is allocated oldest due first.
	Allocations []Allocation
	// AdvanceOnly keeps the whole amount as an advance (a deposit for a pre-order): nothing is allocated.
	AdvanceOnly bool
	// SourceType/SourceID link a payment taken on another document (a sale or a purchase).
	SourceType string
	SourceID   uuid.UUID
	// Role, set by posting code only, is the account role that takes the money instead of the
	// method's: a POS receipt paid from stored value (gift card, store credit, points) debits the
	// stored value liability, an exchange the POS clearing account (ADR-0020).
	Role string
}

// PaymentResult is what a posted payment did.
type PaymentResult struct {
	ID          uuid.UUID    `json:"id"`
	DocNo       string       `json:"doc_no"`
	JournalID   uuid.UUID    `json:"journal_id"`
	Allocated   []Allocation `json:"allocations"`
	Unallocated dec.Decimal  `json:"unallocated_amount"`
	Balance     dec.Decimal  `json:"party_balance"`
}

// Service exposes accounting use cases that run in their own transaction.
type Service struct {
	Pool *pgxpool.Pool
}

// ReceivePayment posts a payment in its own transaction (Receive Payment / Pay Vendor screens).
func (s *Service) ReceivePayment(ctx context.Context, in PaymentInput) (PaymentResult, error) {
	var out PaymentResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = PostPayment(ctx, tx, in)
		return err
	})
	return out, err
}

// PostPayment records a payment inside the caller's transaction: the payment document, its journal,
// the party ledger row and the allocation against open items.
//
//	in  + settlement:      Dr Cash/Bank, Cr AR; any unallocated rest → Cr Customer Advances
//	out + settlement:      Dr AP, Cr Cash/Bank; any unallocated rest → Dr Vendor Advances
//	in  + loan_repayment:  Dr Cash/Bank, Cr Loans Receivable (may not exceed what is outstanding)
func PostPayment(ctx context.Context, tx pgx.Tx, in PaymentInput) (PaymentResult, error) {
	var out PaymentResult
	id, ok := tenancy.From(ctx)
	if !ok {
		return out, tenancy.ErrNoIdentity
	}
	in.Amount = dec.Money(in.Amount)
	if !in.Amount.IsPositive() {
		return out, apperr.Validation("bad_amount", "payment amount must be greater than zero")
	}
	if in.Purpose == "" {
		in.Purpose = "settlement"
	}
	if in.Method == "" {
		in.Method = "cash"
	}
	var side, controlRole, advanceRole string
	switch {
	case in.Direction == "in" && in.Purpose == "settlement":
		side, controlRole, advanceRole = SideAR, RoleAR, RoleCustomerAdvances
	case in.Direction == "out" && in.Purpose == "settlement":
		side, controlRole, advanceRole = SideAP, RoleAP, RoleVendorAdvances
	case in.Direction == "in" && in.Purpose == "loan_repayment":
		side, controlRole = SideLoan, RoleLoansReceivable
	default:
		return out, apperr.Validation("bad_payment", "unsupported payment: direction %q, purpose %q", in.Direction, in.Purpose)
	}
	moneyRole := in.Role
	if moneyRole == "" {
		var err error
		if moneyRole, err = MethodRole(in.Method); err != nil {
			return out, err
		}
	}
	var moneyAccount uuid.UUID
	var err error
	if in.AccountID != uuid.Nil {
		if err := checkMoneyAccount(ctx, tx, in.CompanyID, in.AccountID); err != nil {
			return out, err
		}
		moneyAccount = in.AccountID
	} else if moneyAccount, err = AccountForRole(ctx, tx, in.CompanyID, moneyRole); err != nil {
		return out, err
	}

	// Work out the allocation. Open items are locked so two payments cannot settle the same bill twice.
	open, err := ListOpenItems(ctx, tx, in.CompanyID, in.PartyID, side, true)
	if err != nil {
		return out, err
	}
	remaining := in.Amount
	var allocs []Allocation
	if len(in.Allocations) > 0 {
		byID := map[uuid.UUID]OpenRow{}
		for _, o := range open {
			byID[o.ID] = o
		}
		for _, a := range in.Allocations {
			o, found := byID[a.OpenItemID]
			amt := dec.Money(a.Amount)
			if !found || !amt.IsPositive() || amt.GreaterThan(o.Open) {
				return out, apperr.Validation("bad_allocation", "allocation does not match an open bill of this party")
			}
			if amt.GreaterThan(remaining) {
				return out, apperr.Validation("bad_allocation", "allocations add up to more than the payment")
			}
			allocs = append(allocs, Allocation{OpenItemID: a.OpenItemID, Amount: amt})
			remaining = remaining.Sub(amt)
		}
	} else if !in.AdvanceOnly {
		for _, o := range open {
			if !remaining.IsPositive() {
				break
			}
			if !o.Open.IsPositive() {
				continue // credits held by the party are not settled by a payment
			}
			amt := dec.Money(decimalMin(remaining, o.Open))
			allocs = append(allocs, Allocation{OpenItemID: o.ID, Amount: amt})
			remaining = remaining.Sub(amt)
		}
	}
	if remaining.IsPositive() && side == SideLoan {
		return out, apperr.Validation("over_payment", "the repayment is %s more than the outstanding loan", remaining)
	}
	allocated := in.Amount.Sub(remaining)

	prefix := "RCV"
	if in.Direction == "out" {
		prefix = "PAY"
	}
	docNo, err := numbering.Next(ctx, tx, in.CompanyID, "acct.payment."+in.Direction, prefix)
	if err != nil {
		return out, err
	}
	paymentID := ids.New()
	var srcType *string
	if in.SourceType != "" {
		srcType = &in.SourceType
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.payments (id, tenant_id, company_id, doc_no, doc_date, direction, party_id, method, account_id, amount, unallocated_amount, reference, purpose, source_type, source_id, notes, collected_by, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $17)`,
		paymentID, id.TenantID, in.CompanyID, docNo, in.Date, in.Direction, in.PartyID, in.Method, moneyAccount, in.Amount, remaining,
		nullStr(in.Reference), in.Purpose, srcType, nullUUID(in.SourceID), nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
		return out, fmt.Errorf("acct: insert payment: %w", err)
	}
	if err := ReduceOpenItems(ctx, tx, allocs); err != nil {
		return out, err
	}
	if err := addAllocations(ctx, tx, id.TenantID, paymentID, allocs); err != nil {
		return out, fmt.Errorf("acct: payment allocations: %w", err)
	}

	// Journal.
	var lines []Line
	if in.Direction == "in" {
		lines = append(lines, Line{AccountID: moneyAccount, Debit: in.Amount},
			Cr(controlRole, allocated).WithParty(in.PartyID))
		if remaining.IsPositive() {
			lines = append(lines, Cr(advanceRole, remaining).WithParty(in.PartyID))
		}
	} else {
		lines = append(lines, Dr(controlRole, allocated).WithParty(in.PartyID))
		if remaining.IsPositive() {
			lines = append(lines, Dr(advanceRole, remaining).WithParty(in.PartyID))
		}
		lines = append(lines, Line{AccountID: moneyAccount, Credit: in.Amount})
	}
	journalID, err := Post(ctx, tx, Journal{
		CompanyID: in.CompanyID, Date: in.Date, SourceType: "acct.payment", SourceID: paymentID,
		Memo: "Payment " + docNo, Lines: lines,
	})
	if err != nil {
		return out, err
	}

	// Party ledger: a receipt credits the customer, a payment debits the vendor.
	entry := PartyEntry{
		CompanyID: in.CompanyID, PartyID: in.PartyID, Side: side, Date: in.Date,
		SourceType: "acct.payment", SourceID: paymentID, DocNo: docNo, JournalID: journalID,
		Description: paymentDescription(in),
	}
	if in.Direction == "in" {
		entry.Credit = in.Amount
	} else {
		entry.Debit = in.Amount
	}
	if err := AddPartyEntry(ctx, tx, entry); err != nil {
		return out, err
	}
	// The unallocated rest stays on the account as a credit that the next bill uses up.
	if remaining.IsPositive() {
		if _, err := AddOpenItem(ctx, tx, OpenItem{
			CompanyID: in.CompanyID, PartyID: in.PartyID, Side: side, SourceType: "acct.payment", SourceID: paymentID,
			DocNo: docNo, Date: in.Date, DueDate: in.Date, Amount: remaining.Neg(),
		}); err != nil {
			return out, err
		}
	}
	bal, err := PartyBalance(ctx, tx, in.CompanyID, in.PartyID, side)
	if err != nil {
		return out, err
	}
	out = PaymentResult{ID: paymentID, DocNo: docNo, JournalID: journalID, Allocated: allocs, Unallocated: remaining, Balance: bal}
	return out, nil
}

// controlCreditSources are sources of negative open items whose amount already sits in the control
// account (AP), not in an advance account: a purchase return or a cancelled bill worth more than
// what was still open. Using them against a new bill changes only the open items.
var controlCreditSources = map[string]map[string]bool{
	SideAP: {"purchase.purchase_return": true, "purchase.vendor_bill": true},
}

// ApplyAdvances uses credits the party holds against a new bill and returns the total applied:
//   - advances (negative open items from acct.payment) are moved from the advance account to the
//     control account with a journal (Dr Customer Advances / Cr AR, or Dr AP / Cr Vendor Advances);
//   - vendor credits from purchase returns and cancelled bills are already in AP, so only the open
//     items are reduced.
//
// Credits are used oldest due first, advances before credit notes in the same order as the list.
func ApplyAdvances(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string, billOpenItemID uuid.UUID, billOpen dec.Decimal, date time.Time, srcType string, srcID uuid.UUID) (dec.Decimal, error) {
	open, err := ListOpenItems(ctx, tx, companyID, partyID, side, true)
	if err != nil {
		return dec.Zero, err
	}
	advance, credit := dec.Zero, dec.Zero
	for _, o := range open {
		left := billOpen.Sub(advance).Sub(credit)
		if !o.Open.IsNegative() || !left.IsPositive() || o.ID == billOpenItemID {
			continue
		}
		inControl := controlCreditSources[side][o.SourceType]
		if o.SourceType != "acct.payment" && !inControl {
			continue
		}
		amt := decimalMin(o.Open.Neg(), left)
		if err := ReduceOpenItem(ctx, tx, o.ID, amt.Neg()); err != nil {
			return dec.Zero, err
		}
		if inControl {
			credit = credit.Add(amt)
		} else {
			advance = advance.Add(amt)
		}
	}
	applied := advance.Add(credit)
	if applied.IsZero() {
		return dec.Zero, nil
	}
	if err := ReduceOpenItem(ctx, tx, billOpenItemID, applied); err != nil {
		return dec.Zero, err
	}
	if advance.IsZero() {
		return applied, nil
	}
	var lines []Line
	if side == SideAR {
		lines = []Line{Dr(RoleCustomerAdvances, advance).WithParty(partyID), Cr(RoleAR, advance).WithParty(partyID)}
	} else {
		lines = []Line{Dr(RoleAP, advance).WithParty(partyID), Cr(RoleVendorAdvances, advance).WithParty(partyID)}
	}
	_, err = Post(ctx, tx, Journal{CompanyID: companyID, Date: date, SourceType: srcType, SourceID: srcID, Memo: "Advance applied", Lines: lines})
	return applied, err
}

// checkMoneyAccount makes sure an account can hold money: an active posting account of subtype
// cash or bank in the company.
func checkMoneyAccount(ctx context.Context, tx pgx.Tx, companyID, accountID uuid.UUID) error {
	var subtype string
	var active, group bool
	err := tx.QueryRow(ctx, `SELECT subtype, is_active, is_group FROM acct.accounts WHERE id = $1 AND company_id = $2`, accountID, companyID).
		Scan(&subtype, &active, &group)
	if err == pgx.ErrNoRows {
		return apperr.Validation("account_not_found", "the cash or bank account does not exist")
	}
	if err != nil {
		return err
	}
	if !active || group || (subtype != "cash" && subtype != "bank") {
		return apperr.Validation("not_a_money_account", "the account is not an active cash or bank account")
	}
	return nil
}

func paymentDescription(in PaymentInput) string {
	switch {
	case in.Purpose == "loan_repayment":
		return "Loan repayment (" + in.Method + ")"
	case in.Direction == "in":
		return "Payment received (" + in.Method + ")"
	default:
		return "Payment made (" + in.Method + ")"
	}
}

func decimalMin(a, b dec.Decimal) dec.Decimal {
	if a.LessThan(b) {
		return a
	}
	return b
}
