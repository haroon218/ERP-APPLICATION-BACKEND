package apitest

import (
	"github.com/erp/erp/internal/modules/mfg"
)

// Manufacturing routes added in session 5 round 1 (ADR-0022). Same rules as spec_routes_test.go.

func init() { extraRouteGroups = append(extraRouteGroups, mfgRouteGroups) }

func mfgRouteGroups() []group {
	return []group{
		{tag: "mfg", prefix: "/api/v1/mfg", sec: secCompany, ops: []op{
			{m: "POST", p: "/mrp-suggestions/convert", sum: "Turn MRP suggestions into draft purchase orders and planned work orders",
				desc: "Purchases become one draft purchase order per vendor; each production suggestion becomes a planned work order. The suggestions are then accepted.",
				perm: "mfg.mrp.convert", in: mfg.ConvertInput{}, out: mfg.ConvertResult{}},
		}},
	}
}
