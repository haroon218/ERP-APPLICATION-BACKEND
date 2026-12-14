package pos

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Stored value (docs/10 §5, §11; ADR-0020): gift cards sold for money, store-credit vouchers issued
// by a refund, and loyalty points earned on a named customer's receipt. All three are what the shop
// owes the holder and sit on the stored_value_liability account (2400):
//
//	sell a gift card       Dr Cash (or the tender's account)  / Cr Stored value
//	refund to store credit Dr Sales Returns (sales)           / Cr Stored value
//	earn points            Dr Loyalty Points Expense          / Cr Stored value
//	redeem as a tender     Dr Stored value                    / Cr Sales (walk-in) or AR (customer)
//
// The balance of every card and loyalty account is kept with its movements (pos.gift_card_txns,
// pos.loyalty_txns, append-only) in the transaction that posts the journal, so the sum of balances
// equals the account at all times.

// Permissions and sources of the stored-value commands.
const (
	// PermStoredValueManage sets up the loyalty programme and blocks or unblocks cards.
	PermStoredValueManage = "pos.stored_value.manage"

	SrcGiftCard       = "pos.gift_card"
	SrcLoyalty        = "pos.loyalty"
	SrcLoyaltyProgram = "pos.loyalty_program"

	EventGiftCardIssued  = "pos.gift_card.issued"
	EventGiftCardBlocked = "pos.gift_card.status_changed"
	EventLoyaltySaved    = "pos.loyalty.program_saved"
)

// Tender methods that draw on stored value.
const (
	TenderGiftCard    = "gift_card"
	TenderStoreCredit = "store_credit"
	TenderPoints      = "points"
)

func isStoredValue(method string) bool {
	return method == TenderGiftCard || method == TenderStoreCredit || method == TenderPoints
}

// StoredValueCard is a gift card or a store-credit voucher.
type StoredValueCard struct {
	ID           uuid.UUID   `json:"id"`
	Kind         string      `json:"kind"` // gift_card or store_credit
	Code         string      `json:"code"`
	CustomerID   *uuid.UUID  `json:"customer_id"`
	IssuedAmount dec.Decimal `json:"issued_amount"`
	Balance      dec.Decimal `json:"balance"`
	Status       string      `json:"status"` // active or blocked
	ExpiresOn    *time.Time  `json:"expires_on"`
	ShiftID      *uuid.UUID  `json:"shift_id"`
	IssuedAt     time.Time   `json:"issued_at"`
	Version      int         `json:"version"`
}

const cardCols = `id, kind, code, customer_id, issued_amount, balance, status, expires_on, shift_id, issued_at, version`

func scanCard(row pgx.Row) (StoredValueCard, error) {
	var c StoredValueCard
	err := row.Scan(&c.ID, &c.Kind, &c.Code, &c.CustomerID, &c.IssuedAmount, &c.Balance, &c.Status, &c.ExpiresOn, &c.ShiftID, &c.IssuedAt, &c.Version)
	return c, err
}

// newCardCode makes a card number that cannot be guessed from the previous one: a prefix and 12
// random digits.
func newCardCode(kind string) (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000_000))
	if err != nil {
		return "", err
	}
	prefix := "GC"
	if kind == TenderStoreCredit {
		prefix = "SC"
	}
	return fmt.Sprintf("%s%012d", prefix, n), nil
}

// cardIssue is a new card or voucher.
type cardIssue struct {
	kind       string
	code       string
	customerID uuid.UUID
	amount     dec.Decimal
	expiresOn  *time.Time
	shiftID    uuid.UUID
	sourceType string
	sourceID   uuid.UUID
	journalID  uuid.UUID
	method     string // how a sold gift card was paid for
	reference  string
}

