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
)

// Service issues and verifies tokens.
type Service struct {
	Pool       *pgxpool.Pool
	Secret     []byte
	AccessTTL  time.Duration
	RefreshTTL time.Duration
	Cache      cache.Cache
	Now        func() time.Time
}

// NewService returns a Service. secret must be at least 32 bytes.
func NewService(pool *pgxpool.Pool, secret []byte, accessTTL, refreshTTL time.Duration, c cache.Cache) (*Service, error) {
	if len(secret) < 32 {
		return nil, errors.New("auth: JWT secret must be at least 32 bytes")
	}
	if c == nil {
		c = cache.NewMemory(0)
	}
	return &Service{Pool: pool, Secret: secret, AccessTTL: accessTTL, RefreshTTL: refreshTTL, Cache: c, Now: time.Now}, nil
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
	jwt.RegisteredClaims
}

func errInvalidCredentials() error {
	return apperr.Unauthorized("The company, email or password is not correct.")
}

func errInvalidToken() error {
	return apperr.Unauthorized("The session is not valid or has expired. Sign in again.")
}

func (s *Service) issueAccess(tenantID, userID uuid.UUID) (string, error) {
	now := s.Now()
	claims := accessClaims{
		TenantID: tenantID.String(),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.AccessTTL)),
			ID:        ids.New().String(),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.Secret)
}

