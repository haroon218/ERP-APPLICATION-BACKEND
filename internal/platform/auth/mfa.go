package auth

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Two-factor sign-in with TOTP (RFC 6238), docs/15 §1.
//
// The secret is sealed with the Keyring (AES-256-GCM, key id in the value) in core.users.totp_secret.
// core.user_mfa holds the state: totp_enabled_at (NULL while an enrolment waits for its first code),
// totp_last_step (replay protection), the hashed recovery codes and the failure counters.

// Audiences of the short-lived tokens. Access tokens carry no audience, so none of these can be
// used as one; they are also signed with their own derived key.
const (
	audMFATenant   = "erp-mfa"
	audMFAPlatform = "erp-platform-mfa"
	audPlatform    = "erp-platform"
)

type mfaClaims struct {
	TenantID string `json:"tid,omitempty"`
	Enroll   bool   `json:"enr,omitempty"`
	jwt.RegisteredClaims
}

func (s *Service) tokenKey(purpose string) []byte { return derive(s.Secret, "erp/jwt/"+purpose) }

// issueMFA returns the token that carries a password sign-in to its second step.
func (s *Service) issueMFA(aud string, tenantID, subject uuid.UUID, enroll bool) (string, error) {
	now := s.Now()
	c := mfaClaims{Enroll: enroll, RegisteredClaims: jwt.RegisteredClaims{
		Issuer: issuer, Subject: subject.String(), Audience: jwt.ClaimStrings{aud},
		IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(mfaTokenTTL)), ID: ids.New().String(),
	}}
	if tenantID != uuid.Nil {
		c.TenantID = tenantID.String()
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(s.tokenKey("mfa"))
}

func (s *Service) parseMFA(aud, token string) (tenantID, subject uuid.UUID, enroll bool, err error) {
	var c mfaClaims
	_, err = jwt.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return s.tokenKey("mfa"), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(issuer), jwt.WithAudience(aud),
		jwt.WithExpirationRequired(), jwt.WithTimeFunc(s.Now))
	if err != nil {
		return uuid.Nil, uuid.Nil, false, errMFAToken()
	}
	if subject, err = uuid.Parse(c.Subject); err != nil {
		return uuid.Nil, uuid.Nil, false, errMFAToken()
	}
	if aud == audMFATenant {
		if tenantID, err = uuid.Parse(c.TenantID); err != nil {
			return uuid.Nil, uuid.Nil, false, errMFAToken()
		}
	}
	return tenantID, subject, c.Enroll, nil
}

func errMFAToken() error {
	return &apperr.Error{Status: http.StatusUnauthorized, Code: "mfa_token_invalid", Title: "Sign in again",
		Detail: "The sign-in has expired or is no longer valid. Sign in again."}
}

// errLoginCode is the answer to a wrong second factor during sign-in (also used while locked, so the
// two cannot be told apart by guessing).
func errLoginCode() error {
	return &apperr.Error{Status: http.StatusUnauthorized, Code: "mfa_code_invalid", Title: "Code not accepted",
		Detail: "The code is not correct or has already been used. Wait for a new code and try again."}
}

// errCode is the answer to a wrong code on the signed-in security endpoints (422, not 401, so the
// client does not treat it as an expired session).
func errCode() error {
	e := apperr.Validation("mfa_code_invalid", "The code is not correct or has already been used. Wait for a new code and try again.")
	e.Fields = map[string]string{"code": "not accepted"}
	return e
}

func errLocked() error {
	return apperr.Forbidden("account_locked", "Too many wrong attempts. The account is locked for a while; try again later.")
}

func totpAAD(table string, owner uuid.UUID) []byte {
	return []byte(table + ".totp_secret:" + owner.String())
}

// Enrollment is what an authenticator app needs. The recovery codes are shown once; only their
// hashes are kept.
type Enrollment struct {
	Secret        string   `json:"secret"`      // base32, for typing in by hand
	OTPAuthURI    string   `json:"otpauth_uri"` // render as a QR code
	Issuer        string   `json:"issuer"`
	Account       string   `json:"account"`
	Digits        int      `json:"digits"`
	Period        int      `json:"period"`
	RecoveryCodes []string `json:"recovery_codes"`
}

// MFAStatus is the two-factor state of the signed-in user.
type MFAStatus struct {
	Enabled   bool       `json:"enabled"`
	EnabledAt *time.Time `json:"enabled_at,omitempty"`
	// Pending means an enrolment was started and waits for its first code.
	Pending bool `json:"pending"`
	// Required means the tenant or one of the user's roles enforces two-factor sign-in.
	Required               bool `json:"required"`
	RecoveryCodesRemaining int  `json:"recovery_codes_remaining"`
}

