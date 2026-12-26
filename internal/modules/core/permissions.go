// Package core is the administration module: tenants, companies, branches, warehouses, users,
// roles and fiscal periods.
package core

import (
	"path"
	"sort"
	"strings"

	"github.com/erp/erp/internal/platform/auth"
)

// Permissions follow module.resource.action (docs/15-security-and-rbac.md).
// Constants exist for the permissions checked in Go code; the full list comes from AllPermissions.
const (
	PermAll = "*" // owner: every permission, including ones added later (not platform-only ones, nor those of switched-off modules)

	PermCompanyView            = "core.company.view"
	PermCompanyCreate          = "core.company.create"
	PermCompanyEdit            = "core.company.edit"
	PermBranchView             = "core.branch.view"
	PermBranchCreate           = "core.branch.create"
	PermBranchEdit             = "core.branch.edit"
	PermBranchDelete           = "core.branch.delete"
	PermWarehouseView          = "core.warehouse.view"
	PermWarehouseCreate        = "core.warehouse.create"
	PermWarehouseEdit          = "core.warehouse.edit"
	PermWarehouseDelete        = "core.warehouse.delete"
	PermUserView               = "core.user.view"
	PermUserCreate             = "core.user.create"
	PermUserEdit               = "core.user.edit"
	PermUserResetPassword      = "core.user.reset_password"
	PermRoleView               = "core.role.view"
	PermRoleCreate             = "core.role.create"
	PermRoleEdit               = "core.role.edit"
	PermRoleDelete             = "core.role.delete"
	PermPartyView              = "core.party.view"
	PermPartyCreate            = "core.party.create"
	PermPartyEdit              = "core.party.edit"
	PermFiscalPeriodView       = "core.fiscal_period.view"
	PermFiscalPeriodClose      = "core.fiscal_period.close"
	PermFiscalPeriodReopen     = "core.fiscal_period.reopen"
	PermCustomerSetCreditLimit = "core.customer.set_credit_limit"
	PermSettingsManage         = "core.settings.manage"
	PermJobRunView             = "core.job_run.view"
	PermAttachmentDelete       = "core.attachment.delete"

	PermInventoryCostView        = "inventory.cost.view"
	PermInventoryItemEditPrice   = "inventory.item.edit_price"
	PermInventoryWriteOff        = "inventory.adjustment.write_off"
	PermInventoryAllowNegative   = "inventory.stock.allow_negative"
	PermInventoryOpeningPost     = "inventory.opening.post"
	PermPurchasePriceView        = "purchase.price.view"
	PermSalesProfitView          = "sales.profit.view"
	PermSalesPriceOverride       = "sales.price.override"
	PermSalesPriceBelowMin       = "sales.price.below_min"
	PermSalesDiscountApply       = "sales.discount.apply"
	PermSalesDiscountOverLimit   = "sales.discount.over_limit"
	PermSalesSellOnCredit        = "sales.credit.sell_on_credit"
	PermSalesOverrideCreditLimit = "sales.credit.override_limit"
	PermSalesBadDebtWriteOff     = "sales.bad_debt.write_off"
	PermAcctJournalPostManual    = "acct.journal.post_manual"
	PermAcctJournalReverse       = "acct.journal.reverse"
	PermAcctPaymentAllocate      = "acct.payment.allocate"
	PermPayrollSalaryView        = "payroll.salary.view"
	PermAuditLogView             = "audit.log.view"
	PermReportsExport            = "reports.export"
)

var standardActions = []string{"view", "create", "edit", "delete", "post", "cancel", "approve", "export", "print"}

var resources = map[string][]string{
	"core":      {"company", "branch", "warehouse", "user", "role", "party", "customer", "vendor", "number_series", "currency", "fiscal_period", "custom_field", "approval_rule", "template", "import", "webhook", "api_key", "notification_rule"},
	"inventory": {"item", "category", "uom", "price_list", "promotion", "markdown", "warranty", "lot", "adjustment", "transfer", "landed_cost", "reason_code"},
	"wms":       {"bin", "putaway_rule", "asn", "gate_entry", "qc", "task", "wave", "package", "shipment", "count"},
	"purchase":  {"requisition", "rfq", "order", "grn", "bill", "return", "quick_purchase"},
	"sales":     {"lead", "quotation", "order", "delivery", "invoice", "return", "quick_sale", "approval_note", "loan", "installment_plan", "commission", "reminder", "route", "target", "preorder"},
	"pos":       {"register", "shift", "sale", "cash_movement", "held_cart"},
	"mfg":       {"bom", "assembly", "work_order", "work_center", "routing", "mrp", "subcontract"},
	"acct":      {"account", "journal", "payment", "receipt", "expense", "bank_account", "cheque", "bank_reconciliation", "tax", "cost_center", "budget", "fixed_asset", "posting_rule"},
	"hr":        {"employee", "department", "shift", "roster", "attendance", "leave_type", "leave_request", "holiday"},
	"payroll":   {"component", "structure", "salary", "run", "payslip", "loan", "tax_slab"},
	"projects":  {"project", "entry"},
}

