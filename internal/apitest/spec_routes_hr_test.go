package apitest

import "github.com/erp/erp/internal/modules/payroll"

// HR and payroll routes added in session 5 round 1 (milestone M10): the salary structure formula
// tester and the pay group calendar. Same rules as spec_routes_test.go.

func init() { extraRouteGroups = append(extraRouteGroups, hrRouteGroups) }

func hrRouteGroups() []group {
	return []group{
		{tag: "payroll", prefix: "/api/v1/payroll", sec: secCompany, ops: []op{
			{m: "POST", p: "/structures/preview", sum: "Try a saved or draft salary structure without saving (formula tester)",
				desc: "Evaluates structure_id, or draft lines and components, for sample values or for an employee's period (employee_id needs payroll.salary.view). " +
					"Formula errors come back in errors[] with the component, the code and the 1-based position in the formula; nothing is saved.",
				perm: payroll.PermStructureCreate, in: payroll.PreviewInput{}, out: payroll.PreviewResult{}, st: 200},
			{m: "GET", p: "/pay-groups/{id}/periods", sum: "Periods of a pay group's calendar, with the run of each",
				desc: "From the period containing ?from= (default today), ?count= periods (default 12, at most 60).",
				perm: payroll.PermStructureView, q: qs("from:date", "count:int"), out: []payroll.PayPeriod{}},
		}},
	}
}
