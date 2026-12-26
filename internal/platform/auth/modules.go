package auth

import (
	"encoding/json"
	"sort"
	"sync"
)

// Module switches (docs/22 §4, ADR-0032). The platform operator decides which areas each company may
// use: core.companies.settings.modules maps a module key to true or false. A permission owned by
// modules that are all off is taken from everyone in that company, the owner wildcard included, so
// the API answers 403 and GET /auth/me reports it denied (the web hides the screen). A company
// without a modules object, or a key that is missing from it, has the module on.
//
// Some permissions belong to the platform operator only (creating a company): no tenant role can
// hold them and "*" does not include them, in any company.
//
// Others are operator-managed (ADR-0032): the structure and the access of an account (companies'
// details, branches, warehouses, users, roles). The owner wildcard does not include them, so a
// company's own admins do not see those screens; the operator manages them from the console, and may
// give them to a tenant role explicitly when a customer should manage its own staff.

// Module keys of core.companies.settings.modules that own permissions (core.ModuleKeys is the full
// list; a core test keeps the two in step). quick_flows is always on and owns nothing here.
const (
	ModulePurchaseAdvanced = "purchase_advanced"
	ModuleSalesAdvanced    = "sales_advanced"
	ModulePOS              = "pos"
	ModuleRestaurant       = "restaurant"
	ModuleWMS              = "wms"
	ModuleAssembly         = "assembly"
	ModuleManufacturing    = "manufacturing"
	ModuleCredit           = "credit"
	ModuleHR               = "hr"
	ModulePayroll          = "payroll"
	ModuleFixedAssets      = "fixed_assets"
	ModuleMultiCurrency    = "multi_currency"
	ModuleProjects         = "projects"
)

// area says who may use a permission.
type area struct {
	// modules own the permission: it is usable while at least one of them is on. None: always on.
	modules []string
	// platform: only the platform operator may do this; no tenant role holds it.
	platform bool
	// operator: left out of the owner wildcard; the operator may still grant it to a role.
	operator bool
	// all: usable only while every one of modules is on (a restaurant feature of the till).
	all bool
}

var (
	always       = area{}
	platformOnly = area{platform: true}
	operatorTier = area{operator: true}
)

func of(modules ...string) area { return area{modules: modules} }

// allOf owns a permission jointly: it is usable only while every module is on.
func allOf(modules ...string) area { return area{modules: modules, all: true} }