var specialPermissions = []string{
	"core.fiscal_period.close", "core.fiscal_period.reopen", "core.user.reset_password", "core.customer.set_credit_limit",
	"core.settings.manage", "core.attachment.delete", "core.job_run.view",
	"inventory.cost.view", "inventory.item.edit_price", "inventory.adjustment.write_off", "inventory.stock.allow_negative",
	"inventory.opening.post", "inventory.transfer.receive",
	"wms.task.assign", "wms.task.execute", "wms.count.approve_variance", "wms.count.freeze", "wms.qc.decide",
	"purchase.bill.override_match", "purchase.price.view",
	"sales.profit.view", "sales.price.override", "sales.price.below_min", "sales.discount.apply", "sales.discount.over_limit",
	"sales.credit.sell_on_credit", "sales.credit.override_limit", "sales.return.without_invoice", "sales.bad_debt.write_off",
	"pos.shift.open", "pos.shift.close", "pos.shift.close_other", "pos.sale.void", "pos.sale.refund", "pos.drawer.open",
	"pos.report.x", "pos.report.z", "pos.override.grant", "pos.cash.move", "pos.register.manage", "pos.return.create",
	"pos.discount.override", "pos.shift.approve_variance", "pos.catalog.sync", // checked by the POS module in Go code
	"mfg.assembly.edit_recipe_on_run", "mfg.work_order.release", "mfg.work_order.close", "mfg.mrp.run", "mfg.costing.view",
	"acct.journal.post_manual", "acct.journal.reverse", "acct.payment.allocate", "acct.period.post_closed", "acct.year.close", "acct.fx.revalue",
	"hr.attendance.edit_manual", "hr.attendance.lock", "hr.employee.view_sensitive",
	"payroll.salary.view", "payroll.run.compute", "payroll.run.pay", "payroll.run.override_sod",
	"reports.exec.view", "reports.inventory.view", "reports.wms.view", "reports.purchase.view", "reports.sales.view",
	"reports.pos.view", "reports.mfg.view", "reports.acct.view", "reports.hr.view", "reports.audit.view",
	"reports.credit.view", "reports.profit.view", "reports.export", "reports.schedule", "reports.view.share", "reports.consolidated.view",
	"audit.log.view",
	// mfg (session 5 round 1)
	"mfg.mrp.convert",
	// pos (session 5 round 1)
	"pos.return.no_receipt",
	"pos.stored_value.manage",
	"pos.fiscal.manage",
	"pos.table.manage",
	// restaurant menu choices (R1, ADR-0038)
	"pos.menu.manage",
	// restaurant delivery (R3, ADR-0040)
	"pos.delivery.view", "pos.delivery.dispatch", "pos.delivery.setup",
	// restaurant kitchens (R4, ADR-0041)
	"pos.kitchen.view", "pos.kitchen.send", "pos.kitchen.prepare", "pos.kitchen.void", "pos.kitchen.setup",
	"pos.kitchen.accept", "pos.kitchen.reject", "pos.kitchen.sold_out",
	"pos.foodpanda.manage",
	// coupons (R5, ADR-0042)
	"pos.coupon.manage",
	// projects (X11, ADR-0056)
	"reports.projects.view",
}

var (
	allPermissions []string
	permissionSet  map[string]bool
)

func init() {
	permissionSet = make(map[string]bool)
	for module, rs := range resources {
		for _, res := range rs {
			for _, a := range standardActions {
				permissionSet[module+"."+res+"."+a] = true
			}
		}
	}
	for _, p := range specialPermissions {
		permissionSet[p] = true
	}
	for p := range permissionSet {
		allPermissions = append(allPermissions, p)
	}
	sort.Strings(allPermissions)
	// The owner wildcard loses the permissions of switched-off modules through the catalog (ADR-0032).
	auth.SetPermissionCatalog(allPermissions)
}

// AllPermissions returns the fixed catalog, sorted.
func AllPermissions() []string { return append([]string(nil), allPermissions...) }

// GrantablePermissions returns the catalog without the platform-only permissions (creating a
// company): what a tenant role can hold. The role editor lists these.
func GrantablePermissions() []string {
	out := make([]string, 0, len(allPermissions))
	for _, p := range allPermissions {
		if !auth.PlatformOnly(p) {
			out = append(out, p)
		}
	}
	return out
}

// IsPermission reports whether p is in the catalog (or is the owner wildcard).
func IsPermission(p string) bool { return p == PermAll || permissionSet[p] }

// expand returns the catalog permissions that match any include pattern and no exclude pattern.
// Patterns are dot-separated with * standing for one whole segment, e.g. "sales.*.view".
// A pattern ending in ".**" matches everything under the prefix.
func expand(include []string, exclude ...string) []string {
	match := func(pat, p string) bool {
		if strings.HasSuffix(pat, ".**") {
			return strings.HasPrefix(p, strings.TrimSuffix(pat, "**"))
		}
		ok, _ := path.Match(strings.ReplaceAll(pat, ".", "/"), strings.ReplaceAll(p, ".", "/"))
		return ok
	}
	var out []string
	for _, p := range allPermissions {
		if auth.PlatformOnly(p) {
			continue // no tenant role holds these
		}
		in := false
		for _, pat := range include {
			if match(pat, p) {
				in = true
				break
			}
		}
		if !in {
			continue
		}
		for _, pat := range exclude {
			if match(pat, p) {
				in = false
				break
			}
		}
		if in {
			out = append(out, p)
		}
	}
	return out
}

