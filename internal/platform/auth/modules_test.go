package auth

import (
	"reflect"
	"testing"

	"github.com/erp/erp/internal/platform/tenancy"
)

func TestPermissionModules(t *testing.T) {
	cases := []struct {
		perm string
		want []string
	}{
		{"pos.sale.create", []string{ModulePOS}},
		{"reports.pos.view", []string{ModulePOS}},
		{"wms.task.view", []string{ModuleWMS}},
		{"purchase.order.view", []string{ModulePurchaseAdvanced}},
		{"purchase.bill.override_match", []string{ModulePurchaseAdvanced}},
		{"purchase.bill.view", nil},
		{"purchase.quick_purchase.create", nil},
		{"sales.order.post", []string{ModuleSalesAdvanced}},
		{"sales.quick_sale.post", nil},
		{"sales.credit.sell_on_credit", nil},
		{"sales.credit.override_limit", []string{ModuleCredit}},
		{"core.customer.set_credit_limit", []string{ModuleCredit}},
		{"core.customer.view", nil},
		{"mfg.assembly.create", []string{ModuleAssembly}},
		{"mfg.bom.view", []string{ModuleAssembly, ModuleManufacturing}},
		{"mfg.work_order.release", []string{ModuleManufacturing}},
		{"hr.employee.view", []string{ModuleHR}},
		{"payroll.run.view", []string{ModulePayroll}},
		{"acct.fx.revalue", []string{ModuleMultiCurrency}},
		{"acct.fixed_asset.view", []string{ModuleFixedAssets}},
		{"acct.receipt.post", nil},
		{"inventory.transfer.receive", nil},
		{"reports.export", nil},
	}
	for _, c := range cases {
		got, ok := PermissionModules(c.perm)
		if !ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: modules %v (mapped %v), want %v", c.perm, got, ok, c.want)
		}
	}
	if _, ok := PermissionModules("teleport.beam.up"); ok {
		t.Error("an unknown module is reported as mapped")
	}
	if !PlatformOnly("core.company.create") || PlatformOnly("core.company.edit") {
		t.Error("only core.company.create is platform-only among company permissions")
	}
}

func TestModulesOff(t *testing.T) {
	if got := ModulesOff(nil); got != nil {
		t.Errorf("no modules object: %v", got)
	}
	if got := ModulesOff([]byte(`["pos"]`)); got != nil {
		t.Errorf("not an object: %v", got)
	}
	got := ModulesOff([]byte(`{"wms": false, "pos": false, "hr": true, "quick_flows": false, "credit": "no"}`))
	if !reflect.DeepEqual(got, []string{"pos", "wms"}) {
		t.Errorf("off: %v", got)
	}
}

func set(perms ...string) map[string]bool {
	m := map[string]bool{}
	for _, p := range perms {
		m[p] = true
	}
	return m
}

func TestEffectivePermissions(t *testing.T) {
	SetPermissionCatalog([]string{"core.company.create", "core.company.view", "pos.sale.create", "reports.pos.view",
		"sales.quick_sale.post", "mfg.bom.view", "mfg.assembly.create"})
	defer SetPermissionCatalog(nil)

	// Owner, nothing switched off: everything but the platform-only permission.
	perms, granted := effectivePermissions(set("*"), nil, false)
	owner := tenancy.Identity{Permissions: perms, Granted: granted}
	if !owner.Can("pos.sale.create") || !owner.Can("anything.added.later") || owner.Can("core.company.create") || owner.CanGrant("core.company.create") {
		t.Fatalf("owner with all modules on: %v", perms)
	}

	// Owner, POS and assembly off: POS goes, recipes stay while manufacturing is on.
	perms, granted = effectivePermissions(set("*"), []string{ModuleAssembly, ModulePOS}, false)
	owner = tenancy.Identity{Permissions: perms, Granted: granted}
	for p, want := range map[string]bool{
		"pos.sale.create": false, "reports.pos.view": false, "mfg.assembly.create": false, "core.company.create": false,
		"mfg.bom.view": true, "sales.quick_sale.post": true, "core.company.view": true, "anything.added.later": true,
	} {
		if owner.Can(p) != want {
			t.Errorf("owner, pos and assembly off: Can(%s) = %v", p, !want)
		}
	}
	if !owner.CanGrant("pos.sale.create") || owner.CanGrant("core.company.create") {
		t.Error("the owner must still be able to hand out POS permissions, never company creation")
	}

	// Explicit holder (cashier): the POS entries are removed, the rest stays.
	perms, granted = effectivePermissions(set("pos.sale.create", "sales.quick_sale.post", "core.company.create"), []string{ModulePOS}, false)
	if !reflect.DeepEqual(perms, set("sales.quick_sale.post")) {
		t.Errorf("cashier, pos off: %v", perms)
	}
	if !reflect.DeepEqual(granted, set("pos.sale.create", "sales.quick_sale.post")) {
		t.Errorf("cashier, granted: %v", granted)
	}
}

