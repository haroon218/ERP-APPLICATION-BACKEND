package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

const (
	issuer = "erp"
	// Account lockout: after maxLoginFailures wrong passwords in a row the account is locked for lockoutFor.
	maxLoginFailures = 10
	lockoutFor       = 15 * time.Minute
	// authzTTL is how long a user's effective permissions are cached.
	authzTTL = 30 * time.Second
	// mfaTokenTTL is how long a login may wait for its second factor.
	mfaTokenTTL = 5 * time.Minute
)

// Authentication methods recorded in the amr claim (RFC 8176).
const (
	AMRPassword = "pwd"
	AMROTP      = "otp"
)

// Service issues and verifies tokens.
type Service struct {
	Pool       *pgxpool.Pool
	Secret     []byte
	AccessTTL  time.Duration
	RefreshTTL time.Duration
	Cache      cache.Cache
	Now        func() time.Time
	// Keys encrypt TOTP secrets at rest (ERP_MFA_KEYS).
	Keys *Keyring
	// MFAIssuer is the name authenticator apps show next to the code.
	MFAIssuer string
}

// NewService returns a Service. secret must be at least 32 bytes.
func NewService(pool *pgxpool.Pool, secret []byte, accessTTL, refreshTTL time.Duration, c cache.Cache) (*Service, error) {
	if len(secret) < 32 {
		return nil, errors.New("auth: JWT secret must be at least 32 bytes")
	}
	if c == nil {
		c = cache.NewMemory(0)
	}
	keys, err := KeyringFromEnv(secret)
	if err != nil {
		return nil, err
	}
	return &Service{Pool: pool, Secret: secret, AccessTTL: accessTTL, RefreshTTL: refreshTTL, Cache: c, Now: time.Now,
		Keys: keys, MFAIssuer: "ERP"}, nil
}

// Tokens is what a successful login or refresh returns.
type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
}

type accessClaims struct {
	TenantID string `json:"tid"`
	// SessionID is the refresh-token family the token belongs to.
	SessionID string `json:"sid,omitempty"`
	// AMR lists how the user authenticated: "pwd", plus "otp" after a second factor.
	AMR []string `json:"amr,omitempty"`
	jwt.RegisteredClaims
}

// Session describes how the caller of a request signed in.
type Session struct {
	ID  uuid.UUID // refresh-token family; uuid.Nil for tokens issued before sessions were recorded
	AMR []string
	// APIKey is set when the request authenticated with an API key instead of a sign-in.
	APIKey *APIKeyCaller
}

// HasOTP reports whether the session passed a second factor.
func (s Session) HasOTP() bool {
	for _, m := range s.AMR {
		if m == AMROTP {
			return true
		}
	}
	return false
}

func errInvalidCredentials() error {
	return apperr.Unauthorized("The company, email or password is not correct.")
}

func errInvalidToken() error {
	return apperr.Unauthorized("The session is not valid or has expired. Sign in again.")
}

func (s *Service) issueAccess(tenantID, userID, sessionID uuid.UUID, amr []string) (string, error) {
	now := s.Now()
	claims := accessClaims{
		TenantID: tenantID.String(),
		AMR:      amr,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.AccessTTL)),
			ID:        ids.New().String(),
		},
	}
	if sessionID != uuid.Nil {
		claims.SessionID = sessionID.String()
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.Secret)
}

// IssueOperatorAccess issues an access token for the account's system user, through which the
// platform operator manages the account (ADR-0032). It has no refresh token: the console asks for a
// new one with the operator's platform token, which passed a second factor.
func (s *Service) IssueOperatorAccess(tenantID, systemUserID uuid.UUID) (token string, expiresIn int, err error) {
	token, err = s.issueAccess(tenantID, systemUserID, uuid.Nil, []string{AMRPassword, AMROTP})
	return token, int(s.AccessTTL.Seconds()), err
}

// ParseAccess verifies an access token and returns the tenant and user it names.
func (s *Service) ParseAccess(token string) (tenantID, userID uuid.UUID, err error) {
	tenantID, userID, _, err = s.parseAccess(token)
	return tenantID, userID, err
}

