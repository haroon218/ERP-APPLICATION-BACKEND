package apitest

import (
	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/notify"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/projects"
	"github.com/erp/erp/internal/modules/reports"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/modules/tax"
	"github.com/erp/erp/internal/modules/wms"
)

// Routes mounted after the first spec run (accounting, tax, attachments, notifications, saved and
// consolidated report views, and the session 2–3 additions of the other modules). Same rules as
// spec_routes_test.go.

// Mirrors of unexported request and response bodies.
type (
	tax_CodeBody struct {
		tax.CodeInput
		EffectiveFrom string `json:"effective_from"` // YYYY-MM-DD
	}
	tax_RateBody struct {
		EffectiveFrom string `json:"effective_from"` // YYYY-MM-DD
		Rate          string `json:"rate"`
	}
	tax_CalcBody struct {
		tax.PreviewInput
		DocDate string `json:"doc_date"` // YYYY-MM-DD
	}
	acct_AutoMatchResult struct {
		Matched int `json:"matched"`
	}
	notify_UnreadCount struct {
		Unread int  `json:"unread"`
		Capped bool `json:"capped"`
	}
	notify_Marked struct {
		Marked int `json:"marked"`
	}
	wms_PullBody struct {
		WarehouseID uuid.UUID `json:"warehouse_id"`
		TaskTypes   []string  `json:"task_types"`
	}
)