// issueCard stores a new card with its opening movement. The journal is the caller's.
func issueCard(ctx context.Context, tx pgx.Tx, cardID uuid.UUID, in cardIssue) (StoredValueCard, error) {
	id, err := who(ctx)
	if err != nil {
		return StoredValueCard{}, err
	}
	code := strings.TrimSpace(in.code)
	if code == "" {
		if code, err = newCardCode(in.kind); err != nil {
			return StoredValueCard{}, err
		}
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO pos.gift_cards (id, tenant_id, company_id, kind, code, customer_id, issued_amount, balance, expires_on, shift_id,
			source_type, source_id, issued_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (tenant_id, company_id, code) DO NOTHING`,
		cardID, id.TenantID, id.CompanyID, in.kind, code, nullUUID(in.customerID), in.amount, in.expiresOn, nullUUID(in.shiftID),
		in.sourceType, in.sourceID, nullUUID(id.UserID))
	if err != nil {
		return StoredValueCard{}, err
	}
	if tag.RowsAffected() == 0 {
		return StoredValueCard{}, apperr.Conflict("card_code_taken", "card %s is already in use", code)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO pos.gift_card_txns (id, tenant_id, company_id, card_id, kind, amount, balance_after, source_type, source_id, shift_id,
			method, reference, journal_id, created_by)
		VALUES ($1, $2, $3, $4, 'issue', $5, $5, $6, $7, $8, $9, $10, $11, $12)`,
		ids.New(), id.TenantID, id.CompanyID, cardID, in.amount, in.sourceType, in.sourceID, nullUUID(in.shiftID),
		nullStr(in.method), nullStr(in.reference), nullUUID(in.journalID), nullUUID(id.UserID)); err != nil {
		return StoredValueCard{}, err
	}
	return scanCard(tx.QueryRow(ctx, `SELECT `+cardCols+` FROM pos.gift_cards WHERE id = $1`, cardID))
}

// moveCard changes a card's balance by amount (negative uses it) and records the movement.
func moveCard(ctx context.Context, tx pgx.Tx, card StoredValueCard, kind string, amount dec.Decimal, sourceType string, sourceID, shiftID, journalID uuid.UUID) error {
	id, err := who(ctx)
	if err != nil {
		return err
	}
	after := card.Balance.Add(amount)
	if after.IsNegative() {
		return apperr.Conflict("insufficient_balance", "card %s holds %s", card.Code, card.Balance.StringFixed(2))
	}
	if _, err := tx.Exec(ctx, `UPDATE pos.gift_cards SET balance = $2, updated_at = now(), version = version + 1 WHERE id = $1`, card.ID, after); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO pos.gift_card_txns (id, tenant_id, company_id, card_id, kind, amount, balance_after, source_type, source_id, shift_id, journal_id, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		ids.New(), id.TenantID, id.CompanyID, card.ID, kind, amount, after, sourceType, sourceID, nullUUID(shiftID), nullUUID(journalID), nullUUID(id.UserID))
	return err
}

// GiftCardSaleInput sells a gift card at the register.
type GiftCardSaleInput struct {
	ShiftID uuid.UUID `json:"shift_id"`
	// Code is the number printed on the card; empty: a number is made.
	Code       string      `json:"code"`
	Amount     dec.Decimal `json:"amount"`
	Method     string      `json:"method"` // cash (default), card, wallet, bank, cheque
	Reference  string      `json:"reference"`
	CustomerID uuid.UUID   `json:"customer_id"` // optional: the buyer
	ExpiresOn  string      `json:"expires_on"`  // YYYY-MM-DD, optional
}

// SellGiftCard sells a gift card in an open shift: Dr the tender's account / Cr Stored value. Cash
// taken for gift cards is part of the drawer's expected cash.
func (s *Service) SellGiftCard(ctx context.Context, in GiftCardSaleInput) (StoredValueCard, error) {
	var out StoredValueCard
	amount := dec.Money(in.Amount)
	if !amount.IsPositive() {
		return out, apperr.Validation("bad_amount", "the card's value must be greater than zero")
	}
	method := in.Method
	if method == "" {
		method = "cash"
	}
	if isStoredValue(method) {
		return out, apperr.Validation("bad_payment_method", "a gift card is paid for with money")
	}
	role, err := acct.MethodRole(method)
	if err != nil {
		return out, err
	}
	var expires *time.Time
	if in.ExpiresOn != "" {
		e, err := parseDate(in.ExpiresOn)
		if err != nil {
			return out, err
		}
		expires = &e
	}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		sh, err := lockShift(ctx, tx, id.CompanyID, in.ShiftID, "FOR SHARE")
		if err != nil {
			return err
		}
		if err := requireOpen(sh); err != nil {
			return err
		}
		if in.CustomerID != uuid.Nil {
			if err := requireCustomer(ctx, tx, id.CompanyID, in.CustomerID); err != nil {
				return err
			}
		}
		cardID := ids.New()
		journalID, err := acct.Post(ctx, tx, acct.Journal{
			CompanyID: id.CompanyID, Date: sh.BusinessDate, SourceType: SrcGiftCard, SourceID: cardID, Memo: "Gift card sold",
			Lines: []acct.Line{acct.Dr(role, amount), acct.Cr(acct.RoleStoredValue, amount)},
		})
		if err != nil {
			return err
		}
		if out, err = issueCard(ctx, tx, cardID, cardIssue{kind: TenderGiftCard, code: in.Code, customerID: in.CustomerID, amount: amount,
			expiresOn: expires, shiftID: sh.ID, sourceType: SrcGiftCard, sourceID: cardID, journalID: journalID, method: method, reference: in.Reference}); err != nil {
			return err
		}
		return record(ctx, tx, SrcGiftCard, cardID, audit.ActionCreate, EventGiftCardIssued, map[string]any{
			"card_id": cardID, "kind": TenderGiftCard, "amount": amount.String(), "shift_id": sh.ID, "method": method,
		})
	})
	return out, err
}

