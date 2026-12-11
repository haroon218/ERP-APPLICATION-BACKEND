package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Platform administrators (platform.admins) run the service itself: they create tenants. Their
// sign-in is separate from tenant users' and always needs a second factor (docs/15 §1): the first
// sign-in enrols an authenticator, every later one asks for a code. A platform session is a 15-minute
// access token with no refresh token.

// PlatformAdmin is an operator account.
type PlatformAdmin struct {
	ID          uuid.UUID  `json:"id"`
	Email       string     `json:"email"`
	FullName    string     `json:"full_name"`
	IsActive    bool       `json:"is_active"`
	MFAEnabled  bool       `json:"mfa_enabled"`
	LastLoginAt *time.Time `json:"last_login_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// PlatformAdminInput creates an operator account.
type PlatformAdminInput struct {
	Email    string `json:"email"`
	FullName string `json:"full_name"`
	Password string `json:"password"`
}

// PlatformTokens is a platform session.
type PlatformTokens struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
}

// PlatformCaller is who is calling a platform endpoint: an operator, or the static bootstrap token
// (ERP_PLATFORM_TOKEN), which has no admin id.
type PlatformCaller struct {
	AdminID uuid.UUID
	Email   string
}

type platformKey struct{}

// PlatformCallerFrom returns the caller of a platform endpoint.
func PlatformCallerFrom(ctx context.Context) (PlatformCaller, bool) {
	c, ok := ctx.Value(platformKey{}).(PlatformCaller)
	return c, ok
}

type platformClaims struct {
	AMR []string `json:"amr,omitempty"`
	jwt.RegisteredClaims
}

func (s *Service) issuePlatform(adminID uuid.UUID) (PlatformTokens, error) {
	now := s.Now()
	c := platformClaims{AMR: []string{AMRPassword, AMROTP}, RegisteredClaims: jwt.RegisteredClaims{
		Issuer: issuer, Subject: adminID.String(), Audience: jwt.ClaimStrings{audPlatform},
		IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(s.AccessTTL)), ID: ids.New().String(),
	}}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(s.tokenKey("platform"))
	return PlatformTokens{AccessToken: tok, TokenType: "Bearer", ExpiresIn: int(s.AccessTTL.Seconds())}, err
}

func (s *Service) parsePlatform(token string) (uuid.UUID, error) {
	var c platformClaims
	_, err := jwt.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return s.tokenKey("platform"), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(issuer), jwt.WithAudience(audPlatform),
		jwt.WithExpirationRequired(), jwt.WithTimeFunc(s.Now))
	if err != nil {
		return uuid.Nil, errInvalidToken()
	}
	hasOTP := false
	for _, m := range c.AMR {
		hasOTP = hasOTP || m == AMROTP
	}
	id, err := uuid.Parse(c.Subject)
	if err != nil || !hasOTP {
		return uuid.Nil, errInvalidToken()
	}
	return id, nil
}

// RequirePlatform is middleware for platform endpoints. It accepts the static bootstrap token in
// X-Platform-Token (when one is configured) or an operator's platform access token as a bearer token.
//
// Not inlined: Declared (required.go) recognises the closure by its code pointer, and an inlined
// copy would have another.
//
//go:noinline
func (s *Service) RequirePlatform(staticToken string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if t := r.Header.Get("X-Platform-Token"); t != "" || !hasBearer(r) {
				if staticToken == "" || subtle.ConstantTimeCompare([]byte(t), []byte(staticToken)) != 1 {
					httpx.Error(w, r, apperr.Forbidden("forbidden", "This needs operator credentials."))
					return
				}
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), platformKey{}, PlatformCaller{})))
				return
			}
			adminID, err := s.parsePlatform(strings.TrimSpace(r.Header.Get("Authorization")[7:]))
			if err != nil {
				httpx.Error(w, r, err)
				return
			}
			var email string
			var active bool
			err = s.Pool.QueryRow(r.Context(), `SELECT email::text, is_active FROM platform.admins WHERE id = $1`, adminID).Scan(&email, &active)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && !active) {
				httpx.Error(w, r, errInvalidToken())
				return
			}
			if err != nil {
				httpx.Error(w, r, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), platformKey{}, PlatformCaller{AdminID: adminID, Email: email})))
		})
	}
}

func hasBearer(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	return len(h) > 7 && strings.EqualFold(h[:7], "Bearer ")
}

// CreatePlatformAdmin adds an operator. The first sign-in enrols the authenticator.
func (s *Service) CreatePlatformAdmin(ctx context.Context, in PlatformAdminInput) (PlatformAdmin, error) {
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	in.FullName = strings.TrimSpace(in.FullName)
	fields := map[string]string{}
	if at := strings.IndexByte(in.Email, '@'); at < 1 || at > len(in.Email)-4 || strings.ContainsAny(in.Email, " \t\r\n") {
		fields["email"] = "not a valid email address"
	}
	if in.FullName == "" {
		fields["full_name"] = "required"
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_input", "Some fields are not valid.")
		e.Fields = fields
		return PlatformAdmin{}, e
	}
	if err := ValidatePassword(in.Password); err != nil {
		return PlatformAdmin{}, err
	}
	hash, err := HashPassword(in.Password)
	if err != nil {
		return PlatformAdmin{}, err
	}
	a := PlatformAdmin{ID: ids.New(), Email: in.Email, FullName: in.FullName, IsActive: true}
	err = s.Pool.QueryRow(ctx, `
		INSERT INTO platform.admins (id, email, password_hash, full_name) VALUES ($1, $2, $3, $4) RETURNING created_at`,
		a.ID, a.Email, hash, a.FullName).Scan(&a.CreatedAt)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		e := apperr.Conflict("duplicate", "An operator with this email already exists.")
		e.Fields = map[string]string{"email": "already used"}
		return PlatformAdmin{}, e
	}
	return a, err
}

// PlatformMe returns the signed-in operator.
func (s *Service) PlatformMe(ctx context.Context) (PlatformAdmin, error) {
	c, ok := PlatformCallerFrom(ctx)
	if !ok || c.AdminID == uuid.Nil {
		return PlatformAdmin{}, apperr.Forbidden("forbidden", "Sign in as an operator to see this.")
	}
	var a PlatformAdmin
	err := s.Pool.QueryRow(ctx, `
		SELECT id, email::text, full_name, is_active, totp_enabled_at IS NOT NULL, last_login_at, created_at
		FROM platform.admins WHERE id = $1`, c.AdminID).
		Scan(&a.ID, &a.Email, &a.FullName, &a.IsActive, &a.MFAEnabled, &a.LastLoginAt, &a.CreatedAt)
	return a, err
}

type adminSecrets struct {
	id          uuid.UUID
	email       string
	hash        string
	active      bool
	sealed      *string
	enabledAt   *time.Time
	lastStep    int64
	recovery    []string
	lockedUntil *time.Time
}

const adminCols = `id, email::text, password_hash, is_active, totp_secret, totp_enabled_at, totp_last_step, recovery_codes_hash, login_locked_until`

func scanAdmin(row pgx.Row) (adminSecrets, error) {
	var a adminSecrets
	err := row.Scan(&a.id, &a.email, &a.hash, &a.active, &a.sealed, &a.enabledAt, &a.lastStep, &a.recovery, &a.lockedUntil)
	return a, err
}

func adminHistory(ctx context.Context, tx pgx.Tx, adminID uuid.UUID, email string, success bool, reason string) error {
	info := audit.RequestInfoFrom(ctx)
	_, err := tx.Exec(ctx, `
		INSERT INTO platform.admin_login_history (id, admin_id, email, ip, user_agent, success, reason)
		VALUES ($1, $2, $3, nullif($4, ''), nullif($5, ''), $6, nullif($7, ''))`,
		ids.New(), nilIfZero(adminID), email, info.IP, info.UserAgent, success, reason)
	return err
}

func (s *Service) adminFailure(ctx context.Context, tx pgx.Tx, adminID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE platform.admins SET
		  login_failed_count = login_failed_count + 1,
		  login_locked_until = CASE WHEN login_failed_count + 1 >= $2 THEN $3::timestamptz ELSE login_locked_until END
		WHERE id = $1`, adminID, maxLoginFailures, s.Now().Add(lockoutFor))
	return err
}