func TestOperatorTier(t *testing.T) {
	SetPermissionCatalog([]string{"core.company.create", "core.company.edit", "core.company.view", "core.branch.create",
		"core.warehouse.edit", "core.user.create", "core.user.view", "core.role.edit", "sales.quick_sale.post"})
	defer SetPermissionCatalog(nil)

	for _, p := range []string{"core.user.create", "core.user.edit", "core.user.reset_password", "core.role.create", "core.role.edit", "core.role.delete"} {
		if !OperatorManaged(p) {
			t.Errorf("%s is not operator-managed", p)
		}
	}
	for _, p := range []string{"core.company.view", "core.company.edit", "core.branch.create", "core.warehouse.delete", "core.user.view", "core.role.view", "sales.quick_sale.post", "core.company.create"} {
		if OperatorManaged(p) {
			t.Errorf("%s is operator-managed", p)
		}
	}

	// The owner's wildcard keeps company details, branches and warehouses, but not users or roles.
	perms, granted := effectivePermissions(set("*"), nil, false)
	owner := tenancy.Identity{Permissions: perms, Granted: granted}
	for p, want := range map[string]bool{
		"core.user.create": false, "core.role.edit": false, "core.company.create": false,
		"core.company.edit": true, "core.branch.create": true, "core.warehouse.edit": true,
		"core.company.view": true, "core.user.view": true, "sales.quick_sale.post": true,
	} {
		if owner.Can(p) != want {
			t.Errorf("owner: Can(%s) = %v", p, !want)
		}
	}
	if owner.CanGrant("core.user.create") {
		t.Error("the owner must not hand out user management it does not hold")
	}

	// The super admin granted user management to this account's owner role: it is kept.
	perms, granted = effectivePermissions(set("*", "core.user.create"), nil, false)
	owner = tenancy.Identity{Permissions: perms, Granted: granted}
	if !owner.Can("core.user.create") || owner.Can("core.role.edit") {
		t.Errorf("owner with an explicit grant: %v", perms)
	}

	// The operator (platform super admin) holds everything, company creation included,
	// even with a module switched off it may still configure.
	perms, granted = effectivePermissions(set("*"), []string{ModulePOS}, true)
	op := tenancy.Identity{Permissions: perms, Granted: granted}
	for _, p := range []string{"core.company.create", "core.branch.create", "core.user.create", "core.role.edit", "sales.quick_sale.post"} {
		if !op.Can(p) {
			t.Errorf("operator: Can(%s) = false", p)
		}
	}
}

// Delivery (R3, ADR-0040) belongs to the till of a restaurant: off when either module is off.
func TestDeliveryNeedsPOSAndRestaurant(t *testing.T) {
	for _, c := range []struct {
		off  map[string]bool
		want bool
	}{
		{nil, false},
		{map[string]bool{ModulePOS: true}, true},
		{map[string]bool{ModuleRestaurant: true}, true},
		{map[string]bool{ModuleWMS: true}, false},
	} {
		if got := switchedOff("pos.delivery.dispatch", c.off); got != c.want {
			t.Errorf("switchedOff(pos.delivery.dispatch, %v) = %v, want %v", c.off, got, c.want)
		}
	}
	if !switchedOff("pos.table.manage", map[string]bool{ModuleRestaurant: true}) || switchedOff("pos.table.manage", map[string]bool{ModulePOS: true}) {
		t.Error("pos.table.manage stays owned by the restaurant module alone")
	}
}