// GetCard returns a gift card or store-credit voucher by its code: the balance check.
func (s *Service) GetCard(ctx context.Context, code string) (StoredValueCard, error) {
	var out StoredValueCard
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		out, err = scanCard(tx.QueryRow(ctx, `SELECT `+cardCols+` FROM pos.gift_cards WHERE company_id = $1 AND code = $2`, id.CompanyID, strings.TrimSpace(code)))
		if err == pgx.ErrNoRows {
			return apperr.NotFound("card " + code)
		}
		return err
	})
	return out, err
}

// CardStatusInput blocks a lost card or unblocks it.
type CardStatusInput struct {
	Code    string `json:"-"`
	Status  string `json:"status"` // active or blocked
	Reason  string `json:"reason"`
	Version int    `json:"version"`
}

// SetCardStatus blocks or unblocks a card. A blocked card cannot be redeemed; its balance stays owed.
func (s *Service) SetCardStatus(ctx context.Context, in CardStatusInput) (StoredValueCard, error) {
	var out StoredValueCard
	if in.Status != "active" && in.Status != "blocked" {
		return out, apperr.Validation("bad_status", "status must be active or blocked")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		card, err := scanCard(tx.QueryRow(ctx, `SELECT `+cardCols+` FROM pos.gift_cards WHERE company_id = $1 AND code = $2 FOR UPDATE`, id.CompanyID, in.Code))
		if err == pgx.ErrNoRows {
			return apperr.NotFound("card " + in.Code)
		}
		if err != nil {
			return err
		}
		if in.Version != 0 && in.Version != card.Version {
			return apperr.Conflict("version_conflict", "the card was changed by someone else; reload it")
		}
		if _, err := tx.Exec(ctx, `UPDATE pos.gift_cards SET status = $2, updated_at = now(), version = version + 1 WHERE id = $1`, card.ID, in.Status); err != nil {
			return err
		}
		if out, err = scanCard(tx.QueryRow(ctx, `SELECT `+cardCols+` FROM pos.gift_cards WHERE id = $1`, card.ID)); err != nil {
			return err
		}
		return record(ctx, tx, SrcGiftCard, card.ID, audit.ActionUpdate, EventGiftCardBlocked, map[string]any{
			"card_id": card.ID, "status": in.Status, "reason": in.Reason,
		})
	})
	return out, err
}

