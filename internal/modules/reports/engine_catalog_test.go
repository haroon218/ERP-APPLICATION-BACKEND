package reports

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/testkit"
)

// Tests of the report engine (doc 13 §1.3, §1.6, §4): definitions in the catalog, drill targets on
// every row, and reconciliation checks with the run.

// engineJSONFields lists the JSON field names of a row type (embedded structs flattened).
func engineJSONFields(t reflect.Type, out map[string]bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		if f.Anonymous && name == "" {
			engineJSONFields(f.Type, out)
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = true
	}
}

// Every definition names real reports, filters the target reads and fields its rows have.
func TestReportEngineDefinitionsAreConsistent(t *testing.T) {
	if len(metas) < 80 {
		t.Fatalf("only %d report definitions", len(metas))
	}
	for id, m := range metas {
		r, ok := catalog[id]
		if !ok {
			t.Errorf("%s: defined but not in the catalog", id)
			continue
		}
		seen := map[string]bool{}
		for _, f := range m.filters {
			if f.Name == "" || f.Type == "" || f.Label == "" {
				t.Errorf("%s: incomplete filter %+v", id, f)
			}
			if seen[f.Name] {
				t.Errorf("%s: filter %s twice", id, f.Name)
			}
			seen[f.Name] = true
			if f.Type == "enum" && len(f.Options) == 0 {
				t.Errorf("%s: enum filter %s has no options", id, f.Name)
			}
		}
		for _, g := range m.groupings {
			if _, ok := catalog[g.Report]; !ok {
				t.Errorf("%s: grouping %s opens unknown report %s", id, g.Key, g.Report)
			}
		}
		if m.drill == nil {
			continue
		}
		fields := map[string]bool{}
		engineJSONFields(r.row, fields)
		field := func(what, name string) {
			if name = strings.TrimSuffix(name, "?"); !fields[name] {
				t.Errorf("%s: drill %s names field %q, not a field of %s", id, what, name, r.row)
			}
		}
		d := m.drill
		if d.Report != "" {
			if _, ok := catalog[d.Report]; !ok {
				t.Errorf("%s: drills to unknown report %s", id, d.Report)
			}
			for filter, f := range d.Params {
				if !filterAccepted(d.Report, filter) {
					t.Errorf("%s: drill sets %s, which %s does not read", id, filter, d.Report)
				}
				field("param "+filter, f)
			}
		}
		if d.DocIDField != "" {
			field("doc id", d.DocIDField)
		}
		if d.DocTypeField != "" {
			field("doc type", d.DocTypeField)
		}
		if d.Report == "" && d.DocIDField == "" {
			t.Errorf("%s: drill leads nowhere", id)
		}
	}
}

// The drill resolver: row fields fill the target's filters, the run's period and place follow
// when the target reads them, a row's own dates replace the run's range, and a row without a
// required field has no report target.
func TestReportDrillResolver(t *testing.T) {
	item := uuid.Must(uuid.NewV7()).String()
	run := Params{"range": "this_month", "branch_id": "b1", "warehouse_id": "w1", "q": "x"}

	got := resolveDrill(toReport("sales.by_item", "from", "key", "to", "key"), run, map[string]string{"key": "2027-01-08"})
	if got == nil || got.Report != "sales.by_item" || got.Params["from"] != "2027-01-08" || got.Params["to"] != "2027-01-08" ||
		got.Params["range"] != "" || got.Params["branch_id"] != "b1" || got.Params["q"] != "" || got.Params["warehouse_id"] != "" {
		t.Errorf("by day → items %+v", got)
	}
	got = resolveDrill(toReport("inventory.stock_ledger", "item_id", "item_id", "lot_id", "lot_id?"), run, map[string]string{"item_id": item})
	if got == nil || got.Params["item_id"] != item || got.Params["range"] != "this_month" || got.Params["warehouse_id"] != "w1" {
		t.Errorf("optional lot %+v", got)
	}
	if _, has := got.Params["lot_id"]; has {
		t.Errorf("empty optional field sent %+v", got)
	}
	if got = resolveDrill(toReport("profit.by_invoice", "customer_id", "key"), run, map[string]string{}); got != nil {
		t.Errorf("walk-in row drills %+v", got)
	}
	got = resolveDrill(toSource("source_type", "source_id"), run, map[string]string{"source_type": "sales.invoice", "source_id": item})
	if got == nil || got.Report != "" || got.DocType != "sales.invoice" || got.DocID != item {
		t.Errorf("source drill %+v", got)
	}
	if got = resolveDrill(toDoc("sales.invoice", "invoice_id"), run, map[string]string{}); got != nil {
		t.Errorf("document drill without an id %+v", got)
	}

	// Row fields: nil UUIDs, empty strings, nulls and nested values are not drill values.
	fields, err := rowFields(struct {
		A uuid.UUID  `json:"a"`
		B string     `json:"b"`
		C *string    `json:"c"`
		D int        `json:"d"`
		E bool       `json:"e"`
		F []string   `json:"f"`
		G *uuid.UUID `json:"g,omitempty"`
	}{B: " ", D: 7, E: true, F: []string{"x"}})
	if err != nil || len(fields) != 2 || fields["d"] != "7" || fields["e"] != "true" {
		t.Errorf("row fields %v %v", fields, err)
	}

	// Checks carried by totals are found by their Checks field, by value or pointer.
	c := []Check{newCheck("x", "X", d("1"), d("1"))}
	if len(totalsChecks(ValuationTotals{Checks: c})) != 1 || len(totalsChecks(&ValuationTotals{Checks: c})) != 1 ||
		totalsChecks(nil) != nil || totalsChecks(SalesTotals{}) != nil || totalsChecks((*ValuationTotals)(nil)) != nil {
		t.Errorf("totals checks")
	}
}

