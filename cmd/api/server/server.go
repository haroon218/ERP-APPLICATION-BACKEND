// Package server builds the HTTP handler of the API. It is separate from package main so tests can
// drive the full router.
package server

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/metrics"
	"github.com/erp/erp/internal/platform/ratelimit"
	"github.com/erp/erp/internal/platform/storage"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Options configures the router.
type Options struct {
	Deps           httpx.Deps
	Auth           *auth.Service
	PlatformToken  string
	AllowedOrigins []string
	// TrustProxy makes the client address come from X-Forwarded-For. Set it only behind a trusted proxy.
	TrustProxy bool
	// LoginLimiter throttles POST /auth/login. Nil means 10 attempts a minute per address and per account.
	LoginLimiter *httpx.RateLimiter
	// RateLimits turns on the request rate limits of docs/16 §9 (the API process sets
	// DefaultRateLimits). Nil leaves only LoginLimiter, for tests that send many requests at once.
	RateLimits *RateLimits
	// Extra modules are mounted after the built-in list (used by tests).
	Extra []httpx.Module
	// Files keeps attachments. Nil uses an in-memory store (tests, quick development runs).
	Files storage.Store
	// MaxUploadBytes limits one attachment; 0 means core.DefaultMaxUploadBytes.
	MaxUploadBytes int64
	// Metrics records request counts and latency; nil turns metrics off.
	Metrics *metrics.Registry
	// MetricsPublic serves GET /metrics on this router. It answers a bearer MetricsToken when one
	// is set, else only loopback callers when MetricsLoopback is set, else nobody (404).
	MetricsPublic   bool
	MetricsToken    string
	MetricsLoopback bool
}

// RateLimits are the token buckets of docs/16 §9. A rule with Limit 0 is off.
type RateLimits struct {
	// Limiter keeps the buckets; nil uses an in-memory limiter (one API instance).
	Limiter ratelimit.Limiter
	// IP limits every /api/v1 request by client address.
	IP ratelimit.Rule
	// User limits signed-in users, by user.
	User ratelimit.Rule
	// APIKey limits API keys, by key. A key's own rate_limit_per_min replaces Limit (the burst is
	// capped at that limit).
	APIKey ratelimit.Rule
	// Sensitive is the stricter bucket of the endpoints that check a secret: sign-in, refresh and
	// MFA (by address), PIN, override and MFA changes, password reset (by user).
	Sensitive ratelimit.Rule
}

// DefaultRateLimits returns the limits of docs/16 §9.
func DefaultRateLimits() RateLimits {
	return RateLimits{
		IP:        ratelimit.PerMinute("ip", 1200, 300),
		User:      ratelimit.PerMinute("user", 600, 100),
		APIKey:    ratelimit.PerMinute("api_key", 300, 60),
		Sensitive: ratelimit.PerMinute("sensitive", 10, 10),
	}
}