func requireCustomer(ctx context.Context, tx pgx.Tx, companyID, partyID uuid.UUID) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT is_customer AND deleted_at IS NULL FROM core.parties WHERE id = $1 AND company_id = $2`, partyID, companyID).Scan(&ok)
	if err == pgx.ErrNoRows || (err == nil && !ok) {
		return apperr.Validation("customer_not_found", "the customer does not exist")
	}
	return err
}

// ---------------------------------------------------------------------------------------------
// Loyalty

// LoyaltyProgram is the company's points programme.
type LoyaltyProgram struct {
	// PointsPerUnit: points earned per unit of currency of a receipt's net sales (without tax and
	// without what was paid with points). Earned points are whole points, rounded down.
	PointsPerUnit dec.Decimal `json:"points_per_unit"`
	// PointValue is what one point is worth when redeemed. Changing it revalues the points already
	// earned (Dr/Cr Loyalty Points Expense / Stored value).
	PointValue      dec.Decimal `json:"point_value"`
	MinRedeemPoints dec.Decimal `json:"min_redeem_points"`
	IsActive        bool        `json:"is_active"`
	Version         int         `json:"version"`
	// Revalued is the change in the value of points already earned when point_value changed.
	Revalued dec.Decimal `json:"revalued"`
}

func loadProgram(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, lock string) (*LoyaltyProgram, error) {
	var p LoyaltyProgram
	err := tx.QueryRow(ctx, `SELECT points_per_unit, point_value, min_redeem_points, is_active, version FROM pos.loyalty_programs WHERE company_id = $1 `+lock,
		companyID).Scan(&p.PointsPerUnit, &p.PointValue, &p.MinRedeemPoints, &p.IsActive, &p.Version)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return &p, err
}

// GetLoyaltyProgram returns the programme (404 when there is none).
func (s *Service) GetLoyaltyProgram(ctx context.Context) (LoyaltyProgram, error) {
	var out LoyaltyProgram
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		p, err := loadProgram(ctx, tx, id.CompanyID, "")
		if err != nil {
			return err
		}
		if p == nil {
			// No programme yet: an off one at version 0 (saving it with version 0 creates it).
			out = LoyaltyProgram{PointsPerUnit: dec.Zero, PointValue: dec.Zero, MinRedeemPoints: dec.Zero, Revalued: dec.Zero}
			return nil
		}
		out = *p
		return nil
	})
	return out, err
}

// SaveLoyaltyProgram creates (version 0) or changes the programme.
func (s *Service) SaveLoyaltyProgram(ctx context.Context, in LoyaltyProgram) (LoyaltyProgram, error) {
	var out LoyaltyProgram
	if in.PointsPerUnit.IsNegative() || !in.PointValue.IsPositive() || in.MinRedeemPoints.IsNegative() {
		return out, apperr.Validation("bad_program", "points per unit and the minimum cannot be negative; a point must be worth more than zero")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		old, err := loadProgram(ctx, tx, id.CompanyID, "FOR UPDATE")
		if err != nil {
			return err
		}
		pv := dec.Money(in.PointValue)
		if old == nil {
			if in.Version != 0 {
				return apperr.NotFound("loyalty programme")
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO pos.loyalty_programs (company_id, tenant_id, points_per_unit, point_value, min_redeem_points, is_active, updated_by)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				id.CompanyID, id.TenantID, dec.Qty(in.PointsPerUnit), pv, in.MinRedeemPoints, in.IsActive, nullUUID(id.UserID)); err != nil {
				return err
			}
		} else {
			if in.Version != old.Version {
				return apperr.Conflict("version_conflict", "the programme was changed by someone else; reload it")
			}
			if _, err := tx.Exec(ctx, `
				UPDATE pos.loyalty_programs SET points_per_unit = $2, point_value = $3, min_redeem_points = $4, is_active = $5,
					updated_at = now(), updated_by = $6, version = version + 1
				WHERE company_id = $1`,
				id.CompanyID, dec.Qty(in.PointsPerUnit), pv, in.MinRedeemPoints, in.IsActive, nullUUID(id.UserID)); err != nil {
				return err
			}
		}
		revalued := dec.Zero
		if old != nil && !old.PointValue.Equal(pv) {
			if revalued, err = revaluePoints(ctx, tx, id, pv); err != nil {
				return err
			}
		}
		p, err := loadProgram(ctx, tx, id.CompanyID, "")
		if err != nil {
			return err
		}
		out = *p
		out.Revalued = revalued
		return record(ctx, tx, SrcLoyaltyProgram, id.CompanyID, audit.ActionUpdate, EventLoyaltySaved, map[string]any{
			"points_per_unit": out.PointsPerUnit.String(), "point_value": out.PointValue.String(), "is_active": out.IsActive,
			"revalued": revalued.String(),
		})
	})
	return out, err
}

// revaluePoints carries every account's points at the new point value and posts the difference.
func revaluePoints(ctx context.Context, tx pgx.Tx, id tenancy.Identity, pv dec.Decimal) (dec.Decimal, error) {
	type acc struct {
		id            uuid.UUID
		points, value dec.Decimal
	}
	rows, err := tx.Query(ctx, `SELECT id, points, value FROM pos.loyalty_accounts WHERE company_id = $1 AND points > 0 ORDER BY id FOR UPDATE`, id.CompanyID)
	if err != nil {
		return dec.Zero, err
	}
	var accs []acc
	for rows.Next() {
		var a acc
		if err := rows.Scan(&a.id, &a.points, &a.value); err != nil {
			rows.Close()
			return dec.Zero, err
		}
		accs = append(accs, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return dec.Zero, err
	}
	revalID := ids.New()
	total := dec.Zero
	type change struct {
		a    acc
		diff dec.Decimal
	}
	var changes []change
	for _, a := range accs {
		diff := dec.Money(a.points.Mul(pv)).Sub(a.value)
		if diff.IsZero() {
			continue
		}
		changes = append(changes, change{a, diff})
		total = total.Add(diff)
	}
	if len(changes) == 0 {
		return dec.Zero, nil
	}
	lines := []acct.Line{acct.Dr(acct.RoleLoyaltyExpense, total), acct.Cr(acct.RoleStoredValue, total)}
	if total.IsNegative() {
		lines = []acct.Line{acct.Dr(acct.RoleStoredValue, total.Neg()), acct.Cr(acct.RoleLoyaltyExpense, total.Neg())}
	}
	date, _, err := firstOpenDate(ctx, tx, id.CompanyID, today())
	if err != nil {
		return dec.Zero, err
	}
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: id.CompanyID, Date: date, SourceType: SrcLoyaltyProgram, SourceID: revalID, Memo: "Loyalty points revalued at " + pv.String(), Lines: lines,
	})
	if err != nil {
		return dec.Zero, err
	}
	for _, c := range changes {
		if err := moveLoyalty(ctx, tx, loyaltyAccount{ID: c.a.id, Points: c.a.points, Value: c.a.value}, "revalue", dec.Zero, c.diff,
			SrcLoyaltyProgram, revalID, uuid.Nil, journalID); err != nil {
			return dec.Zero, err
		}
	}
	return total, nil
}

// LoyaltyAccount is a customer's points.
type LoyaltyAccount struct {
	CustomerID uuid.UUID   `json:"customer_id"`
	Points     dec.Decimal `json:"points"`
	Value      dec.Decimal `json:"value"`
	PointValue dec.Decimal `json:"point_value"`
}

// GetLoyaltyAccount returns a customer's points (zero when they have none yet).
func (s *Service) GetLoyaltyAccount(ctx context.Context, customerID uuid.UUID) (LoyaltyAccount, error) {
	out := LoyaltyAccount{CustomerID: customerID}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		if err := requireCustomer(ctx, tx, id.CompanyID, customerID); err != nil {
			return err
		}
		p, err := loadProgram(ctx, tx, id.CompanyID, "")
		if err != nil {
			return err
		}
		if p != nil {
			out.PointValue = p.PointValue
		}
		err = tx.QueryRow(ctx, `SELECT points, value FROM pos.loyalty_accounts WHERE company_id = $1 AND party_id = $2`, id.CompanyID, customerID).
			Scan(&out.Points, &out.Value)
		if err == pgx.ErrNoRows {
			return nil
		}
		return err
	})
	return out, err
}

type loyaltyAccount struct {
	ID     uuid.UUID
	Points dec.Decimal
	Value  dec.Decimal
}

// lockLoyalty locks (making it when needed) a customer's points account.
func lockLoyalty(ctx context.Context, tx pgx.Tx, partyID uuid.UUID) (loyaltyAccount, error) {
	id, err := who(ctx)
	if err != nil {
		return loyaltyAccount{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO pos.loyalty_accounts (id, tenant_id, company_id, party_id) VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, company_id, party_id) DO NOTHING`, ids.New(), id.TenantID, id.CompanyID, partyID); err != nil {
		return loyaltyAccount{}, err
	}
	var a loyaltyAccount
	err = tx.QueryRow(ctx, `SELECT id, points, value FROM pos.loyalty_accounts WHERE company_id = $1 AND party_id = $2 FOR UPDATE`, id.CompanyID, partyID).
		Scan(&a.ID, &a.Points, &a.Value)
	return a, err
}