// PINStatus is the supervisor PIN state of the signed-in user.
type PINStatus struct {
	Set         bool       `json:"set"`
	LockedUntil *time.Time `json:"locked_until,omitempty"`
}

// SecurityStatus is the answer of GET /auth/security.
type SecurityStatus struct {
	MFA MFAStatus `json:"mfa"`
	PIN PINStatus `json:"pin"`
}

// userSecrets is a user's credential state, read under a row lock on core.users.
type userSecrets struct {
	email, slug, tenantName string
	active                  bool
	sealed                  *string
	enabledAt               *time.Time
	lastStep                int64
	recovery                []string
	lockedUntil             *time.Time
	pinHash                 *string
	pinFailed               int
	pinLockedUntil          *time.Time
}

func loadUserSecrets(ctx context.Context, tx pgx.Tx, userID uuid.UUID) (userSecrets, error) {
	var u userSecrets
	err := tx.QueryRow(ctx, `
		SELECT u.email::text, t.slug, t.name, u.is_active AND t.status IN ('active', 'trial'), u.totp_secret,
		       m.totp_enabled_at, coalesce(m.totp_last_step, 0), coalesce(m.recovery_codes_hash, '{}'), m.login_locked_until,
		       u.pin_hash, coalesce(m.pin_failed_count, 0), m.pin_locked_until
		FROM core.users u
		JOIN platform.tenants t ON t.id = u.tenant_id
		LEFT JOIN core.user_mfa m ON m.user_id = u.id
		WHERE u.id = $1 AND u.deleted_at IS NULL
		FOR UPDATE OF u`, userID).Scan(&u.email, &u.slug, &u.tenantName, &u.active, &u.sealed,
		&u.enabledAt, &u.lastStep, &u.recovery, &u.lockedUntil, &u.pinHash, &u.pinFailed, &u.pinLockedUntil)
	return u, err
}

func (u userSecrets) locked(now time.Time) bool {
	return u.lockedUntil != nil && u.lockedUntil.After(now)
}

func ensureMFARow(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID) error {
	_, err := tx.Exec(ctx, `INSERT INTO core.user_mfa (user_id, tenant_id) VALUES ($1, $2) ON CONFLICT (user_id) DO NOTHING`, userID, tenantID)
	return err
}

// mfaState reports whether the user has two-factor sign-in, and whether it is enforced for them
// (tenant-wide, or by any role they hold).
func mfaState(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID) (enabled, enforced bool, err error) {
	err = tx.QueryRow(ctx, `
		SELECT coalesce((SELECT m.totp_enabled_at IS NOT NULL FROM core.user_mfa m WHERE m.user_id = $1), false),
		       coalesce((SELECT t.require_mfa FROM platform.tenants t WHERE t.id = $2), false)
		       OR EXISTS (SELECT 1 FROM core.user_roles ur JOIN core.roles r ON r.id = ur.role_id
		                  WHERE ur.user_id = $1 AND r.require_mfa)`, userID, tenantID).Scan(&enabled, &enforced)
	return enabled, enforced, err
}