// ParseAccess verifies an access token and returns the tenant and user it names.
func (s *Service) ParseAccess(token string) (tenantID, userID uuid.UUID, err error) {
	var claims accessClaims
	_, err = jwt.ParseWithClaims(token, &claims, func(*jwt.Token) (any, error) { return s.Secret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(issuer), jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(s.Now))
	if err != nil {
		return uuid.Nil, uuid.Nil, errInvalidToken()
	}
	tenantID, err1 := uuid.Parse(claims.TenantID)
	userID, err2 := uuid.Parse(claims.Subject)
	if err1 != nil || err2 != nil {
		return uuid.Nil, uuid.Nil, errInvalidToken()
	}
	return tenantID, userID, nil
}

// newRefresh creates a refresh token row. The raw token is "<tenant id>.<random>" so that the
// tenant is known before the row is looked up under Row-Level Security.
func (s *Service) newRefresh(ctx context.Context, tx pgx.Tx, tenantID, userID, familyID uuid.UUID) (raw string, id uuid.UUID, err error) {
	secret, err := randomToken(32)
	if err != nil {
		return "", uuid.Nil, err
	}
	raw = tenantID.String() + "." + secret
	id = ids.New()
	info := audit.RequestInfoFrom(ctx)
	_, err = tx.Exec(ctx, `
		INSERT INTO core.refresh_tokens (id, tenant_id, user_id, token_hash, family_id, expires_at, ip, user_agent)
		VALUES ($1, $2, $3, $4, $5, $6, nullif($7, ''), nullif($8, ''))`,
		id, tenantID, userID, hashToken(raw), familyID, s.Now().Add(s.RefreshTTL), info.IP, info.UserAgent)
	return raw, id, err
}

func (s *Service) tokens(access, refresh string) Tokens {
	return Tokens{AccessToken: access, RefreshToken: refresh, TokenType: "Bearer", ExpiresIn: int(s.AccessTTL.Seconds())}
}

// Login checks tenant slug, email and password. Every attempt against a known tenant is written to
// audit.login_history. Failures all return the same 401 so callers cannot tell which part was wrong.
func (s *Service) Login(ctx context.Context, tenantSlug, email, password string) (Tokens, error) {
	tenantSlug = strings.ToLower(strings.TrimSpace(tenantSlug))
	email = strings.ToLower(strings.TrimSpace(email))
	if tenantSlug == "" || email == "" || password == "" {
		return Tokens{}, errInvalidCredentials()
	}
	var tenantID uuid.UUID
	var status string
	err := s.Pool.QueryRow(ctx, `SELECT id, status FROM platform.tenants WHERE slug = $1`, tenantSlug).Scan(&tenantID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		_, _ = VerifyPassword(dummyHash, password)
		return Tokens{}, errInvalidCredentials()
	}
	if err != nil {
		return Tokens{}, err
	}

	var out Tokens
	var failure string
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
			WHERE u.email = $1 AND u.deleted_at IS NULL
			FOR UPDATE OF u`, email).Scan(&userID, &hash, &active, &lockedUntil)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			_, _ = VerifyPassword(dummyHash, password)
			failure = "unknown_user"
		case err != nil:
			return err
		case status != "active" && status != "trial":
			failure = "tenant_" + status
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
		if _, err := tx.Exec(ctx, `
			INSERT INTO audit.login_history (id, tenant_id, user_id, email, ip, user_agent, success, reason)
			VALUES ($1, $2, $3, $4, nullif($5, ''), nullif($6, ''), $7, nullif($8, ''))`,
			ids.New(), tenantID, uid, email, info.IP, info.UserAgent, failure == "", failure); err != nil {
			return err
		}
		if failure != "" {
			return nil // commit the history row and the failure counter
		}
		if _, err := tx.Exec(ctx, `UPDATE core.users SET last_login_at = now() WHERE id = $1`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.user_mfa SET login_failed_count = 0, login_locked_until = NULL WHERE user_id = $1`, userID); err != nil {
			return err
		}
		refresh, _, err := s.newRefresh(ctx, tx, tenantID, userID, ids.New())
		if err != nil {
			return err
		}
		access, err := s.issueAccess(tenantID, userID)
		if err != nil {
			return err
		}
		out = s.tokens(access, refresh)
		return nil
	})
	if err != nil {
		return Tokens{}, err
	}
	if failure != "" {
		return Tokens{}, errInvalidCredentials()
	}
	return out, nil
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
		err := tx.QueryRow(ctx, `
			SELECT t.id, t.user_id, t.family_id, t.expires_at, t.revoked_at, u.is_active AND u.deleted_at IS NULL
			FROM core.refresh_tokens t JOIN core.users u ON u.id = t.user_id
			WHERE t.token_hash = $1
			FOR UPDATE OF t`, hashToken(raw)).Scan(&id, &userID, &familyID, &expiresAt, &revokedAt, &active)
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
		newRaw, newID, err := s.newRefresh(ctx, tx, tenantID, userID, familyID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.refresh_tokens SET revoked_at = now(), replaced_by = $2 WHERE id = $1`, id, newID); err != nil {
			return err
		}
		access, err := s.issueAccess(tenantID, userID)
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
	Active      bool
	HasAccess   bool // the user has at least one role row that applies to the company
	Permissions map[string]bool
	Scope       Scope
	CompanyIDs  []uuid.UUID // companies the user has a role in; empty with AllCompanies
	AllCompany  bool        // the user has a tenant-wide role row
}

func authzKey(tenantID, userID, companyID uuid.UUID) string {
	return fmt.Sprintf("authz:%s:%s:%s", tenantID, userID, companyID)
}

// InvalidateUser drops the cached permissions of one user (call after role assignments change).
func (s *Service) InvalidateUser(tenantID, userID uuid.UUID) {
	s.Cache.DeletePrefix(fmt.Sprintf("authz:%s:%s:", tenantID, userID))
}

// InvalidateTenant drops the cached permissions of every user of a tenant (call after a role changes).
func (s *Service) InvalidateTenant(tenantID uuid.UUID) {
	s.Cache.DeletePrefix(fmt.Sprintf("authz:%s:", tenantID))
}

// Resolve loads the user's effective permissions and scope. companyID uuid.Nil means "no active
// company": the permissions are the union over all the user's roles, for tenant-level endpoints.
func (s *Service) Resolve(ctx context.Context, tenantID, userID, companyID uuid.UUID) (Authz, error) {
	key := authzKey(tenantID, userID, companyID)
	if v, ok := s.Cache.Get(key); ok {
		return v.(Authz), nil
	}
	az := Authz{Permissions: map[string]bool{}}
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID, UserID: userID})
	err := tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT is_active AND deleted_at IS NULL FROM core.users WHERE id = $1`, userID).Scan(&az.Active)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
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
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		// A tenant-wide role covers every company of the tenant, but only companies that exist:
		// an id from another tenant is invisible under RLS and must not be accepted.
		if companyID != uuid.Nil && az.HasAccess {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.companies WHERE id = $1 AND deleted_at IS NULL)`, companyID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				az.HasAccess = false
				az.Permissions = map[string]bool{}
				az.Scope = Scope{}
				return nil
			}
		}
		for id := range companies {
			az.CompanyIDs = append(az.CompanyIDs, id)
		}
		for id := range branches {
			az.Scope.BranchIDs = append(az.Scope.BranchIDs, id)
		}
		// A branch scope implies the warehouses of that branch.
		if !az.Scope.AllWarehouses && len(az.Scope.BranchIDs) > 0 {
			wrows, err := tx.Query(ctx, `SELECT id FROM core.warehouses WHERE branch_id = ANY($1) AND deleted_at IS NULL`, az.Scope.BranchIDs)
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