// moveLoyalty changes an account by points and value (signed) and records the movement.
func moveLoyalty(ctx context.Context, tx pgx.Tx, a loyaltyAccount, kind string, points, value dec.Decimal, sourceType string, sourceID, shiftID, journalID uuid.UUID) error {
	id, err := who(ctx)
	if err != nil {
		return err
	}
	pAfter, vAfter := a.Points.Add(points), a.Value.Add(value)
	if pAfter.IsNegative() || vAfter.IsNegative() {
		return apperr.Conflict("insufficient_points", "the customer has %s points", a.Points.String())
	}
	if _, err := tx.Exec(ctx, `UPDATE pos.loyalty_accounts SET points = $2, value = $3, updated_at = now() WHERE id = $1`, a.ID, pAfter, vAfter); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO pos.loyalty_txns (id, tenant_id, company_id, account_id, kind, points, value, points_after, source_type, source_id, shift_id, journal_id, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		ids.New(), id.TenantID, id.CompanyID, a.ID, kind, points, value, pAfter, sourceType, sourceID, nullUUID(shiftID), nullUUID(journalID), nullUUID(id.UserID))
	return err
}

// ---------------------------------------------------------------------------------------------
// Stored value at the register

// svPlan holds the stored-value tenders of a receipt, checked and locked before it posts.
type svPlan struct {
	cards     []svCardUse
	points    dec.Decimal // points redeemed
	pointsAmt dec.Decimal // their money value
	total     dec.Decimal // all stored-value tenders
	program   *LoyaltyProgram
}

