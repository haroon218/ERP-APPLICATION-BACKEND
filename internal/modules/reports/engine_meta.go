package reports

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/shared/apperr"
)

// Report definitions (doc 13 §1.1, §1.3): what the viewer needs to draw a report's filter bar, its
// grouping choice and its drill-down, kept next to the catalog. GET /reports/catalog lists every
// report the caller may run with its definition; GET /reports/{id} returns one. Reports registered
// without a definition (meta) still run; they list no filters. See ADR-0026.

// Filter is one parameter a report reads from the query string.
type Filter struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"` // date, enum, uuid, bool, int, text
	Label    string   `json:"label"`
	Required bool     `json:"required,omitempty"`
	Default  string   `json:"default,omitempty"`
	Options  []string `json:"options,omitempty"` // enum values
	// Lookup names the list a uuid filter picks from: item, category, lot, warehouse, branch,
	// customer, vendor, party, user, employee, department, account, pos_terminal, reason_code,
	// payroll_run, mrp_run, wms_count, wms_zone, leave_type.
	Lookup string `json:"lookup,omitempty"`
}

// Grouping is another way to summarise the same figures: the viewer's "group by" choice opens the
// report that groups by Key.
type Grouping struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Report string `json:"report"`
}

// DrillDown says where a row of the report leads (doc 13 §1.6): a detail report with filters taken
// from the row (Params: filter → row field; a field ending in "?" may be empty, any other empty
// field means the row has no report target) plus the run's own date and location filters the
// target also reads, and/or the source document named by the row (DocType, or the row field
// DocTypeField, and the row field DocIDField). Each page answers the resolved target of every row
// in its drill array (Drill).
type DrillDown struct {
	Report       string            `json:"report,omitempty"`
	Params       map[string]string `json:"params,omitempty"`
	DocType      string            `json:"doc_type,omitempty"`
	DocTypeField string            `json:"doc_type_field,omitempty"`
	DocIDField   string            `json:"doc_id_field,omitempty"`
}

// reportMeta is the definition part of a catalog entry.
type reportMeta struct {
	filters   []Filter
	groupings []Grouping
	drill     *DrillDown
	checks    []string // reconciliation checks the report answers (doc 13 §4)
}

var metas = map[string]*reportMeta{}

// describe attaches a definition to a report id. Filters are written as specs (see parseFilter).
func describe(id string, drill *DrillDown, filters ...string) *reportMeta {
	m := &reportMeta{drill: drill}
	for _, f := range filters {
		m.filters = append(m.filters, parseFilter(f))
	}
	metas[id] = m
	return m
}

func (m *reportMeta) group(g []Grouping) *reportMeta { m.groupings = g; return m }

func (m *reportMeta) checked(names ...string) *reportMeta { m.checks = names; return m }

// toReport is a drill to another report; pairs are filter, row field, filter, row field, ...
func toReport(id string, pairs ...string) *DrillDown {
	d := &DrillDown{Report: id, Params: map[string]string{}}
	for i := 0; i+1 < len(pairs); i += 2 {
		d.Params[pairs[i]] = pairs[i+1]
	}
	return d
}

// toDoc is a drill to a document of a fixed type whose id is in idField.
func toDoc(docType, idField string) *DrillDown {
	return &DrillDown{DocType: docType, DocIDField: idField}
}

// toSource is a drill to the document named by the row's typeField and idField.
func toSource(typeField, idField string) *DrillDown {
	return &DrillDown{DocTypeField: typeField, DocIDField: idField}
}

// relativeRanges are the names the range filter takes (Params.rangeOf).
var relativeRanges = []string{"today", "yesterday", "last_7_days", "last_30_days", "this_month", "last_month", "this_year"}

