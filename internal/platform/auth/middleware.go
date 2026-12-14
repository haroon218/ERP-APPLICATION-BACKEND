package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

type scopeKey struct{}

type sessionKey struct{}

// SessionFrom returns how the caller signed in (zero value outside an authenticated request).
func SessionFrom(ctx context.Context) Session {
	s, _ := ctx.Value(sessionKey{}).(Session)
	return s
}

// ScopeFrom returns the branch/warehouse scope of the caller. Trusted in-process callers
// (no HTTP request) get an unrestricted scope.
func ScopeFrom(ctx context.Context) Scope {
	if s, ok := ctx.Value(scopeKey{}).(Scope); ok {
		return s
	}
	return Scope{AllBranches: true, AllWarehouses: true}
}

// WithScope returns a context carrying a scope (used by the middleware and by tests).
func WithScope(ctx context.Context, s Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, s)
}

// Authenticate verifies the bearer credential (an access token, or an API key: see apikey.go),
// resolves the active company from X-Company-Id, loads the caller's permissions and scope, and puts
// a tenancy.Identity in the request context.
//
// Without X-Company-Id the identity has no company and carries the union of all the user's
// permissions: enough for tenant-level endpoints (who am I, list my companies). Endpoints that work
// on company data add RequireCompany.
func (s *Service) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		if len(h) < 8 || !strings.EqualFold(h[:7], "Bearer ") {
			w.Header().Set("WWW-Authenticate", `Bearer realm="erp"`)
			httpx.Error(w, r, apperr.Unauthorized("Send the access token in the Authorization header."))
			return
		}
		credential := strings.TrimSpace(h[7:])
		if IsAPIKey(credential) {
			ctx, err := s.authenticateAPIKey(r, credential)
			if err != nil {
				if ae, ok := err.(*apperr.Error); ok && ae.Status == http.StatusUnauthorized {
					w.Header().Set("WWW-Authenticate", `Bearer realm="erp", error="invalid_token"`)
				}
				httpx.Error(w, r, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		tenantID, userID, sess, err := s.parseAccess(credential)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="erp", error="invalid_token"`)
			httpx.Error(w, r, err)
			return
		}
		companyID := uuid.Nil
		if c := r.Header.Get("X-Company-Id"); c != "" {
			companyID, err = uuid.Parse(c)
			if err != nil {
				httpx.Error(w, r, apperr.Validation("invalid_company", "X-Company-Id must be a UUID."))
				return
			}
		}
		az, err := s.Resolve(r.Context(), tenantID, userID, companyID)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		if !az.Active {
			httpx.Error(w, r, errInvalidToken())
			return
		}
		if az.Suspended && !az.Operator {
			httpx.Error(w, r, ErrSuspended())
			return
		}
		if companyID != uuid.Nil && !az.HasAccess {
			httpx.Error(w, r, apperr.Forbidden("no_company_access", "You do not have access to this company."))
			return
		}
		ctx := tenancy.WithIdentity(r.Context(), tenancy.Identity{
			TenantID: tenantID, CompanyID: companyID, UserID: userID, Permissions: az.Permissions, Granted: az.Granted, Operator: az.Operator,
		})
		ctx = WithScope(ctx, az.Scope)
		ctx = context.WithValue(ctx, sessionKey{}, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Check returns a 403 error when the caller lacks the permission, else nil. Use cases call it for
// actions reachable from more than one endpoint.
func Check(ctx context.Context, perm string) error {
	id, ok := tenancy.From(ctx)
	if !ok {
		return tenancy.ErrNoIdentity
	}
	if !id.Can(perm) {
		return apperr.Forbidden("forbidden", "You do not have the permission %q.", perm)
	}
	return nil
}

// Require is middleware that rejects callers without the permission.
func Require(perm string) func(http.Handler) http.Handler {
	noteRequired(perm)
	return require(perm)
}

// Not inlined: Declared (required.go) recognises the closure by its code pointer, and an inlined
// copy would have another.
//
//go:noinline
func require(perm string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := Check(r.Context(), perm); err != nil {
				httpx.Error(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RequireAny is middleware that accepts callers holding at least one of the permissions.
func RequireAny(perms ...string) func(http.Handler) http.Handler {
	noteRequired(perms...)
	return requireAny(perms...)
}

// Not inlined, see require.
//
//go:noinline
func requireAny(perms ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := tenancy.From(r.Context())
			if !ok {
				httpx.Error(w, r, tenancy.ErrNoIdentity)
				return
			}
			for _, p := range perms {
				if id.Can(p) {
					next.ServeHTTP(w, r)
					return
				}
			}
			httpx.Error(w, r, apperr.Forbidden("forbidden", "You do not have permission for this action."))
		})
	}
}

// RequireCompany is middleware for endpoints that work on company data: X-Company-Id is mandatory.
func RequireCompany(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := tenancy.From(r.Context())
		if !ok {
			httpx.Error(w, r, tenancy.ErrNoIdentity)
			return
		}
		if id.CompanyID == uuid.Nil {
			httpx.Error(w, r, apperr.Validation("company_required", "Send the active company in the X-Company-Id header."))
			return
		}
		next.ServeHTTP(w, r)
	})
}
