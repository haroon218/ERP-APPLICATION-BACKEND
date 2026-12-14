package server_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/cmd/api/server"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/jobs"
	"github.com/erp/erp/internal/platform/metrics"
	"github.com/erp/erp/internal/platform/ratelimit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/webhook"
	"github.com/erp/erp/internal/wiring"
)

// newAPIWith builds the router like newAPI, then lets the test change the options.
func newAPIWith(t *testing.T, mod func(o *server.Options)) *api {
	t.Helper()
	a := newAPI(t)
	c := cache.NewMemory(0)
	svc, err := auth.NewService(a.db.App, []byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, time.Hour, c)
	if err != nil {
		t.Fatal(err)
	}
	o := server.Options{
		Deps:          httpx.Deps{Pool: a.db.App, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Cache: c, Bus: events.NewInProcess()},
		Auth:          svc,
		PlatformToken: platformToken,
		LoginLimiter:  httpx.NewRateLimiter(1000, time.Minute),
	}
	mod(&o)
	a.h, a.authSvc = server.New(o), svc
	return a
}

// keyed is a caller that authenticates with an API key.
func (a *api) keyed(key string, extra ...string) session {
	return session{a: a, token: key}
}

func createKey(t *testing.T, s session, body map[string]any) core.NewAPIKey {
	t.Helper()
	r := s.do(http.MethodPost, "/api/v1/core/api-keys", body)
	want(t, r, http.StatusCreated)
	var k core.NewAPIKey
	r.json(t, &k)
	return k
}

var keyRe = regexp.MustCompile(`^erp_live_[a-z2-7]{12}_[a-z2-7]{48}$`)

