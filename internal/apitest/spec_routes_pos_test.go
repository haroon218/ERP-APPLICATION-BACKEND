package apitest

import (
	"github.com/erp/erp/internal/modules/pos"
)

// POS routes added in session 5 round 1 (M7): customer feed, stored value, loyalty, exchanges,
// returns without a receipt and fiscal submissions. Same rules as spec_routes_test.go.

func init() { extraRouteGroups = append(extraRouteGroups, posRouteGroups) }

func posRouteGroups() []group {
	const anySync = "pos.catalog.sync, pos.sale.create or pos.register.manage"
	return []group{
		{tag: "pos", prefix: "/api/v1/pos", sec: secCompany, ops: []op{
			{m: "GET", p: "/customers", sum: "Customer delta feed for offline registers (keyset by change)",
				desc: "An empty cursor starts a full pass; removed lists parties that are no longer customers.", perm: anySync,
				q: paging, out: pos.CustomerPage{}},
		}},
	}
}