func (s *Service) parseAccess(token string) (tenantID, userID uuid.UUID, sess Session, err error) {
	var claims accessClaims
	_, err = jwt.ParseWithClaims(token, &claims, func(*jwt.Token) (any, error) { return s.Secret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(issuer), jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(s.Now))
	if err != nil || len(claims.Audience) > 0 { // MFA and platform tokens carry an audience; access tokens do not
		return uuid.Nil, uuid.Nil, Session{}, errInvalidToken()
	}
	tenantID, err1 := uuid.Parse(claims.TenantID)
	userID, err2 := uuid.Parse(claims.Subject)
	if err1 != nil || err2 != nil {
		return uuid.Nil, uuid.Nil, Session{}, errInvalidToken()
	}
	sess.AMR = claims.AMR
	if claims.SessionID != "" {
		if sess.ID, err = uuid.Parse(claims.SessionID); err != nil {
			return uuid.Nil, uuid.Nil, Session{}, errInvalidToken()
		}
	}
	return tenantID, userID, sess, nil
}

// newRefresh creates a refresh token row. The raw token is "<tenant id>.<random>" so that the
// tenant is known before the row is looked up under Row-Level Security.
func (s *Service) newRefresh(ctx context.Context, tx pgx.Tx, tenantID, userID, familyID uuid.UUID, amr []string) (raw string, id uuid.UUID, err error) {
	secret, err := randomToken(32)
	if err != nil {
		return "", uuid.Nil, err
	}
	raw = tenantID.String() + "." + secret
	id = ids.New()
	info := audit.RequestInfoFrom(ctx)
	_, err = tx.Exec(ctx, `
		INSERT INTO core.refresh_tokens (id, tenant_id, user_id, token_hash, family_id, expires_at, ip, user_agent, amr)
		VALUES ($1, $2, $3, $4, $5, $6, nullif($7, ''), nullif($8, ''), $9)`,
		id, tenantID, userID, hashToken(raw), familyID, s.Now().Add(s.RefreshTTL), info.IP, info.UserAgent, amr)
	return raw, id, err
}

func (s *Service) tokens(access, refresh string) Tokens {
	return Tokens{AccessToken: access, RefreshToken: refresh, TokenType: "Bearer", ExpiresIn: int(s.AccessTTL.Seconds())}
}

// startSession creates a refresh-token family and the first token pair of a successful sign-in.
func (s *Service) startSession(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID, amr []string) (Tokens, error) {
	family := ids.New()
	refresh, _, err := s.newRefresh(ctx, tx, tenantID, userID, family, amr)
	if err != nil {
		return Tokens{}, err
	}
	access, err := s.issueAccess(tenantID, userID, family, amr)
	if err != nil {
		return Tokens{}, err
	}
	return s.tokens(access, refresh), nil
}

// LoginResult is the answer to a password sign-in: either tokens, or a request for the second
// factor (mfa_required) with a short-lived MFA token to send to POST /auth/mfa/verify.
type LoginResult struct {
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	ExpiresIn    int    `json:"expires_in,omitempty"`

	MFARequired bool   `json:"mfa_required"`
	MFAToken    string `json:"mfa_token,omitempty"`
	// MFAExpiresIn is the lifetime of the MFA token in seconds.
	MFAExpiresIn int `json:"mfa_expires_in,omitempty"`
	// EnrollmentRequired means two-factor sign-in is enforced for this user but not yet set up:
	// call POST /auth/mfa/setup with the MFA token, then verify with a code from the new authenticator.
	EnrollmentRequired bool `json:"enrollment_required,omitempty"`
	// Methods are the second factors accepted: "totp", and "recovery_code" once enrolled.
	Methods []string `json:"methods,omitempty"`
}

func loginTokens(t Tokens) LoginResult {
	return LoginResult{AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, TokenType: t.TokenType, ExpiresIn: t.ExpiresIn}
}

// Login checks tenant slug, email and password. Every attempt against a known tenant is written to
// audit.login_history. Failures all return the same 401 so callers cannot tell which part was wrong.
//
// When the user has two-factor sign-in, or it is enforced for them (tenant-wide or by one of their
// roles), no session is started: the result has mfa_required and an MFA token for the second step.
// The failure counter is not reset until the second factor passes, so a known password does not
// buy unlimited guesses at the code.
func (s *Service) Login(ctx context.Context, tenantSlug, email, password string) (LoginResult, error) {
	tenantSlug = strings.ToLower(strings.TrimSpace(tenantSlug))
	email = strings.ToLower(strings.TrimSpace(email))
	if tenantSlug == "" || email == "" || password == "" {
		return LoginResult{}, errInvalidCredentials()
	}
	var tenantID uuid.UUID
	var status string
	err := s.Pool.QueryRow(ctx, `SELECT id, status FROM platform.tenants WHERE slug = $1`, tenantSlug).Scan(&tenantID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		_, _ = VerifyPassword(dummyHash, password)
		return LoginResult{}, errInvalidCredentials()
	}
	if err != nil {
		return LoginResult{}, err
	}

	var out LoginResult
	var failure string
	var suspended bool
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID})
	err = tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		info := audit.RequestInfoFrom(ctx)
		var userID uuid.UUID
		var hash string
		var active bool
		var lockedUntil *time.Time
		err := tx.QueryRow(ctx, `
			SELECT u.id, u.password_hash, u.is_active, m.login_locked_until
			FROM core.users u LEFT JOIN core.user_mfa m ON m.user_id = u.id
			WHERE u.email = $1 AND u.deleted_at IS NULL AND NOT u.is_system
			FOR UPDATE OF u`, email).Scan(&userID, &hash, &active, &lockedUntil)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			_, _ = VerifyPassword(dummyHash, password)
			failure = "unknown_user"
		case err != nil:
			return err
		case status != "active" && status != "trial":
			failure = "tenant_" + status
			// The right password learns why (S2): a suspended account, not wrong credentials.
			if ok, _ := VerifyPassword(hash, password); ok && status == "suspended" {
				suspended = true
			}
		case !active:
			failure = "inactive_user"
		case lockedUntil != nil && lockedUntil.After(s.Now()):
			failure = "locked"
		default:
			ok, verr := VerifyPassword(hash, password)
			if verr != nil {
				return verr
			}
			if !ok {
				failure = "wrong_password"
				if _, err := tx.Exec(ctx, `
					INSERT INTO core.user_mfa AS m (user_id, tenant_id, login_failed_count) VALUES ($1, $2, 1)
					ON CONFLICT (user_id) DO UPDATE SET
					  login_failed_count = m.login_failed_count + 1,
					  login_locked_until = CASE WHEN m.login_failed_count + 1 >= $3 THEN $4::timestamptz ELSE m.login_locked_until END`,
					userID, tenantID, maxLoginFailures, s.Now().Add(lockoutFor)); err != nil {
					return err
				}
			}
		}
		var uid *uuid.UUID
		if userID != uuid.Nil {
			uid = &userID
		}
		var enabled, enforced bool
		if failure == "" {
			if enabled, enforced, err = mfaState(ctx, tx, tenantID, userID); err != nil {
				return err
			}
		}
		reason := failure
		if failure == "" && (enabled || enforced) {
			reason = "mfa_pending"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO audit.login_history (id, tenant_id, user_id, email, ip, user_agent, success, reason)
			VALUES ($1, $2, $3, $4, nullif($5, ''), nullif($6, ''), $7, nullif($8, ''))`,
			ids.New(), tenantID, uid, email, info.IP, info.UserAgent, reason == "", reason); err != nil {
			return err
		}
		if failure != "" {
			return nil // commit the history row and the failure counter
		}
		if enabled || enforced {
			tok, err := s.issueMFA(audMFATenant, tenantID, userID, !enabled)
			if err != nil {
				return err
			}
			out = LoginResult{MFARequired: true, MFAToken: tok, MFAExpiresIn: int(mfaTokenTTL.Seconds()), EnrollmentRequired: !enabled,
				Methods: []string{"totp"}}
			if enabled {
				out.Methods = append(out.Methods, "recovery_code")
			}
			return nil
		}
		t, err := s.completeLogin(ctx, tx, tenantID, userID, []string{AMRPassword})
		out = loginTokens(t)
		return err
	})
	if err != nil {
		return LoginResult{}, err
	}
	if failure != "" {
		if suspended {
			return LoginResult{}, ErrSuspended()
		}
		return LoginResult{}, errInvalidCredentials()
	}
	return out, nil
}

// completeLogin clears the failure counter and starts the session.
func (s *Service) completeLogin(ctx context.Context, tx pgx.Tx, tenantID, userID uuid.UUID, amr []string) (Tokens, error) {
	if _, err := tx.Exec(ctx, `UPDATE core.users SET last_login_at = now() WHERE id = $1`, userID); err != nil {
		return Tokens{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET login_failed_count = 0, login_locked_until = NULL WHERE user_id = $1`, userID); err != nil {
		return Tokens{}, err
	}
	return s.startSession(ctx, tx, tenantID, userID, amr)
}