// PlatformLogin checks an operator's password and always answers with mfa_required.
func (s *Service) PlatformLogin(ctx context.Context, email, password string) (LoginResult, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || password == "" {
		return LoginResult{}, apperr.Unauthorized("The email or password is not correct.")
	}
	var out LoginResult
	failed := false
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		a, err := scanAdmin(tx.QueryRow(ctx, `SELECT `+adminCols+` FROM platform.admins WHERE email = $1 FOR UPDATE`, email))
		reason := ""
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			_, _ = VerifyPassword(dummyHash, password)
			reason = "unknown_admin"
		case err != nil:
			return err
		case !a.active:
			reason = "inactive"
		case a.lockedUntil != nil && a.lockedUntil.After(s.Now()):
			reason = "locked"
		default:
			ok, err := VerifyPassword(a.hash, password)
			if err != nil {
				return err
			}
			if !ok {
				reason = "wrong_password"
				if err := s.adminFailure(ctx, tx, a.id); err != nil {
					return err
				}
			}
		}
		if reason != "" {
			failed = true
			return adminHistory(ctx, tx, a.id, email, false, reason)
		}
		tok, err := s.issueMFA(audMFAPlatform, uuid.Nil, a.id, a.enabledAt == nil)
		if err != nil {
			return err
		}
		out = LoginResult{MFARequired: true, MFAToken: tok, MFAExpiresIn: int(mfaTokenTTL.Seconds()), EnrollmentRequired: a.enabledAt == nil,
			Methods: []string{"totp"}}
		if a.enabledAt != nil {
			out.Methods = append(out.Methods, "recovery_code")
		}
		return adminHistory(ctx, tx, a.id, email, false, "mfa_pending")
	})
	if err != nil {
		return LoginResult{}, err
	}
	if failed {
		return LoginResult{}, apperr.Unauthorized("The email or password is not correct.")
	}
	return out, nil
}

