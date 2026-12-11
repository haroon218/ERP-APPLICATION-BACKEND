package apitest

import (
	"github.com/erp/erp/internal/modules/reports"
)

// Report engine routes of session 5 round 1: a report's definition, and the cashier, storekeeper
// and accountant dashboards (under /reports/dashboards and /dashboards). Same rules as
// spec_routes_test.go.

func init() { extraRouteGroups = append(extraRouteGroups, reportsRouteGroups) }

func reportsRouteGroups() []group {
	cashier := qs("date:date")
	storekeeper := qs("date:date", "warehouse_id:uuid")
	accountant := qs("as_of:date")
	dashboards := func(where string) []op {
		return []op{
			{m: "GET", p: "/cashier", sum: "Cashier dashboard: the caller's open shift (X report) and their day" + where, perm: reports.PermPOS,
				q: cashier, out: reports.CashierDashboard{}},
			{m: "GET", p: "/storekeeper", sum: "Storekeeper dashboard: receipts, putaway, picks, dispatch, transfers, low stock, expiry, count accuracy" + where,
				desc: "warehouse_id outside the caller's warehouse scope is refused (403).", perm: reports.PermInventory, q: storekeeper, out: reports.StorekeeperDashboard{}},
			{m: "GET", p: "/accountant", sum: "Accountant dashboard: cash, bank, receivables, payables, month to date, reconciliation checks" + where,
				perm: reports.PermAcct, q: accountant, out: reports.AccountantDashboard{}},
		}
	}
	return []group{
		{tag: "reports", prefix: "/api/v1/reports", sec: secCompany, ops: append([]op{
			{m: "GET", p: "/{report}", sum: "A report's definition: filters, groupings, drill-down and reconciliation checks",
				desc: "The same entry as in /reports/catalog. 404 for an unknown report, 403 without the report's permission.",
				perm: "the report's permission", out: reports.ReportInfo{}},
		}, prefixOps("/dashboards", dashboards(""))...)},
		{tag: "reports", prefix: "/api/v1/dashboards", sec: secCompany, ops: dashboards(" (same as /reports/dashboards)")},
	}
}

// prefixOps puts a path prefix in front of each op.
func prefixOps(prefix string, ops []op) []op {
	out := make([]op, len(ops))
	for i, o := range ops {
		o.p = prefix + o.p
		out[i] = o
	}
	return out
}