// permissionAreas maps a permission, or a prefix ending in "." (a module or a module.resource), to
// its area. The longest match wins. Every catalog permission must match an entry (core test), so a
// new resource is placed in a module on purpose. Always on: core masters, users, roles and settings;
// items and stock; Quick Purchase, Quick Sale, Receive Payment, Pay vendor, payables; accounting;
// the reports of those areas.
var permissionAreas = map[string]area{
	"core.company.create":            platformOnly, // the platform operator adds companies (super admin)
	"core.company.":                  always,       // the account's admin keeps company details, branches, warehouses
	"core.branch.":                   always,
	"core.warehouse.":                always,
	"core.user.":                     always, // users and what each role may see are the super admin's (ADR-0032)
	"core.user.create":               operatorTier,
	"core.user.edit":                 operatorTier,
	"core.user.reset_password":       operatorTier,
	"core.role.":                     always,
	"core.role.create":               operatorTier,
	"core.role.edit":                 operatorTier,
	"core.role.delete":               operatorTier,
	"core.party.":                    always,
	"core.customer.":                 always,
	"core.customer.set_credit_limit": of(ModuleCredit),
	"core.vendor.":                   always,
	"core.number_series.":            always,
	"core.currency.":                 of(ModuleMultiCurrency),
	"core.fiscal_period.":            always,
	"core.custom_field.":             always,
	"core.approval_rule.":            always,
	"core.template.":                 always,
	"core.import.":                   always,
	"core.webhook.":                  always,
	"core.api_key.":                  always,
	"core.notification_rule.":        always,
	"core.settings.":                 always,
	"core.job_run.":                  always,
	"core.attachment.":               always,

	"inventory.": always, // items, units, prices, promotions, lots, adjustments, transfers, landed cost

	"wms.": of(ModuleWMS),

	"purchase.quick_purchase.":     always,
	"purchase.bill.":               always, // payables: Quick Purchase posts a vendor bill
	"purchase.bill.override_match": of(ModulePurchaseAdvanced),
	"purchase.return.":             always,
	"purchase.price.":              always,
	"purchase.requisition.":        of(ModulePurchaseAdvanced),
	"purchase.rfq.":                of(ModulePurchaseAdvanced),
	"purchase.order.":              of(ModulePurchaseAdvanced),
	"purchase.grn.":                of(ModulePurchaseAdvanced),

	"sales.quick_sale.":           always,
	"sales.invoice.":              always,
	"sales.return.":               always,
	"sales.commission.":           always,
	"sales.profit.":               always,
	"sales.price.":                always,
	"sales.discount.":             always,
	"sales.credit.sell_on_credit": always, // every invoice left unpaid needs it, khata module or not
	"sales.credit.":               of(ModuleCredit),
	"sales.lead.":                 of(ModuleSalesAdvanced),
	"sales.quotation.":            of(ModuleSalesAdvanced),
	"sales.order.":                of(ModuleSalesAdvanced),
	"sales.delivery.":             of(ModuleSalesAdvanced),
	"sales.route.":                of(ModuleSalesAdvanced), // routes and van sales (X2, ADR-0049)
	"sales.preorder.":             always,                  // pre-orders with a deposit (X4, ADR-0053)
	"sales.target.":               of(ModuleSalesAdvanced),
	"sales.approval_note.":        of(ModuleCredit),
	"sales.loan.":                 of(ModuleCredit),
	"sales.installment_plan.":     of(ModuleCredit),
	"sales.reminder.":             of(ModuleCredit),
	"sales.bad_debt.":             of(ModuleCredit),

	"pos.":           of(ModulePOS),
	"pos.table.":     of(ModuleRestaurant), // dining tables (ADR-0035)
	"pos.menu.":      of(ModuleRestaurant), // menu choices (ADR-0038)
	"pos.delivery.":  allOf(ModulePOS, ModuleRestaurant),
	"pos.foodpanda.": allOf(ModulePOS, ModuleRestaurant), // orders from Foodpanda
	"pos.kitchen.":   allOf(ModulePOS, ModuleRestaurant), // kitchen stations, tickets, Kitchen Display (ADR-0041) // delivery orders, zones, riders (ADR-0040)

	"mfg.assembly.":    of(ModuleAssembly), // assembly, break bulk, mix, repack, disassembly, lot trace
	"mfg.bom.":         of(ModuleAssembly, ModuleManufacturing),
	"mfg.costing.":     of(ModuleAssembly, ModuleManufacturing),
	"mfg.work_order.":  of(ModuleManufacturing),
	"mfg.work_center.": of(ModuleManufacturing),
	"mfg.routing.":     of(ModuleManufacturing),
	"mfg.mrp.":         of(ModuleManufacturing),
	"mfg.subcontract.": of(ModuleManufacturing),

	"acct.account.":             always,
	"acct.journal.":             always,
	"acct.payment.":             always,
	"acct.receipt.":             always,
	"acct.expense.":             always,
	"acct.bank_account.":        always,
	"acct.cheque.":              always,
	"acct.bank_reconciliation.": always,
	"acct.tax.":                 always,
	"acct.cost_center.":         always,
	"acct.budget.":              always,
	"acct.posting_rule.":        always,
	"acct.period.":              always,
	"acct.year.":                always,
	"acct.fixed_asset.":         of(ModuleFixedAssets),
	"acct.fx.":                  of(ModuleMultiCurrency),

	"projects.": of(ModuleProjects), // projects, BOQ, site costs, progress bills (X11, ADR-0056)

	"hr.":      of(ModuleHR),
	"payroll.": of(ModulePayroll),

	"reports.exec.":         always,
	"reports.inventory.":    always,
	"reports.purchase.":     always,
	"reports.sales.":        always,
	"reports.acct.":         always,
	"reports.audit.":        always,
	"reports.profit.":       always,
	"reports.consolidated.": always,
	"reports.view.":         always,
	"reports.export":        always,
	"reports.schedule":      always,
	"reports.wms.":          of(ModuleWMS),
	"reports.pos.":          of(ModulePOS),
	"reports.mfg.":          of(ModuleAssembly, ModuleManufacturing),
	"reports.hr.":           of(ModuleHR, ModulePayroll),
	"reports.credit.":       of(ModuleCredit),
	"reports.projects.":     of(ModuleProjects),

	"audit.": always,
}

// lookupArea finds the entry for a permission: the permission itself, else its longest prefix.
func lookupArea(perm string) (area, bool) {
	if a, ok := permissionAreas[perm]; ok {
		return a, true
	}
	for i := len(perm) - 1; i > 0; i-- {
		if perm[i] == '.' {
			if a, ok := permissionAreas[perm[:i+1]]; ok {
				return a, true
			}
		}
	}
	return area{}, false
}

