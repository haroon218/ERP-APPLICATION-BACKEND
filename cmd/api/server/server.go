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
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/metrics"
	"github.com/erp/erp/internal/platform/storage"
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

	r := chi.NewRouter()
	if o.Metrics != nil {
		r.Use(httpx.Metrics(o.Metrics))
	}
	r.Use(httpx.RequestContext(o.TrustProxy))
	r.Use(httpx.AccessLog(d.Log))
	r.Use(httpx.Recover(d.Log))
	r.Use(httpx.SecurityHeaders)
	r.Use(httpx.CORS(o.AllowedOrigins))
	if o.Metrics != nil && o.MetricsPublic {
		r.Method(http.MethodGet, "/metrics", o.Metrics.Handler(o.MetricsToken, o.MetricsLoopback))
	}

	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		httpx.Error(w, r, &apperr.Error{Status: http.StatusNotFound, Code: "not_found", Title: "Not found", Detail: "There is nothing at this address."})
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		httpx.Error(w, r, &apperr.Error{Status: http.StatusMethodNotAllowed, Code: "method_not_allowed", Title: "Method not allowed", Detail: "This address does not accept that method."})
	})

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := d.Pool.Ping(ctx); err != nil {
			httpx.JSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "database": "down"})
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]string{"status": "ready", "database": "up"})
	})

	r.Route("/api/v1", func(r chi.Router) {
		authH.MountPublic(r)
		coreH.MountPublic(r)
		authH.MountPlatform(r)
		coreH.MountPlatform(r)

		r.Group(func(r chi.Router) {
			r.Use(o.Auth.Authenticate)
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
