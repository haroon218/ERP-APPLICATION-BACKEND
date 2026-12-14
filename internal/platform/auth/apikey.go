package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// API keys (docs/15 §1, docs/16 §9, ADR-0028).
//
// A key looks like erp_live_<prefix>_<secret>: a 12-character public prefix that finds the row and
// names the key in lists, and a 48-character secret. Only the SHA-256 of the whole key is stored
// (the key has 240 random bits, so a slow hash adds nothing). A key is sent like a token:
// "Authorization: Bearer erp_live_…". It belongs to one company and acts as the user who created it,
// with the permissions that are both in its scopes and still held by that user, so a key never
// outranks its owner and loses its power when the owner does.
const (
	APIKeyPrefix   = "erp_live_"
	apiKeyIDLen    = 12
	apiKeySecretLn = 48
	apiKeyCacheTTL = 15 * time.Second
	// apiKeyTouchEvery limits how often last_used_at is written for one key.
	apiKeyTouchEvery = time.Minute
)

var keyEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// IsAPIKey reports whether a bearer credential is an API key rather than an access token.
func IsAPIKey(credential string) bool { return strings.HasPrefix(credential, APIKeyPrefix) }

// NewAPIKey returns a new raw key (shown to the user once), its prefix and the hash to store.
func NewAPIKey() (raw, prefix string, hash []byte, err error) {
	b := make([]byte, 40) // 8 bytes of prefix material, 30 of secret, rest unused
	if _, err := rand.Read(b); err != nil {
		return "", "", nil, err
	}
	prefix = keyEncoding.EncodeToString(b[:8])[:apiKeyIDLen]
	secret := keyEncoding.EncodeToString(b[8:38])[:apiKeySecretLn]
	raw = APIKeyPrefix + prefix + "_" + secret
	sum := sha256.Sum256([]byte(raw))
	return raw, prefix, sum[:], nil
}

// apiKeyPrefixOf returns the prefix of a well-formed key.
func apiKeyPrefixOf(raw string) (string, bool) {
	rest, ok := strings.CutPrefix(raw, APIKeyPrefix)
	if !ok || len(rest) != apiKeyIDLen+1+apiKeySecretLn || rest[apiKeyIDLen] != '_' {
		return "", false
	}
	for _, c := range rest[:apiKeyIDLen] + rest[apiKeyIDLen+1:] {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return "", false
		}
	}
	return rest[:apiKeyIDLen], true
}

// APIKeyCaller describes the API key of a request (zero for user sessions).
type APIKeyCaller struct {
	ID   uuid.UUID
	Name string
	// RateLimitPerMin is the key's own request budget.
	RateLimitPerMin int
}

// apiKeyRecord is what authentication needs from core.api_keys; it is cached for apiKeyCacheTTL.
type apiKeyRecord struct {
	ID              uuid.UUID
	TenantID        uuid.UUID
	CompanyID       uuid.UUID
	OwnerID         uuid.UUID
	Name            string
	Hash            []byte
	Scopes          []string
	RateLimitPerMin int
	AllowedIPs      []string
	ExpiresAt       *time.Time
	Revoked         bool
}

// The cached types travel through a shared cache (Redis) when one is configured.
func init() { cache.Register(Authz{}, apiKeyRecord{}) }

func apiKeyCacheKey(prefix string) string { return "apikey:" + prefix }

// InvalidateAPIKey drops the cached copy of a key (call after revoking it).
func (s *Service) InvalidateAPIKey(prefix string) { s.Cache.Delete(apiKeyCacheKey(prefix)) }

var errNoSuchKey = errors.New("auth: no such api key")

func (s *Service) loadAPIKey(ctx context.Context, prefix string) (apiKeyRecord, error) {
	if v, ok := s.Cache.Get(apiKeyCacheKey(prefix)); ok {
		if rec, ok := v.(apiKeyRecord); ok {
			return rec, nil
		}
	}
	var tenantID *uuid.UUID
	if err := s.Pool.QueryRow(ctx, `SELECT core.api_key_tenant($1)`, prefix).Scan(&tenantID); err != nil {
		return apiKeyRecord{}, err
	}
	if tenantID == nil {
		return apiKeyRecord{}, errNoSuchKey
	}
	rec := apiKeyRecord{TenantID: *tenantID}
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: *tenantID})
	err := tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var revokedAt *time.Time
		err := tx.QueryRow(ctx, `
			SELECT id, company_id, created_by, name, key_hash, scopes, rate_limit_per_min, allowed_ips::text[], expires_at, revoked_at
			FROM core.api_keys WHERE prefix = $1`, prefix).
			Scan(&rec.ID, &rec.CompanyID, &rec.OwnerID, &rec.Name, &rec.Hash, &rec.Scopes, &rec.RateLimitPerMin, &rec.AllowedIPs,
				&rec.ExpiresAt, &revokedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoSuchKey
		}
		rec.Revoked = revokedAt != nil
		return err
	})
	if err != nil {
		return apiKeyRecord{}, err
	}
	s.Cache.Set(apiKeyCacheKey(prefix), rec, apiKeyCacheTTL)
	return rec, nil
}