func (s *Service) adminTx(ctx context.Context, mfaToken string, fn func(tx pgx.Tx, a adminSecrets, enroll bool) (fail error, err error)) error {
	_, adminID, enroll, err := s.parseMFA(audMFAPlatform, mfaToken)
	if err != nil {
		return err
	}
	var fail error
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		a, err := scanAdmin(tx.QueryRow(ctx, `SELECT `+adminCols+` FROM platform.admins WHERE id = $1 FOR UPDATE`, adminID))
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !a.active) {
			fail = errMFAToken()
			return nil
		}
		if err != nil {
			return err
		}
		fail, err = fn(tx, a, enroll)
		return err
	})
	if err != nil {
		return err
	}
	return fail
}

// PlatformSetup enrols an operator's authenticator during the first sign-in.
func (s *Service) PlatformSetup(ctx context.Context, mfaToken string) (Enrollment, error) {
	var out Enrollment
	err := s.adminTx(ctx, mfaToken, func(tx pgx.Tx, a adminSecrets, enroll bool) (error, error) {
		if !enroll {
			return errMFAToken(), nil
		}
		if a.enabledAt != nil {
			return nil, apperr.Conflict("mfa_already_enabled", "Two-factor sign-in is already on. Sign in with a code.")
		}
		secret, err := newTOTPSecret()
		if err != nil {
			return nil, err
		}
		sealed, err := s.Keys.Seal(secret, totpAAD("platform.admins", a.id))
		if err != nil {
			return nil, err
		}
		codes, err := newRecoveryCodes()
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE platform.admins SET totp_secret = $2, totp_enabled_at = NULL, totp_last_step = 0, recovery_codes_hash = $3
			WHERE id = $1`, a.id, sealed, hashRecoveryCodes(a.id, codes)); err != nil {
			return nil, err
		}
		issuerName := s.MFAIssuer + " (platform)"
		out = Enrollment{Secret: b32.EncodeToString(secret), OTPAuthURI: otpauthURI(issuerName, a.email, secret), Issuer: issuerName,
			Account: a.email, Digits: totpDigits, Period: totpStep, RecoveryCodes: codes}
		return nil, nil
	})
	return out, err
}

// PlatformVerify completes an operator sign-in with a TOTP code or a recovery code.
func (s *Service) PlatformVerify(ctx context.Context, mfaToken, code string) (PlatformTokens, error) {
	var out PlatformTokens
	err := s.adminTx(ctx, mfaToken, func(tx pgx.Tx, a adminSecrets, enroll bool) (error, error) {
		completing := a.enabledAt == nil
		if completing && (!enroll || a.sealed == nil) {
			return errMFAToken(), nil
		}
		if a.lockedUntil != nil && a.lockedUntil.After(s.Now()) {
			return errLoginCode(), adminHistory(ctx, tx, a.id, a.email, false, "locked")
		}
		ok, method := false, "totp"
		if isTOTPCode(code) && a.sealed != nil {
			aad := totpAAD("platform.admins", a.id)
			secret, reseal, err := s.openSecret(*a.sealed, aad)
			if err != nil {
				return nil, err
			}
			var step int64
			if step, ok = verifyTOTP(secret, code, s.Now(), a.lastStep); ok {
				if reseal == "" {
					reseal = *a.sealed
				}
				if _, err := tx.Exec(ctx, `UPDATE platform.admins SET totp_last_step = $2, totp_secret = $3 WHERE id = $1`, a.id, step, reseal); err != nil {
					return nil, err
				}
			}
		} else if !completing && normaliseRecoveryCode(code) != "" {
			method = "recovery_code"
			tag, err := tx.Exec(ctx, `
				UPDATE platform.admins SET recovery_codes_hash = array_remove(recovery_codes_hash, $2)
				WHERE id = $1 AND $2 = ANY(recovery_codes_hash)`, a.id, hashRecoveryCode(a.id, code))
			if err != nil {
				return nil, err
			}
			ok = tag.RowsAffected() == 1
		}
		if !ok {
			if err := s.adminFailure(ctx, tx, a.id); err != nil {
				return nil, err
			}
			return errLoginCode(), adminHistory(ctx, tx, a.id, a.email, false, "wrong_mfa_code")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE platform.admins SET totp_enabled_at = coalesce(totp_enabled_at, now()), login_failed_count = 0,
			       login_locked_until = NULL, last_login_at = now()
			WHERE id = $1`, a.id); err != nil {
			return nil, err
		}
		reason := ""
		if method == "recovery_code" {
			reason = method
		}
		if err := adminHistory(ctx, tx, a.id, a.email, true, reason); err != nil {
			return nil, err
		}
		var err error
		out, err = s.issuePlatform(a.id)
		return nil, err
	})
	return out, err
}
