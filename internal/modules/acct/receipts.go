package acct

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// SettlementHook runs inside the transaction of a receipt or payment posted through the accounting
// API, after the open items changed. Modules that keep state derived from open items (the sales
// module's installment plans) register one so that the state stays in step whichever screen took
// the money. acct cannot import those modules, so they plug in here.
type SettlementHook func(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string) error

var (
	hooksMu sync.RWMutex
	hooks   []namedHook
)

type namedHook struct {
	name string
	fn   SettlementHook
}

// RegisterSettlementHook adds a hook. Registering the same name again replaces it.
func RegisterSettlementHook(name string, fn SettlementHook) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	for i, h := range hooks {
		if h.name == name {
			hooks[i].fn = fn
			return
		}
	}
	hooks = append(hooks, namedHook{name, fn})
}

func runSettlementHooks(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID, side string) error {
	hooksMu.RLock()
	hs := append([]namedHook(nil), hooks...)
	hooksMu.RUnlock()
	for _, h := range hs {
		if err := h.fn(ctx, tx, companyID, partyID, side); err != nil {
			return err
		}
	}
	return nil
}

// MoneyInput is the body of POST /acct/receipts and POST /acct/payments.
type MoneyInput struct {
	CompanyID uuid.UUID   `json:"-"`
	PartyID   uuid.UUID   `json:"party_id"`
	DocDate   Date        `json:"doc_date"`
	Method    string      `json:"method"`
	AccountID uuid.UUID   `json:"account_id"`
	Amount    dec.Decimal `json:"amount"`
	Reference string      `json:"reference"`
	Notes     string      `json:"notes"`
	// Purpose is settlement (default) or, for receipts, loan_repayment.
	Purpose string `json:"purpose"`
	// Allocations settles named open items; AutoAllocate "oldest_first" (the default) settles the
	// oldest due first. Send one or the other.
	Allocations  []Allocation `json:"allocations"`
	AutoAllocate string       `json:"auto_allocate"`
}

// MoneyResult is what a receipt or payment did.
type MoneyResult struct {
	ID          uuid.UUID    `json:"id"`
	DocNo       string       `json:"doc_no"`
	JournalID   uuid.UUID    `json:"journal_id"`
	Allocated   dec.Decimal  `json:"allocated"`
	Unallocated dec.Decimal  `json:"unallocated"`
	Allocations []Allocation `json:"allocations"`
	// BalanceAfter is what the party owes us after a receipt (ar or loan side), or what we still owe
	// the vendor after a payment (ap side), as a positive number; negative means a credit.
	BalanceAfter dec.Decimal `json:"balance_after"`
}

// Receive posts money received from a party (Receive Payment).
func (s *Service) Receive(ctx context.Context, in MoneyInput) (MoneyResult, error) {
	return s.money(ctx, "in", in)
}

// Pay posts money paid to a party (Pay Vendor).
func (s *Service) Pay(ctx context.Context, in MoneyInput) (MoneyResult, error) {
	return s.money(ctx, "out", in)
}

func (s *Service) money(ctx context.Context, direction string, in MoneyInput) (MoneyResult, error) {
	var out MoneyResult
	if in.PartyID == uuid.Nil {
		e := apperr.Validation("party_required", "Choose the party.")
		e.Fields = map[string]string{"party_id": "required"}
		return out, e
	}
	if in.AutoAllocate != "" && in.AutoAllocate != "oldest_first" {
		return out, apperr.Validation("bad_auto_allocate", "auto_allocate must be oldest_first")
	}
	if in.AutoAllocate != "" && len(in.Allocations) > 0 {
		return out, apperr.Validation("bad_allocation", "send allocations or auto_allocate, not both")
	}
	purpose := in.Purpose
	if purpose == "" {
		purpose = "settlement"
	}
	if direction == "out" && purpose != "settlement" {
		return out, apperr.Validation("bad_payment", "a payment to a vendor has purpose settlement")
	}
	date := in.DocDate.Time
	if date.IsZero() {
		date = DateOf(time.Now()).Time
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := checkParty(ctx, tx, in.CompanyID, in.PartyID); err != nil {
			return err
		}
		res, err := PostPayment(ctx, tx, PaymentInput{
			CompanyID: in.CompanyID, Date: date, Direction: direction, PartyID: in.PartyID, Method: in.Method, AccountID: in.AccountID,
			Amount: in.Amount, Purpose: purpose, Reference: in.Reference, Notes: in.Notes, Allocations: in.Allocations,
		})
		if err != nil {
			return err
		}
		side := SideAR
		switch {
		case direction == "out":
			side = SideAP
		case purpose == "loan_repayment":
			side = SideLoan
		}
		if err := runSettlementHooks(ctx, tx, in.CompanyID, in.PartyID, side); err != nil {
			return err
		}
		out = MoneyResult{
			ID: res.ID, DocNo: res.DocNo, JournalID: res.JournalID, Allocations: res.Allocated,
			Allocated: dec.Money(in.Amount).Sub(res.Unallocated), Unallocated: res.Unallocated, BalanceAfter: res.Balance,
		}
		if out.Allocations == nil {
			out.Allocations = []Allocation{}
		}
		if side == SideAP {
			out.BalanceAfter = res.Balance.Neg()
		}
		entity := "acct.receipt"
		if direction == "out" {
			entity = "acct.payment"
		}
		if err := audit.Write(ctx, tx, entity, res.ID, audit.ActionPost, nil, map[string]any{
			"doc_no": res.DocNo, "party_id": in.PartyID, "date": date.Format(dateLayout), "method": in.Method,
			"amount": dec.Money(in.Amount), "allocations": res.Allocated, "unallocated": res.Unallocated,
		}); err != nil {
			return err
		}
		return events.Emit(ctx, tx, EventPaymentPosted, "acct.payment", res.ID, map[string]any{
			"payment_id": res.ID, "company_id": in.CompanyID, "party_id": in.PartyID, "direction": direction,
			"purpose": purpose, "amount": dec.Money(in.Amount).String(), "doc_no": res.DocNo,
		})
	})
	return out, err
}
