package httpx

import (
	"log/slog"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/events"
)

// Deps is what every module needs to serve HTTP.
type Deps struct {
	// Pool connects as erp_app: Row-Level Security applies. Use it only through tenancy.WithTx.
	Pool  *pgxpool.Pool
	Log   *slog.Logger
	Cache cache.Cache
	Bus   events.Bus
}

// Module registers a module's routes.
//
// How a module plugs in:
//
//  1. In the module package (for example internal/modules/inventory/adapters/http) write
//     func Mount(r chi.Router, d httpx.Deps) { r.With(auth.Require("inventory.item.view")).Get("/items", ...) }
//  2. Add it to the list in cmd/api/server/modules.go.
//
// The router passed to Mount is rooted at /api/v1 and already runs, in order: request id, access log,
// panic recovery, security headers, CORS, authentication (tenancy.Identity is in the context, with
// permissions for the company named by X-Company-Id) and idempotency for POST requests.
// Handlers check permissions with auth.Require / auth.RequireCompany and report failures with httpx.Error.
type Module func(r chi.Router, d Deps)
