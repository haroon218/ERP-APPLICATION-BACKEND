package auth

import (
	"context"
	"net/http"
	"sort"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
)

// Handlers serves /auth/*.
type Handlers struct {
	Svc *Service
	// LoginLimiter throttles login attempts per client address and per account.
	LoginLimiter *httpx.RateLimiter
	TrustProxy   bool
	// PlatformToken is the static bootstrap credential for platform endpoints (ERP_PLATFORM_TOKEN);
	// empty disables it, leaving operator sign-in as the only way in.
	PlatformToken string
	// SensitiveByIP and SensitiveByUser throttle the endpoints that check a secret (sign-in, refresh,
	// MFA codes, PINs): by client address before sign-in, by user after. Nil does nothing.
	SensitiveByIP, SensitiveByUser func(http.Handler) http.Handler
}

func orPass(mw func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	if mw == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return mw
}

// MountPublic registers the endpoints that need no access token.
func (h *Handlers) MountPublic(r chi.Router) {
	r = r.With(Public, orPass(h.SensitiveByIP))
	r.Post("/auth/login", h.login)
	r.Post("/auth/refresh", h.refresh)
	r.Post("/auth/logout", h.logout)
	h.mountMFAPublic(r)
}

// MountAuthenticated registers the endpoints that need an access token.
func (h *Handlers) MountAuthenticated(r chi.Router) {
	r = r.With(Authenticated) // the caller's own account; API keys are refused
	r.Get("/auth/me", h.me)
	h.mountSecurity(r.With(orPass(h.SensitiveByUser)))
}

type loginRequest struct {
	Tenant   string `json:"tenant"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (h *Handlers) login(w http.ResponseWriter, r *http.Request) {
	var in loginRequest
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if h.LoginLimiter != nil {
		ip := httpx.ClientIP(r, h.TrustProxy)
		if !h.LoginLimiter.Allow("ip:"+ip) || !h.LoginLimiter.Allow("acct:"+in.Tenant+"/"+in.Email) {
			w.Header().Set("Retry-After", "60")
			httpx.Error(w, r, httpx.ErrRateLimited())
			return
		}
	}
	t, err := h.Svc.Login(r.Context(), in.Tenant, in.Email, in.Password)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	// 200 either way: with tokens, or with mfa_required and an MFA token for the second step.
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, t)
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

func (h *Handlers) refresh(w http.ResponseWriter, r *http.Request) {
	var in refreshRequest
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	t, err := h.Svc.Refresh(r.Context(), in.RefreshToken)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, t)
}

func (h *Handlers) logout(w http.ResponseWriter, r *http.Request) {
	var in refreshRequest
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	if err := h.Svc.Logout(r.Context(), in.RefreshToken); err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Me is the response of GET /auth/me.
type Me struct {
	User struct {
		ID       uuid.UUID `json:"id"`
		Email    string    `json:"email"`
		FullName string    `json:"full_name"`
		Locale   string    `json:"locale"`
	} `json:"user"`
	Tenant struct {
		ID   uuid.UUID `json:"id"`
		Name string    `json:"name"`
		Slug string    `json:"slug"`
	} `json:"tenant"`
	Companies []MeCompany `json:"companies"`
	CompanyID *uuid.UUID  `json:"company_id,omitempty"`
	// Permissions the user holds in the active company; "*" means every permission not denied.
	Permissions []string `json:"permissions"`
	// DeniedPermissions are taken away even from "*": the permissions of modules the platform
	// switched off for the active company, and platform-only ones such as creating a company
	// (ADR-0032). An explicit holder simply does not get them in Permissions.
	DeniedPermissions []string `json:"denied_permissions"`
	Scope             Scope    `json:"scope"`
	// Operator: the platform super admin is managing this account ("Manage account", ADR-0032).
	Operator bool `json:"operator,omitempty"`
}

// MeCompany is a company the user can switch to.
type MeCompany struct {
	ID           uuid.UUID `json:"id"`
	Code         string    `json:"code"`
	Name         string    `json:"name"`
	BaseCurrency string    `json:"base_currency"`
	// IndustryTemplate is the template the company was made from (pharmacy, restaurant...), for screens that
	// show industry details (X5: medicine details). Empty when none.
	IndustryTemplate string `json:"industry_template,omitempty"`
	// IndustryFamily is the template whose trade-specific screens this company shares (a hardware shop: retail).
	IndustryFamily string `json:"industry_family,omitempty"`
	// DefaultItemType is what a new item starts as (service for a salon). Empty: a stock item.
	DefaultItemType string `json:"default_item_type,omitempty"`
}

func (h *Handlers) me(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, _ := tenancy.From(ctx)
	var out Me
	if err := h.Svc.Pool.QueryRow(ctx, `SELECT id, name, slug FROM platform.tenants WHERE id = $1`, id.TenantID).
		Scan(&out.Tenant.ID, &out.Tenant.Name, &out.Tenant.Slug); err != nil {
		httpx.Error(w, r, err)
		return
	}
	az, err := h.Svc.Resolve(ctx, id.TenantID, id.UserID, uuid.Nil)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	err = tenancy.WithTx(ctx, h.Svc.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT id, email::text, full_name, locale FROM core.users WHERE id = $1`, id.UserID).
			Scan(&out.User.ID, &out.User.Email, &out.User.FullName, &out.User.Locale); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT id, code, name, base_currency::text, coalesce(industry_template, ''),
			       coalesce((SELECT t.family FROM platform.industry_templates t WHERE t.code = industry_template), ''),
			       coalesce(settings->>'default_item_type', '')
			FROM core.companies
			WHERE deleted_at IS NULL AND ($1 OR id = ANY($2))
			ORDER BY name`, az.AllCompany, az.CompanyIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		out.Companies = []MeCompany{}
		for rows.Next() {
			var c MeCompany
			if err := rows.Scan(&c.ID, &c.Code, &c.Name, &c.BaseCurrency, &c.IndustryTemplate, &c.IndustryFamily, &c.DefaultItemType); err != nil {
				return err
			}
			out.Companies = append(out.Companies, c)
		}
		return rows.Err()
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if id.CompanyID != uuid.Nil {
		c := id.CompanyID
		out.CompanyID = &c
	}
	out.Permissions = make([]string, 0, len(id.Permissions))
	out.DeniedPermissions = []string{}
	for p, on := range id.Permissions {
		if on {
			out.Permissions = append(out.Permissions, p)
		} else {
			out.DeniedPermissions = append(out.DeniedPermissions, p)
		}
	}
	sort.Strings(out.Permissions)
	sort.Strings(out.DeniedPermissions)
	out.Scope = ScopeFrom(ctx)
	out.Operator = id.Operator
	httpx.JSON(w, http.StatusOK, out)
}
