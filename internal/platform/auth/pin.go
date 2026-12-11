package auth

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Supervisor PIN and override tokens (docs/15 §1, "POS PIN override").
//
// A cashier stays signed in. For a restricted action the cashier asks a supervisor, who types a
// 4–6 digit PIN on the register. POST /auth/overrides checks the PIN and that the supervisor holds
// pos.override.grant and the action's permission in that branch, and returns a single-use override
// token, valid for 60 seconds and bound to the action, the document and the amount. The module
// doing the action consumes it with ConsumeOverride inside its own transaction.

const (
	// PermOverrideGrant marks the users who may approve overrides with their PIN.
	PermOverrideGrant = "pos.override.grant"
	maxPINFailures    = 5
	pinLockoutFor     = 15 * time.Minute
	overrideTTL       = 60 * time.Second
)

var pinRe = regexp.MustCompile(`^[0-9]{4,6}$`)

// ValidatePIN applies the PIN policy: 4–6 digits, not all the same digit, not a straight run.
func ValidatePIN(pin string) error {
	bad := func(msg string) error {
		e := apperr.Validation("weak_pin", "%s", msg)
		e.Fields = map[string]string{"pin": msg}
		return e
	}
	if !pinRe.MatchString(pin) {
		return bad("The PIN must be 4 to 6 digits.")
	}
	same, up, down := true, true, true
	for i := 1; i < len(pin); i++ {
		d := int(pin[i]) - int(pin[i-1])
		same = same && d == 0
		up = up && (d == 1 || d == -9)
		down = down && (d == -1 || d == 9)
	}
	if same || up || down {
		return bad("The PIN is too easy to guess (repeated or consecutive digits).")
	}
	return nil
}

func errInvalidPIN() error {
	e := apperr.Forbidden("invalid_pin", "The supervisor or PIN is not correct.")
	e.Fields = map[string]string{"pin": "not accepted"}
	return e
}

func errPINLocked() error {
	return apperr.Forbidden("pin_locked", "Too many wrong PINs. This supervisor's PIN is locked for 15 minutes.")
}

// pinFailure counts a wrong PIN; the fifth in a row locks the PIN. It reports whether it locked.
func (s *Service) pinFailure(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID) (bool, error) {
	var locked bool
	err := tx.QueryRow(ctx, `
		INSERT INTO core.user_mfa AS m (user_id, tenant_id, pin_failed_count) VALUES ($1, $2, 1)
		ON CONFLICT (user_id) DO UPDATE SET
		  pin_failed_count = CASE WHEN m.pin_failed_count + 1 >= $3 THEN 0 ELSE m.pin_failed_count + 1 END,
		  pin_locked_until = CASE WHEN m.pin_failed_count + 1 >= $3 THEN $4::timestamptz ELSE m.pin_locked_until END
		RETURNING pin_locked_until IS NOT NULL AND pin_locked_until > now()`,
		userID, tenantID, maxPINFailures, s.Now().Add(pinLockoutFor)).Scan(&locked)
	if err == nil && locked {
		err = audit.Write(ctx, tx, "core.user", userID, audit.ActionUpdate, nil, map[string]any{"event": "pin_locked"})
	}
	return locked, err
}

func pinLocked(u userSecrets, now time.Time) bool {
	return u.pinLockedUntil != nil && u.pinLockedUntil.After(now)
}

// SetPIN gives the signed-in user a supervisor PIN. It needs the account password; a PIN that is
// already set is changed with ChangePIN.
func (s *Service) SetPIN(ctx context.Context, password, pin string) error {
	if err := ValidatePIN(pin); err != nil {
		return err
	}
	hash, err := HashPassword(pin)
	if err != nil {
		return err
	}
	return s.withUser(ctx, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, u userSecrets) (error, error) {
		if u.pinHash != nil {
			return nil, apperr.Conflict("pin_already_set", "A PIN is already set. Change it with your current PIN, or ask an administrator to reset it.")
		}
		if u.locked(s.Now()) {
			return errLocked(), nil
		}
		var pwHash string
		if err := tx.QueryRow(ctx, `SELECT password_hash FROM core.users WHERE id = $1`, id.UserID).Scan(&pwHash); err != nil {
			return nil, err
		}
		ok, err := VerifyPassword(pwHash, password)
		if err != nil {
			return nil, err
		}
		if !ok {
			e := apperr.Validation("invalid_password", "The password is not correct.")
			e.Fields = map[string]string{"password": "not correct"}
			return e, s.recordLoginFailure(ctx, tx, id.TenantID, id.UserID)
		}
		return nil, s.storePIN(ctx, tx, id, hash, "pin_set")
	})
}