// DefaultRole is a role seeded for every tenant with is_system = true.
type DefaultRole struct {
	Code        string
	Name        string
	Permissions []string
}

// DefaultRoles implements the matrix in docs/15-security-and-rbac.md §3.1.
func DefaultRoles() []DefaultRole {
	return []DefaultRole{
		{Code: "owner", Name: "Owner", Permissions: []string{PermAll}},
		{Code: "manager", Name: "Manager", Permissions: expand(
			[]string{
				"core.*.view", "core.party.*", "core.customer.*", "core.vendor.*", "core.template.*", "core.number_series.*",
				"core.custom_field.*", "core.customer.set_credit_limit",
				"inventory.**", "wms.**", "purchase.**", "sales.**", "pos.**", "mfg.**", "projects.**",
				"acct.*.view", "acct.payment.*", "acct.receipt.*", "acct.expense.*", "acct.payment.allocate",
				"hr.**", "reports.**",
			},
			"sales.bad_debt.write_off", "reports.audit.view", "hr.employee.view_sensitive",
		)},
		{Code: "accountant", Name: "Accountant", Permissions: expand(
			[]string{
				"core.party.*", "core.customer.*", "core.vendor.*", "core.company.view", "core.branch.view", "core.warehouse.view",
				"core.fiscal_period.*", "core.currency.*",
				"inventory.*.view", "inventory.cost.view",
				"purchase.*.view", "purchase.bill.*", "purchase.return.*", "purchase.quick_purchase.*", "purchase.price.view",
				"sales.**", "pos.*.view", "pos.report.x", "pos.report.z", "mfg.*.view", "mfg.costing.view", "projects.**", "reports.projects.view",
				"acct.**", "payroll.run.post", "payroll.run.view", "payroll.run.pay", "payroll.payslip.view", "payroll.salary.view",
				"reports.acct.view", "reports.credit.view", "reports.profit.view", "reports.purchase.view", "reports.sales.view",
				"reports.export", "audit.log.view",
			},
			"sales.credit.override_limit", "sales.discount.over_limit", "sales.price.override", "sales.price.below_min",
			"core.party.delete", "core.customer.delete", "core.vendor.delete",
		)},
		{Code: "cashier", Name: "Cashier", Permissions: expand([]string{
			"core.party.view", "core.customer.view", "core.customer.create",
			"inventory.item.view", "inventory.category.view", "inventory.price_list.view",
			"sales.quick_sale.view", "sales.quick_sale.create", "sales.quick_sale.post", "sales.quick_sale.print",
			"sales.invoice.view", "sales.invoice.print", "sales.return.view", "sales.return.create",
			"sales.discount.apply", "sales.credit.sell_on_credit",
			"pos.sale.view", "pos.sale.create", "pos.sale.post", "pos.sale.print", "pos.held_cart.*", "pos.cash_movement.view",
			"pos.cash_movement.create", "pos.cash.move", "pos.return.create", "pos.shift.view", "pos.shift.open", "pos.shift.close", "pos.drawer.open", "pos.report.x",
			"pos.delivery.view", "pos.delivery.dispatch",
			"pos.kitchen.view", "pos.kitchen.send", "pos.kitchen.prepare", "pos.kitchen.accept", "pos.kitchen.reject", "pos.kitchen.sold_out",
			"acct.receipt.view", "acct.receipt.create", "acct.receipt.post", "acct.receipt.print",
			"reports.pos.view",
		})},
		{Code: "storekeeper", Name: "Storekeeper", Permissions: expand(
			[]string{
				"core.party.view", "core.vendor.view", "core.warehouse.view",
				"inventory.item.view", "inventory.category.view", "inventory.uom.view", "inventory.lot.*",
				"inventory.adjustment.view", "inventory.adjustment.create", "inventory.adjustment.edit", "inventory.adjustment.post",
				"inventory.transfer.*", "inventory.transfer.receive", "inventory.reason_code.view",
				"purchase.order.view", "purchase.grn.*",
				"wms.**", "mfg.assembly.*", "mfg.bom.view", "mfg.work_order.view",
				"reports.inventory.view", "reports.wms.view",
			},
			"wms.count.approve_variance", "inventory.transfer.approve", "inventory.adjustment.approve",
		)},
		{Code: "hr", Name: "HR", Permissions: expand([]string{"hr.**", "payroll.**", "core.branch.view", "reports.hr.view", "reports.export"}, "payroll.run.override_sod")},
		{Code: "picker", Name: "Picker", Permissions: expand([]string{
			"inventory.item.view", "wms.task.view", "wms.task.execute", "wms.bin.view", "wms.package.view", "wms.package.create",
		})},
	}
}