// PermissionModules returns the module keys that own a permission: it is usable in a company while
// at least one of them is on. None: always on. ok is false when the table does not cover the
// permission (it is then treated as always on).
func PermissionModules(perm string) (modules []string, ok bool) {
	a, ok := lookupArea(perm)
	return append([]string(nil), a.modules...), ok
}

// PlatformOnly reports whether only the platform operator may hold a permission: no tenant role can
// be given it and the owner wildcard does not include it.
func PlatformOnly(perm string) bool {
	a, _ := lookupArea(perm)
	return a.platform
}

// OperatorManaged reports whether the owner wildcard leaves a permission out (account structure and
// access): only the operator, or a role it was given to explicitly, holds it.
func OperatorManaged(perm string) bool {
	a, _ := lookupArea(perm)
	return a.operator
}

// platformOnlyPermissions lists the exact permissions reserved to the platform operator.
func platformOnlyPermissions() []string {
	return areaPermissions(func(a area) bool { return a.platform })
}

// operatorManagedPermissions lists the exact permissions the owner wildcard leaves out.
func operatorManagedPermissions() []string {
	return areaPermissions(func(a area) bool { return a.operator })
}

func areaPermissions(keep func(area) bool) []string {
	var out []string
	for p, a := range permissionAreas {
		if keep(a) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// switchedOff reports whether every module owning perm is in off.
func switchedOff(perm string, off map[string]bool) bool {
	if len(off) == 0 {
		return false
	}
	a, _ := lookupArea(perm)
	if len(a.modules) == 0 {
		return false
	}
	for _, m := range a.modules {
		if a.all && off[m] {
			return true
		}
		if !a.all && !off[m] {
			return false
		}
	}
	return !a.all
}

// ModulesOff reads core.companies.settings->'modules' and returns the keys switched off (false),
// sorted. Anything that is not an object of booleans counts as everything on; quick_flows cannot be
// switched off.
func ModulesOff(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var mods map[string]any
	if json.Unmarshal(raw, &mods) != nil {
		return nil
	}
	var off []string
	for k, v := range mods {
		if on, ok := v.(bool); ok && !on && k != "quick_flows" {
			off = append(off, k)
		}
	}
	sort.Strings(off)
	return off
}

var (
	catalogMu sync.RWMutex
	catalog   []string
)

// SetPermissionCatalog installs the permission catalog (the core module does, at start-up). The owner
// wildcard meets the module switches through it: every catalog permission of a switched-off module
// gets an explicit false entry next to "*".
func SetPermissionCatalog(perms []string) {
	catalogMu.Lock()
	catalog = append([]string(nil), perms...)
	catalogMu.Unlock()
}

func permissionCatalog() []string {
	catalogMu.RLock()
	defer catalogMu.RUnlock()
	return catalog
}

// effectivePermissions turns the permissions of the caller's roles into what the caller may do in
// the company whose switched-off modules are off. operator is the platform operator managing the
// account (its system user): it holds everything, platform-only and operator-managed included.
//
//   - granted: the roles' permissions without platform-only ones (with "*", they get false entries,
//     and so do operator-managed ones the roles do not name). Handing out roles is checked against it.
//   - perms: granted without the permissions of switched-off modules. An explicit holder loses the
//     entry; with "*" every such catalog permission gets a false entry, so "*" still covers
//     permissions added to the catalog later.
func effectivePermissions(roles map[string]bool, off []string, operator bool) (perms, granted map[string]bool) {
	const wildcard = "*"
	granted = make(map[string]bool, len(roles))
	if operator {
		granted[wildcard] = true
	}
	for p, on := range roles {
		if on && (operator || !PlatformOnly(p)) {
			granted[p] = true
		}
	}
	if granted[wildcard] && !operator {
		for _, p := range platformOnlyPermissions() {
			granted[p] = false
		}
		for _, p := range operatorManagedPermissions() {
			if !roles[p] {
				granted[p] = false
			}
		}
	}
	if len(off) == 0 {
		return granted, granted
	}
	offSet := make(map[string]bool, len(off))
	for _, m := range off {
		offSet[m] = true
	}
	perms = make(map[string]bool, len(granted))
	for p, v := range granted {
		if v && p != wildcard && switchedOff(p, offSet) {
			continue
		}
		perms[p] = v
	}
	if granted[wildcard] {
		for _, p := range permissionCatalog() {
			if switchedOff(p, offSet) {
				perms[p] = false
			}
		}
	}
	return perms, granted
}
