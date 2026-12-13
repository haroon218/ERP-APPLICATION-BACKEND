package core

import (
	"slices"
	"strings"
	"testing"

	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Every catalog permission is placed in a module, or declared always on, in auth's table
// (ADR-0032): a new permission cannot reach a company whose module the platform switched off.
func TestEveryPermissionHasAModule(t *testing.T) {
	var unmapped, unknown []string
	for _, p := range AllPermissions() {
		mods, ok := auth.PermissionModules(p)
		if !ok {
			unmapped = append(unmapped, p)
			continue
		}
		for _, m := range mods {
			if !moduleKeySet[m] || m == "quick_flows" {
				unknown = append(unknown, p+" -> "+m)
			}
		}
	}
	if len(unmapped) > 0 {
		t.Errorf("%d permissions have no module in auth.permissionAreas (internal/platform/auth/modules.go):\n%s",
			len(unmapped), strings.Join(unmapped, "\n"))
	}
	if len(unknown) > 0 {
		t.Errorf("permissions mapped to a module key that core.ModuleKeys does not switch:\n%s", strings.Join(unknown, "\n"))
	}
}

// Creating a company belongs to the platform operator: no default role, no role editor list and no
// role definition can carry it.
func TestCompanyCreationIsPlatformOnly(t *testing.T) {
	if !auth.PlatformOnly(PermCompanyCreate) {
		t.Fatal("core.company.create is not platform-only")
	}
	if !IsPermission(PermCompanyCreate) {
		t.Fatal("core.company.create left the catalog: the route that names it would fail the catalog test")
	}
	if slices.Contains(GrantablePermissions(), PermCompanyCreate) {
		t.Error("the role editor lists core.company.create")
	}
	for _, r := range DefaultRoles() {
		for _, p := range r.Permissions {
			if auth.PlatformOnly(p) {
				t.Errorf("default role %s holds the platform-only permission %s", r.Code, p)
			}
		}
	}
	in := RoleInput{Code: "maker", Name: "Company maker", Permissions: []string{PermCompanyView, PermCompanyCreate}}
	if err := in.normalise(); apperr.Code(err) != "invalid_input" {
		t.Fatalf("a role with core.company.create: %v", err)
	}
	// The owner wildcard does not include it, and an owner cannot hand it out.
	owner := tenancy.Identity{Permissions: map[string]bool{PermAll: true, PermCompanyCreate: false},
		Granted: map[string]bool{PermAll: true, PermCompanyCreate: false}}
	if err := canGrant(owner, []string{PermCompanyCreate}); apperr.Code(err) != "privilege_escalation" {
		t.Fatalf("owner granting company creation: %v", err)
	}
}

// Granting a role is checked against what the caller's roles give, not against what the active
// company's module switches leave: the owner of a company without POS can still assign the cashier role.
func TestCanGrantIgnoresModuleSwitches(t *testing.T) {
	owner := tenancy.Identity{
		Permissions: map[string]bool{PermAll: true, "pos.sale.create": false},
		Granted:     map[string]bool{PermAll: true},
	}
	if owner.Can("pos.sale.create") {
		t.Fatal("POS is off in the company but the owner can sell")
	}
	if err := canGrant(owner, []string{"pos.sale.create", "sales.quick_sale.post"}); err != nil {
		t.Fatalf("owner granting a POS permission: %v", err)
	}
	manager := tenancy.Identity{Permissions: map[string]bool{"sales.quick_sale.post": true}, Granted: map[string]bool{"sales.quick_sale.post": true}}
	if err := canGrant(manager, []string{"pos.sale.void"}); apperr.Code(err) != "privilege_escalation" {
		t.Fatalf("a caller without the permission granted it: %v", err)
	}
}