func splitRefresh(raw string) (uuid.UUID, bool) {
	i := strings.IndexByte(raw, '.')
	if i <= 0 || i == len(raw)-1 || len(raw) > 200 {
		return uuid.Nil, false
	}
	tenantID, err := uuid.Parse(raw[:i])
	return tenantID, err == nil
}

// Refresh exchanges a refresh token for a new pair and revokes the old token (rotation).
// Presenting a token that was already rotated means it was stolen or replayed: the whole token
// family is revoked and every session started from that login must sign in again.
func (s *Service) Refresh(ctx context.Context, raw string) (Tokens, error) {
	tenantID, ok := splitRefresh(raw)
	if !ok {
		return Tokens{}, errInvalidToken()
	}
	var out Tokens
	rejected := false
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID})
	err := tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var id, userID, familyID uuid.UUID
		var expiresAt time.Time
		var revokedAt *time.Time
		var active bool
		var amr []string
		err := tx.QueryRow(ctx, `
			SELECT t.id, t.user_id, t.family_id, t.expires_at, t.revoked_at, u.is_active AND u.deleted_at IS NULL, t.amr
			FROM core.refresh_tokens t JOIN core.users u ON u.id = t.user_id
			WHERE t.token_hash = $1
			FOR UPDATE OF t`, hashToken(raw)).Scan(&id, &userID, &familyID, &expiresAt, &revokedAt, &active, &amr)
		if errors.Is(err, pgx.ErrNoRows) {
			rejected = true
			return nil
		}
		if err != nil {
			return err
		}
		if revokedAt != nil { // reuse of a rotated token
			rejected = true
			if _, err := tx.Exec(ctx, `UPDATE core.refresh_tokens SET revoked_at = now() WHERE family_id = $1 AND revoked_at IS NULL`, familyID); err != nil {
				return err
			}
			return audit.Write(tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID, UserID: userID}), tx,
				"core.refresh_token", id, audit.ActionOverride, nil, map[string]any{"event": "refresh_token_reuse", "family_id": familyID})
		}
		if !expiresAt.After(s.Now()) || !active {
			rejected = true
			return nil
		}
		newRaw, newID, err := s.newRefresh(ctx, tx, tenantID, userID, familyID, amr)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.refresh_tokens SET revoked_at = now(), replaced_by = $2 WHERE id = $1`, id, newID); err != nil {
			return err
		}
		access, err := s.issueAccess(tenantID, userID, familyID, amr)
		if err != nil {
			return err
		}
		out = s.tokens(access, newRaw)
		return nil
	})
	if err != nil {
		return Tokens{}, err
	}
	if rejected {
		return Tokens{}, errInvalidToken()
	}
	return out, nil
}

// Logout revokes the token family of the given refresh token. It never fails for an unknown token.
func (s *Service) Logout(ctx context.Context, raw string) error {
	tenantID, ok := splitRefresh(raw)
	if !ok {
		return nil
	}
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID})
	return tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE core.refresh_tokens SET revoked_at = now()
			WHERE revoked_at IS NULL AND family_id = (SELECT family_id FROM core.refresh_tokens WHERE token_hash = $1)`, hashToken(raw))
		return err
	})
}