// recordLoginFailure counts a wrong password or code; maxLoginFailures in a row lock the account.
func (s *Service) recordLoginFailure(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO core.user_mfa AS m (user_id, tenant_id, login_failed_count) VALUES ($1, $2, 1)
		ON CONFLICT (user_id) DO UPDATE SET
		  login_failed_count = m.login_failed_count + 1,
		  login_locked_until = CASE WHEN m.login_failed_count + 1 >= $3 THEN $4::timestamptz ELSE m.login_locked_until END`,
		userID, tenantID, maxLoginFailures, s.Now().Add(lockoutFor))
	return err
}

// openSecret decrypts a sealed TOTP secret and re-seals it with the active key when an older key
// sealed it (key rotation). reseal is the new sealed value, or "" when nothing changed.
func (s *Service) openSecret(sealed string, aad []byte) (secret []byte, reseal string, err error) {
	secret, kid, err := s.Keys.Open(sealed, aad)
	if err != nil {
		return nil, "", err
	}
	if kid != s.Keys.ActiveKeyID() {
		if reseal, err = s.Keys.Seal(secret, aad); err != nil {
			return nil, "", err
		}
	}
	return secret, reseal, nil
}

// checkUserCode verifies a TOTP code, or a recovery code when allowRecovery, and records its use
// (the TOTP step, or the recovery code removed). method is "totp" or "recovery_code".
func (s *Service) checkUserCode(ctx context.Context, tx pgx.Tx, userID uuid.UUID, u userSecrets, code string, allowRecovery bool) (method string, ok bool, err error) {
	if isTOTPCode(code) {
		if u.sealed == nil {
			return "", false, nil
		}
		secret, reseal, err := s.openSecret(*u.sealed, totpAAD("core.users", userID))
		if err != nil {
			return "", false, err
		}
		step, ok := verifyTOTP(secret, code, s.Now(), u.lastStep)
		if !ok {
			return "", false, nil
		}
		if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET totp_last_step = $2 WHERE user_id = $1`, userID, step); err != nil {
			return "", false, err
		}
		if reseal != "" {
			if _, err := tx.Exec(ctx, `UPDATE core.users SET totp_secret = $2 WHERE id = $1`, userID, reseal); err != nil {
				return "", false, err
			}
		}
		return "totp", true, nil
	}
	if !allowRecovery || normaliseRecoveryCode(code) == "" {
		return "", false, nil
	}
	tag, err := tx.Exec(ctx, `
		UPDATE core.user_mfa SET recovery_codes_hash = array_remove(recovery_codes_hash, $2)
		WHERE user_id = $1 AND $2 = ANY(recovery_codes_hash)`, userID, hashRecoveryCode(userID, code))
	if err != nil {
		return "", false, err
	}
	return "recovery_code", tag.RowsAffected() == 1, nil
}

// enrollTx starts (or restarts) an enrolment: a new secret, sealed, and ten new recovery codes.
// Two-factor sign-in is not on until the first code is confirmed.
func (s *Service) enrollTx(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID, u userSecrets) (Enrollment, error) {
	secret, err := newTOTPSecret()
	if err != nil {
		return Enrollment{}, err
	}
	sealed, err := s.Keys.Seal(secret, totpAAD("core.users", userID))
	if err != nil {
		return Enrollment{}, err
	}
	codes, err := newRecoveryCodes()
	if err != nil {
		return Enrollment{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE core.users SET totp_secret = $2, updated_at = now() WHERE id = $1`, userID, sealed); err != nil {
		return Enrollment{}, err
	}
	if err := ensureMFARow(ctx, tx, tenantID, userID); err != nil {
		return Enrollment{}, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core.user_mfa SET totp_enabled_at = NULL, totp_last_step = 0, recovery_codes_hash = $2, recovery_codes_created_at = now()
		WHERE user_id = $1`, userID, hashRecoveryCodes(userID, codes)); err != nil {
		return Enrollment{}, err
	}
	if err := audit.Write(ctx, tx, "core.user", userID, audit.ActionUpdate, nil, map[string]any{"event": "mfa_enrolment_started"}); err != nil {
		return Enrollment{}, err
	}
	issuerName := s.MFAIssuer + " (" + u.tenantName + ")"
	account := u.email + " @ " + u.slug
	return Enrollment{Secret: b32.EncodeToString(secret), OTPAuthURI: otpauthURI(issuerName, account, secret), Issuer: issuerName,
		Account: account, Digits: totpDigits, Period: totpStep, RecoveryCodes: codes}, nil
}

// withUser runs fn in a tenant transaction for the signed-in user, with that user's row locked.
// A non-nil fail returned by fn is reported after the transaction commits (so failure counters stick).
func (s *Service) withUser(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, u userSecrets) (fail error, err error)) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	var fail error
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		u, err := loadUserSecrets(ctx, tx, id.UserID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errInvalidToken()
		}
		if err != nil {
			return err
		}
		fail, err = fn(ctx, tx, id, u)
		return err
	})
	if err != nil {
		return err
	}
	return fail
}

// Status returns the signed-in user's two-factor and PIN state.
func (s *Service) Status(ctx context.Context) (SecurityStatus, error) {
	var out SecurityStatus
	err := s.withUser(ctx, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, u userSecrets) (error, error) {
		_, enforced, err := mfaState(ctx, tx, id.TenantID, id.UserID)
		if err != nil {
			return nil, err
		}
		out.MFA = MFAStatus{Enabled: u.enabledAt != nil, EnabledAt: u.enabledAt, Pending: u.enabledAt == nil && u.sealed != nil,
			Required: enforced}
		if u.enabledAt != nil {
			out.MFA.RecoveryCodesRemaining = len(u.recovery)
		}
		out.PIN = PINStatus{Set: u.pinHash != nil}
		if u.pinLockedUntil != nil && u.pinLockedUntil.After(s.Now()) {
			out.PIN.LockedUntil = u.pinLockedUntil
		}
		return nil, nil
	})
	return out, err
}

