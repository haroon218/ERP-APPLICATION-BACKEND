package auth

import (
	"net/http"
	"reflect"
	"sort"
	"sync"
)

// Every permission passed to Require or RequireAny while routes are built is recorded, so a test
// can check that each one exists in the permission catalog (otherwise no custom role could hold it).
var (
	requiredMu  sync.Mutex
	requiredSet = map[string]bool{}
)

func noteRequired(perms ...string) {
	requiredMu.Lock()
	defer requiredMu.Unlock()
	for _, p := range perms {
		requiredSet[p] = true
	}
}

// RequiredPermissions returns the sorted permissions used by route middleware so far.
func RequiredPermissions() []string {
	requiredMu.Lock()
	defer requiredMu.Unlock()
	out := make([]string, 0, len(requiredSet))
	for p := range requiredSet {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ---- deny by default (docs/15 §9 A01, ADR-0029) ----
//
// Every route declares who may call it. A route behind Authenticate declares a permission with
// Require or RequireAny (or checks one in its handler before doing anything), or declares
// Authenticated: open to every signed-in user, no permission. A route outside Authenticate declares
// Public, or is guarded by RequirePlatform. TestEveryRouteDeclaresAccess (cmd/api/server) walks the
// router and fails on a route that declares nothing and lets a caller without permissions through.

// Authenticated declares a route that every signed-in user may call without a permission: the
// handler acts on the caller's own data (profile, security settings, inbox) or returns only what
// the caller may see (the company switcher). API keys are refused: such routes act for a person.
func Authenticated(next http.Handler) http.Handler { return UsersOnly(next) }

// Public declares a route that needs no credentials at all (sign-in, health checks, signed links).
// It does nothing at run time.
func Public(next http.Handler) http.Handler { return next }

// Access is what a route's middleware chain declares.
type Access int

// Route declarations, from the strongest.
const (
	AccessUndeclared    Access = iota // nothing: the route must still refuse a caller without permissions
	AccessPermission                  // Require / RequireAny
	AccessPlatform                    // RequirePlatform (operators)
	AccessAuthenticated               // Authenticated
	AccessPublic                      // Public
)

func (a Access) String() string {
	return [...]string{"undeclared", "permission", "platform", "authenticated", "public"}[a]
}

func codePtr(f any) uintptr { return reflect.ValueOf(f).Pointer() }

var (
	ptrRequire       = codePtr(require(""))
	ptrRequireAny    = codePtr(requireAny())
	ptrAuthenticated = codePtr(Authenticated)
	ptrPublic        = codePtr(Public)
	ptrPlatform      = codePtr((&Service{}).RequirePlatform(""))
	ptrAuthenticate  = codePtr((&Service{}).Authenticate)
)

// Declared reports the strongest access declaration among a route's middleware (as chi.Walk lists
// it) and whether the route runs behind Authenticate.
func Declared(mws ...func(http.Handler) http.Handler) (access Access, authenticated bool) {
	for _, mw := range mws {
		var a Access
		switch codePtr(mw) {
		case ptrAuthenticate:
			authenticated = true
			continue
		case ptrRequire, ptrRequireAny:
			a = AccessPermission
		case ptrPlatform:
			a = AccessPlatform
		case ptrAuthenticated:
			a = AccessAuthenticated
		case ptrPublic:
			a = AccessPublic
		default:
			continue
		}
		if access == AccessUndeclared || a < access {
			access = a
		}
	}
	return access, authenticated
}
