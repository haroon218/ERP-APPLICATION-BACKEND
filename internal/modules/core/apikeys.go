package core

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// API key permissions (catalog: core.api_key.view/create/delete).
const (
	PermAPIKeyView   = "core.api_key.view"
	PermAPIKeyCreate = "core.api_key.create"
	PermAPIKeyRevoke = "core.api_key.delete" // keys are revoked, never deleted
)

// Default and largest request budget of a key, per minute (docs/16 §9).
const (
	DefaultAPIKeyRatePerMin = 300
	MaxAPIKeyRatePerMin     = 100000
)

// APIKey is a key as listed; the secret is never shown again after creation.
type APIKey struct {
	ID              uuid.UUID  `json:"id"`
	CompanyID       uuid.UUID  `json:"company_id"`
	Name            string     `json:"name"`
	Prefix          string     `json:"prefix"` // the public part, erp_live_<prefix>_…
	Scopes          []string   `json:"scopes"`
	RateLimitPerMin int        `json:"rate_limit_per_min"`
	AllowedIPs      []string   `json:"allowed_ips"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	LastUsedAt      *time.Time `json:"last_used_at,omitempty"`
	LastUsedIP      *string    `json:"last_used_ip,omitempty"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	CreatedBy       uuid.UUID  `json:"created_by"`
	Status          string     `json:"status"` // active, expired, revoked
}

// NewAPIKey is the answer to creating a key: the key itself is in Key, shown this once.
type NewAPIKey struct {
	APIKey
	Key string `json:"key"`
}

// APIKeyInput creates a key. Scopes are catalog permissions the creator holds; AllowedIPs are
// addresses or CIDR ranges (empty: any address).
type APIKeyInput struct {
	Name            string     `json:"name"`
	Scopes          []string   `json:"scopes"`
	RateLimitPerMin int        `json:"rate_limit_per_min"`
	AllowedIPs      []string   `json:"allowed_ips"`
	ExpiresAt       *time.Time `json:"expires_at"`
}

const apiKeyCols = `id, company_id, name, prefix, scopes, rate_limit_per_min, allowed_ips::text[], expires_at, last_used_at,
	last_used_ip, revoked_at, created_at, created_by`

func scanAPIKey(row pgx.Row, now time.Time) (APIKey, error) {
	var k APIKey
	err := row.Scan(&k.ID, &k.CompanyID, &k.Name, &k.Prefix, &k.Scopes, &k.RateLimitPerMin, &k.AllowedIPs, &k.ExpiresAt,
		&k.LastUsedAt, &k.LastUsedIP, &k.RevokedAt, &k.CreatedAt, &k.CreatedBy)
	switch {
	case err != nil:
	case k.RevokedAt != nil:
		k.Status = "revoked"
	case k.ExpiresAt != nil && !k.ExpiresAt.After(now):
		k.Status = "expired"
	default:
		k.Status = "active"
	}
	return k, err
}

func (in *APIKeyInput) validate(who tenancy.Identity, now time.Time) error {
	in.Name = strings.TrimSpace(in.Name)
	fields := map[string]string{}
	if in.Name == "" || len(in.Name) > 100 {
		fields["name"] = "1 to 100 characters"
	}
	if len(in.Scopes) == 0 {
		fields["scopes"] = "give at least one permission"
	}
	seen := map[string]bool{}
	scopes := make([]string, 0, len(in.Scopes))
	var notHeld []string
	for _, p := range in.Scopes {
		p = strings.TrimSpace(p)
		if p == PermAll || !IsPermission(p) {
			fields["scopes"] = "unknown permission " + p
			continue
		}
		if auth.PlatformOnly(p) {
			fields["scopes"] = "only the platform operator can do this: " + p
			continue
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		if !who.Can(p) {
			notHeld = append(notHeld, p)
		}
		scopes = append(scopes, p)
	}
	sort.Strings(scopes)
	in.Scopes = scopes
	if in.RateLimitPerMin == 0 {
		in.RateLimitPerMin = DefaultAPIKeyRatePerMin
	}
	if in.RateLimitPerMin < 1 || in.RateLimitPerMin > MaxAPIKeyRatePerMin {
		fields["rate_limit_per_min"] = "between 1 and 100000"
	}
	ips := make([]string, 0, len(in.AllowedIPs))
	for _, s := range in.AllowedIPs {
		s = strings.TrimSpace(s)
		if p, err := netip.ParsePrefix(s); err == nil {
			ips = append(ips, p.Masked().String())
		} else if a, err := netip.ParseAddr(s); err == nil {
			ips = append(ips, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()).String())
		} else {
			fields["allowed_ips"] = s + " is not an address or CIDR range"
		}
	}
	in.AllowedIPs = ips
	if in.ExpiresAt != nil && !in.ExpiresAt.After(now) {
		fields["expires_at"] = "must be in the future"
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_api_key", "The API key is not valid.")
		e.Fields = fields
		return e
	}
	if len(notHeld) > 0 {
		return apperr.Forbidden("scope_not_held", "A key cannot have permissions you do not hold: %s.", strings.Join(notHeld, ", "))
	}
	return nil
}