// ChangePIN replaces the signed-in user's PIN; it needs the current PIN.
func (s *Service) ChangePIN(ctx context.Context, currentPIN, pin string) error {
	if err := ValidatePIN(pin); err != nil {
		return err
	}
	hash, err := HashPassword(pin)
	if err != nil {
		return err
	}
	return s.withUser(ctx, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, u userSecrets) (error, error) {
		if u.pinHash == nil {
			return nil, apperr.Conflict("pin_not_set", "No PIN is set yet. Set one first.")
		}
		if pinLocked(u, s.Now()) {
			return errPINLocked(), nil
		}
		ok, err := VerifyPassword(*u.pinHash, currentPIN)
		if err != nil {
			return nil, err
		}
		if !ok {
			locked, err := s.pinFailure(ctx, tx, id.TenantID, id.UserID)
			if locked {
				return errPINLocked(), err
			}
			e := apperr.Validation("invalid_pin", "The current PIN is not correct.")
			e.Fields = map[string]string{"current_pin": "not correct"}
			return e, err
		}
		return nil, s.storePIN(ctx, tx, id, hash, "pin_changed")
	})
}

func (s *Service) storePIN(ctx context.Context, tx pgx.Tx, id tenancy.Identity, hash, event string) error {
	if _, err := tx.Exec(ctx, `UPDATE core.users SET pin_hash = $2, updated_at = now() WHERE id = $1`, id.UserID, hash); err != nil {
		return err
	}
	if err := ensureMFARow(ctx, tx, id.TenantID, id.UserID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET pin_failed_count = 0, pin_locked_until = NULL WHERE user_id = $1`, id.UserID); err != nil {
		return err
	}
	return audit.Write(ctx, tx, "core.user", id.UserID, audit.ActionUpdate, nil, map[string]any{"event": event})
}

// ClearPIN removes a user's PIN and its lock inside the caller's transaction (administrator reset).
// The caller checks permissions and writes the audit row.
func ClearPIN(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE core.users SET pin_hash = NULL, updated_at = now() WHERE id = $1`, userID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE core.user_mfa SET pin_failed_count = 0, pin_locked_until = NULL WHERE user_id = $1`, userID)
	return err
}

// ---------- override tokens ----------

var (
	actionCheckMu sync.RWMutex
	actionCheck   func(string) bool
)

// SetOverrideActionValidator sets the check that an override action is a known permission. The
// core module installs its permission catalog here.
func SetOverrideActionValidator(fn func(string) bool) {
	actionCheckMu.Lock()
	actionCheck = fn
	actionCheckMu.Unlock()
}

func validAction(a string) bool {
	if a == "" || a == "*" || len(a) > 100 {
		return false
	}
	actionCheckMu.RLock()
	fn := actionCheck
	actionCheckMu.RUnlock()
	return fn == nil || fn(a)
}

// OverrideRequest is what the register sends when a supervisor approves an action with a PIN.
type OverrideRequest struct {
	// SupervisorID or SupervisorEmail names the approving user.
	SupervisorID    uuid.UUID `json:"supervisor_id"`
	SupervisorEmail string    `json:"supervisor_email"`
	PIN             string    `json:"pin"`
	// Action is the permission the cashier lacks, e.g. "pos.sale.void" or "sales.discount.over_limit".
	Action string `json:"action"`
	// DocumentID is the document the action applies to (for a sale not yet posted, the register's
	// client_uuid of the cart). Omit it for actions without a document, such as opening the drawer.
	DocumentID uuid.UUID `json:"document_id"`
	// Amount is the value approved (discount, refund, price); 0 when the action has none.
	Amount   decimal.Decimal `json:"amount"`
	BranchID uuid.UUID       `json:"branch_id"`
	Reason   string          `json:"reason"`
}

// OverrideGrant is the answer: a single-use token for the cashier's next request.
type OverrideGrant struct {
	Token          string          `json:"override_token"`
	ExpiresAt      time.Time       `json:"expires_at"`
	Action         string          `json:"action"`
	DocumentID     *uuid.UUID      `json:"document_id,omitempty"`
	Amount         decimal.Decimal `json:"amount"`
	BranchID       uuid.UUID       `json:"branch_id"`
	SupervisorID   uuid.UUID       `json:"supervisor_id"`
	SupervisorName string          `json:"supervisor_name"`
}

// Override is a consumed override, returned to the module that performed the action.
type Override struct {
	ID           uuid.UUID
	Action       string
	DocumentID   uuid.UUID
	Amount       decimal.Decimal
	BranchID     uuid.UUID
	SupervisorID uuid.UUID
	RequestedBy  uuid.UUID
}

func nilIfZero(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// RequestOverride checks a supervisor's PIN and authority and issues an override token to the
// signed-in cashier, for the active company.
func (s *Service) RequestOverride(ctx context.Context, in OverrideRequest) (OverrideGrant, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return OverrideGrant{}, tenancy.ErrNoIdentity
	}
	in.Action = strings.TrimSpace(in.Action)
	in.SupervisorEmail = strings.ToLower(strings.TrimSpace(in.SupervisorEmail))
	fields := map[string]string{}
	if !validAction(in.Action) {
		fields["action"] = "not a known permission"
	}
	if in.BranchID == uuid.Nil {
		fields["branch_id"] = "required"
	}
	if in.SupervisorID == uuid.Nil && in.SupervisorEmail == "" {
		fields["supervisor_id"] = "name the supervisor by id or email"
	}
	if in.PIN == "" {
		fields["pin"] = "required"
	}
	if in.Amount.IsNegative() || !in.Amount.Equal(in.Amount.Round(4)) || in.Amount.GreaterThanOrEqual(decimal.New(1, 16)) {
		fields["amount"] = "zero or more, at most 4 decimals"
	}
	if len(in.Reason) > 500 {
		fields["reason"] = "at most 500 characters"
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_input", "Some fields are not valid.")
		e.Fields = fields
		return OverrideGrant{}, e
	}
	if id.CompanyID == uuid.Nil {
		return OverrideGrant{}, apperr.Validation("company_required", "Send the active company in the X-Company-Id header.")
	}
	if !ScopeFrom(ctx).InBranch(in.BranchID) {
		return OverrideGrant{}, apperr.Forbidden("out_of_scope", "You do not work in that branch.")
	}

	var out OverrideGrant
	var fail error
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var branchOK bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.branches WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`,
			in.BranchID, id.CompanyID).Scan(&branchOK); err != nil {
			return err
		}
		if !branchOK {
			e := apperr.Validation("invalid_input", "The branch is not in the active company.")
			e.Fields = map[string]string{"branch_id": "not in this company"}
			fail = e
			return nil
		}
		var supID uuid.UUID
		var name string
		err := tx.QueryRow(ctx, `
			SELECT id, full_name FROM core.users
			WHERE deleted_at IS NULL AND ((id = $1 AND $1 <> '00000000-0000-0000-0000-000000000000'::uuid) OR ($2 <> '' AND email = $2))`,
			in.SupervisorID, in.SupervisorEmail).Scan(&supID, &name)
		if errors.Is(err, pgx.ErrNoRows) {
			_, _ = VerifyPassword(dummyHash, in.PIN)
			fail = errInvalidPIN()
			return nil
		}
		if err != nil {
			return err
		}
		u, err := loadUserSecrets(ctx, tx, supID)
		if err != nil {
			return err
		}
		if pinLocked(u, s.Now()) {
			fail = errPINLocked()
			return nil
		}
		if !u.active || u.pinHash == nil {
			_, _ = VerifyPassword(dummyHash, in.PIN)
			fail = errInvalidPIN()
			return nil
		}
		ok, err := VerifyPassword(*u.pinHash, in.PIN)
		if err != nil {
			return err
		}
		if !ok {
			locked, err := s.pinFailure(ctx, tx, id.TenantID, supID)
			fail = errInvalidPIN()
			if locked {
				fail = errPINLocked()
			}
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET pin_failed_count = 0, pin_locked_until = NULL WHERE user_id = $1`, supID); err != nil {
			return err
		}
		az, err := s.Resolve(ctx, id.TenantID, supID, id.CompanyID)
		if err != nil {
			return err
		}
		can := func(p string) bool { return az.Permissions[PermAllWildcard] || az.Permissions[p] }
		if !az.Active || !az.HasAccess || !can(PermOverrideGrant) || !can(in.Action) || !az.Scope.InBranch(in.BranchID) {
			fail = apperr.Forbidden("supervisor_not_authorized", "This supervisor may not approve %q in this branch.", in.Action)
			return nil
		}
		raw, err := randomToken(32)
		if err != nil {
			return err
		}
		ovID := ids.New()
		var reason *string
		if r := strings.TrimSpace(in.Reason); r != "" {
			reason = &r
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO core.override_tokens (id, tenant_id, company_id, branch_id, token_hash, action, document_id, amount,
			                                  supervisor_id, requested_by, reason, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now() + $12 * interval '1 second')
			RETURNING expires_at`,
			ovID, id.TenantID, id.CompanyID, in.BranchID, hashToken(raw), in.Action, nilIfZero(in.DocumentID), in.Amount,
			supID, id.UserID, reason, int(overrideTTL.Seconds())).Scan(&out.ExpiresAt); err != nil {
			return err
		}
		out = OverrideGrant{Token: raw, ExpiresAt: out.ExpiresAt, Action: in.Action, DocumentID: nilIfZero(in.DocumentID),
			Amount: in.Amount, BranchID: in.BranchID, SupervisorID: supID, SupervisorName: name}
		return audit.Write(ctx, tx, "core.override", ovID, audit.ActionApprove, nil, map[string]any{
			"action": in.Action, "document_id": nilIfZero(in.DocumentID), "amount": in.Amount.String(), "branch_id": in.BranchID,
			"supervisor_id": supID, "cashier_id": id.UserID, "reason": reason,
		})
	})
	if err != nil {
		return OverrideGrant{}, err
	}
	if fail != nil {
		return OverrideGrant{}, fail
	}
	return out, nil
}