func TestAPIKeysOverHTTP(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Keys")
	owner := a.ownerSession(tn)
	admin := a.adminSession(tn) // roles are the super admin's (ADR-0032)

	// Create: the key is shown once, scoped, with the default budget.
	k := createKey(t, owner, map[string]any{"name": "Shop sync", "scopes": []string{"core.branch.view", "core.branch.create", "core.branch.view"}})
	if !keyRe.MatchString(k.Key) || !strings.Contains(k.Key, "_"+k.Prefix+"_") || k.Status != "active" ||
		len(k.Scopes) != 2 || k.RateLimitPerMin != core.DefaultAPIKeyRatePerMin || k.CompanyID != tn.CompanyID {
		t.Fatalf("new key: %+v", k)
	}
	// Only the hash is stored.
	var stored []byte
	if err := tenancy.WithTx(tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: tn.TenantID}), a.db.App,
		func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT key_hash FROM core.api_keys WHERE id = $1`, k.ID).Scan(&stored)
		}); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 32 || strings.Contains(string(stored), k.Key) {
		t.Fatalf("stored hash %x", stored)
	}
	r := owner.do(http.MethodGet, "/api/v1/core/api-keys", nil)
	want(t, r, http.StatusOK)
	if strings.Contains(string(r.body), k.Key) || strings.Contains(string(r.body), `"key"`) {
		t.Fatalf("the list shows the secret: %s", r.body)
	}

	// Validation: unknown scope, the owner wildcard, bad address range, past expiry.
	for _, bad := range []map[string]any{
		{"name": "x", "scopes": []string{"core.nothing.view"}},
		{"name": "x", "scopes": []string{"*"}},
		{"name": "x", "scopes": []string{"core.branch.view"}, "allowed_ips": []string{"not-an-ip"}},
		{"name": "x", "scopes": []string{"core.branch.view"}, "expires_at": time.Now().Add(-time.Hour)},
		{"name": "", "scopes": []string{}},
	} {
		wantCode(t, owner.do(http.MethodPost, "/api/v1/core/api-keys", bad), http.StatusUnprocessableEntity, "invalid_api_key")
	}

	// The key authenticates as a Bearer credential, within its scopes and its company.
	key := a.keyed(k.Key)
	want(t, key.do(http.MethodGet, "/api/v1/branches", nil), http.StatusOK)
	wantCode(t, key.do(http.MethodGet, "/api/v1/warehouses", nil), http.StatusForbidden, "forbidden") // not in its scopes
	r = key.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "K1", "name": "Key Branch"})
	want(t, r, http.StatusCreated)
	var branch struct {
		ID uuid.UUID `json:"id"`
	}
	r.json(t, &branch)
	other := uuid.NewString()
	wantCode(t, key.do(http.MethodGet, "/api/v1/branches", nil, "X-Company-Id", other), http.StatusForbidden, "no_company_access")
	// Never the person's own endpoints, never key management.
	wantCode(t, key.do(http.MethodGet, "/api/v1/auth/me", nil), http.StatusForbidden, "api_key_not_allowed")
	wantCode(t, key.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": password, "pin": "4321"}), http.StatusForbidden, "api_key_not_allowed")
	wantCode(t, key.do(http.MethodGet, "/api/v1/core/api-keys", nil), http.StatusForbidden, "api_key_not_allowed")
	// Malformed and unknown keys.
	for _, bad := range []string{"erp_live_short", "erp_live_" + strings.Repeat("a", 12) + "_" + strings.Repeat("b", 48), tampered(k.Key)} {
		r := a.keyed(bad).do(http.MethodGet, "/api/v1/branches", nil)
		want(t, r, http.StatusUnauthorized)
		if !strings.Contains(r.header.Get("WWW-Authenticate"), "invalid_token") {
			t.Fatalf("no invalid_token challenge for %q", bad)
		}
	}

	// The audit trail names the key; last use is recorded.
	var auditKey *uuid.UUID
	var lastUsed *time.Time
	if err := tenancy.WithTx(tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: tn.TenantID}), a.db.App,
		func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT api_key_id FROM audit.audit_log WHERE entity_id = $1 AND action = 'create'`, branch.ID).Scan(&auditKey); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT last_used_at FROM core.api_keys WHERE id = $1`, k.ID).Scan(&lastUsed)
		}); err != nil {
		t.Fatal(err)
	}
	if auditKey == nil || *auditKey != k.ID || lastUsed == nil {
		t.Fatalf("audit api_key_id %v, last_used_at %v", auditKey, lastUsed)
	}

	// A key cannot outrank its creator: a clerk without core.branch.create cannot mint it, and a
	// key loses permissions its owner loses.
	clerkRole := admin.do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "keyclerk", "name": "Key clerk",
		"permissions": []string{"core.api_key.create", "core.api_key.view", "core.branch.view"}})
	want(t, clerkRole, http.StatusCreated)
	_, clerkEmail := a.createUser(owner, tn, "keyclerk")
	clerkTok, _ := a.login(tn.Slug, clerkEmail, password)
	clerk := session{a: a, token: clerkTok.AccessToken, company: tn.CompanyID.String()}
	wantCode(t, clerk.do(http.MethodPost, "/api/v1/core/api-keys", map[string]any{"name": "x", "scopes": []string{"core.branch.create"}}),
		http.StatusForbidden, "scope_not_held")
	ck := createKey(t, clerk, map[string]any{"name": "Clerk key", "scopes": []string{"core.branch.view"}})
	want(t, a.keyed(ck.Key).do(http.MethodGet, "/api/v1/branches", nil), http.StatusOK)
	var role core.Role
	clerkRole.json(t, &role)
	want(t, admin.do(http.MethodPut, "/api/v1/roles/"+role.ID.String(), map[string]any{"code": "keyclerk", "name": "Key clerk",
		"permissions": []string{"core.api_key.view"}, "version": role.Version}), http.StatusOK)
	a.authSvc.InvalidateTenant(tn.TenantID)
	wantCode(t, a.keyed(ck.Key).do(http.MethodGet, "/api/v1/branches", nil), http.StatusForbidden, "forbidden")

	// IP allow-list (httptest requests come from 192.0.2.1).
	ipk := createKey(t, owner, map[string]any{"name": "Office only", "scopes": []string{"core.branch.view"}, "allowed_ips": []string{"10.0.0.0/8"}})
	wantCode(t, a.keyed(ipk.Key).do(http.MethodGet, "/api/v1/branches", nil), http.StatusForbidden, "ip_not_allowed")
	ipk2 := createKey(t, owner, map[string]any{"name": "Test net", "scopes": []string{"core.branch.view"}, "allowed_ips": []string{"192.0.2.1"}})
	want(t, a.keyed(ipk2.Key).do(http.MethodGet, "/api/v1/branches", nil), http.StatusOK)

	// Expiry.
	exp := createKey(t, owner, map[string]any{"name": "Short", "scopes": []string{"core.branch.view"}, "expires_at": time.Now().Add(time.Hour)})
	clk := a.withClock()
	clk.advance(2 * time.Hour)
	want(t, a.keyed(exp.Key).do(http.MethodGet, "/api/v1/branches", nil), http.StatusUnauthorized)
	clk.advance(-2 * time.Hour)

	// Revoke: the next request fails at once (the cached copy is dropped), the row stays.
	r = owner.do(http.MethodPost, "/api/v1/core/api-keys/"+k.ID.String()+"/revoke", nil)
	want(t, r, http.StatusOK)
	var revoked core.APIKey
	r.json(t, &revoked)
	if revoked.Status != "revoked" || revoked.RevokedAt == nil {
		t.Fatalf("revoked: %s", r.body)
	}
	want(t, key.do(http.MethodGet, "/api/v1/branches", nil), http.StatusUnauthorized)
	r = owner.do(http.MethodGet, "/api/v1/core/api-keys/"+k.ID.String(), nil)
	want(t, r, http.StatusOK)

	// Another tenant cannot see the key.
	tn2 := a.provision("KeysOther")
	want(t, a.ownerSession(tn2).do(http.MethodGet, "/api/v1/core/api-keys/"+k.ID.String(), nil), http.StatusNotFound)
}

func TestRateLimitsOverHTTP(t *testing.T) {
	limits := server.RateLimits{
		IP:        ratelimit.PerMinute("ip", 1000, 1000),
		User:      ratelimit.PerMinute("user", 60, 5),
		APIKey:    ratelimit.PerMinute("api_key", 300, 60),
		Sensitive: ratelimit.PerMinute("sensitive", 3, 3),
	}
	a := newAPIWith(t, func(o *server.Options) { o.RateLimits = &limits })
	tn := a.provision("Limits")
	owner := a.ownerSession(tn)

	// Per user: a burst of 5, then 429 with Retry-After and the RateLimit headers.
	var last resp
	for i := 0; i < 5; i++ {
		last = owner.do(http.MethodGet, "/api/v1/branches", nil)
		want(t, last, http.StatusOK)
	}
	if last.header.Get("RateLimit-Limit") != "5" || last.header.Get("RateLimit-Remaining") != "0" {
		t.Fatalf("headers after the burst: %v", last.header)
	}
	r := owner.do(http.MethodGet, "/api/v1/branches", nil)
	wantCode(t, r, http.StatusTooManyRequests, "rate_limited")
	if ra := r.header.Get("Retry-After"); ra != "1" {
		t.Fatalf("Retry-After %q, want 1 (one token a second)", ra)
	}

	// Per API key: the key's own budget, independent of its owner's bucket.
	k := createKeyAfter(t, a, tn, map[string]any{"name": "Slow", "scopes": []string{"core.branch.view"}, "rate_limit_per_min": 2})
	key := a.keyed(k.Key)
	want(t, key.do(http.MethodGet, "/api/v1/branches", nil), http.StatusOK)
	want(t, key.do(http.MethodGet, "/api/v1/branches", nil), http.StatusOK)
	r = key.do(http.MethodGet, "/api/v1/branches", nil)
	wantCode(t, r, http.StatusTooManyRequests, "rate_limited")
	if r.header.Get("Retry-After") != "30" {
		t.Fatalf("key Retry-After %q, want 30 (two a minute)", r.header.Get("Retry-After"))
	}

	// Sign-in is stricter: three attempts from one address, then 429 even with the right password.
	b := newAPIWith(t, func(o *server.Options) { o.RateLimits = &limits })
	tn2 := b.provision("Logins")
	for i := 0; i < 3; i++ {
		_, r := b.login(tn2.Slug, tn2.email, "wrong-password-1")
		want(t, r, http.StatusUnauthorized)
	}
	_, r = b.login(tn2.Slug, tn2.email, password)
	wantCode(t, r, http.StatusTooManyRequests, "rate_limited")
	if r.header.Get("Retry-After") == "" {
		t.Fatal("login 429 without Retry-After")
	}

	// PIN endpoints too, by user.
	c := newAPIWith(t, func(o *server.Options) { o.RateLimits = &limits })
	tn3 := c.provision("Pins")
	s := c.ownerSession(tn3)
	for i := 0; i < 3; i++ {
		r := s.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": "wrong-password-1", "pin": "1234"})
		if r.status == http.StatusTooManyRequests {
			t.Fatalf("PIN attempt %d throttled", i+1)
		}
	}
	wantCode(t, s.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": password, "pin": "1234"}), http.StatusTooManyRequests, "rate_limited")
}

// createKeyAfter creates a key with the owner's session in a fresh login (the owner's own request
// bucket in the test above is already empty).
func createKeyAfter(t *testing.T, a *api, tn tenant, body map[string]any) core.NewAPIKey {
	t.Helper()
	time.Sleep(1100 * time.Millisecond) // one token back in the owner's bucket
	return createKey(t, a.ownerSessionNoLimit(tn), body)
}

func (a *api) ownerSessionNoLimit(tn tenant) session {
	a.t.Helper()
	tok, r := a.login(tn.Slug, tn.email, password)
	want(a.t, r, http.StatusOK)
	return session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}
}

// receiver is an https webhook endpoint that records what it gets.
type receiver struct {
	mu     sync.Mutex
	got    []http.Header
	bodies [][]byte
	status int
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	rc.mu.Lock()
	rc.got = append(rc.got, r.Header.Clone())
	rc.bodies = append(rc.bodies, b)
	st := rc.status
	rc.mu.Unlock()
	if st == 0 {
		st = http.StatusOK
	}
	w.WriteHeader(st)
}

func (rc *receiver) count() int {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return len(rc.got)
}

func TestWebhooksOverHTTP(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Hooks")
	owner := a.ownerSession(tn)
	rc := &receiver{}
	srv := httptest.NewTLSServer(rc)
	defer srv.Close()

	// Target URLs: https only, and never an internal address (checked after DNS resolution).
	for _, u := range []string{"http://example.com/hook", "https://10.0.0.1/hook", "https://169.254.169.254/latest", srv.URL + "/hook",
		"https://user:pw@example.com/"} {
		wantCode(t, owner.do(http.MethodPost, "/api/v1/core/webhooks", map[string]any{"name": "x", "url": u, "events": []string{"*"}}),
			http.StatusUnprocessableEntity, "invalid_webhook")
	}
	wantCode(t, owner.do(http.MethodPost, "/api/v1/core/webhooks", map[string]any{"name": "x", "url": "https://example.com/", "events": []string{"Sales!"}}),
		http.StatusUnprocessableEntity, "invalid_webhook")

	// The test server listens on 127.0.0.1: open that hole for this test only.
	webhook.AllowForTest(t, netip.MustParsePrefix("127.0.0.1/32"))
	r := owner.do(http.MethodPost, "/api/v1/core/webhooks", map[string]any{"name": "Parties", "url": srv.URL + "/hook", "events": []string{"core.party.*"}})
	want(t, r, http.StatusCreated)
	var hook core.WebhookWithSecret
	r.json(t, &hook)
	if !strings.HasPrefix(hook.Secret, "whsec_") || !hook.IsActive || hook.Version != 1 {
		t.Fatalf("webhook: %s", r.body)
	}
	r = owner.do(http.MethodGet, "/api/v1/core/webhooks/"+hook.ID.String(), nil)
	want(t, r, http.StatusOK)
	if strings.Contains(string(r.body), hook.Secret) || strings.Contains(string(r.body), "secret_sealed") {
		t.Fatalf("the secret is shown again: %s", r.body)
	}

	// A party is created: the outbox event becomes one delivery, sent signed.
	want(t, owner.do(http.MethodPost, "/api/v1/core/parties", map[string]any{"name": "Hook Customer", "is_customer": true}), http.StatusCreated)
	want(t, owner.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "H1", "name": "Not subscribed"}), http.StatusCreated)
	bus := events.NewInProcess()
	wiring.Subscribe(bus, a.db.App)
	dispatch := func() {
		t.Helper()
		if _, err := events.NewDispatcher(a.db.App, bus, nil).DispatchOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	dispatch()
	dispatch() // at-least-once: a second dispatch (or a redelivered event) queues nothing new
	sender := &core.WebhookSender{Pool: a.db.App, Keys: a.authSvc.Keys, Client: webhook.NewClient(5*time.Second, srv.Client().Transport.(*http.Transport).TLSClientConfig)}
	// A second ahead: on Windows time.Now() can trail PostgreSQL's now(), which stamped the delivery due.
	now := time.Now().Add(time.Second)
	n, err := sender.SendPending(context.Background(), now)
	if err != nil || n != 1 || rc.count() != 1 {
		t.Fatalf("sent %d (%v), receiver got %d", n, err, rc.count())
	}
	h, body := rc.got[0], rc.bodies[0]
	if err := webhook.Verify(h.Get(webhook.HeaderSignature), body, []byte(hook.Secret), time.Now(), webhook.DefaultTolerance); err != nil {
		t.Fatalf("signature: %v (%s)", err, h.Get(webhook.HeaderSignature))
	}
	if h.Get(webhook.HeaderEventType) != "core.party.created" || h.Get(webhook.HeaderAttempt) != "1" || h.Get(webhook.HeaderEventID) == "" ||
		!strings.Contains(string(body), `"type":"core.party.created"`) || !strings.Contains(string(body), `"company_id":"`+tn.CompanyID.String()+`"`) {
		t.Fatalf("delivery %v %s", h, body)
	}

	// Delivery log.
	var deliveries page[core.WebhookDelivery]
	r = owner.do(http.MethodGet, "/api/v1/core/webhooks/"+hook.ID.String()+"/deliveries", nil)
	want(t, r, http.StatusOK)
	r.json(t, &deliveries)
	if len(deliveries.Items) != 1 || deliveries.Items[0].Status != "succeeded" || deliveries.Items[0].Attempts != 1 ||
		deliveries.Items[0].LastStatusCode == nil || *deliveries.Items[0].LastStatusCode != 200 {
		t.Fatalf("deliveries: %s", r.body)
	}

	// A failing receiver: retried with back-off, every attempt logged; then it recovers.
	rc.mu.Lock()
	rc.status = http.StatusInternalServerError
	rc.mu.Unlock()
	r = owner.do(http.MethodPost, "/api/v1/core/webhooks/"+hook.ID.String()+"/test", nil)
	want(t, r, http.StatusAccepted)
	var ping core.WebhookDelivery
	r.json(t, &ping)
	now = time.Now().Add(time.Second)
	if n, _ := sender.SendPending(context.Background(), now); n != 0 {
		t.Fatalf("a failing delivery counted as sent")
	}
	r = owner.do(http.MethodGet, "/api/v1/core/webhook-deliveries/"+ping.ID.String(), nil)
	want(t, r, http.StatusOK)
	var log core.WebhookDeliveryLog
	r.json(t, &log)
	if log.Status != "pending" || log.Attempts != 1 || log.NextAttemptAt == nil || len(log.AttemptLog) != 1 ||
		log.AttemptLog[0].StatusCode == nil || *log.AttemptLog[0].StatusCode != 500 {
		t.Fatalf("after one failure: %s", r.body)
	}
	if wait := log.NextAttemptAt.Sub(now); wait < 50*time.Second || wait > 70*time.Second {
		t.Fatalf("first retry in %s, want about a minute", wait)
	}
	if n, _ := sender.SendPending(context.Background(), now.Add(30*time.Second)); n != 0 || rc.count() != 2 {
		t.Fatalf("retried before the back-off: receiver got %d", rc.count())
	}
	rc.mu.Lock()
	rc.status = http.StatusNoContent
	rc.mu.Unlock()
	if n, err := sender.SendPending(context.Background(), now.Add(2*time.Minute)); n != 1 || err != nil {
		t.Fatalf("retry after back-off: %d, %v", n, err)
	}
	if rc.got[2].Get(webhook.HeaderAttempt) != "2" || rc.got[2].Get(webhook.HeaderEventType) != core.WebhookTestEvent {
		t.Fatalf("retry headers %v", rc.got[2])
	}
	r = owner.do(http.MethodGet, "/api/v1/core/webhook-deliveries/"+ping.ID.String(), nil)
	r.json(t, &log)
	if log.Status != "succeeded" || len(log.AttemptLog) != 2 {
		t.Fatalf("after recovery: %s", r.body)
	}
	wantCode(t, owner.do(http.MethodPost, "/api/v1/core/webhook-deliveries/"+ping.ID.String()+"/retry", nil), http.StatusConflict, "already_delivered")

	// Rotation: for 24 hours both secrets sign.
	r = owner.do(http.MethodPost, "/api/v1/core/webhooks/"+hook.ID.String()+"/rotate-secret", nil)
	want(t, r, http.StatusOK)
	var rotated core.WebhookWithSecret
	r.json(t, &rotated)
	if rotated.Secret == hook.Secret || rotated.PrevSecretUntil == nil {
		t.Fatalf("rotated: %s", r.body)
	}
	want(t, owner.do(http.MethodPost, "/api/v1/core/webhooks/"+hook.ID.String()+"/test", nil), http.StatusAccepted)
	if n, _ := sender.SendPending(context.Background(), time.Now().Add(time.Second)); n != 1 {
		t.Fatal("ping after rotation not sent")
	}
	last := rc.count() - 1
	for _, sec := range []string{hook.Secret, rotated.Secret} {
		if err := webhook.Verify(rc.got[last].Get(webhook.HeaderSignature), rc.bodies[last], []byte(sec), time.Now(), webhook.DefaultTolerance); err != nil {
			t.Fatalf("secret %q does not verify after rotation: %v", sec[:10], err)
		}
	}

	// Switched off: events queue nothing; another company's or tenant's events never arrive.
	want(t, owner.do(http.MethodPut, "/api/v1/core/webhooks/"+hook.ID.String(), map[string]any{"name": "Parties", "url": srv.URL + "/hook",
		"events": []string{"core.party.*"}, "is_active": false, "version": rotated.Version}), http.StatusOK)
	want(t, owner.do(http.MethodPost, "/api/v1/core/parties", map[string]any{"name": "Quiet Customer", "is_customer": true}), http.StatusCreated)
	tn2 := a.provision("HooksOther")
	want(t, a.ownerSession(tn2).do(http.MethodPost, "/api/v1/core/parties", map[string]any{"name": "Other Customer", "is_customer": true}), http.StatusCreated)
	dispatch()
	before := rc.count()
	if _, err := sender.SendPending(context.Background(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if rc.count() != before {
		t.Fatalf("an inactive webhook or another tenant's event was delivered")
	}
	want(t, a.ownerSession(tn2).do(http.MethodGet, "/api/v1/core/webhooks/"+hook.ID.String(), nil), http.StatusNotFound)
	want(t, owner.do(http.MethodDelete, "/api/v1/core/webhooks/"+hook.ID.String(), nil), http.StatusNoContent)
	want(t, owner.do(http.MethodGet, "/api/v1/core/webhooks/"+hook.ID.String(), nil), http.StatusNotFound)
}

// TestWebhookGivesUpAndSwitchesOff drives one delivery through all its attempts.
func TestWebhookGivesUpAndSwitchesOff(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("HookFail")
	owner := a.ownerSession(tn)
	rc := &receiver{status: http.StatusServiceUnavailable}
	srv := httptest.NewTLSServer(rc)
	defer srv.Close()
	webhook.AllowForTest(t, netip.MustParsePrefix("127.0.0.1/32"))
	r := owner.do(http.MethodPost, "/api/v1/core/webhooks", map[string]any{"name": "Down", "url": srv.URL, "events": []string{"*"}})
	want(t, r, http.StatusCreated)
	var hook core.WebhookWithSecret
	r.json(t, &hook)
	r = owner.do(http.MethodPost, "/api/v1/core/webhooks/"+hook.ID.String()+"/test", nil)
	want(t, r, http.StatusAccepted)
	var d core.WebhookDelivery
	r.json(t, &d)
	sender := &core.WebhookSender{Pool: a.db.App, Keys: a.authSvc.Keys, Client: webhook.NewClient(5*time.Second, srv.Client().Transport.(*http.Transport).TLSClientConfig)}
	// Each attempt runs when the back-off says (1m, 5m, 30m, 2h, 6h, 12h, 24h, about 45 hours in all).
	// The first is due at the delivery's own next_attempt_at (PostgreSQL's now()): time.Now() can trail
	// the database clock by a few milliseconds on Windows, and then the first attempt is not yet due.
	if d.NextAttemptAt == nil {
		t.Fatalf("test delivery without next_attempt_at: %+v", d)
	}
	at := *d.NextAttemptAt
	var log core.WebhookDeliveryLog
	for i := 1; i <= core.WebhookMaxAttempts; i++ {
		if _, err := sender.SendPending(context.Background(), at.Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		if rc.count() != i-1 {
			t.Fatalf("attempt %d ran before its back-off", i)
		}
		if _, err := sender.SendPending(context.Background(), at); err != nil {
			t.Fatal(err)
		}
		r = owner.do(http.MethodGet, "/api/v1/core/webhook-deliveries/"+d.ID.String(), nil)
		r.json(t, &log)
		if rc.count() != i || log.Attempts != i || len(log.AttemptLog) != i {
			t.Fatalf("attempt %d: receiver got %d; %s", i, rc.count(), r.body)
		}
		if i < core.WebhookMaxAttempts {
			at = *log.NextAttemptAt
		}
	}
	if log.Status != "failed" {
		t.Fatalf("after all attempts: %s", r.body)
	}
	if n, _ := sender.SendPending(context.Background(), at.Add(48*time.Hour)); n != 0 || rc.count() != core.WebhookMaxAttempts {
		t.Fatalf("a failed delivery was sent again")
	}
	r = owner.do(http.MethodGet, "/api/v1/core/webhooks/"+hook.ID.String(), nil)
	var w core.Webhook
	r.json(t, &w)
	if !w.IsActive || w.FailingSince == nil {
		t.Fatalf("after 45 hours of failure: %s", r.body)
	}
	// Still failing three days after the first failure: the webhook is switched off.
	want(t, owner.do(http.MethodPost, "/api/v1/core/webhooks/"+hook.ID.String()+"/test", nil), http.StatusAccepted)
	if _, err := sender.SendPending(context.Background(), w.FailingSince.Add(core.WebhookDisableAfter)); err != nil {
		t.Fatal(err)
	}
	r = owner.do(http.MethodGet, "/api/v1/core/webhooks/"+hook.ID.String(), nil)
	r.json(t, &w)
	if w.IsActive || w.DisabledReason == nil || w.FailingSince == nil {
		t.Fatalf("a webhook failing for days stays on: %s", r.body)
	}
	// The owner is told, in the inbox.
	r = owner.do(http.MethodGet, "/api/v1/core/notifications", nil)
	want(t, r, http.StatusOK)
	if !strings.Contains(string(r.body), "Webhook delivery failed") || !strings.Contains(string(r.body), "Webhook switched off") {
		t.Fatalf("inbox: %s", r.body)
	}
	// Retrying needs the webhook on again; switching it on clears the failure record.
	wantCode(t, owner.do(http.MethodPost, "/api/v1/core/webhook-deliveries/"+d.ID.String()+"/retry", nil), http.StatusConflict, "webhook_inactive")
	want(t, owner.do(http.MethodPut, "/api/v1/core/webhooks/"+hook.ID.String(), map[string]any{"name": "Down", "url": srv.URL,
		"events": []string{"*"}, "is_active": true, "version": w.Version}), http.StatusOK)
	r = owner.do(http.MethodPost, "/api/v1/core/webhook-deliveries/"+d.ID.String()+"/retry", nil)
	want(t, r, http.StatusOK)
	r.json(t, &d)
	if d.Status != "pending" || d.Attempts != 0 {
		t.Fatalf("retried: %s", r.body)
	}
}

// TestEveryRouteDeclaresAccess is the deny-by-default router test (docs/15 §9 A01, ADR-0029). It
// walks every mounted route and fails when one declares nothing and still serves a caller who holds
// no permission at all:
//   - outside Authenticate a route must declare auth.Public or be guarded by RequirePlatform;
//   - behind Authenticate it declares auth.Require / RequireAny, or auth.Authenticated (any
//     signed-in user, no permission, API keys refused), or checks a permission in its handler
//     before doing anything — which the probe proves: a signed-in user whose only role grants no
//     permission must get 403 from every such route.
func TestEveryRouteDeclaresAccess(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Deny")
	owner := a.ownerSession(tn)
	want(t, a.adminSession(tn).do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "nothing", "name": "No permissions", "permissions": []string{}}),
		http.StatusCreated)
	_, email := a.createUser(owner, tn, "nothing")
	tok, r := a.login(tn.Slug, email, password)
	want(t, r, http.StatusOK)
	nobody := session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}
	k := createKey(t, owner, map[string]any{"name": "Probe", "scopes": []string{"core.company.view"}})

	param := regexp.MustCompile(`\{[^}]+\}`)
	// Inputs that pass validation, so that the handler's own permission check is what answers.
	samples := map[string]struct{ query, body string }{
		"GET /api/v1/hr/attendance/days": {query: "?from=2026-01-01&to=2026-01-31&employee_id=" + uuid.NewString()},
		"GET /api/v1/hr/leave/balances":  {query: "?year=2026&employee_id=" + uuid.NewString()},
		"POST /api/v1/print":             {body: `{"doc_type":"sales.invoice","id":"` + uuid.NewString() + `"}`},
		"POST /api/v1/print/share":       {body: `{"doc_type":"sales.invoice","id":"` + uuid.NewString() + `","channel":"email"}`},
	}
	var undeclared, leaks, keyLeaks []string
	counts := map[auth.Access]int{}
	probed := 0
	err := chi.Walk(a.h.(chi.Routes), func(method, route string, _ http.Handler, mws ...func(http.Handler) http.Handler) error {
		access, behindAuth := auth.Declared(mws...)
		counts[access]++
		name := method + " " + route
		path := strings.ReplaceAll(route, "{report}", "stock.on_hand") // a real report: its permission is checked
		path = strings.ReplaceAll(param.ReplaceAllString(path, uuid.NewString()), "/*", "/x")
		sample := samples[name]
		path += sample.query
		body := "{}"
		if sample.body != "" {
			body = sample.body
		}
		switch {
		case !behindAuth:
			if access != auth.AccessPublic && access != auth.AccessPlatform {
				undeclared = append(undeclared, name+" (no credentials needed, but not declared auth.Public)")
			}
		case access == auth.AccessAuthenticated:
			// Open to every user by declaration; an API key must still be refused.
			if r := a.keyed(k.Key).do(method, path, "{}"); r.status != http.StatusForbidden {
				keyLeaks = append(keyLeaks, name+" answered an API key with "+http.StatusText(r.status))
			}
		default:
			probed++
			r := nobody.do(method, path, body, "Content-Type", "application/json")
			if r.status != http.StatusForbidden {
				leaks = append(leaks, name+" answered a caller without permissions with "+http.StatusText(r.status))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(undeclared)
	sort.Strings(leaks)
	sort.Strings(keyLeaks)
	if len(undeclared)+len(leaks)+len(keyLeaks) > 0 {
		t.Fatalf("deny by default:\n%s", strings.Join(append(append(undeclared, leaks...), keyLeaks...), "\n"))
	}
	if probed < 400 || counts[auth.AccessAuthenticated] == 0 || counts[auth.AccessPublic] == 0 {
		t.Fatalf("walked too little: %d probed, declarations %v", probed, counts)
	}
	t.Logf("%d routes probed; declarations: %v", probed, counts)
}

// TestPostingAndJobHistograms checks the posting and job duration histograms on /metrics.
func TestPostingAndJobHistograms(t *testing.T) {
	reg := metrics.New()
	a := newAPIWith(t, func(o *server.Options) { o.Metrics, o.MetricsPublic, o.MetricsLoopback = reg, true, true })
	tn := a.provision("Metrics")
	owner := a.ownerSession(tn)
	today := time.Now().Format("2006-01-02")
	want(t, owner.do(http.MethodPost, "/api/v1/acct/journals", map[string]any{"doc_date": today, "memo": "float", "lines": []map[string]any{
		{"account_code": "1110", "debit": "100"}, {"account_code": "1100", "credit": "100"}}}), http.StatusCreated)
	// A journal that does not balance is a failed posting... it fails before reaching the ledger, so
	// it is not a posting at all: only transactions that reached a posting path are measured.
	r := owner.do(http.MethodPost, "/api/v1/acct/journals", map[string]any{"doc_date": today, "lines": []map[string]any{
		{"account_code": "1110", "debit": "100"}, {"account_code": "1100", "credit": "90"}}})
	if r.status < 400 {
		t.Fatalf("unbalanced journal accepted: %s", r.body)
	}

	// A job run through the scheduler with the registry as observer.
	sched := jobs.New(a.db.App, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sched.Observer = reg
	sched.Filter = func(id uuid.UUID) bool { return id == tn.TenantID }
	if err := sched.Register(jobs.Job{Name: "test.metrics_probe", Scope: jobs.PerCompany, Every: time.Hour,
		Tx: func(ctx context.Context, tx pgx.Tx, r jobs.Run) (int64, error) {
			_, err := tx.Exec(ctx, `SELECT 1`)
			return 1, err
		}}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	a.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics %d", rec.Code)
	}
	body := rec.Body.String()
	for _, line := range []string{
		"# TYPE erp_posting_duration_seconds histogram",
		`erp_posting_duration_seconds_count{doc_type="acct.manual_journal",outcome="ok"} 1`,
		`erp_posting_duration_seconds_bucket{doc_type="acct.manual_journal",outcome="ok",le="+Inf"} 1`,
		"# TYPE erp_job_duration_seconds histogram",
		`erp_job_duration_seconds_count{job="test.metrics_probe",status="succeeded"} 1`,
	} {
		if !strings.Contains(body, line) {
			t.Fatalf("/metrics lacks %q:\n%s", line, grep(body, "erp_posting|erp_job_duration"))
		}
	}
}

func grep(s, pat string) string {
	re := regexp.MustCompile(pat)
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if re.MatchString(l) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// tampered changes the key's last character, always to a different one.
func tampered(key string) string {
	last := "x"
	if strings.HasSuffix(key, "x") {
		last = "y"
	}
	return key[:len(key)-1] + last
}