// CreateAPIKey creates a key for the active company, owned by the caller. The key is returned once.
func (s *Service) CreateAPIKey(ctx context.Context, in APIKeyInput) (NewAPIKey, error) {
	who, _ := tenancy.From(ctx)
	now := time.Now()
	if err := in.validate(who, now); err != nil {
		return NewAPIKey{}, err
	}
	raw, prefix, hash, err := auth.NewAPIKey()
	if err != nil {
		return NewAPIKey{}, err
	}
	var out NewAPIKey
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id := ids.New()
		k, err := scanAPIKey(tx.QueryRow(ctx, `
			INSERT INTO core.api_keys (id, tenant_id, company_id, name, prefix, key_hash, scopes, rate_limit_per_min, allowed_ips, expires_at, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::cidr[], $10, $11)
			RETURNING `+apiKeyCols,
			id, who.TenantID, who.CompanyID, in.Name, prefix, hash, in.Scopes, in.RateLimitPerMin, in.AllowedIPs, in.ExpiresAt, who.UserID), now)
		if err != nil {
			return err
		}
		out = NewAPIKey{APIKey: k, Key: raw}
		return audit.Write(ctx, tx, "core.api_key", id, audit.ActionCreate, nil, k)
	})
	return out, err
}

// ListAPIKeys returns the company's keys, newest first (keyset on created_at, id).
func (s *Service) ListAPIKeys(ctx context.Context, beforeAt time.Time, beforeID uuid.UUID, limit int) ([]APIKey, error) {
	var before *time.Time
	if !beforeAt.IsZero() {
		before = &beforeAt
	}
	out := []APIKey{}
	now := time.Now()
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		rows, err := tx.Query(ctx, `SELECT `+apiKeyCols+` FROM core.api_keys
			WHERE company_id = $1 AND ($2::timestamptz IS NULL OR (created_at, id) < ($2, $3))
			ORDER BY created_at DESC, id DESC LIMIT $4`, who.CompanyID, before, beforeID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			k, err := scanAPIKey(rows, now)
			if err != nil {
				return err
			}
			out = append(out, k)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Service) getAPIKey(ctx context.Context, tx pgx.Tx, id uuid.UUID, lock bool) (APIKey, error) {
	who, _ := tenancy.From(ctx)
	q := `SELECT ` + apiKeyCols + ` FROM core.api_keys WHERE id = $1 AND company_id = $2`
	if lock {
		q += ` FOR UPDATE`
	}
	k, err := scanAPIKey(tx.QueryRow(ctx, q, id, who.CompanyID), time.Now())
	if errors.Is(err, pgx.ErrNoRows) {
		return k, apperr.NotFound("The API key")
	}
	return k, err
}

// GetAPIKey returns one key of the active company.
func (s *Service) GetAPIKey(ctx context.Context, id uuid.UUID) (APIKey, error) {
	var out APIKey
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.getAPIKey(ctx, tx, id, false)
		return err
	})
	return out, err
}

// RevokeAPIKey revokes a key at once. Revoking a revoked key changes nothing.
func (s *Service) RevokeAPIKey(ctx context.Context, id uuid.UUID) (APIKey, error) {
	var out APIKey
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := s.getAPIKey(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if before.RevokedAt != nil {
			out = before
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE core.api_keys SET revoked_at = now(), revoked_by = $2 WHERE id = $1`, id, optUUID(who.UserID)); err != nil {
			return err
		}
		if out, err = s.getAPIKey(ctx, tx, id, false); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.api_key", id, audit.ActionCancel, before, out)
	})
	if err == nil && s.Auth != nil {
		s.Auth.InvalidateAPIKey(out.Prefix)
	}
	return out, err
}

// ---- HTTP ----

// mountAPIKeys registers /core/api-keys. Keys are managed by people only: an API key cannot list,
// mint or revoke keys whatever its scopes.
func (h *HTTP) mountAPIKeys(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireCompany, auth.UsersOnly) // keys are managed by people, never by another key
		r.With(auth.Require(PermAPIKeyView)).Get("/core/api-keys", h.listAPIKeys)
		r.With(auth.Require(PermAPIKeyCreate)).Post("/core/api-keys", h.createAPIKey)
		r.With(auth.Require(PermAPIKeyView)).Get("/core/api-keys/{id}", h.getAPIKeyHTTP)
		r.With(auth.Require(PermAPIKeyRevoke)).Post("/core/api-keys/{id}/revoke", h.revokeAPIKey)
	})
}

type apiKeyCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

func (h *HTTP) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	limit, err := httpx.Limit(r, 50, 200)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var cur apiKeyCursor
	if _, err := httpx.DecodeCursor(r, &cur); err != nil {
		httpx.Error(w, r, err)
		return
	}
	items, err := h.Svc.ListAPIKeys(r.Context(), cur.At, cur.ID, limit+1)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.Page[APIKey]{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = httpx.EncodeCursor(apiKeyCursor{At: last.CreatedAt, ID: last.ID})
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *HTTP) createAPIKey(w http.ResponseWriter, r *http.Request) {
	var in APIKeyInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	k, err := h.Svc.CreateAPIKey(r.Context(), in)
	if err == nil {
		w.Header().Set("Cache-Control", "no-store")
	}
	respond(w, r, http.StatusCreated, k, err)
}

func (h *HTTP) getAPIKeyHTTP(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	k, err := h.Svc.GetAPIKey(r.Context(), id)
	respond(w, r, http.StatusOK, k, err)
}

func (h *HTTP) revokeAPIKey(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	k, err := h.Svc.RevokeAPIKey(r.Context(), id)
	respond(w, r, http.StatusOK, k, err)
}