type svCardUse struct {
	card   StoredValueCard
	amount dec.Decimal
}

// prepareStoredValue checks the stored-value tenders of a receipt (cards active, not expired, held
// by this customer when issued to one, with enough balance; points of a named customer above the
// programme's minimum) and locks what they draw on. It returns the tenders as the sales module
// takes them: method kept, posting to the stored-value account.
func prepareStoredValue(ctx context.Context, tx pgx.Tx, companyID, customerID uuid.UUID, date time.Time, tenders []sales.Tender) (*svPlan, []sales.Tender, error) {
	plan := &svPlan{}
	out := make([]sales.Tender, len(tenders))
	used := map[uuid.UUID]int{} // card id → index in plan.cards
	copy(out, tenders)
	for i, t := range tenders {
		if !isStoredValue(t.Method) {
			continue
		}
		amt := dec.Money(t.Amount)
		if !amt.IsPositive() {
			return nil, nil, apperr.Validation("amount_required", "tender %d: enter the %s amount", i+1, t.Method)
		}
		out[i].Amount, out[i].Role = amt, acct.RoleStoredValue
		plan.total = plan.total.Add(amt)
		if t.Method == TenderPoints {
			if customerID == uuid.Nil {
				return nil, nil, apperr.Validation("customer_required", "points are redeemed by a named customer")
			}
			if plan.program == nil {
				p, err := loadProgram(ctx, tx, companyID, "")
				if err != nil {
					return nil, nil, err
				}
				if p == nil || !p.IsActive {
					return nil, nil, apperr.Conflict("loyalty_inactive", "there is no active loyalty programme")
				}
				plan.program = p
			}
			plan.pointsAmt = plan.pointsAmt.Add(amt)
			continue
		}
		code := strings.TrimSpace(t.Reference)
		if code == "" {
			return nil, nil, apperr.Validation("card_required", "tender %d: scan the card or type its number", i+1)
		}
		card, err := scanCard(tx.QueryRow(ctx, `SELECT `+cardCols+` FROM pos.gift_cards WHERE company_id = $1 AND code = $2 FOR UPDATE`, companyID, code))
		if err == pgx.ErrNoRows {
			return nil, nil, apperr.NotFound("card " + code)
		}
		if err != nil {
			return nil, nil, err
		}
		switch {
		case card.Kind != t.Method:
			return nil, nil, apperr.Validation("wrong_card_kind", "card %s is a %s, not a %s", code, strings.ReplaceAll(card.Kind, "_", " "), strings.ReplaceAll(t.Method, "_", " "))
		case card.Status != "active":
			return nil, nil, apperr.Conflict("card_blocked", "card %s is blocked", code)
		case card.ExpiresOn != nil && card.ExpiresOn.Before(date):
			return nil, nil, apperr.Conflict("card_expired", "card %s expired on %s", code, card.ExpiresOn.Format(time.DateOnly))
		case card.CustomerID != nil && *card.CustomerID != customerID:
			return nil, nil, apperr.Conflict("card_customer_mismatch", "card %s belongs to another customer", code)
		}
		k, ok := used[card.ID]
		if !ok {
			k = len(plan.cards)
			used[card.ID] = k
			plan.cards = append(plan.cards, svCardUse{card: card})
		}
		plan.cards[k].amount = plan.cards[k].amount.Add(amt)
		if plan.cards[k].amount.GreaterThan(card.Balance) {
			return nil, nil, apperr.Conflict("insufficient_balance", "card %s holds %s", code, card.Balance.StringFixed(2))
		}
	}
	if plan.pointsAmt.IsPositive() {
		pts := dec.Div(plan.pointsAmt, plan.program.PointValue).RoundCeil(4)
		if pts.LessThan(plan.program.MinRedeemPoints) {
			return nil, nil, apperr.Conflict("points_below_minimum", "at least %s points must be redeemed", plan.program.MinRedeemPoints.String())
		}
		acc, err := lockLoyalty(ctx, tx, customerID)
		if err != nil {
			return nil, nil, err
		}
		if pts.GreaterThan(acc.Points) || plan.pointsAmt.GreaterThan(acc.Value) {
			return nil, nil, apperr.Conflict("insufficient_points", "the customer has %s points worth %s", acc.Points.String(), acc.Value.StringFixed(2))
		}
		plan.points = pts
	}
	return plan, out, nil
}