// Enroll starts two-factor enrolment for the signed-in user.
func (s *Service) Enroll(ctx context.Context) (Enrollment, error) {
	var out Enrollment
	err := s.withUser(ctx, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, u userSecrets) (error, error) {
		if u.enabledAt != nil {
			return nil, apperr.Conflict("mfa_already_enabled", "Two-factor sign-in is already on. Turn it off first to move it to another device.")
		}
		var err error
		out, err = s.enrollTx(ctx, tx, id.TenantID, id.UserID, u)
		return nil, err
	})
	return out, err
}

// Confirm turns two-factor sign-in on with the first code from the authenticator. Every other
// session of the user is ended, since they were opened with the password alone.
func (s *Service) Confirm(ctx context.Context, code string) (SecurityStatus, error) {
	err := s.withUser(ctx, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, u userSecrets) (error, error) {
		if u.enabledAt != nil {
			return nil, apperr.Conflict("mfa_already_enabled", "Two-factor sign-in is already on.")
		}
		if u.sealed == nil {
			return nil, apperr.Conflict("mfa_not_pending", "Start the enrolment first (POST /auth/mfa/enroll).")
		}
		if u.locked(s.Now()) {
			return errLocked(), nil
		}
		if !isTOTPCode(code) {
			return errCode(), nil
		}
		_, ok, err := s.checkUserCode(ctx, tx, id.UserID, u, code, false)
		if err != nil {
			return nil, err
		}
		if !ok {
			return errCode(), s.recordLoginFailure(ctx, tx, id.TenantID, id.UserID)
		}
		if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET totp_enabled_at = now(), login_failed_count = 0, login_locked_until = NULL WHERE user_id = $1`, id.UserID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.refresh_tokens SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL AND family_id <> $2`,
			id.UserID, SessionFrom(ctx).ID); err != nil {
			return nil, err
		}
		return nil, audit.Write(ctx, tx, "core.user", id.UserID, audit.ActionUpdate, nil, map[string]any{"event": "mfa_enabled"})
	})
	if err != nil {
		return SecurityStatus{}, err
	}
	return s.Status(ctx)
}

// Disable turns two-factor sign-in off. It needs a current code or a recovery code, and is refused
// while the tenant or a role enforces it.
func (s *Service) Disable(ctx context.Context, code string) error {
	return s.withUser(ctx, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, u userSecrets) (error, error) {
		if u.enabledAt == nil {
			return nil, apperr.Conflict("mfa_not_enabled", "Two-factor sign-in is not on.")
		}
		_, enforced, err := mfaState(ctx, tx, id.TenantID, id.UserID)
		if err != nil {
			return nil, err
		}
		if enforced {
			return nil, apperr.Conflict("mfa_enforced", "Two-factor sign-in is required for your account and cannot be turned off.")
		}
		if u.locked(s.Now()) {
			return errLocked(), nil
		}
		_, ok, err := s.checkUserCode(ctx, tx, id.UserID, u, code, true)
		if err != nil {
			return nil, err
		}
		if !ok {
			return errCode(), s.recordLoginFailure(ctx, tx, id.TenantID, id.UserID)
		}
		if err := ClearMFA(ctx, tx, id.UserID); err != nil {
			return nil, err
		}
		return nil, audit.Write(ctx, tx, "core.user", id.UserID, audit.ActionUpdate, nil, map[string]any{"event": "mfa_disabled"})
	})
}