// touched remembers when each key's last_used_at was last written by this process.
var touched sync.Map // uuid.UUID -> time.Time

func (s *Service) touchAPIKey(ctx context.Context, rec apiKeyRecord, ip string) {
	now := s.Now()
	if v, ok := touched.Load(rec.ID); ok && now.Sub(v.(time.Time)) < apiKeyTouchEvery {
		return
	}
	touched.Store(rec.ID, now)
	tctx := tenancy.WithIdentity(context.WithoutCancel(ctx), tenancy.Identity{TenantID: rec.TenantID})
	_ = tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE core.api_keys SET last_used_at = $2, last_used_ip = nullif($3, '') WHERE id = $1`, rec.ID, now, ip)
		return err
	})
}

func ipAllowed(list []string, ip string) bool {
	if len(list) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, c := range list {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			continue
		}
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func errInvalidAPIKey() error {
	return apperr.Unauthorized("The API key is not valid, has expired or was revoked.")
}

// authenticateAPIKey resolves an API key into the identity of its owner, limited to its scopes.
func (s *Service) authenticateAPIKey(r *http.Request, raw string) (context.Context, error) {
	ctx := r.Context()
	prefix, ok := apiKeyPrefixOf(raw)
	if !ok {
		return nil, errInvalidAPIKey()
	}
	rec, err := s.loadAPIKey(ctx, prefix)
	if errors.Is(err, errNoSuchKey) {
		return nil, errInvalidAPIKey()
	}
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(raw))
	if subtle.ConstantTimeCompare(sum[:], rec.Hash) != 1 || rec.Revoked || (rec.ExpiresAt != nil && !rec.ExpiresAt.After(s.Now())) {
		return nil, errInvalidAPIKey()
	}
	info := audit.RequestInfoFrom(ctx)
	if !ipAllowed(rec.AllowedIPs, info.IP) {
		return nil, apperr.Forbidden("ip_not_allowed", "This API key may not be used from this address.")
	}
	if c := r.Header.Get("X-Company-Id"); c != "" {
		if id, err := uuid.Parse(c); err != nil || id != rec.CompanyID {
			return nil, apperr.Forbidden("no_company_access", "This API key belongs to another company.")
		}
	}
	az, err := s.Resolve(ctx, rec.TenantID, rec.OwnerID, rec.CompanyID)
	if err != nil {
		return nil, err
	}
	if !az.Active {
		return nil, errInvalidAPIKey()
	}
	if az.Suspended {
		return nil, ErrSuspended()
	}
	if !az.HasAccess {
		return nil, apperr.Forbidden("no_company_access", "The owner of this API key no longer has access to its company.")
	}
	perms := make(map[string]bool, len(rec.Scopes))
	for _, p := range rec.Scopes {
		if az.Can(p) {
			perms[p] = true
		}
	}
	s.touchAPIKey(ctx, rec, info.IP)

	info.APIKeyID = rec.ID
	ctx = audit.WithRequestInfo(ctx, info)
	ctx = tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: rec.TenantID, CompanyID: rec.CompanyID, UserID: rec.OwnerID, Permissions: perms})
	ctx = WithScope(ctx, az.Scope)
	ctx = context.WithValue(ctx, sessionKey{}, Session{APIKey: &APIKeyCaller{ID: rec.ID, Name: rec.Name, RateLimitPerMin: rec.RateLimitPerMin}})
	return ctx, nil
}

// UsersOnly refuses API keys: the route acts for a person (their own security settings, their
// inbox) or manages credentials, which a key must not do even when its scopes would allow it.
func UsersOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if SessionFrom(r.Context()).APIKey != nil {
			httpx.Error(w, r, apperr.Forbidden("api_key_not_allowed", "This endpoint cannot be used with an API key."))
			return
		}
		next.ServeHTTP(w, r)
	})
}
