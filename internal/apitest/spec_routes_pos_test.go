package apitest

import (
	"github.com/erp/erp/internal/modules/pos"
)

// POS routes added in session 5 round 1 (M7): customer feed, stored value, loyalty, exchanges,
// returns without a receipt and fiscal submissions. Same rules as spec_routes_test.go.

func init() { extraRouteGroups = append(extraRouteGroups, posRouteGroups) }

func posRouteGroups() []group {
	const anySync = "pos.catalog.sync, pos.sale.create or pos.register.manage"
	const anyPOS = "any POS permission"
	return []group{
		{tag: "pos", prefix: "/api/v1/pos", sec: secCompany, ops: []op{
			{m: "GET", p: "/customers", sum: "Customer delta feed for offline registers (keyset by change)",
				desc: "An empty cursor starts a full pass; removed lists parties that are no longer customers.", perm: anySync,
				q: paging, out: pos.CustomerPage{}},
			{m: "POST", p: "/exchanges", sum: "Exchange: a return and a new sale in one cart, settled net",
				desc: "The return's credit pays the new sale (tender exchange); the rest is paid out in cash or as a store-credit voucher. Cost fields are zero without sales.profit.view.",
				perm: pos.PermSaleCreate, in: pos.ExchangeInput{}, optBody: true, out: pos.ExchangeResult{}},
			{m: "POST", p: "/gift-cards", sum: "Sell a gift card", desc: "Dr the tender's account / Cr Stored value (2400).",
				perm: pos.PermSaleCreate, in: pos.GiftCardSaleInput{}, optBody: true, out: pos.StoredValueCard{}},
			{m: "GET", p: "/gift-cards/{code}", sum: "Gift card or store-credit voucher by its number (balance check)", perm: anyPOS, out: pos.StoredValueCard{}},
			{m: "POST", p: "/gift-cards/{code}/status", sum: "Block or unblock a card", perm: pos.PermStoredValueManage,
				in: pos.CardStatusInput{}, optBody: true, out: pos.StoredValueCard{}, st: 200},
			{m: "GET", p: "/loyalty/program", sum: "The loyalty programme", perm: anyPOS, out: pos.LoyaltyProgram{}},
			{m: "PUT", p: "/loyalty/program", sum: "Create or change the loyalty programme",
				desc: "Version 0 creates it. A new point value revalues the points already earned.", perm: pos.PermStoredValueManage,
				in: pos.LoyaltyProgram{}, optBody: true, out: pos.LoyaltyProgram{}},
			{m: "GET", p: "/loyalty/accounts/{customer_id}", sum: "A customer's loyalty points", perm: anyPOS, out: pos.LoyaltyAccount{}},
		}},
	}
}