// knownFilters are the parameters many reports share.
var knownFilters = map[string]Filter{
	"range":             {Type: "enum", Label: "Period", Options: relativeRanges},
	"from":              {Type: "date", Label: "From"},
	"to":                {Type: "date", Label: "To"},
	"as_of":             {Type: "date", Label: "As of"},
	"q":                 {Type: "text", Label: "Search"},
	"warehouse_id":      {Type: "uuid", Label: "Warehouse", Lookup: "warehouse"},
	"from_warehouse_id": {Type: "uuid", Label: "From warehouse", Lookup: "warehouse"},
	"to_warehouse_id":   {Type: "uuid", Label: "To warehouse", Lookup: "warehouse"},
	"branch_id":         {Type: "uuid", Label: "Branch", Lookup: "branch"},
	"category_id":       {Type: "uuid", Label: "Category", Lookup: "category"},
	"item_id":           {Type: "uuid", Label: "Item", Lookup: "item"},
	"lot_id":            {Type: "uuid", Label: "Lot", Lookup: "lot"},
	"vendor_id":         {Type: "uuid", Label: "Vendor", Lookup: "vendor"},
	"customer_id":       {Type: "uuid", Label: "Customer", Lookup: "customer"},
	"party_id":          {Type: "uuid", Label: "Party", Lookup: "party"},
	"user_id":           {Type: "uuid", Label: "User", Lookup: "user"},
	"worker_id":         {Type: "uuid", Label: "Worker", Lookup: "user"},
	"salesperson_id":    {Type: "uuid", Label: "Salesperson", Lookup: "user"},
	"collected_by":      {Type: "uuid", Label: "Collected by", Lookup: "user"},
	"employee_id":       {Type: "uuid", Label: "Employee", Lookup: "employee"},
	"department_id":     {Type: "uuid", Label: "Department", Lookup: "department"},
	"terminal_id":       {Type: "uuid", Label: "Register", Lookup: "pos_terminal"},
	"route_id":          {Type: "uuid", Label: "Route", Lookup: "sales_route"},
	"reason_id":         {Type: "uuid", Label: "Reason", Lookup: "reason_code"},
	"account_id":        {Type: "uuid", Label: "Account", Lookup: "account"},
	"count_id":          {Type: "uuid", Label: "Count", Lookup: "wms_count"},
	"zone_id":           {Type: "uuid", Label: "Zone", Lookup: "wms_zone"},
	"leave_type_id":     {Type: "uuid", Label: "Leave type", Lookup: "leave_type"},
	"entity_id":         {Type: "uuid", Label: "Document id"},
	"status":            {Type: "text", Label: "Status"},
	"kind":              {Type: "text", Label: "Kind"},
}

// parseFilter reads a filter spec: name[:type][@lookup][(a|b|c)][=default][!]. "!" marks it
// required; a known name supplies its type, label and lookup; "(a|b)" makes it an enum with those
// options.
func parseFilter(spec string) Filter {
	required := strings.HasSuffix(spec, "!")
	spec = strings.TrimSuffix(spec, "!")
	var def string
	if i := strings.Index(spec, "="); i >= 0 {
		spec, def = spec[:i], spec[i+1:]
	}
	var opts []string
	if i := strings.Index(spec, "("); i >= 0 && strings.HasSuffix(spec, ")") {
		opts = strings.Split(spec[i+1:len(spec)-1], "|")
		spec = spec[:i]
	}
	spec, lookupName, _ := strings.Cut(spec, "@")
	name, typ, _ := strings.Cut(spec, ":")
	f, ok := knownFilters[name]
	if !ok {
		f = Filter{Type: "text", Label: labelOf(name)}
	}
	f.Name = name
	if typ != "" {
		f.Type = typ
	}
	if lookupName != "" {
		f.Type, f.Lookup = "uuid", lookupName
	}
	if opts != nil {
		f.Type, f.Options = "enum", opts
	}
	f.Default, f.Required = def, required
	return f
}