func engineGetJSON(t *testing.T, h http.Handler, ctx context.Context, path string, dst any) int {
	t.Helper()
	rec := call(t, h, ctx, path)
	if rec.Code == http.StatusOK && dst != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
			t.Fatalf("%s: %v: %s", path, err, rec.Body.String())
		}
	}
	return rec.Code
}

func engineFind(list []ReportInfo, id string) (ReportInfo, bool) {
	for _, r := range list {
		if r.ID == id {
			return r, true
		}
	}
	return ReportInfo{}, false
}

func engineFilter(r ReportInfo, name string) (Filter, bool) {
	for _, f := range r.Filters {
		if f.Name == name {
			return f, true
		}
	}
	return Filter{}, false
}

func TestReportCatalogAndDefinitionHTTP(t *testing.T) {
	f := testkit.StandardCompany(t)
	h := newRoot(f)

	// The catalog lists every report with its definition; filters is never null.
	rec := call(t, h, f.Ctx, "/reports/catalog")
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"filters":null`) {
		t.Fatalf("a report lists filters as null")
	}
	var all []ReportInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if len(all) != len(catalog) {
		t.Fatalf("catalog lists %d of %d reports", len(all), len(catalog))
	}
	if !sort.SliceIsSorted(all, func(i, j int) bool { return all[i].ID < all[j].ID }) {
		t.Errorf("catalog not sorted by id")
	}

	onHand, ok := engineFind(all, "stock.on_hand")
	if !ok || onHand.Group != "inventory" || onHand.Permission != PermInventory {
		t.Fatalf("stock.on_hand %+v", onHand)
	}
	if wf, ok := engineFilter(onHand, "warehouse_id"); !ok || wf.Type != "uuid" || wf.Lookup != "warehouse" || wf.Label != "Warehouse" {
		t.Errorf("warehouse filter %+v", wf)
	}
	if bf, ok := engineFilter(onHand, "below_reorder"); !ok || bf.Type != "bool" {
		t.Errorf("below_reorder filter %+v", bf)
	}
	if onHand.DrillDown == nil || onHand.DrillDown.Report != "inventory.stock_ledger" || onHand.DrillDown.Params["item_id"] != "item_id" {
		t.Errorf("stock.on_hand drill %+v", onHand.DrillDown)
	}

	val, _ := engineFind(all, "stock.valuation")
	if len(val.Checks) != 1 || val.Checks[0] != "stock_value_equals_gl" {
		t.Errorf("stock.valuation checks %v", val.Checks)
	}
	byDay, _ := engineFind(all, "sales.by_day")
	if rf, ok := engineFilter(byDay, "range"); !ok || rf.Type != "enum" || len(rf.Options) != len(relativeRanges) {
		t.Errorf("range filter %+v", rf)
	}
	if len(byDay.Groupings) != len(SalesDimensions) {
		t.Errorf("sales.by_day groupings %+v", byDay.Groupings)
	}
	if byDay.Group != "sales" {
		t.Errorf("sales.by_day group %q", byDay.Group)
	}
	tb, _ := engineFind(all, "acct.trial_balance")
	if len(tb.Checks) != 1 || tb.Checks[0] != "debits_equal_credits" || tb.Path == "" {
		t.Errorf("trial balance %+v", tb)
	}

	// One report's definition.
	var ledger ReportInfo
	if code := engineGetJSON(t, h, f.Ctx, "/reports/inventory.stock_ledger", &ledger); code != http.StatusOK {
		t.Fatalf("definition %d", code)
	}
	if itf, ok := engineFilter(ledger, "item_id"); !ok || !itf.Required || itf.Lookup != "item" {
		t.Errorf("stock ledger item filter %+v", itf)
	}
	if ledger.DrillDown == nil || ledger.DrillDown.DocTypeField != "source_type" || ledger.DrillDown.DocIDField != "source_id" {
		t.Errorf("stock ledger drill %+v", ledger.DrillDown)
	}
	var lot ReportInfo
	engineGetJSON(t, h, f.Ctx, "/reports/inventory.lot_trace", &lot)
	if df, ok := engineFilter(lot, "direction"); !ok || df.Type != "enum" || df.Default != "backward" || strings.Join(df.Options, ",") != "backward,forward" {
		t.Errorf("lot trace direction %+v", df)
	}
	if code := engineGetJSON(t, h, f.Ctx, "/reports/no.such_report", nil); code != http.StatusNotFound {
		t.Errorf("unknown report: %d", code)
	}
	// Static routes still win over the definition route.
	if code := engineGetJSON(t, h, f.Ctx, "/reports/stock", nil); code != http.StatusOK {
		t.Errorf("/reports/stock: %d", code)
	}

	// Permissions: a sales-only user sees only the sales reports and cannot read another definition.
	sctx := as(f, PermSales)
	var mine []ReportInfo
	if code := engineGetJSON(t, h, sctx, "/reports/catalog", &mine); code != http.StatusOK {
		t.Fatalf("sales catalog %d", code)
	}
	for _, r := range mine {
		if r.Permission != PermSales {
			t.Errorf("sales user sees %s (%s)", r.ID, r.Permission)
		}
	}
	if _, ok := engineFind(mine, "sales.by_item"); !ok {
		t.Errorf("sales user misses sales.by_item")
	}
	if code := engineGetJSON(t, h, sctx, "/reports/stock.on_hand", nil); code != http.StatusForbidden {
		t.Errorf("sales user reads stock.on_hand definition: %d", code)
	}
	if code := engineGetJSON(t, h, sctx, "/reports/sales.by_item", nil); code != http.StatusOK {
		t.Errorf("sales user cannot read sales.by_item definition: %d", code)
	}
}

// engineRun is a decoded catalog run.
type engineRun struct {
	Items      []map[string]any `json:"items"`
	NextCursor string           `json:"next_cursor"`
	Drill      []*Drill         `json:"drill"`
	Checks     []Check          `json:"checks"`
}

func engineRunReport(t *testing.T, h http.Handler, ctx context.Context, id string, q url.Values) engineRun {
	t.Helper()
	var out engineRun
	path := "/reports/run/" + id
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	if code := engineGetJSON(t, h, ctx, path, &out); code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", path, code, call(t, h, ctx, path).Body.String())
	}
	if out.Drill != nil && len(out.Drill) != len(out.Items) {
		t.Fatalf("%s: %d drills for %d rows", id, len(out.Drill), len(out.Items))
	}
	return out
}

// engineDocTables maps the document types drill targets name to their tables.
var engineDocTables = map[string]string{
	"sales.invoice": "sales.invoices", "sales.sales_return": "sales.sales_returns", "sales.return": "sales.sales_returns",
	"sales.sales_order": "sales.sales_orders", "sales.order": "sales.sales_orders", "sales.delivery": "sales.deliveries",
	"purchase.purchase_order": "purchase.purchase_orders", "purchase.grn": "purchase.grns", "purchase.vendor_bill": "purchase.vendor_bills",
	"purchase.purchase_return": "purchase.purchase_returns", "inventory.adjustment": "inventory.adjustments",
	"inventory.transfer": "inventory.transfers", "inventory.landed_cost": "inventory.landed_costs",
	"mfg.transformation": "mfg.transformations", "mfg.work_order": "mfg.work_orders", "wms.count": "wms.counts",
	"wms.shipment": "wms.shipments", "wms.task": "wms.tasks", "acct.payment": "acct.payments", "pos.shift": "pos.shifts",
	"payroll.payslip": "payroll.payslips", "payroll.run": "payroll.runs",
}

// engineCheckDrills checks that every drill of a run resolves: report targets exist, read the
// params they are given and run; document targets name a row of their table. It returns how many
// rows had a report target and how many a document target.
func engineCheckDrills(t *testing.T, f *testkit.Fixture, h http.Handler, id string, run engineRun) (reports, docs int) {
	t.Helper()
	followed := map[string]bool{}
	for i, d := range run.Drill {
		if d == nil {
			continue
		}
		if d.Report != "" {
			reports++
			if _, ok := catalog[d.Report]; !ok {
				t.Errorf("%s row %d: unknown report %s", id, i, d.Report)
				continue
			}
			q := url.Values{}
			for k, v := range d.Params {
				if !filterAccepted(d.Report, k) {
					t.Errorf("%s row %d: %s does not read %s", id, i, d.Report, k)
				}
				q.Set(k, v)
			}
			if key := d.Report + "?" + q.Encode(); !followed[key] && len(followed) < 5 {
				followed[key] = true
				engineRunReport(t, h, f.Ctx, d.Report, q)
			}
		}
		if d.DocType != "" {
			docs++
			table, ok := engineDocTables[d.DocType]
			if !ok {
				t.Errorf("%s row %d: unknown document type %q", id, i, d.DocType)
				continue
			}
			if n := countRows(t, f, "SELECT count(*) FROM "+table+" WHERE id = $1", uuid.MustParse(d.DocID)); n != 1 {
				t.Errorf("%s row %d: %s %s not found", id, i, d.DocType, d.DocID)
			}
		}
	}
	return reports, docs
}

func TestReportDrillTargetsResolve(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	h := newRoot(f)
	janQ := url.Values{"from": {"2027-01-01"}, "to": {"2027-01-31"}}

	// Stock on hand → the item's stock ledger in that warehouse.
	onHand := engineRunReport(t, h, f.Ctx, "stock.on_hand", nil)
	if len(onHand.Items) == 0 || onHand.Drill == nil {
		t.Fatalf("stock on hand %+v", onHand)
	}
	for i, row := range onHand.Items {
		d := onHand.Drill[i]
		if d == nil || d.Report != "inventory.stock_ledger" || d.Params["item_id"] != row["item_id"] || d.Params["warehouse_id"] != f.WarehouseID.String() {
			t.Errorf("on-hand row %v drill %+v", row, d)
		}
	}
	if r, _ := engineCheckDrills(t, f, h, "stock.on_hand", onHand); r != len(onHand.Items) {
		t.Errorf("on-hand report drills %d of %d", r, len(onHand.Items))
	}

	// The stock ledger of the necklace → its source documents (vendor bill, assembly).
	ledger := engineRunReport(t, h, f.Ctx, "inventory.stock_ledger", url.Values{"item_id": {m.necklace.ID.String()}, "from": {"2027-01-01"}, "to": {"2027-01-31"}})
	if _, docs := engineCheckDrills(t, f, h, "inventory.stock_ledger", ledger); docs != len(ledger.Items) || docs < 2 {
		t.Errorf("stock ledger document drills %d of %d rows", docs, len(ledger.Items))
	}
	types := map[string]bool{}
	for _, d := range ledger.Drill {
		if d != nil {
			types[d.DocType] = true
		}
	}
	if !types["mfg.transformation"] {
		t.Errorf("stock ledger drills to %v, want the assembly", types)
	}

	// Sales by customer → Ali's invoices for the same period; walk-in sales lead nowhere.
	byCustomer := engineRunReport(t, h, f.Ctx, "sales.by_customer", janQ)
	aliDrills := 0
	for i, row := range byCustomer.Items {
		d := byCustomer.Drill[i]
		if row["key"] == m.ali.String() {
			aliDrills++
			if d == nil || d.Report != "profit.by_invoice" || d.Params["customer_id"] != m.ali.String() || d.Params["from"] != "2027-01-01" || d.Params["to"] != "2027-01-31" {
				t.Errorf("Ali drill %+v", d)
			}
		} else if d != nil && d.Params["customer_id"] == "" {
			t.Errorf("row %v drills without a customer: %+v", row, d)
		}
	}
	if aliDrills != 1 {
		t.Fatalf("Ali rows %d in %+v", aliDrills, byCustomer.Items)
	}
	engineCheckDrills(t, f, h, "sales.by_customer", byCustomer)
	aliInvoices := engineRunReport(t, h, f.Ctx, "profit.by_invoice", url.Values{"customer_id": {m.ali.String()}, "from": {"2027-01-01"}, "to": {"2027-01-31"}})
	if len(aliInvoices.Items) != 1 || aliInvoices.Items[0]["invoice_id"] != m.giftSale.ID.String() {
		t.Errorf("Ali's invoices %+v", aliInvoices.Items)
	}

	// Sales by day → that day's invoices (the day replaces the period).
	byDay := engineRunReport(t, h, f.Ctx, "sales.by_day", janQ)
	if len(byDay.Items) == 0 || len(byDay.Drill) != len(byDay.Items) {
		t.Fatalf("sales by day %+v", byDay)
	}
	for i, d := range byDay.Drill {
		key := byDay.Items[i]["key"]
		if d == nil || d.Params["from"] != key || d.Params["to"] != key {
			t.Errorf("day %v drill %+v", key, d)
		}
	}
	engineCheckDrills(t, f, h, "sales.by_day", byDay)

	// Profit by invoice → the invoice documents.
	byInvoice := engineRunReport(t, h, f.Ctx, "profit.by_invoice", janQ)
	if _, docs := engineCheckDrills(t, f, h, "profit.by_invoice", byInvoice); docs != 3 || len(byInvoice.Items) != 3 {
		t.Errorf("invoice drills %d of %d", docs, len(byInvoice.Items))
	}

	// The general ledger of cash → journal sources; the trial balance → the account's ledger.
	tb := engineRunReport(t, h, f.Ctx, "acct.trial_balance", url.Values{"from": {"2027-01-01"}, "as_of": {"2027-01-31"}})
	if r, _ := engineCheckDrills(t, f, h, "acct.trial_balance", tb); r == 0 || r != len(tb.Items) {
		t.Errorf("trial balance drills %d of %d", r, len(tb.Items))
	}
	for i, d := range tb.Drill {
		if d.Params["account_id"] != tb.Items[i]["account_id"] {
			t.Errorf("tb drill %+v for %v", d, tb.Items[i])
		}
	}

	// A report without a drill definition sends no drill array.
	if heat := engineRunReport(t, h, f.Ctx, "pos.payment_methods", janQ); heat.Drill != nil {
		t.Errorf("payment methods drill %+v", heat.Drill)
	}
}

func engineCheck(t *testing.T, run engineRun, name string) Check {
	t.Helper()
	for _, c := range run.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check %s in %+v", name, run.Checks)
	return Check{}
}

func TestReportRunChecks(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	h := newRoot(f)
	janQ := url.Values{"from": {"2027-01-01"}, "to": {"2027-01-31"}}
	tbQ := url.Values{"from": {"2027-01-01"}, "as_of": {"2027-01-31"}}
	asOf := url.Values{"as_of": {"2027-01-31"}}

	// A consistent month: every check passes.
	tb := engineCheck(t, engineRunReport(t, h, f.Ctx, "acct.trial_balance", tbQ), "debits_equal_credits")
	if !tb.OK || !tb.Difference.IsZero() || tb.Actual.IsZero() {
		t.Errorf("TB check %+v", tb)
	}
	bs := engineCheck(t, engineRunReport(t, h, f.Ctx, "acct.balance_sheet", asOf), "assets_equal_liabilities_plus_equity")
	if !bs.OK {
		t.Errorf("BS check %+v", bs)
	}
	ar := engineCheck(t, engineRunReport(t, h, f.Ctx, "acct.ar_aging", asOf), "receivables_equal_gl")
	if !ar.OK {
		t.Errorf("AR check %+v", ar)
	}
	eq(t, "AR sub-ledger", ar.Actual, "2500")
	ap := engineCheck(t, engineRunReport(t, h, f.Ctx, "acct.ap_aging", asOf), "payables_equal_gl")
	if !ap.OK {
		t.Errorf("AP check %+v", ap)
	}
	eq(t, "AP sub-ledger", ap.Actual, "4000") // earrings bought on credit
	profit := engineCheck(t, engineRunReport(t, h, f.Ctx, "profit.by_product", janQ), "profit_equals_gl")
	if !profit.OK {
		t.Errorf("profit check %+v", profit)
	}
	eq(t, "profit from documents", profit.Actual, "8000")
	eq(t, "P&L gross profit", profit.Expected, "8000")
	stock := engineCheck(t, engineRunReport(t, h, f.Ctx, "stock.valuation", url.Values{"as_of": {"2027-01-31"}}), "stock_value_equals_gl")
	if !stock.OK {
		t.Errorf("stock check %+v", stock)
	}

	// Filtered profit cannot be compared with the ledger: no check. Later pages carry no checks.
	if run := engineRunReport(t, h, f.Ctx, "profit.by_customer", url.Values{"customer_id": {m.ali.String()}, "from": {"2027-01-01"}, "to": {"2027-01-31"}}); len(run.Checks) != 0 {
		t.Errorf("filtered profit checks %+v", run.Checks)
	}
	first := engineRunReport(t, h, f.Ctx, "stock.valuation", url.Values{"as_of": {"2027-01-31"}, "limit": {"1"}})
	if len(first.Checks) != 1 || first.NextCursor == "" {
		t.Fatalf("first page %+v", first)
	}
	if next := engineRunReport(t, h, f.Ctx, "stock.valuation", url.Values{"as_of": {"2027-01-31"}, "limit": {"1"}, "cursor": {first.NextCursor}}); len(next.Checks) != 0 {
		t.Errorf("second page checks %+v", next.Checks)
	}

	// The JSON a viewer reads for its banner.
	rec := call(t, h, f.Ctx, "/reports/run/acct.trial_balance?"+tbQ.Encode())
	var raw struct {
		Checks []map[string]any `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil || len(raw.Checks) != 1 {
		t.Fatalf("raw checks %s", rec.Body.String())
	}
	for _, k := range []string{"name", "ok", "expected", "actual", "difference", "message"} {
		if _, ok := raw.Checks[0][k]; !ok {
			t.Errorf("check JSON lacks %s: %v", k, raw.Checks[0])
		}
	}

	// Inconsistent rows written straight into the ledger (below the posting guards) make the checks
	// fail, and the run still returns them, with ok=false.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		// Revenue with no invoice behind it: P&L gross profit 8,100 against 8,000 in the documents.
		if _, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(15), Kind: "manual",
			SourceType: "test.stray", SourceID: uuid.Must(uuid.NewV7()), Memo: "Stray revenue",
			Lines: []acct.Line{{AccountCode: "1100", Debit: d("100")}, {AccountCode: "4100", Credit: d("100")}}}); err != nil {
			return err
		}
		// A receivable with no open item behind it.
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(15), Kind: "manual",
			SourceType: "test.stray", SourceID: uuid.Must(uuid.NewV7()), Memo: "Stray receivable",
			Lines: []acct.Line{{AccountCode: "1300", Debit: d("70")}, {AccountCode: "1100", Credit: d("70")}}})
		return err
	})
	profit = engineCheck(t, engineRunReport(t, h, f.Ctx, "profit.by_invoice", janQ), "profit_equals_gl")
	if profit.OK {
		t.Errorf("profit check passes after stray revenue %+v", profit)
	}
	eq(t, "profit actual", profit.Actual, "8000")
	eq(t, "profit expected", profit.Expected, "8100")
	eq(t, "profit difference", profit.Difference, "-100")
	if !strings.Contains(profit.Message, "differs") {
		t.Errorf("message %q", profit.Message)
	}
	ar = engineCheck(t, engineRunReport(t, h, f.Ctx, "acct.ar_aging", asOf), "receivables_equal_gl")
	if ar.OK {
		t.Errorf("AR check passes after stray receivable %+v", ar)
	}
	eq(t, "AR ledger", ar.Expected, "2570")
	eq(t, "AR difference", ar.Difference, "-70")
	// The balance checks hold after balanced postings ...
	if tb := engineCheck(t, engineRunReport(t, h, f.Ctx, "acct.trial_balance", tbQ), "debits_equal_credits"); !tb.OK {
		t.Errorf("TB after balanced stray postings %+v", tb)
	}
	// ... and fail when the period balance summary is corrupted (a one-sided debit of 50 on rent).
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE acct.gl_period_balances SET debit = debit + 50
			WHERE company_id = $1 AND period_start = '2027-01-01'
			  AND account_id = (SELECT id FROM acct.accounts WHERE company_id = $1 AND code = '6200')`, f.CompanyID)
		return err
	})
	tb = engineCheck(t, engineRunReport(t, h, f.Ctx, "acct.trial_balance", tbQ), "debits_equal_credits")
	if tb.OK {
		t.Errorf("TB check passes on a one-sided balance %+v", tb)
	}
	eq(t, "TB difference", tb.Difference, "50")
	bs = engineCheck(t, engineRunReport(t, h, f.Ctx, "acct.balance_sheet", asOf), "assets_equal_liabilities_plus_equity")
	if bs.OK || bs.Difference.IsZero() {
		t.Errorf("BS check passes on a one-sided balance %+v", bs)
	}
}