// RevokeUserSessions revokes every refresh token of a user (password change, deactivation).
func RevokeUserSessions(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	_, err := tx.Exec(ctx, `UPDATE core.refresh_tokens SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, userID)
	return err
}

// ChangePassword replaces the signed-in user's password; it needs the current one. Wrong passwords
// count as failed sign-ins (the account locks after too many). Every other session of the user ends;
// the one that made the change goes on.
func (s *Service) ChangePassword(ctx context.Context, current, password string) error {
	if err := ValidatePassword(password); err != nil {
		return err
	}
	if current == password {
		e := apperr.Validation("same_password", "The new password must be different from the current one.")
		e.Fields = map[string]string{"password": "same as the current password"}
		return e
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	return s.withUser(ctx, func(ctx context.Context, tx pgx.Tx, id tenancy.Identity, u userSecrets) (error, error) {
		if id.Operator {
			return nil, apperr.Forbidden("operator_account", "This is the platform operator's access to the account; it has no password of its own.")
		}
		if u.locked(s.Now()) {
			return errLocked(), nil
		}
		var pwHash string
		if err := tx.QueryRow(ctx, `SELECT password_hash FROM core.users WHERE id = $1`, id.UserID).Scan(&pwHash); err != nil {
			return nil, err
		}
		ok, err := VerifyPassword(pwHash, current)
		if err != nil {
			return nil, err
		}
		if !ok {
			e := apperr.Validation("invalid_password", "The current password is not correct.")
			e.Fields = map[string]string{"current_password": "not correct"}
			return e, s.recordLoginFailure(ctx, tx, id.TenantID, id.UserID)
		}
		if _, err := tx.Exec(ctx, `UPDATE core.users SET password_hash = $2, updated_at = now(), updated_by = $1, version = version + 1 WHERE id = $1`,
			id.UserID, hash); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET login_failed_count = 0, login_locked_until = NULL WHERE user_id = $1`, id.UserID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.refresh_tokens SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL AND family_id <> $2`,
			id.UserID, SessionFrom(ctx).ID); err != nil {
			return nil, err
		}
		return nil, audit.Write(ctx, tx, "core.user", id.UserID, audit.ActionUpdate, nil, map[string]any{"event": "password_changed"})
	})
}

// Scope is the set of branches and warehouses a user may act on in the active company (doc 15 §4).
type Scope struct {
	AllBranches   bool        `json:"all_branches"`
	BranchIDs     []uuid.UUID `json:"branch_ids,omitempty"`
	AllWarehouses bool        `json:"all_warehouses"`
	WarehouseIDs  []uuid.UUID `json:"warehouse_ids,omitempty"`
}

// InBranch reports whether a branch is inside the scope.
func (s Scope) InBranch(id uuid.UUID) bool {
	if s.AllBranches {
		return true
	}
	for _, b := range s.BranchIDs {
		if b == id {
			return true
		}
	}
	return false
}

// InWarehouse reports whether a warehouse is inside the scope.
func (s Scope) InWarehouse(id uuid.UUID) bool {
	if s.AllWarehouses {
		return true
	}
	for _, w := range s.WarehouseIDs {
		if w == id {
			return true
		}
	}
	return false
}

// Authz is the result of resolving a user's roles for a company.
type Authz struct {
	Active    bool
	HasAccess bool // the user has at least one role row that applies to the company
	// Permissions is what the user may do in the company: the roles' permissions without
	// platform-only ones and without those of modules switched off for the company (ADR-0032).
	// A false entry denies a permission even to "*"; check with Can.
	Permissions map[string]bool
	// Granted is the roles' permissions before the module switches (for handing out roles).
	Granted map[string]bool
	// ModulesOff are the module keys switched off for the company (settings.modules), sorted.
	ModulesOff []string
	Scope      Scope
	CompanyIDs []uuid.UUID // companies the user has a role in; empty with AllCompanies
	AllCompany bool        // the user has a tenant-wide role row
	// Operator is the account's system user, through which the platform operator manages the
	// account (ADR-0032): every company, every permission.
	Operator bool
	// Suspended: the account is suspended or cancelled (S2, ADR-0045); only the operator may work in it.
	Suspended bool
}

// ErrSuspended is the answer to a user of a suspended account.
func ErrSuspended() error {
	return apperr.Forbidden("account_suspended", "This company account is suspended. Contact your provider.")
}

// Can reports whether the resolved permissions allow perm.
func (a Authz) Can(perm string) bool { return tenancy.Allows(a.Permissions, perm) }

func authzKey(tenantID, userID, companyID uuid.UUID) string {
	return fmt.Sprintf("authz:%s:%s:%s", tenantID, userID, companyID)
}

// InvalidateUser drops the cached permissions of one user (call after role assignments change).
func (s *Service) InvalidateUser(tenantID, userID uuid.UUID) {
	s.Cache.DeletePrefix(fmt.Sprintf("authz:%s:%s:", tenantID, userID))
}

// InvalidateTenant drops the cached permissions of every user of a tenant (call after a role
// changes, or after the platform switches a module of one of its companies on or off).
func (s *Service) InvalidateTenant(tenantID uuid.UUID) {
	s.Cache.DeletePrefix(fmt.Sprintf("authz:%s:", tenantID))
}

// Resolve loads the user's effective permissions and scope. companyID uuid.Nil means "no active
// company": the permissions are the union over all the user's roles, for tenant-level endpoints,
// and no module switch applies. With a company, the permissions of modules switched off in its
// settings are taken away (ADR-0032). Platform-only permissions are never included.
func (s *Service) Resolve(ctx context.Context, tenantID, userID, companyID uuid.UUID) (Authz, error) {
	key := authzKey(tenantID, userID, companyID)
	if v, ok := s.Cache.Get(key); ok {
		return v.(Authz), nil
	}
	az := Authz{Permissions: map[string]bool{}}
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID, UserID: userID})
	err := tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT status NOT IN ('active', 'trial') FROM platform.tenants WHERE id = $1`, tenantID).Scan(&az.Suspended); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT is_active AND deleted_at IS NULL, is_system FROM core.users WHERE id = $1`, userID).
			Scan(&az.Active, &az.Operator)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if az.Operator {
			// The operator's system user has no role rows: it reaches every company and branch.
			az.AllCompany, az.HasAccess = true, true
			az.Scope.AllBranches, az.Scope.AllWarehouses = true, true
		}
		rows, err := tx.Query(ctx, `
			SELECT ur.company_id, ur.branch_id, ur.warehouse_id, rp.permission
			FROM core.user_roles ur
			LEFT JOIN core.role_permissions rp ON rp.role_id = ur.role_id
			WHERE ur.user_id = $1`, userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		companies := map[uuid.UUID]bool{}
		branches := map[uuid.UUID]bool{}
		warehouses := map[uuid.UUID]bool{}
		wholeBranches := map[uuid.UUID]bool{} // branch-only rows: every warehouse of the branch
		for rows.Next() {
			var cID, bID, wID *uuid.UUID
			var perm *string
			if err := rows.Scan(&cID, &bID, &wID, &perm); err != nil {
				return err
			}
			if cID == nil {
				az.AllCompany = true
			} else {
				companies[*cID] = true
			}
			if companyID != uuid.Nil && cID != nil && *cID != companyID {
				continue // the role row is for another company
			}
			az.HasAccess = true
			if perm != nil {
				az.Permissions[*perm] = true
			}
			switch {
			case bID == nil && wID == nil:
				az.Scope.AllBranches, az.Scope.AllWarehouses = true, true
			case wID != nil:
				warehouses[*wID] = true
				if bID != nil {
					branches[*bID] = true
				}
			default:
				branches[*bID] = true
				wholeBranches[*bID] = true
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		// A tenant-wide role covers every company of the tenant, but only companies that exist:
		// an id from another tenant is invisible under RLS and must not be accepted. The same read
		// brings the company's module switches.
		if companyID != uuid.Nil && az.HasAccess {
			var modules []byte
			err := tx.QueryRow(ctx, `SELECT settings->'modules' FROM core.companies WHERE id = $1 AND deleted_at IS NULL`, companyID).Scan(&modules)
			if errors.Is(err, pgx.ErrNoRows) {
				az.HasAccess = false
				az.Permissions = map[string]bool{}
				az.Granted = map[string]bool{}
				az.Scope = Scope{}
				return nil
			}
			if err != nil {
				return err
			}
			az.ModulesOff = ModulesOff(modules)
		}
		az.Permissions, az.Granted = effectivePermissions(az.Permissions, az.ModulesOff, az.Operator)
		for id := range companies {
			az.CompanyIDs = append(az.CompanyIDs, id)
		}
		for id := range branches {
			az.Scope.BranchIDs = append(az.Scope.BranchIDs, id)
		}
		// A branch-only role row implies the warehouses of that branch. A row that names a warehouse
		// (with its branch) gives that warehouse only, not its siblings.
		var expand []uuid.UUID
		for id := range wholeBranches {
			expand = append(expand, id)
		}
		if !az.Scope.AllWarehouses && len(expand) > 0 {
			wrows, err := tx.Query(ctx, `SELECT id FROM core.warehouses WHERE branch_id = ANY($1) AND deleted_at IS NULL`, expand)
			if err != nil {
				return err
			}
			ws, err := pgx.CollectRows(wrows, pgx.RowTo[uuid.UUID])
			if err != nil {
				return err
			}
			for _, id := range ws {
				warehouses[id] = true
			}
		}
		for id := range warehouses {
			az.Scope.WarehouseIDs = append(az.Scope.WarehouseIDs, id)
		}
		return nil
	})
	if err != nil {
		return Authz{}, err
	}
	s.Cache.Set(key, az, authzTTL)
	return az, nil
}