// RegenerateRecoveryCodes replaces the recovery codes; it needs a current code from the authenticator.
func (s *Service) RegenerateRecoveryCodes(ctx context.Context, code string) ([]string, error) {
	var codes []string
	err := s.withUser(ctx, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, u userSecrets) (error, error) {
		if u.enabledAt == nil {
			return nil, apperr.Conflict("mfa_not_enabled", "Two-factor sign-in is not on.")
		}
		if u.locked(s.Now()) {
			return errLocked(), nil
		}
		if !isTOTPCode(code) {
			return errCode(), nil
		}
		_, ok, err := s.checkUserCode(ctx, tx, id.UserID, u, code, false)
		if err != nil {
			return nil, err
		}
		if !ok {
			return errCode(), s.recordLoginFailure(ctx, tx, id.TenantID, id.UserID)
		}
		if codes, err = newRecoveryCodes(); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET recovery_codes_hash = $2, recovery_codes_created_at = now() WHERE user_id = $1`,
			id.UserID, hashRecoveryCodes(id.UserID, codes)); err != nil {
			return nil, err
		}
		return nil, audit.Write(ctx, tx, "core.user", id.UserID, audit.ActionUpdate, nil, map[string]any{"event": "mfa_recovery_codes_regenerated"})
	})
	return codes, err
}

// ClearMFA removes a user's two-factor secret and recovery codes inside the caller's transaction
// (administrator reset for a lost device). The caller checks permissions and writes the audit row.
func ClearMFA(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE core.users SET totp_secret = NULL, updated_at = now() WHERE id = $1`, userID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE core.user_mfa SET totp_enabled_at = NULL, totp_last_step = 0, recovery_codes_hash = '{}' WHERE user_id = $1`, userID)
	return err
}

// loginTx runs the second step of a sign-in for the user named by an MFA token.
func (s *Service) loginTx(ctx context.Context, mfaToken string, fn func(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID, enroll bool, u userSecrets) (fail error, err error)) error {
	tenantID, userID, enroll, err := s.parseMFA(audMFATenant, mfaToken)
	if err != nil {
		return err
	}
	var fail error
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID, UserID: userID})
	err = tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		u, err := loadUserSecrets(ctx, tx, userID)
		if errors.Is(err, pgx.ErrNoRows) {
			fail = errMFAToken()
			return nil
		}
		if err != nil {
			return err
		}
		if !u.active {
			fail = errMFAToken()
			return nil
		}
		fail, err = fn(ctx, tx, tenantID, userID, enroll, u)
		return err
	})
	if err != nil {
		return err
	}
	return fail
}

// SetupAtLogin enrols a user whose sign-in stopped at enrollment_required. Verify with a code
// from the new authenticator then completes both the enrolment and the sign-in.
func (s *Service) SetupAtLogin(ctx context.Context, mfaToken string) (Enrollment, error) {
	var out Enrollment
	err := s.loginTx(ctx, mfaToken, func(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID, enroll bool, u userSecrets) (error, error) {
		if !enroll {
			return errMFAToken(), nil
		}
		if u.enabledAt != nil {
			return nil, apperr.Conflict("mfa_already_enabled", "Two-factor sign-in is already on. Sign in with a code.")
		}
		var err error
		out, err = s.enrollTx(ctx, tx, tenantID, userID, u)
		return nil, err
	})
	return out, err
}

// VerifyLogin completes a sign-in with a TOTP code or a recovery code (each recovery code works
// once). For a sign-in that required enrolment, the code confirms the new authenticator.
func (s *Service) VerifyLogin(ctx context.Context, mfaToken, code string) (Tokens, error) {
	var out Tokens
	err := s.loginTx(ctx, mfaToken, func(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID, enroll bool, u userSecrets) (error, error) {
		info := audit.RequestInfoFrom(ctx)
		history := func(success bool, reason string) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO audit.login_history (id, tenant_id, user_id, email, ip, user_agent, success, reason)
				VALUES ($1, $2, $3, $4, nullif($5, ''), nullif($6, ''), $7, nullif($8, ''))`,
				ids.New(), tenantID, userID, u.email, info.IP, info.UserAgent, success, reason)
			return err
		}
		completingEnrolment := u.enabledAt == nil
		if completingEnrolment && (!enroll || u.sealed == nil) {
			return errMFAToken(), nil // two-factor was reset or never started: begin again
		}
		if u.locked(s.Now()) {
			return errLoginCode(), history(false, "locked")
		}
		method, ok, err := s.checkUserCode(ctx, tx, userID, u, code, !completingEnrolment)
		if err != nil {
			return nil, err
		}
		if !ok {
			if err := s.recordLoginFailure(ctx, tx, tenantID, userID); err != nil {
				return nil, err
			}
			return errLoginCode(), history(false, "wrong_mfa_code")
		}
		if completingEnrolment {
			if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET totp_enabled_at = now() WHERE user_id = $1`, userID); err != nil {
				return nil, err
			}
			if err := audit.Write(ctx, tx, "core.user", userID, audit.ActionUpdate, nil, map[string]any{"event": "mfa_enabled"}); err != nil {
				return nil, err
			}
		}
		reason := ""
		if method == "recovery_code" {
			reason = "recovery_code"
		}
		if err := history(true, reason); err != nil {
			return nil, err
		}
		out, err = s.completeLogin(ctx, tx, tenantID, userID, []string{AMRPassword, AMROTP})
		return nil, err
	})
	return out, err
}