// applyStoredValue takes the tenders off the cards and points once the receipt has posted, and
// earns points on a named customer's receipt.
func applyStoredValue(ctx context.Context, tx pgx.Tx, sh Shift, plan *svPlan, customerID uuid.UUID, res sales.SaleResult) error {
	if plan.total.GreaterThan(res.Total) {
		return apperr.Validation("tender_exceeds_total", "gift cards, store credit and points cannot pay more than the bill (%s)", res.Total.StringFixed(2))
	}
	for _, u := range plan.cards {
		if err := moveCard(ctx, tx, u.card, "redeem", u.amount.Neg(), sales.SrcInvoice, res.ID, sh.ID, res.JournalID); err != nil {
			return err
		}
	}
	if plan.points.IsPositive() {
		acc, err := lockLoyalty(ctx, tx, customerID)
		if err != nil {
			return err
		}
		if err := moveLoyalty(ctx, tx, acc, "redeem", plan.points.Neg(), plan.pointsAmt.Neg(), sales.SrcInvoice, res.ID, sh.ID, res.JournalID); err != nil {
			return err
		}
	}
	if customerID == uuid.Nil {
		return nil
	}
	return earnPoints(ctx, tx, sh, customerID, res, plan.pointsAmt)
}

// earnPoints gives a named customer points on a receipt: whole points on its net sales (without tax
// and without what was paid with points). Dr Loyalty Points Expense / Cr Stored value.
func earnPoints(ctx context.Context, tx pgx.Tx, sh Shift, customerID uuid.UUID, res sales.SaleResult, paidWithPoints dec.Decimal) error {
	p, err := loadProgram(ctx, tx, sh.CompanyID, "")
	if err != nil || p == nil || !p.IsActive || !p.PointsPerUnit.IsPositive() {
		return err
	}
	base := res.Total.Sub(res.Tax).Sub(paidWithPoints)
	if !base.IsPositive() {
		return nil
	}
	points := base.Mul(p.PointsPerUnit).Floor()
	if !points.IsPositive() {
		return nil
	}
	value := dec.Money(points.Mul(p.PointValue))
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: sh.CompanyID, Date: res.Date, SourceType: SrcLoyalty, SourceID: res.ID, Memo: "Loyalty points earned on " + res.DocNo,
		Lines: []acct.Line{acct.Dr(acct.RoleLoyaltyExpense, value), acct.Cr(acct.RoleStoredValue, value)},
	})
	if err != nil {
		return err
	}
	acc, err := lockLoyalty(ctx, tx, customerID)
	if err != nil {
		return err
	}
	return moveLoyalty(ctx, tx, acc, "earn", points, value, sales.SrcInvoice, res.ID, sh.ID, journalID)
}

