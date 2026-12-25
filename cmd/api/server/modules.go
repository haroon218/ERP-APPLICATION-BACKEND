package server

import (
	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/notify"
	"github.com/erp/erp/internal/modules/parties"
	"github.com/erp/erp/internal/modules/payroll"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/projects"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/reports"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/modules/templates"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/wiring"
)

// businessModules lists the route sets of the business modules, mounted under /api/v1 behind
// authentication and idempotency. To plug a module in, append its Mount function here.
//
// The core module (companies, users, roles, audit) is wired in server.go because it also needs the
// auth service and the platform token.
var businessModules = []httpx.Module{
	acct.Mount,
	inventory.Mount,
	parties.Mount,
	purchase.Mount,
	tax.Mount,
	sales.Mount,
	pos.Mount,
	mfg.Mount,
	wms.Mount,
	projects.Mount,
	hr.Mount,
	payroll.Mount,
	templates.Mount,
	reports.Mount,
	notify.Mount,
}

// Every new company gets the default chart of accounts and the default units, reason codes and
// category, inside the company-creation transaction.
func init() {
	// A shipment of a sales order posts its sales delivery in the shipment's transaction.
	wms.SalesDeliverer = wiring.NewSalesDeliverer()

	core.RegisterCompanySeeder("acct", acct.SeedCompany)
	core.RegisterCompanySeeder("inventory", inventory.SeedCompany)

	// Industry template sections (docs/03 §5.1), applied after the seeders. The chart comes first so
	// reason codes can rely on its account roles.
	core.RegisterTemplateSection("chart_of_accounts", acct.ApplyChartTemplate)
	core.RegisterAdditiveTemplateSection("uoms", inventory.ApplyUomTemplate)
	core.RegisterTemplateSection("categories", inventory.ApplyCategoryTemplate)
	core.RegisterAdditiveTemplateSection("reason_codes", inventory.ApplyReasonCodeTemplate)

	core.RegisterStarter("asset_categories", "fixed_assets", "SELECT EXISTS (SELECT 1 FROM acct.asset_categories WHERE company_id = $1)", acct.StartAssetCategories)

	// The first steps Home shows a new company, in the order it takes them.
	exists := func(from string) string { return "SELECT EXISTS (SELECT 1 FROM " + from + " WHERE company_id = $1)" }
	core.RegisterSetupStep(
		core.SetupStep{Key: "company", Done: `SELECT coalesce(legal_name, '') <> '' OR coalesce(tax_id, '') <> '' FROM core.companies WHERE id = $1`},
		core.SetupStep{Key: "items", Done: exists("inventory.items")},
		core.SetupStep{Key: "recipes", Module: "assembly", Done: exists("mfg.boms")},
		core.SetupStep{Key: "stock", Done: exists("inventory.stock_balances")},
		core.SetupStep{Key: "till", Module: "pos", Done: exists("pos.shifts")},
		core.SetupStep{Key: "bins", Module: "wms", Done: `SELECT count(*) > 1 FROM wms.bins WHERE company_id = $1 AND deleted_at IS NULL AND NOT is_system`},
		core.SetupStep{Key: "work_order", Module: "manufacturing", Done: exists("mfg.work_orders")},
		core.SetupStep{Key: "project", Module: "projects", Done: exists("projects.projects")},
		core.SetupStep{Key: "employees", Module: "hr", Done: exists("hr.employees")},
		core.SetupStep{Key: "payroll", Module: "payroll", Done: exists("payroll.runs")},
		core.SetupStep{Key: "assets", Module: "fixed_assets", Done: exists("acct.fixed_assets")},
		core.SetupStep{Key: "sale", Done: exists("sales.invoices")},
	)
}