// PermAllWildcard is the owner permission that includes every other.
const PermAllWildcard = "*"

func errOverride(code, detail string) error {
	return apperr.Forbidden(code, "%s", detail)
}

// ConsumeOverride uses an override token inside the caller's transaction. It succeeds once, for
// the user it was issued to, in the active company, within 60 seconds, and only for the same action,
// document and amount it was approved for (docID uuid.Nil and amount 0 when there are none). It
// writes the audit row (action "override", with the supervisor and the cashier). When the caller's
// transaction rolls back the token is not used up.
func ConsumeOverride(ctx context.Context, tx pgx.Tx, token, action string, docID uuid.UUID, amount decimal.Decimal) (Override, error) {
	id, ok := tenancy.From(ctx)
	if !ok {
		return Override{}, tenancy.ErrNoIdentity
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return Override{}, errOverride("override_required", "This action needs a supervisor's approval.")
	}
	var o Override
	var companyID uuid.UUID
	var stored *uuid.UUID
	var used, expired bool
	var reason *string
	err := tx.QueryRow(ctx, `
		SELECT id, company_id, branch_id, action, document_id, amount, supervisor_id, requested_by, reason,
		       consumed_at IS NOT NULL, expires_at <= now()
		FROM core.override_tokens WHERE token_hash = $1 FOR UPDATE`, hashToken(token)).
		Scan(&o.ID, &companyID, &o.BranchID, &o.Action, &stored, &o.Amount, &o.SupervisorID, &o.RequestedBy, &reason, &used, &expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return Override{}, errOverride("override_invalid", "The supervisor approval is not valid.")
	}
	if err != nil {
		return Override{}, err
	}
	if stored != nil {
		o.DocumentID = *stored
	}
	switch {
	case used:
		return Override{}, errOverride("override_used", "This supervisor approval was already used. Ask again.")
	case expired:
		return Override{}, errOverride("override_expired", "The supervisor approval has expired. Ask again.")
	case o.RequestedBy != id.UserID || (id.CompanyID != uuid.Nil && companyID != id.CompanyID):
		return Override{}, errOverride("override_mismatch", "The supervisor approval was given to someone else.")
	case o.Action != action:
		return Override{}, errOverride("override_mismatch", "The supervisor approved a different action.")
	case o.DocumentID != docID:
		return Override{}, errOverride("override_mismatch", "The supervisor approved this action for a different document.")
	case !o.Amount.Equal(amount):
		return Override{}, errOverride("override_mismatch", "The supervisor approved a different amount.")
	}
	if _, err := tx.Exec(ctx, `UPDATE core.override_tokens SET consumed_at = now() WHERE id = $1`, o.ID); err != nil {
		return Override{}, err
	}
	entityID := o.DocumentID
	if entityID == uuid.Nil {
		entityID = o.ID
	}
	err = audit.Write(ctx, tx, "core.override", entityID, audit.ActionOverride, nil, map[string]any{
		"override_id": o.ID, "action": o.Action, "document_id": nilIfZero(o.DocumentID), "amount": o.Amount.String(),
		"branch_id": o.BranchID, "supervisor_id": o.SupervisorID, "cashier_id": o.RequestedBy, "reason": reason,
	})
	return o, err
}

// CheckOrOverride lets the action through when the caller holds perm; otherwise it consumes an
// override token approved for perm (with docID and amount). override is nil when the caller's own
// permission was enough.
func CheckOrOverride(ctx context.Context, tx pgx.Tx, perm, token string, docID uuid.UUID, amount decimal.Decimal) (*Override, error) {
	if err := Check(ctx, perm); err == nil {
		return nil, nil
	} else if strings.TrimSpace(token) == "" {
		return nil, err
	}
	o, err := ConsumeOverride(ctx, tx, token, perm, docID, amount)
	if err != nil {
		return nil, err
	}
	return &o, nil
}
