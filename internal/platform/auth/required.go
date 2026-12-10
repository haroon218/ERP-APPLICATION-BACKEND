package auth

import (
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