// labelOf turns a parameter name into a label: "only_variance" → "Only variance".
func labelOf(name string) string {
	s := strings.ReplaceAll(strings.TrimSuffix(name, "_id"), "_", " ")
	if s == "" {
		return name
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// groupOf is the catalog area of a report id (its prefix, with the two older prefixes folded in).
func groupOf(id string) string {
	g, _, _ := strings.Cut(id, ".")
	switch g {
	case "stock":
		return "inventory"
	case "purchases":
		return "purchase"
	case "payroll":
		return "hr"
	}
	return g
}

// info builds the catalog entry of a report with its definition.
func (r *listReport) info() ReportInfo {
	out := ReportInfo{ID: r.ID, Title: r.Title, Permission: r.Permission, Columns: r.Header, Path: r.Path, Group: groupOf(r.ID),
		Filters: []Filter{}}
	if m := metas[r.ID]; m != nil {
		if m.filters != nil {
			out.Filters = m.filters
		}
		out.Groupings, out.DrillDown, out.Checks = m.groupings, m.drill, m.checks
	}
	return out
}

// Definition returns one report's definition, checking its permission.
func Definition(r *http.Request, id string) (ReportInfo, error) {
	rep, err := lookup(id)
	if err != nil {
		return ReportInfo{}, err
	}
	if !can(r.Context(), rep.Permission) {
		return ReportInfo{}, apperr.Forbidden("forbidden", "You do not have permission %s.", rep.Permission)
	}
	return rep.info(), nil
}

func (s *Service) handleDefinition(w http.ResponseWriter, r *http.Request) {
	out, err := Definition(r, chi.URLParam(r, "report"))
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

// filterAccepted reports whether a report reads the parameter (by its definition).
func filterAccepted(id, name string) bool {
	m := metas[id]
	if m == nil {
		return false
	}
	for _, f := range m.filters {
		if f.Name == name {
			return true
		}
	}
	return false
}

// ---- groupings by family ----

func groupings(pairs ...string) []Grouping {
	var out []Grouping
	for i := 0; i+2 < len(pairs); i += 3 {
		out = append(out, Grouping{Key: pairs[i], Label: pairs[i+1], Report: pairs[i+2]})
	}
	return out
}

var (
	salesGroupings = groupings("day", "Day", "sales.by_day", "item", "Item", "sales.by_item", "category", "Category", "sales.by_category",
		"customer", "Customer", "sales.by_customer", "salesperson", "Salesperson", "sales.by_salesperson", "branch", "Branch", "sales.by_branch",
		"payment_method", "Payment method", "sales.by_payment_method")
	profitGroupings = groupings("product", "Product", "profit.by_product", "customer", "Customer", "profit.by_customer",
		"invoice", "Invoice", "profit.by_invoice", "vendor", "Vendor", "profit.by_vendor", "salesperson", "Salesperson", "profit.by_salesperson",
		"bundle", "Bundle", "profit.by_bundle", "category", "Category", "sales.by_category", "branch", "Branch", "sales.by_branch",
		"month", "Month", "profit.trend")
	purchaseGroupings = groupings("vendor", "Vendor", "purchases.by_vendor", "item", "Item", "purchases.by_item")
	posGroupings      = groupings("register", "Register and day", "pos.daily_summary", "method", "Payment method", "pos.payment_methods",
		"cashier", "Cashier", "pos.cashier_performance", "hour", "Weekday and hour", "pos.hourly_heatmap")
	payrollGroupings = groupings("employee", "Employee", "payroll.register", "department", "Department", "payroll.salary_sheet")
	creditGroupings  = groupings("customer", "Customer", "credit.outstanding", "document", "Document", "credit.due_overdue")
)

// ---- definitions of the catalog reports ----

func init() {
	dates := []string{"range", "from", "to"}
	with := func(base []string, more ...string) []string { return append(append([]string{}, base...), more...) }

	// inventory (§3.2)
	describe("stock.on_hand", toReport("inventory.stock_ledger", "item_id", "item_id", "warehouse_id", "warehouse_id?", "lot_id", "lot_id?"),
		"warehouse_id", "category_id", "q", "below_reorder:bool", "show_zero:bool")
	describe("stock.valuation", toReport("inventory.stock_ledger", "item_id", "item_id"),
		"as_of", "warehouse_id", "category_id", "q", "show_zero:bool").checked("stock_value_equals_gl")
	describe("stock.movement", toReport("inventory.stock_ledger", "item_id", "item_id"), with(dates, "warehouse_id", "category_id", "q")...)
	describe("stock.expiry", toReport("inventory.lot_trace", "lot_id", "lot_id"),
		"as_of", "days:int=30", "warehouse_id", "include_expired:bool=true")
	describe("stock.slow", toReport("inventory.stock_ledger", "item_id", "item_id"),
		"as_of", "days:int=90", "cover_days:int=90", "warehouse_id", "category_id")
	describe("stock.reorder", toReport("purchases.price_history", "item_id", "item_id", "vendor_id", "vendor_id"), "category_id", "vendor_id")
	describe("inventory.stock_ledger", toSource("source_type", "source_id"), with(dates, "item_id!", "lot_id", "warehouse_id")...)
	describe("inventory.stock_aging", toReport("inventory.stock_ledger", "item_id", "item_id"), "as_of", "buckets=30,60,90,180", "category_id", "q")
	describe("inventory.abc", toReport("profit.by_product", "item_id", "item_id"),
		with(dates, "basis(sales|consumption)=sales", "a_pct:int=80", "b_pct:int=95", "category_id")...)
	describe("inventory.turnover", toReport("inventory.stock_ledger", "item_id", "item_id"), with(dates, "category_id", "q")...)
	describe("inventory.adjustments", toDoc("inventory.adjustment", "adjustment_id"), with(dates, "reason_id", "user_id", "warehouse_id", "status")...)
	describe("inventory.transfers", toDoc("inventory.transfer", "transfer_id"), with(dates, "from_warehouse_id", "to_warehouse_id", "status")...)
	describe("inventory.lot_trace", toSource("source_type", "source_id"), "lot_id!", "direction(backward|forward)=backward")
	describe("inventory.weight_variance", toSource("source_type", "source_id"), with(dates, "item_id", "lot_id")...)

	// warehouse (§3.3)
	describe("wms.inbound_outbound", toReport("wms.dispatch", "from", "date", "to", "date"), with(dates, "warehouse_id")...)
	describe("wms.productivity", nil, with(dates, "warehouse_id", "worker_id", "task_type(putaway|pick|replenish|count|pack)")...)
	describe("wms.putaway_pending", toDoc("wms.task", "task_id"), "warehouse_id", "item_id")
	describe("wms.bin_utilization", nil, "warehouse_id", "zone_id", "bin_type")
	describe("wms.count_variance", toDoc("wms.count", "count_id"), with(dates, "count_id", "warehouse_id", "only_variance:bool")...)
	describe("wms.dispatch", toDoc("wms.shipment", "shipment_id"), with(dates, "warehouse_id", "carrier", "status(dispatched|delivered|cancelled)")...)

	// purchase (§3.4)
	describe("purchases.by_vendor", toReport("purchase.register", "vendor_id", "vendor_id"), with(dates, "vendor_id", "item_id", "category_id")...).
		group(purchaseGroupings)
	describe("purchases.by_item", toReport("purchases.price_history", "item_id", "item_id"), with(dates, "vendor_id", "item_id", "category_id")...).
		group(purchaseGroupings)
	describe("purchases.price_history", toDoc("purchase.vendor_bill", "bill_id"), "item_id!", "vendor_id", "from", "to")
	describe("purchase.po_status", toDoc("purchase.purchase_order", "order_id"), with(dates, "vendor_id", "status")...)
	describe("purchase.pending_grn", toDoc("purchase.purchase_order", "order_id"), "as_of", "vendor_id", "item_id")
	describe("purchase.register", toDoc("purchase.vendor_bill", "bill_id"), with(dates, "vendor_id", "kind", "status")...)
	describe("purchase.price_variance", toDoc("purchase.vendor_bill", "bill_id"), with(dates, "item_id", "vendor_id", "changed_only:bool")...)
	describe("purchase.vendor_performance", toReport("purchase.po_status", "vendor_id", "vendor_id"), with(dates, "vendor_id")...)
	describe("purchase.returns", toDoc("purchase.purchase_return", "return_id"), with(dates, "vendor_id", "item_id", "status")...)
	describe("purchase.pending_bills", toDoc("purchase.grn", "grn_id"), "vendor_id").checked("grni_equals_gl")

	// sales (§3.5)
	for _, dim := range SalesDimensions {
		var drill *DrillDown
		switch dim {
		case DimDay:
			drill = toReport("profit.by_invoice", "from", "key", "to", "key")
		case DimItem:
			drill = toReport("profit.by_invoice", "item_id", "key")
		case DimCustomer:
			drill = toReport("profit.by_invoice", "customer_id", "key")
		case DimCategory:
			drill = toReport("sales.by_item", "category_id", "key")
		case DimBranch:
			drill = toReport("sales.by_item", "branch_id", "key")
		case DimSalesperson:
			drill = toReport("sales.commissions", "salesperson_id", "key")
		}
		describe("sales.by_"+dim, drill, with(dates, "branch_id", "item_id", "customer_id", "category_id")...).group(salesGroupings)
	}

	// POS (§3.6)
	pos := with(dates, "terminal_id", "user_id")
	describe("pos.daily_summary", toReport("profit.by_invoice", "from", "date", "to", "date"), pos...).group(posGroupings)
	describe("pos.shift_variance", toDoc("pos.shift", "shift_id"), pos...)
	describe("pos.payment_methods", nil, pos...).group(posGroupings)
	describe("pos.cashier_performance", nil, pos...).group(posGroupings)
	describe("pos.void_discount_audit", toDoc("sales.invoice", "doc_id"), with(pos, "action(void|discount|discount_override|override)")...)
	describe("pos.hourly_heatmap", nil, pos...).group(posGroupings)
	// restaurant (R6, ADR-0043)
	for _, id := range []string{"pos.order_types", "pos.tables", "pos.modifier_sales", "pos.kitchen_voids", "pos.kitchen_times", "pos.riders", "pos.coupons", "pos.food_cost", "pos.promotions"} {
		describe(id, nil, with(dates, "terminal_id")...)
	}

	// retail (X1, ADR-0047)
	describe("inventory.shrinkage", nil, with(dates, "warehouse_id")...)
	describe("pharmacy.controlled_register", nil, with(dates, "item_id")...)
	// wholesale (X2, ADR-0049)
	describe("sales.route_sales", nil, with(dates, "route_id")...)
	describe("sales.targets", nil, dates...)
	describe("sales.schemes", nil, dates...)
	// FMCG (X10, ADR-0050)
	describe("sales.van_stock", nil, with(dates, "route_id")...)
	describe("sales.salesman_performance", nil, dates...)
	describe("sales.primary_secondary", nil, with(dates, "item_id")...)
	// apparel (X6, ADR-0051)
	describe("inventory.sell_through", nil, with(dates, "season", "collection", "category_id")...)
	describe("inventory.serial_history", nil, with(dates, "serial", "item_id")...)
	describe("mfg.bake_waste", nil, with(dates, "category_id")...)

	// audit (§3.10)
	describe("audit.user_activity", toReport("audit.document_history", "entity", "entity", "entity_id", "entity_id"),
		with(dates, "user_id", "entity", "action")...)
	describe("audit.document_history", nil, "entity!", "entity_id!")
	describe("audit.login_history", nil, with(dates, "user_id", "success:bool")...)
	describe("audit.deleted_voided", toSource("entity", "entity_id"), with(dates, "user_id", "entity", "action(delete|cancel)")...)

	// manufacturing (§3.7)
	mfg := with(dates, "item_id", "warehouse_id", "status", "kind")
	describe("mfg.wo_status", toDoc("mfg.work_order", "work_order_id"), mfg...)
	describe("mfg.consumption_vs_bom", toDoc("mfg.work_order", "work_order_id"), mfg...)
	describe("mfg.yield", toDoc("mfg.transformation", "transformation_id"), mfg...)
	describe("mfg.scrap", toDoc("mfg.transformation", "transformation_id"), mfg...)
	describe("mfg.cost_vs_standard", toDoc("mfg.work_order", "work_order_id"), mfg...)
	describe("mfg.wip", toDoc("mfg.work_order", "work_order_id"), mfg...).checked("wip_equals_gl")
	describe("mfg.mrp_shortage", nil, "run_id@mrp_run", "kind(purchase|work_order)", "status")
	describe("mfg.assembly_cost", toDoc("mfg.transformation", "transformation_id"), mfg...)
	describe("mfg.machine_load", nil, with(dates, "work_center_id")...)
	describe("mfg.batch_yield", nil, with(dates, "item_id")...)
	describe("projects.profit", nil)
	describe("projects.budget", nil)
	describe("projects.utilisation", nil, dates...)

	// HR and payroll (§3.9)
	hr := with(dates, "employee_id", "department_id", "run_id@payroll_run")
	describe("hr.attendance_summary", toReport("hr.late_absent", "employee_id", "employee_id"), hr...)
	describe("hr.late_absent", nil, with(hr, "only(late|absent)")...)
	describe("hr.overtime", nil, hr...)
	describe("hr.leave_balances", nil, with(hr, "year:int", "leave_type_id")...)
	describe("payroll.register", toDoc("payroll.payslip", "payslip_id"), hr...).group(payrollGroupings)
	describe("payroll.salary_sheet", toReport("payroll.register", "department_id", "department_id"), hr...).group(payrollGroupings)
	describe("payroll.statutory", toDoc("payroll.payslip", "payslip_id"), hr...)
	describe("hr.headcount_turnover", nil, hr...)

	// customer credit (§3.11)
	credit := with(dates, "as_of", "customer_id", "overdue_only:bool")
	describe("credit.outstanding", toReport("credit.due_overdue", "customer_id", "customer_id"), credit...).group(creditGroupings)
	describe("credit.installments", nil, with(credit, "status")...)
	describe("credit.limit_breaches", toReport("credit.due_overdue", "customer_id", "customer_id"), credit...)
	describe("credit.collections", toDoc("acct.payment", "payment_id"), with(credit, "method", "collected_by")...)
	describe("credit.vendor_payables", nil, with(dates, "as_of", "vendor_id", "overdue_only:bool")...).checked("payables_equal_gl")
	describe("credit.due_overdue", toSource("source_type", "source_id"), "as_of", "customer_id", "overdue_only:bool").group(creditGroupings)
	describe("credit.loans", nil, with(dates, "as_of", "party_id")...)
	describe("credit.on_approval", nil, "customer_id")

	// profit (§3.12)
	sp := with(dates, "customer_id", "item_id")
	describe("profit.by_product", toReport("profit.by_invoice", "item_id", "item_id"), sp...).group(profitGroupings).checked("profit_equals_gl")
	describe("profit.by_customer", toReport("profit.by_invoice", "customer_id", "customer_id"), sp...).group(profitGroupings).checked("profit_equals_gl")
	describe("profit.by_invoice", toDoc("sales.invoice", "invoice_id"), sp...).group(profitGroupings).checked("profit_equals_gl")
	pp := with(dates, "item_id", "vendor_id", "salesperson_id")
	describe("profit.by_bundle", toReport("profit.by_invoice", "item_id", "item_id"), pp...).group(profitGroupings)
	describe("profit.by_vendor", toReport("purchases.by_item", "vendor_id", "vendor_id"), pp...).group(profitGroupings)
	describe("profit.by_salesperson", toReport("sales.commissions", "salesperson_id", "salesperson_id"), pp...).group(profitGroupings)
	describe("profit.trend", nil, pp...).group(profitGroupings)
	describe("profit.loss", toSource("source_type", "source_id"), with(pp, "source(stock|production|sale|bad_debt)")...)
	describe("profit.cost_reconciliation", nil, pp...).checked("stock_value_equals_gl")

	// financial statements (§3.8)
	describe("acct.trial_balance", toReport("acct.general_ledger", "account_id", "account_id"), "from", "as_of").checked("debits_equal_credits")
	describe("acct.profit_and_loss", nil, dates...)
	describe("acct.balance_sheet", nil, "as_of").checked("assets_equal_liabilities_plus_equity")
	describe("acct.general_ledger", toSource("source_type", "source_id"), with(dates, "account_id!")...)
	describe("acct.cash_book", toSource("source_type", "source_id"), with(dates, "account_id")...)
	describe("acct.ar_aging", toReport("credit.due_overdue", "customer_id", "party_id"), "as_of").checked("receivables_equal_gl")
	describe("acct.ap_aging", toReport("credit.vendor_payables", "vendor_id", "party_id"), "as_of").checked("payables_equal_gl")
}
