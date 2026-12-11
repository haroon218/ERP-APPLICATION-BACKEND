package apitest

import (
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/platform/httpx"
)

// Platform routes of session 5 round 1: public API keys and outgoing webhooks (docs/15 §8–9,
// ADR-0028). Same rules as spec_routes_test.go.

func init() { extraRouteGroups = append(extraRouteGroups, platformRouteGroups) }

// Mirrors of request bodies the handlers read without a named type.
type (
	platform_NoBody struct{}
)

func platformRouteGroups() []group {
	return []group{
		{tag: "api-keys", tagDesc: "Keys for integrations: Authorization: Bearer erp_live_<prefix>_<secret>. A key acts for the user who " +
			"created it, limited to its scopes, and is refused on routes that act for a person (key management, profile, inbox).",
			prefix: "/api/v1/core", sec: secCompany, ops: []op{
				{m: "GET", p: "/api-keys", sum: "List the company's API keys, newest first (never the secret)", perm: core.PermAPIKeyView,
					q: paging, out: httpx.Page[core.APIKey]{}},
				{m: "POST", p: "/api-keys", sum: "Create an API key; the key is shown in this response only",
					desc: "Scopes must be permissions the creator holds. rate_limit_per_min defaults to 300; allowed_ips takes addresses or CIDR ranges.",
					perm: core.PermAPIKeyCreate, in: core.APIKeyInput{}, out: core.NewAPIKey{}},
				{m: "GET", p: "/api-keys/{id}", sum: "Get an API key", perm: core.PermAPIKeyView, out: core.APIKey{}},
				{m: "POST", p: "/api-keys/{id}/revoke", sum: "Revoke an API key (at once, on every instance within 15 seconds)",
					perm: core.PermAPIKeyRevoke, optBody: true, in: platform_NoBody{}, out: core.APIKey{}, st: 200},
			}},
		{tag: "webhooks", tagDesc: "Outgoing webhooks: events of the company POSTed to an https URL, signed with " +
			"X-ERP-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t.body)>, retried with back-off (1m to 24h, 8 attempts).",
			prefix: "/api/v1/core", sec: secCompany, ops: []op{
				{m: "GET", p: "/webhooks", sum: "List webhooks, newest first", perm: core.PermWebhookView, q: paging, out: httpx.Page[core.Webhook]{}},
				{m: "POST", p: "/webhooks", sum: "Create a webhook; the signing secret is shown in this response only",
					desc: "url must be https and resolve to a public address. events lists event types, \"prefix.*\" or \"*\".",
					perm: core.PermWebhookCreate, in: core.WebhookInput{}, out: core.WebhookWithSecret{}},
				{m: "GET", p: "/webhooks/{id}", sum: "Get a webhook", perm: core.PermWebhookView, out: core.Webhook{}},
				{m: "PUT", p: "/webhooks/{id}", sum: "Update a webhook (switching it on clears its failure record)", perm: core.PermWebhookEdit,
					in: core.WebhookInput{}, out: core.Webhook{}},
				{m: "DELETE", p: "/webhooks/{id}", sum: "Delete a webhook; its pending deliveries are dropped", perm: core.PermWebhookDelete},
				{m: "POST", p: "/webhooks/{id}/rotate-secret", sum: "Rotate the signing secret; the old one also signs for 24 hours",
					perm: core.PermWebhookEdit, optBody: true, in: platform_NoBody{}, out: core.WebhookWithSecret{}, st: 200},
				{m: "POST", p: "/webhooks/{id}/test", sum: "Queue a test event (core.webhook.test)", perm: core.PermWebhookEdit,
					optBody: true, in: platform_NoBody{}, out: core.WebhookDelivery{}, st: 202},
				{m: "GET", p: "/webhooks/{id}/deliveries", sum: "Deliveries of a webhook, newest first", perm: core.PermWebhookView,
					q: append(qs("status"), paging...), out: httpx.Page[core.WebhookDelivery]{}},
				{m: "GET", p: "/webhook-deliveries/{id}", sum: "A delivery with its payload and every attempt", perm: core.PermWebhookView,
					out: core.WebhookDeliveryLog{}},
				{m: "POST", p: "/webhook-deliveries/{id}/retry", sum: "Send a delivery again now (a failed one gets a fresh set of attempts)",
					perm: core.PermWebhookEdit, optBody: true, in: platform_NoBody{}, out: core.WebhookDelivery{}, st: 200},
			}},
	}
}