func moreRouteGroups() []group {
	salesDocs := append(qs("customer_id:uuid", "status", "from:date", "to:date", "below_cost:bool"), paging...)
	taxVersion := qs("version:int!")
	return []group{
		{tag: "core", prefix: "/api/v1", sec: secBearer, ops: []op{
			{m: "GET", p: "/industry-templates", sum: "Industry templates (onboarding wizard and company form)", out: core.IndustryTemplate{}, wrap: wrapItems},
		}},
		{tag: "platform", prefix: "/api/v1", sec: secPlatform, ops: []op{
			{m: "GET", p: "/platform/industry-templates", sum: "Industry templates (operator)", out: core.IndustryTemplate{}, wrap: wrapItems},
		}},
		{tag: "attachments", tagDesc: "Files attached to records. The view and upload permission depends on ?entity=.", prefix: "/api/v1", sec: secCompany, ops: []op{
			{m: "GET", p: "/attachments", sum: "Attachments of a record, newest first", perm: "the record kind's view permission",
				q: append(qs("entity!", "entity_id:uuid!"), paging...), out: core.Attachment{}, wrap: wrapItems},
			{m: "POST", p: "/attachments", sum: "Attach a file to a record", desc: "multipart/form-data with a part named file and an optional note.",
				perm: "the record kind's upload permission", q: qs("entity!", "entity_id:uuid!"), inCT: "multipart/form-data", out: core.Attachment{}},
			{m: "GET", p: "/attachments/{id}", sum: "Get an attachment", out: core.Attachment{}},
			{m: "GET", p: "/attachments/{id}/content", sum: "Download an attachment", outCT: "application/octet-stream", st: 200},
			{m: "GET", p: "/attachments/{id}/link", sum: "A short-lived signed download link (not cacheable)", out: core.AttachmentLink{}},
			{m: "DELETE", p: "/attachments/{id}", sum: "Delete an attachment", perm: core.PermAttachmentDelete},
		}},
		{tag: "attachments", prefix: "/api/v1", sec: secPublic, ops: []op{
			{m: "GET", p: "/files/{token}", sum: "Download through a signed link", outCT: "application/octet-stream", st: 200},
		}},
		{tag: "notifications", tagDesc: "The caller's notification inbox and the company's notification rules.", prefix: "/api/v1/core", sec: secCompany, ops: []op{
			{m: "GET", p: "/notifications", sum: "My notifications, newest first", q: append(qs("unread:bool"), paging...), out: notify.Page[notify.Notification]{}},
			{m: "GET", p: "/notifications/unread-count", sum: "How many notifications are unread", out: notify_UnreadCount{}},
			{m: "POST", p: "/notifications/read-all", sum: "Mark every notification read", out: notify_Marked{}, st: 200},
			{m: "POST", p: "/notifications/{id}/read", sum: "Mark one notification read", st: 204},
			{m: "GET", p: "/notification-rules", sum: "Notification rules", perm: notify.PermRuleView, q: append(qs("event_type"), paging...), out: notify.Page[notify.Rule]{}},
			{m: "GET", p: "/notification-rules/event-types", sum: "Events a rule can react to", perm: notify.PermRuleView, out: notify.EventType{}, wrap: wrapItems},
			{m: "POST", p: "/notification-rules", sum: "Create a notification rule", perm: notify.PermRuleCreate, in: notify.RuleInput{}, out: notify.Rule{}},
			{m: "GET", p: "/notification-rules/{id}", sum: "Get a notification rule", perm: notify.PermRuleView, out: notify.Rule{}},
			{m: "PUT", p: "/notification-rules/{id}", sum: "Update a notification rule", perm: notify.PermRuleEdit, in: notify.RuleInput{}, out: notify.Rule{}},
			{m: "DELETE", p: "/notification-rules/{id}", sum: "Delete a notification rule", perm: notify.PermRuleDelete},
		}},
		{tag: "inventory", prefix: "/api/v1/inventory", sec: secCompany, ops: []op{
			{m: "GET", p: "/items/{id}/planning", sum: "Planning settings of an item (safety stock, lead time, lot sizing)", perm: "inventory.item.view", out: inventory.ItemPlanning{}},
			{m: "PUT", p: "/items/{id}/planning", sum: "Set the planning settings of an item", perm: "inventory.item.edit", in: inventory.ItemPlanningInput{}, out: inventory.ItemPlanning{}},
			{m: "PUT", p: "/lots/{id}/potency", sum: "Record a lot's strength in percent (0 clears it)", perm: "inventory.lot.edit", in: inventory.LotPotencyInput{}, st: 204},
			{m: "PUT", p: "/lots/{id}/status", sum: "Set a lot's status (available, quarantine, expired, …)", perm: "inventory.lot.edit", in: inventory.LotStatusInput{}, st: 204},
		}},
		{tag: "sales", prefix: "/api/v1/sales", sec: secCompany, ops: []op{
			{m: "GET", p: "/quotations", sum: "List quotations", perm: "sales.quotation.view", q: salesDocs, out: sales.QuotationRow{}, wrap: wrapItems},
			{m: "GET", p: "/orders", sum: "List sales orders", perm: "sales.order.view", q: salesDocs, out: sales.OrderRow{}, wrap: wrapItems},
			{m: "GET", p: "/deliveries", sum: "List deliveries", desc: "cost_total is zero without sales.profit.view.", perm: "sales.delivery.view", q: salesDocs, out: sales.DeliveryRow{}, wrap: wrapItems},
			{m: "GET", p: "/returns", sum: "List sales returns", desc: "cost_total is zero without sales.profit.view.", perm: "sales.return.view", q: salesDocs, out: sales.ReturnRow{}, wrap: wrapItems},
		}},
		{tag: "pos", prefix: "/api/v1/pos", sec: secCompany, ops: []op{
			{m: "GET", p: "/registers/{id}/bootstrap", sum: "Everything an offline register needs to start", perm: "pos.catalog.sync, pos.sale.create or pos.register.manage",
				q: qs("limit"), out: pos.Bootstrap{}},
			{m: "GET", p: "/catalog", sum: "Catalog delta feed of a register (keyset by change)", perm: "pos.catalog.sync, pos.sale.create or pos.register.manage",
				q: append(qs("terminal_id:uuid!"), paging...), out: pos.CatalogPage{}},
		}},
		{tag: "mfg", prefix: "/api/v1/mfg", sec: secCompany, ops: []op{
			{m: "POST", p: "/disassemblies", sum: "Disassemble a finished item into its components", perm: "mfg.assembly.create", in: mfg.DisassembleInput{}, out: mfg.Result{}},
			{m: "GET", p: "/work-orders/{id}/trace", sum: "Lots consumed and produced by a work order", perm: "mfg.work_order.view", out: mfg.WorkOrderTrace{}},
			{m: "POST", p: "/work-orders/{id}/inspections", sum: "Accept or reject output held for QC", perm: "mfg.work_order.post", in: mfg.InspectInput{}, out: mfg.WorkOrder{}, st: 200},
		}},
		{tag: "wms", prefix: "/api/v1/wms", sec: secCompany, ops: []op{
			{m: "POST", p: "/tasks/next", sum: "Take the next open task (handheld)", desc: "204 when there is no task to take.", perm: wms.PermTaskExecute,
				in: wms_PullBody{}, out: wms.Task{}, st: 200},
			{m: "POST", p: "/warehouses/{id}/setup", sum: "Create the system bins (RECV, QC, STAGE, DMG) of a warehouse", perm: wms.PermBinCreate, out: wms.Bin{}, wrap: wrapData, st: 200},
		}},
		{tag: "hr", prefix: "/api/v1/hr", sec: secCompany, ops: []op{
			{m: "GET", p: "/rosters", sum: "Roster entries by day and employee", perm: hr.PermRosterView + " or " + hr.PermRosterEdit,
				q: append(qs("from:date", "to:date", "employee_id:uuid"), paging...), out: hr.RosterRow{}, wrap: wrapItems},
		}},
		{tag: "projects", tagDesc: "Projects with a budget and a bill of quantities, and what happens on them: materials issued to site, subcontractor bills with retention, timesheets, other costs, progress bills and retention releases (X11). Dates in bodies are RFC 3339.", prefix: "/api/v1/projects", sec: secCompany, ops: []op{
			{m: "GET", p: "/", sum: "Projects with their totals", desc: "Newest first, at most 500.", perm: "projects.project.view", q: qs("status"), out: projects.Project{}, wrap: wrapItems},
			{m: "POST", p: "/", sum: "Create a project", desc: "With its budget per cost type and its bill of quantities.", perm: "projects.project.create", in: projects.ProjectInput{}, out: projects.Project{}},
			{m: "GET", p: "/{id}", sum: "A project with its bill of quantities and totals", perm: "projects.project.view", out: projects.Project{}},
			{m: "PUT", p: "/{id}", sum: "Change a project", desc: "Details, budget and status (open or closed). With boq, the bill of quantities becomes the list given: a billed line cannot be removed or go below what is billed.", perm: "projects.project.edit", in: projects.ProjectInput{}, out: projects.Project{}},
			{m: "POST", p: "/{id}/entries", sum: "Record something on a project", desc: "kind: material (stock leaves for the site at cost), subcontract (a subcontractor's bill; the project's retention percentage is held back), labor (a timesheet: worker, hours, rate), expense (paid from cash or bank), bill (a progress bill by BOQ quantity; the customer holds the retention), retention_release (retention now owed to the subcontractor), retention_bill (retention now due from the customer), time_bill (everything billable not billed yet: timesheet hours at their bill rate and costs marked billable; customer advances are applied). Each posts one journal.", perm: "projects.entry.create", in: projects.EntryInput{}, out: projects.Entry{}},
			{m: "GET", p: "/entries", sum: "Project entries, newest first", desc: "cursor is the id of the last entry of the previous page (next_cursor).", perm: "projects.entry.view", q: append(qs("project_id:uuid", "kind"), paging...), out: projects.Entry{}, wrap: wrapItems},
			{m: "GET", p: "/entries/{id}", sum: "A project entry with its lines", perm: "projects.entry.view", out: projects.Entry{}},
		}},
		{tag: "reports", prefix: "/api/v1/reports", sec: secCompany, ops: []op{
			{m: "GET", p: "/consolidated/financial", sum: "Financial statements side by side for several companies", perm: reports.PermConsolidated,
				q: append(qs("companies"), dateRange...), out: reports.Consolidated{}},
			{m: "GET", p: "/consolidated/operations", sum: "Sales and stock side by side for several companies", perm: reports.PermConsolidated,
				q: append(qs("companies"), dateRange...), out: reports.Consolidated{}},
			{m: "GET", p: "/views", sum: "Saved views the caller may see", q: paging, out: reports.Page[reports.SavedView]{}},
			{m: "GET", p: "/{report}/views", sum: "Saved views of one report", perm: "the report's permission", q: paging, out: reports.Page[reports.SavedView]{}},
			{m: "POST", p: "/{report}/views", sum: "Save a view of a report", perm: "the report's permission (reports.view.share to share)", in: reports.ViewInput{}, out: reports.SavedView{}},
			{m: "GET", p: "/views/{id}", sum: "Get a saved view", out: reports.SavedView{}},
			{m: "PUT", p: "/views/{id}", sum: "Update a saved view", in: reports.ViewInput{}, out: reports.SavedView{}},
			{m: "DELETE", p: "/views/{id}", sum: "Delete a saved view"},
			{m: "GET", p: "/views/{id}/run", sum: "Run a saved view", desc: "format=csv|xlsx exports the whole report; other parameters override the view's filters.",
				q: append(qs("format:json|csv|xlsx"), paging...), out: reports.ViewRun{}, outCT: "text/csv,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		}},
		{tag: "tax", tagDesc: "Tax codes with dated rates, tax groups, settings, item/category/party assignments, calculation preview, the tax register and the return summary. Dates are YYYY-MM-DD.",
			prefix: "/api/v1/tax", sec: secCompany, ops: []op{
				{m: "GET", p: "/codes", sum: "Tax codes", perm: tax.PermView, q: append(qs("kind", "active:bool", "as_of:date"), paging...), out: tax.Code{}, wrap: wrapItems},
				{m: "POST", p: "/codes", sum: "Create a tax code", perm: tax.PermCreate, in: tax_CodeBody{}, out: tax.Code{}},
				{m: "GET", p: "/codes/{id}", sum: "Get a tax code with every rate", perm: tax.PermView, out: tax.Code{}},
				{m: "PUT", p: "/codes/{id}", sum: "Update a tax code", perm: tax.PermEdit, q: taxVersion, in: tax.CodeInput{}, out: tax.Code{}},
				{m: "POST", p: "/codes/{id}/rates", sum: "A new rate from a date on", perm: tax.PermEdit, in: tax_RateBody{}, out: tax.Code{}},
				{m: "DELETE", p: "/codes/{id}/rates/{rate_id}", sum: "Delete a future rate", perm: tax.PermDelete, out: tax.Code{}, st: 200},
				{m: "GET", p: "/groups", sum: "Tax groups", perm: tax.PermView, q: append(qs("active:bool"), paging...), out: tax.Group{}, wrap: wrapItems},
				{m: "POST", p: "/groups", sum: "Create a tax group", perm: tax.PermCreate, in: tax.GroupInput{}, out: tax.Group{}},
				{m: "GET", p: "/groups/{id}", sum: "Get a tax group", perm: tax.PermView, out: tax.Group{}},
				{m: "PUT", p: "/groups/{id}", sum: "Update a tax group", perm: tax.PermEdit, q: taxVersion, in: tax.GroupInput{}, out: tax.Group{}},
				{m: "GET", p: "/settings", sum: "Tax settings of the company", perm: tax.PermView, out: tax.Settings{}},
				{m: "PUT", p: "/settings", sum: "Save the tax settings", perm: tax.PermEdit, in: tax.Settings{}, out: tax.Settings{}},
				{m: "GET", p: "/assignments", sum: "Tax assignments of items, categories and parties", perm: tax.PermView,
					q: append(qs("target_type:item|category|party"), paging...), out: tax.Assignment{}, wrap: wrapItems},
				{m: "GET", p: "/assignments/{type}/{id}", sum: "The tax assignment of an item, category or party", perm: tax.PermView, out: tax.Assignment{}},
				{m: "PUT", p: "/assignments/{type}/{id}", sum: "Save a tax assignment", perm: tax.PermEdit, in: tax.Assignment{}, out: tax.Assignment{}},
				{m: "DELETE", p: "/assignments/{type}/{id}", sum: "Remove a tax assignment", perm: tax.PermDelete},
				{m: "POST", p: "/calc", sum: "Preview the tax of a document", perm: tax.PermView + " or permission to create a sales or purchase document",
					in: tax_CalcBody{}, out: tax.Preview{}, st: 200},
				{m: "GET", p: "/register", sum: "Tax register, newest first", perm: tax.PermView + " or reports.acct.view",
					q: append(qs("direction", "kind", "tax_code_id:uuid", "party_id:uuid", "source_type", "source_id:uuid", "from:date", "to:date"), paging...), out: tax.Entry{}, wrap: wrapItems},
				{m: "GET", p: "/summary", sum: "Tax return summary for a period", perm: tax.PermView + " or reports.acct.view", q: qs("from:date!", "to:date!"), out: tax.Summary{}},
			}},
		{tag: "acct", tagDesc: "Chart of accounts, journals, receipts and payments, expenses, party ledgers, financial statements, banking, cheques, reconciliation and year-end close. Dates in query strings are YYYY-MM-DD.",
			prefix: "/api/v1/acct", sec: secCompany, ops: []op{
				{m: "GET", p: "/accounts", sum: "Chart of accounts (by code)", perm: acct.PermAccountView + " or " + acct.PermExpenseCreate, q: append(qs("type", "q", "active:bool"), paging...), out: acct.Account{}, wrap: wrapItems},
				{m: "POST", p: "/accounts", sum: "Create an account", perm: acct.PermAccountCreate, in: acct.AccountInput{}, out: acct.Account{}},
				{m: "GET", p: "/accounts/{id}", sum: "Get an account", perm: acct.PermAccountView, out: acct.Account{}},
				{m: "PUT", p: "/accounts/{id}", sum: "Update an account", perm: acct.PermAccountEdit, in: acct.AccountInput{}, out: acct.Account{}},
				{m: "GET", p: "/account-roles", sum: "Posting roles and the accounts they post to", perm: acct.PermAccountView, out: acct.RoleMapping{}, wrap: wrapItems},
				{m: "PUT", p: "/account-roles/{role}", sum: "Point a posting role at an account", perm: acct.PermAccountEdit, in: acct.RoleInput{}, out: acct.RoleMapping{}},
				{m: "POST", p: "/journals", sum: "Post a manual journal", desc: "Control accounts (stock, receivables, payables, GRNI) are refused.", perm: acct.PermJournalPostManual,
					in: acct.ManualJournalInput{}, out: acct.JournalDetail{}},
				{m: "GET", p: "/journals", sum: "Journals, newest first", perm: acct.PermJournalView, q: append(qs("source", "kind", "from:date", "to:date"), paging...), out: acct.JournalSummary{}, wrap: wrapItems},
				{m: "GET", p: "/journals/{id}", sum: "Get a journal with its lines", perm: acct.PermJournalView, out: acct.JournalDetail{}},
				{m: "POST", p: "/journals/{id}/reverse", sum: "Reverse a journal", perm: acct.PermJournalReverse, in: acct.ReverseInput{}, out: acct.JournalDetail{}},
				{m: "POST", p: "/receipts", sum: "Receive money from a customer", perm: acct.PermReceiptCreate, in: acct.MoneyInput{}, out: acct.MoneyResult{}},
				{m: "POST", p: "/payments", sum: "Pay a vendor", perm: acct.PermPaymentCreate, in: acct.MoneyInput{}, out: acct.MoneyResult{}},
				{m: "POST", p: "/vendor-payments", sum: "Pay a vendor (same as /payments)", perm: acct.PermPaymentCreate, in: acct.MoneyInput{}, out: acct.MoneyResult{}},
				{m: "GET", p: "/fixed-assets/categories", sum: "Asset categories with their depreciation method", desc: "A company without categories gets the starter ones on the first call.", perm: acct.PermAssetView, out: acct.AssetCategory{}, wrap: wrapItems},
				{m: "POST", p: "/fixed-assets/categories", sum: "Create an asset category", desc: "method: none, straight_line (life_months) or reducing_balance (yearly_rate, percent). An empty account means the posting account of the company.", perm: acct.PermAssetCreate, in: acct.AssetCategoryInput{}, out: acct.AssetCategory{}},
				{m: "PUT", p: "/fixed-assets/categories/{id}", sum: "Change an asset category", desc: "Assets already in the register keep the method and the accounts they have.", perm: acct.PermAssetEdit, in: acct.AssetCategoryInput{}, out: acct.AssetCategory{}},
				{m: "GET", p: "/fixed-assets/register", sum: "Asset register as at a day, next to the ledger", desc: "Cost, depreciation so far and book value by category, compared with the balances of the ledger accounts.", perm: acct.PermAssetView, q: qs("as_of:date"), out: acct.AssetRegister{}},
				{m: "GET", p: "/fixed-assets/depreciation/preview", sum: "What a depreciation run of a month would charge", desc: "month is YYYY-MM.", perm: acct.PermAssetView, q: qs("month!"), out: acct.DepreciationPreview{}},
				{m: "GET", p: "/fixed-assets/depreciation/runs", sum: "Depreciation runs, newest first", perm: acct.PermAssetView, q: paging, out: acct.DepreciationRun{}, wrap: wrapItems},
				{m: "POST", p: "/fixed-assets/depreciation/runs", sum: "Post the depreciation of a month", desc: "One journal on the last day of the month for every active asset not charged up to that month yet; an asset is charged once for a month. A closed period is refused.", perm: acct.PermAssetPost, in: acct.DepreciationInput{}, out: acct.DepreciationRun{}},
				{m: "GET", p: "/fixed-assets/depreciation/runs/{id}", sum: "A depreciation run with what it charged to each asset", perm: acct.PermAssetView, out: acct.DepreciationRun{}},
				{m: "POST", p: "/fixed-assets/depreciation/runs/{id}/undo", sum: "Undo the latest depreciation run", desc: "Posts a reversal journal on the run's own date.", perm: acct.PermAssetCancel, in: acct.ReasonInput{}, out: acct.DepreciationRun{}, st: 200},
				{m: "GET", p: "/fixed-assets", sum: "Assets, newest first", desc: "q searches the number, name, serial, tag and custodian.", perm: acct.PermAssetView, q: append(qs("status:draft|active|disposed|cancelled", "category_id:uuid", "q"), paging...), out: acct.Asset{}, wrap: wrapItems},
				{m: "POST", p: "/fixed-assets", sum: "Add an asset", desc: "acquisition: paid (paid_from_account_id), credit (vendor_id: a payable) or opening (opening_date, opening_accumulated: against opening balance equity). Posts a journal unless draft is true; without draft it also needs acct.fixed_asset.post. The method, life and rate default to those of the category.", perm: acct.PermAssetCreate, in: acct.AssetInput{}, out: acct.Asset{}},
				{m: "GET", p: "/fixed-assets/{id}", sum: "An asset with its history and journals", perm: acct.PermAssetView, out: acct.Asset{}},
				{m: "PUT", p: "/fixed-assets/{id}", sum: "Change an asset", desc: "Everything while it is a draft; the name, serial, tag, place, custodian, project and notes after it is posted.", perm: acct.PermAssetEdit, in: acct.AssetInput{}, out: acct.Asset{}},
				{m: "POST", p: "/fixed-assets/{id}/post", sum: "Post a draft asset", perm: acct.PermAssetPost, out: acct.Asset{}, st: 200},
				{m: "POST", p: "/fixed-assets/{id}/cancel", sum: "Cancel an asset added by mistake", desc: "Reverses the acquisition. Refused once it was depreciated, disposed of, or the vendor was paid.", perm: acct.PermAssetCancel, in: acct.ReasonInput{}, out: acct.Asset{}, st: 200},
				{m: "GET", p: "/fixed-assets/{id}/disposal", sum: "What selling or scrapping an asset on a date works out to", perm: acct.PermAssetView, q: qs("date:date", "proceeds"), out: acct.DisposalFigures{}},
				{m: "POST", p: "/fixed-assets/{id}/dispose", sum: "Sell or scrap an asset", desc: "kind: sale (proceeds into account_id) or scrap. One journal: depreciation up to and including the date, the asset taken out, the money, and the gain or loss.", perm: acct.PermAssetPost, in: acct.DisposalInput{}, out: acct.Asset{}, st: 200},
				{m: "POST", p: "/expenses", sum: "Record an expense", perm: acct.PermExpenseCreate, in: acct.ExpenseInput{}, out: acct.ExpenseResult{}},
				{m: "GET", p: "/expenses", sum: "Expenses, newest first", perm: acct.PermExpenseView + " or " + acct.PermExpenseCreate,
					q: append(qs("from:date", "to:date", "status", "account_id:uuid", "q"), paging...), out: acct.ExpenseRow{}, wrap: wrapItems},
				{m: "GET", p: "/expenses/{id}", sum: "Get an expense with its lines", perm: acct.PermExpenseView + " or " + acct.PermExpenseCreate, out: acct.ExpenseDetail{}},
				{m: "POST", p: "/expenses/{id}/cancel", sum: "Cancel an expense", desc: "Posts a reversal journal; the expense keeps its number with status cancelled.", perm: acct.PermExpenseCancel,
					in: acct.CancelExpenseInput{}, out: acct.ExpenseDetail{}, st: 200},
				{m: "GET", p: "/parties/{id}/open-items", sum: "Open invoices and bills of a party", perm: "party view permission",
					q: append(qs("side", "as_of:date"), paging...), out: acct.OpenItemView{}, wrap: wrapItems},
				{m: "GET", p: "/parties/{id}/ledger", sum: "Party ledger with running balance", perm: "party view permission",
					q: append(qs("side", "from:date", "to:date"), paging...), out: acct.LedgerPage{}},
				{m: "GET", p: "/reports/trial-balance", sum: "Trial balance", perm: acct.PermReportsView, q: qs("from:date", "as_of:date"), out: acct.TrialBalance{}},
				{m: "GET", p: "/reports/profit-loss", sum: "Profit and loss", perm: acct.PermReportsView, q: qs("from:date", "to:date"), out: acct.ProfitLoss{}},
				{m: "GET", p: "/reports/balance-sheet", sum: "Balance sheet", perm: acct.PermReportsView, q: qs("as_of:date"), out: acct.BalanceSheet{}},
				{m: "GET", p: "/reports/general-ledger", sum: "General ledger of an account", perm: acct.PermReportsView,
					q: append(qs("account_id:uuid", "from:date", "to:date"), paging...), out: acct.GeneralLedger{}},
				{m: "GET", p: "/reports/cash-book", sum: "Cash and bank book", perm: acct.PermReportsView, q: qs("account_id:uuid", "from:date", "to:date"), out: acct.CashBook{}},
				{m: "GET", p: "/reports/ar-aging", sum: "Receivables aging", perm: acct.PermReportsView + " or " + acct.PermCreditReportsView, q: append(qs("as_of:date"), paging...), out: acct.Aging{}},
				{m: "GET", p: "/reports/ap-aging", sum: "Payables aging", perm: acct.PermReportsView, q: append(qs("as_of:date"), paging...), out: acct.Aging{}},
				{m: "GET", p: "/year-closings", sum: "Year-end closings", perm: "acct.year.close or reports.acct.view", out: acct.YearClosing{}, wrap: wrapItems},
				{m: "GET", p: "/year-closings/{id}", sum: "Get a year-end closing", perm: "acct.year.close or reports.acct.view", out: acct.YearClosing{}},
				{m: "POST", p: "/year-closings", sum: "Close a financial year", desc: "200 with the existing closing when the year is already closed.", perm: acct.PermYearClose,
					in: acct.CloseYearInput{}, out: acct.YearClosing{}},
				{m: "POST", p: "/year-closings/{id}/reopen", sum: "Reopen a closed year", perm: acct.PermYearClose, in: acct.ReopenYearInput{}, out: acct.YearClosing{}, st: 200},
				{m: "GET", p: "/bank-accounts", sum: "Bank accounts", desc: "Without acct.bank_account.view: the cash and bank accounts a payment may use.",
					q: qs("include_inactive:bool"), out: acct.BankAccount{}, wrap: wrapItems},
				{m: "POST", p: "/bank-accounts", sum: "Create a bank account", perm: acct.PermBankAccountCreate, in: acct.BankAccountInput{}, out: acct.BankAccount{}},
				{m: "GET", p: "/bank-accounts/{id}", sum: "Get a bank account", perm: acct.PermBankAccountView, out: acct.BankAccount{}},
				{m: "PUT", p: "/bank-accounts/{id}", sum: "Update a bank account", perm: acct.PermBankAccountEdit, in: acct.BankAccountInput{}, out: acct.BankAccount{}},
				{m: "GET", p: "/bank-accounts/{id}/register", sum: "Bank register with running balance", perm: acct.PermBankAccountView,
					q: append(qs("from:date", "to:date"), paging...), out: acct.BankRegister{}},
				{m: "POST", p: "/bank-accounts/{id}/statements", sum: "Import a bank statement", perm: acct.PermBankRecCreate, in: acct.StatementImportInput{}, out: acct.StatementImport{}},
				{m: "GET", p: "/bank-accounts/{id}/statement-lines", sum: "Imported statement lines", perm: acct.PermBankRecView,
					q: append(qs("status", "from:date", "to:date"), paging...), out: acct.BankStatementLine{}, wrap: wrapItems},
				{m: "POST", p: "/bank-accounts/{id}/auto-match", sum: "Match statement lines to the ledger automatically", perm: acct.PermBankRecEdit, out: acct_AutoMatchResult{}, st: 200},
				{m: "GET", p: "/bank-accounts/{id}/reconciliation", sum: "Bank reconciliation statement", perm: acct.PermBankRecView, q: qs("as_of:date"), out: acct.Reconciliation{}},
				{m: "POST", p: "/bank-statement-lines/{id}/match", sum: "Match a statement line", perm: acct.PermBankRecEdit, in: acct.MatchInput{}, out: acct.BankStatementLine{}, st: 200},
				{m: "POST", p: "/bank-statement-lines/{id}/unmatch", sum: "Undo a match", perm: acct.PermBankRecEdit, out: acct.BankStatementLine{}, st: 200},
				{m: "POST", p: "/bank-statement-lines/{id}/journal", sum: "Post a statement line (bank charges, interest)", perm: acct.PermBankRecPost,
					in: acct.StatementJournalInput{}, out: acct.BankStatementLine{}},
				{m: "GET", p: "/cheques", sum: "Cheques", perm: acct.PermChequeView,
					q: append(qs("direction", "status", "party_id:uuid", "from:date", "to:date", "due_by:date"), paging...), out: acct.Cheque{}, wrap: wrapItems},
				{m: "POST", p: "/cheques", sum: "Record a cheque", perm: acct.PermChequeCreate, in: acct.ChequeInput{}, out: acct.Cheque{}},
				{m: "GET", p: "/cheques/{id}", sum: "Get a cheque", perm: acct.PermChequeView, out: acct.Cheque{}},
				{m: "POST", p: "/cheques/{id}/deposit", sum: "Deposit a cheque", perm: acct.PermChequePost, in: acct.ChequeAction{}, optBody: true, out: acct.Cheque{}, st: 200},
				{m: "POST", p: "/cheques/{id}/clear", sum: "Clear a cheque", perm: acct.PermChequePost, in: acct.ChequeAction{}, optBody: true, out: acct.Cheque{}, st: 200},
				{m: "POST", p: "/cheques/{id}/bounce", sum: "Bounce a cheque", perm: acct.PermChequeCancel, in: acct.ChequeAction{}, optBody: true, out: acct.Cheque{}, st: 200},
				{m: "POST", p: "/cheques/{id}/cancel", sum: "Cancel a cheque", perm: acct.PermChequeCancel, in: acct.ChequeAction{}, optBody: true, out: acct.Cheque{}, st: 200},
			}},
	}
}

// extraRouteGroups lets each area declare its routes in its own file (spec_routes_<area>_test.go)
// without editing this one or routeGroups:
//
//	func init() { extraRouteGroups = append(extraRouteGroups, posRouteGroups) }
//
// Files initialise in name order, so the spec stays deterministic.
var extraRouteGroups []func() []group

func allMoreRouteGroups() []group {
	out := moreRouteGroups()
	for _, f := range extraRouteGroups {
		out = append(out, f()...)
	}
	return out
}