// reverseStoredValue undoes what a voided receipt did to cards and points: redemptions come back
// (the receipt's journal reversal puts the money back on the account), points earned are taken
// back with their own reversing journal.
func reverseStoredValue(ctx context.Context, tx pgx.Tx, sh Shift, invoiceID uuid.UUID, date time.Time) error {
	// Cards, in id order (locks).
	rows, err := tx.Query(ctx, `
		SELECT card_id, sum(amount) FROM pos.gift_card_txns
		WHERE company_id = $1 AND source_type = $2 AND source_id = $3 AND kind IN ('redeem', 'reversal')
		GROUP BY card_id HAVING sum(amount) <> 0 ORDER BY card_id`, sh.CompanyID, sales.SrcInvoice, invoiceID)
	if err != nil {
		return err
	}
	type use struct {
		cardID uuid.UUID
		amount dec.Decimal
	}
	var uses []use
	for rows.Next() {
		var u use
		if err := rows.Scan(&u.cardID, &u.amount); err != nil {
			rows.Close()
			return err
		}
		uses = append(uses, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range uses {
		card, err := scanCard(tx.QueryRow(ctx, `SELECT `+cardCols+` FROM pos.gift_cards WHERE id = $1 FOR UPDATE`, u.cardID))
		if err != nil {
			return err
		}
		if err := moveCard(ctx, tx, card, "reversal", u.amount.Neg(), sales.SrcInvoice, invoiceID, sh.ID, uuid.Nil); err != nil {
			return err
		}
	}
	return reverseLoyalty(ctx, tx, sh, invoiceID, dec.I(1), true, date, sales.SrcInvoice, invoiceID)
}

// reverseLoyalty takes back share (0..1) of the points a receipt earned (share 1: all that returns
// have not taken back yet) and, with redeemed, gives back the points it was paid with. Earned
// points the customer already spent cannot be taken back.
func reverseLoyalty(ctx context.Context, tx pgx.Tx, sh Shift, invoiceID uuid.UUID, share dec.Decimal, redeemed bool, date time.Time, sourceType string, sourceID uuid.UUID) error {
	var accountID *uuid.UUID
	var earnedPts, earnedVal, usedPts, usedVal, backPts, backVal dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT min(account_id::text)::uuid,
			coalesce(sum(points) FILTER (WHERE kind = 'earn'), 0), coalesce(sum(value) FILTER (WHERE kind = 'earn'), 0),
			coalesce(sum(points) FILTER (WHERE kind = 'redeem'), 0), coalesce(sum(value) FILTER (WHERE kind = 'redeem'), 0)
		FROM pos.loyalty_txns WHERE company_id = $1 AND source_type = $2 AND source_id = $3`,
		sh.CompanyID, sales.SrcInvoice, invoiceID).Scan(&accountID, &earnedPts, &earnedVal, &usedPts, &usedVal)
	if err != nil || accountID == nil {
		return err
	}
	// What returns of this receipt already took back.
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(t.points), 0), coalesce(sum(t.value), 0)
		FROM pos.loyalty_txns t JOIN sales.sales_returns r ON r.id = t.source_id
		WHERE t.company_id = $1 AND t.source_type = $2 AND t.kind = 'reversal' AND r.invoice_id = $3`,
		sh.CompanyID, sales.SrcReturn, invoiceID).Scan(&backPts, &backVal); err != nil {
		return err
	}
	var acc loyaltyAccount
	if err := tx.QueryRow(ctx, `SELECT id, points, value FROM pos.loyalty_accounts WHERE id = $1 FOR UPDATE`, *accountID).Scan(&acc.ID, &acc.Points, &acc.Value); err != nil {
		return err
	}
	// Give the used points back first, so the earned ones can be taken from them when needed.
	if redeemed && usedPts.IsNegative() {
		if err := moveLoyalty(ctx, tx, acc, "reversal", usedPts.Neg(), usedVal.Neg(), sourceType, sourceID, sh.ID, uuid.Nil); err != nil {
			return err
		}
		acc.Points, acc.Value = acc.Points.Add(usedPts.Neg()), acc.Value.Add(usedVal.Neg())
	}
	leftPts, leftVal := earnedPts.Add(backPts), earnedVal.Add(backVal)
	pts := leftPts
	if share.LessThan(dec.I(1)) {
		if pts = earnedPts.Mul(share).Floor(); pts.GreaterThan(leftPts) {
			pts = leftPts
		}
	}
	if !pts.IsPositive() {
		return nil
	}
	val := leftVal
	if pts.LessThan(leftPts) {
		val = dec.Money(dec.Div(leftVal.Mul(pts), leftPts))
	}
	if pts.GreaterThan(acc.Points) || val.GreaterThan(acc.Value) {
		return apperr.Conflict("points_already_used", "the points earned on this receipt were already redeemed")
	}
	journalID, err := acct.Post(ctx, tx, acct.Journal{
		CompanyID: sh.CompanyID, Date: date, SourceType: SrcLoyalty, SourceID: sourceID, Memo: "Loyalty points taken back",
		Lines: []acct.Line{acct.Dr(acct.RoleStoredValue, val), acct.Cr(acct.RoleLoyaltyExpense, val)},
	})
	if err != nil {
		return err
	}
	return moveLoyalty(ctx, tx, acc, "reversal", pts.Neg(), val.Neg(), sourceType, sourceID, sh.ID, journalID)
}
