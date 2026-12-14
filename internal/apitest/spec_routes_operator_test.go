package apitest

import (
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/plans"
)

// Operator console routes (platform_accounts.go in core): company accounts, their companies and the
// modules each company may use. Same rules as spec_routes_test.go.

func init() { extraRouteGroups = append(extraRouteGroups, operatorRouteGroups) }

func operatorRouteGroups() []group {
	return []group{
		{tag: "platform", prefix: "/api/v1", sec: secPlatform, ops: []op{
			{m: "GET", p: "/platform/tenants", sum: "Company accounts, newest first", desc: "q matches the short name (slug) or the name.",
				q: append(qs("q"), paging...), out: httpx.Page[core.TenantSummary]{}},
			{m: "GET", p: "/platform/tenants/{id}", sum: "A company account with its owners' sign-in emails", out: core.TenantDetail{}},
			{m: "GET", p: "/platform/tenants/{id}/companies", sum: "Companies of an account with the modules each may use",
				desc: "modules lists the module keys switched on; a company without a modules setting has every module on.",
				out:  core.PlatformCompany{}, wrap: wrapItems},
			{m: "POST", p: "/platform/tenants/{id}/companies", sum: "Add a company to an account",
				desc: "Creates the company with its HQ branch, MAIN warehouse, fiscal periods and seed data. modules left out: the industry template's, or all.",
				in:   core.PlatformCompanyInput{}, out: core.PlatformCompany{}},
			{m: "PUT", p: "/platform/tenants/{id}/companies/{companyId}/modules", sum: "Set the modules a company may use",
				desc: "quick_flows is always on. version, when sent, must be the company's current version.",
				in:   core.ModulesInput{}, out: core.PlatformCompany{}},
			{m: "GET", p: "/platform/plans", sum: "Subscription plans", desc: "limits: users, branches, registers, companies (a missing key has no limit); modules: what companies may switch on (empty = every module).",
				out: plans.Plan{}, wrap: wrapItems},
			{m: "PUT", p: "/platform/tenants/{id}/plan", sum: "Give an account a plan", desc: "plan empty removes the plan (no limits). Refused while a company has a module the plan does not include.",
				in: core.PlanInput{}, out: core.TenantDetail{}},
			{m: "PUT", p: "/platform/tenants/{id}/status", sum: "Suspend or reactivate an account", desc: "status active or suspended; a suspension needs a reason. Users of a suspended account are refused with account_suspended; the operator can still manage it.",
				in: core.StatusInput{}, out: core.TenantDetail{}},
			{m: "POST", p: "/platform/tenants/{id}/session", sum: "Manage an account as the operator",
				desc: "Operator sign-in only (not the static token). Returns a short tenant access token for the account's system user, which holds every permission in every company; the session is recorded in platform.impersonations. No refresh token: ask again.",
				in:   core.OperatorSessionInput{}, out: core.OperatorSession{}},
		}},
	}
}