// New returns the API handler.
func New(o Options) http.Handler {
	d := o.Deps
	if o.LoginLimiter == nil {
		o.LoginLimiter = httpx.NewRateLimiter(10, time.Minute)
	}
	authH := &auth.Handlers{Svc: o.Auth, LoginLimiter: o.LoginLimiter, TrustProxy: o.TrustProxy, PlatformToken: o.PlatformToken}
	coreH := core.NewHTTP(d, o.Auth, o.PlatformToken)
	if o.Files == nil {
		o.Files = storage.NewMemory()
	}
	coreH.Svc.Files, coreH.Svc.MaxUploadBytes = o.Files, o.MaxUploadBytes

	var ipLimit, callerLimit func(http.Handler) http.Handler
	if rl := o.RateLimits; rl != nil {
		lim := rl.Limiter
		if lim == nil {
			lim = ratelimit.NewMemory()
		}
		byIP := func(r *http.Request) string { return "ip:" + httpx.ClientIP(r, o.TrustProxy) }
		byUser := func(r *http.Request) string {
			if id, ok := tenancy.From(r.Context()); ok {
				return "user:" + id.UserID.String()
			}
			return ""
		}
		ipLimit = ratelimit.Middleware(lim, rl.IP, byIP)
		callerLimit = callerLimiter(lim, rl.User, rl.APIKey)
		authH.SensitiveByIP = ratelimit.Middleware(lim, rl.Sensitive, byIP)
		authH.SensitiveByUser = ratelimit.Middleware(lim, rl.Sensitive, byUser)
		coreH.SensitiveByUser = authH.SensitiveByUser
	}

	r := chi.NewRouter()
	if o.Metrics != nil {
		r.Use(httpx.Metrics(o.Metrics))
	}
	r.Use(httpx.RequestContext(o.TrustProxy))
	r.Use(httpx.AccessLog(d.Log))
	r.Use(httpx.Recover(d.Log))
	r.Use(httpx.SecurityHeaders)
	r.Use(httpx.CORS(o.AllowedOrigins))
	if o.Metrics != nil {
		r.Use(postingObserver(o.Metrics))
		if o.MetricsPublic {
			r.With(auth.Public).Method(http.MethodGet, "/metrics", o.Metrics.Handler(o.MetricsToken, o.MetricsLoopback))
		}
	}

	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		httpx.Error(w, r, &apperr.Error{Status: http.StatusNotFound, Code: "not_found", Title: "Not found", Detail: "There is nothing at this address."})
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		httpx.Error(w, r, &apperr.Error{Status: http.StatusMethodNotAllowed, Code: "method_not_allowed", Title: "Method not allowed", Detail: "This address does not accept that method."})
	})

	r.With(auth.Public).Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	r.With(auth.Public).Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := d.Pool.Ping(ctx); err != nil {
			httpx.JSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "database": "down"})
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "ready", "database": "up"})
	})

	r.Route("/api/v1", func(r chi.Router) {
		if ipLimit != nil {
			r.Use(ipLimit)
		}
		authH.MountPublic(r)
		coreH.MountPublic(r)
		pos.MountPublic(r, d) // orders from Foodpanda
		authH.MountPlatform(r)
		coreH.MountPlatform(r)

		r.Group(func(r chi.Router) {
			r.Use(o.Auth.Authenticate)
			if callerLimit != nil {
				r.Use(callerLimit) // before idempotency: a throttled request stores nothing
			}
			r.Use(inventory.WarningsMiddleware) // X-Stock-Warnings on responses that posted negative stock under the warn policy
			r.Use(httpx.Idempotency(d.Pool))
			authH.MountAuthenticated(r)
			coreH.Mount(r, d)
			for _, m := range businessModules {
				m(r, d)
			}
			for _, m := range o.Extra {
				m(r, d)
			}
		})
	})
	return r
}

// callerLimiter throttles signed-in users by user and API keys by key, each key with its own budget.
func callerLimiter(lim ratelimit.Limiter, user, key ratelimit.Rule) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rule, bucket := user, ""
			if k := auth.SessionFrom(r.Context()).APIKey; k != nil {
				rule, bucket = key, "key:"+k.ID.String()
				if k.RateLimitPerMin > 0 {
					rule.Limit, rule.Per = k.RateLimitPerMin, time.Minute
					if rule.Burst <= 0 || rule.Burst > k.RateLimitPerMin {
						rule.Burst = k.RateLimitPerMin
					}
				}
			} else if id, ok := tenancy.From(r.Context()); ok {
				bucket = "user:" + id.UserID.String()
			}
			if !ratelimit.Check(lim, w, r, bucket, rule) {
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// postingObserver makes the request's transactions report posting durations to the registry
// (erp_posting_duration_seconds).
func postingObserver(reg *metrics.Registry) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(tenancy.WithPostingObserver(r.Context(), reg)))
		})
	}
}
