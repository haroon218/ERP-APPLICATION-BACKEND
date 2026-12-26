package apitest

import (
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/pos/foodpanda"
)

// Orders from Foodpanda: the company's own screens, and the addresses Foodpanda calls. Same rules as spec_routes_test.go.

func init() { extraRouteGroups = append(extraRouteGroups, foodpandaRouteGroups) }

type (
	foodpanda_NoBody  struct{}
	foodpanda_Message struct {
		Message string `json:"message"`
	}
	foodpanda_StatusUpdate struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	foodpanda_Received struct {
		RemoteResponse struct {
			RemoteOrderID string `json:"remoteOrderId"`
		} `json:"remoteResponse"`
	}
)

func foodpandaRouteGroups() []group {
	decide := pos.PermKitchenAccept + " or " + pos.PermKitchenReject
	return []group{
		{tag: "foodpanda", tagDesc: "Orders from Foodpanda: the connection, outlets, orders and settlement.", prefix: "/api/v1/pos/foodpanda", sec: secCompany, ops: []op{
			{m: "GET", p: "/settings", sum: "The connection, outlets, and what Foodpanda owes", desc: "Never returns the password or the secret.", perm: pos.PermFoodpandaManage, out: pos.FoodpandaSettings{}},
			{m: "PUT", p: "/settings", sum: "Save the connection", desc: "A password or secret left out stays as it is.", perm: pos.PermFoodpandaManage, in: pos.FoodpandaSettingsInput{}, out: pos.FoodpandaSettings{}},
			{m: "POST", p: "/check", sum: "Sign in at Foodpanda with the saved credentials", perm: pos.PermFoodpandaManage, optBody: true, in: foodpanda_NoBody{}, out: pos.FoodpandaCheck{}, st: 200},
			{m: "POST", p: "/outlets", sum: "Add an outlet; its remote id is made here", perm: pos.PermFoodpandaManage, in: pos.FoodpandaOutletInput{}, out: pos.FoodpandaSettings{}},
			{m: "PUT", p: "/outlets/{id}", sum: "Edit an outlet", perm: pos.PermFoodpandaManage, in: pos.FoodpandaOutletInput{}, out: pos.FoodpandaSettings{}},
			{m: "GET", p: "/outlets/{id}/store", sum: "Whether the outlet is open on Foodpanda, asked now", perm: pos.PermFoodpandaManage, out: pos.FoodpandaStore{}, wrap: wrapItems},
			{m: "PUT", p: "/outlets/{id}/store", sum: "Open or pause the outlet on Foodpanda", perm: pos.PermFoodpandaManage, in: pos.FoodpandaStoreInput{}, out: pos.FoodpandaStore{}, wrap: wrapItems},
			{m: "POST", p: "/payouts", sum: "Record a payout and the commission kept", perm: pos.PermFoodpandaManage, in: pos.FoodpandaPayoutInput{}, out: pos.FoodpandaSettings{}},
			{m: "POST", p: "/match", sum: "Say which item a dish on Foodpanda's menu is", perm: pos.PermFoodpandaManage + " or " + pos.PermKitchenAccept, in: pos.FoodpandaMatchInput{}, out: pos.FoodpandaMatchInput{}, st: 200},
			{m: "GET", p: "/orders", sum: "Orders from Foodpanda, newest first", perm: pos.PermFoodpandaManage + ", " + pos.PermKitchenView + ", " + pos.PermKitchenPrepare + " or " + pos.PermKitchenSend,
				q: []string{"status", "limit"}, out: pos.FoodpandaOrder{}, wrap: wrapItems},
			{m: "POST", p: "/orders/{id}/decide", sum: "Accept or refuse a waiting order", desc: "Accepting sends it to the kitchen and posts the sale; the order's rule can narrow who may.", perm: decide, in: pos.FoodpandaDecideInput{}, out: pos.FoodpandaOrder{}, st: 200},
			{m: "POST", p: "/orders/{id}/handed-over", sum: "The order left the restaurant", perm: pos.PermKitchenAccept + ", " + pos.PermKitchenPrepare + " or " + pos.PermKitchenSend, optBody: true, in: foodpanda_NoBody{}, out: pos.FoodpandaOrder{}, st: 200},
			{m: "POST", p: "/orders/{id}/seen", sum: "Take a cancelled order off the board", perm: pos.PermKitchenView + ", " + pos.PermKitchenPrepare + " or " + pos.PermKitchenSend, optBody: true, in: foodpanda_NoBody{}, out: pos.FoodpandaOrder{}, st: 200},
			{m: "POST", p: "/orders/{id}/send-again", sum: "Send an answer Foodpanda did not take once more", perm: pos.PermFoodpandaManage + " or " + pos.PermKitchenAccept, optBody: true, in: foodpanda_NoBody{}, out: pos.FoodpandaOrder{}, st: 200},
		}},
		{tag: "foodpanda-link", tagDesc: "Addresses the Foodpanda middleware calls. Authorization: Bearer, a token signed (HS512) with the secret Foodpanda issued.", prefix: "/api/v1/foodpanda", sec: secPublic, ops: []op{
			{m: "POST", p: "/order/{remoteId}", sum: "A new order", desc: "Sent again until answered; stored once.", in: foodpanda.Order{}, out: foodpanda_Received{}, st: 200},
			{m: "PUT", p: "/remoteId/{remoteId}/remoteOrder/{remoteOrderId}/posOrderStatus", sum: "An update of an order (cancelled, picked up, courier arrived)", in: foodpanda_StatusUpdate{}, out: foodpanda_Message{}},
		}},
	}
}
