package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/cmd/api/server"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/testdb"
)

const (
	platformToken = "test-platform-token"
	password      = "a-strong-password-1"
)

var (
	seedMu sync.Mutex
	seeded = map[uuid.UUID]uuid.UUID{} // company id -> tenant id, recorded by the test seeder
)

func TestMain(m *testing.M) {
	core.RegisterCompanySeeder("test-seeder", func(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID) error {
		// A seeder runs inside the provisioning transaction under the new tenant's RLS context.
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.companies WHERE id = $1`, companyID).Scan(&n); err != nil {
			return err
		}
		if n == 1 {
			seedMu.Lock()
			seeded[companyID] = tenantID
			seedMu.Unlock()
		}
		return nil
	})
	testdb.Main(m)
}

// ---- harness ----

type api struct {
	t       *testing.T
	h       http.Handler
	db      *testdb.DB
	authSvc *auth.Service
	admins  map[uuid.UUID]session // super admin sessions by tenant, see adminSession
}

func newAPI(t *testing.T) *api {
	t.Helper()
	db := testdb.Get(t)
	c := cache.NewMemory(0)
	svc, err := auth.NewService(db.App, []byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, time.Hour, c)
	if err != nil {
		t.Fatal(err)
	}
	h := server.New(server.Options{
		Deps:          httpx.Deps{Pool: db.App, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Cache: c, Bus: events.NewInProcess()},
		Auth:          svc,
		PlatformToken: platformToken,
		LoginLimiter:  httpx.NewRateLimiter(1000, time.Minute),
	})
	return &api{t: t, h: h, db: db, authSvc: svc}
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (r resp) json(t *testing.T, dst any) {
	t.Helper()
	if err := json.Unmarshal(r.body, dst); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

func (r resp) problem(t *testing.T) httpx.Problem {
	t.Helper()
	if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("status %d: content type %q is not application/problem+json; body %s", r.status, ct, r.body)
	}
	var p httpx.Problem
	r.json(t, &p)
	if p.Status != r.status || p.Type == "" || p.Title == "" || p.Code == "" || p.RequestID == "" {
		t.Fatalf("incomplete problem document: %s", r.body)
	}
	return p
}

type session struct {
	a       *api
	token   string
	company string
}

func (a *api) do(method, path string, body any, headers map[string]string) resp {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		if s, ok := body.(string); ok {
			rd = strings.NewReader(s)
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				a.t.Fatal(err)
			}
			rd = bytes.NewReader(b)
		}
	}
	req := httptest.NewRequest(method, path, rd)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return resp{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
}

func (s session) do(method, path string, body any, extra ...string) resp {
	s.a.t.Helper()
	h := map[string]string{"Authorization": "Bearer " + s.token}
	if s.company != "" {
		h["X-Company-Id"] = s.company
	}
	for i := 0; i+1 < len(extra); i += 2 {
		h[extra[i]] = extra[i+1]
	}
	return s.a.do(method, path, body, h)
}

func want(t *testing.T, r resp, status int) {
	t.Helper()
	if r.status != status {
		t.Fatalf("status %d, want %d; body %s", r.status, status, r.body)
	}
}

type tenant struct {
	core.ProvisionResult
	email string
}

func (a *api) provision(name string) tenant {
	a.t.Helper()
	slug := strings.ToLower(name) + "-" + uuid.NewString()[:8]
	email := "owner@" + slug + ".test"
	r := a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{
		"tenant_name": name + " Traders", "slug": slug, "owner_name": name + " Owner",
		"owner_email": email, "owner_password": password,
	}, map[string]string{"X-Platform-Token": platformToken})
	want(a.t, r, http.StatusCreated)
	var out tenant
	r.json(a.t, &out.ProvisionResult)
	out.email = email
	return out
}

func (a *api) login(slug, email, pw string) (auth.Tokens, resp) {
	a.t.Helper()
	r := a.do(http.MethodPost, "/api/v1/auth/login", map[string]string{"tenant": slug, "email": email, "password": pw},
		map[string]string{"User-Agent": "erp-test"})
	var tok auth.Tokens
	if r.status == http.StatusOK {
		r.json(a.t, &tok)
	}
	return tok, r
}

// addCompany adds a company to a tenant the way the platform operator does, as a trusted in-process
// caller: no tenant role may create companies (ADR-0032).
func (a *api) addCompany(tn tenant, in core.CompanyInput) core.Company {
	a.t.Helper()
	ctx := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: tn.TenantID, UserID: tn.OwnerUserID})
	c, err := (&core.Service{Pool: a.db.App, Auth: a.authSvc}).CreateCompany(ctx, in)
	if err != nil {
		a.t.Fatalf("add company %s: %v", in.Code, err)
	}
	return c
}

func (a *api) ownerSession(tn tenant) session {
	a.t.Helper()
	tok, r := a.login(tn.Slug, tn.email, password)
	want(a.t, r, http.StatusOK)
	return session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}
}

type page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
}

func roleID(t *testing.T, s session, code string) uuid.UUID {
	t.Helper()
	r := s.do(http.MethodGet, "/api/v1/roles", nil)
	want(t, r, http.StatusOK)
	var p page[core.Role]
	r.json(t, &p)
	for _, role := range p.Items {
		if role.Code == code {
			return role.ID
		}
	}
	t.Fatalf("role %q not found among %d roles", code, len(p.Items))
	return uuid.Nil
}

// createUser adds a user with one role in tn's first company. Users are managed by the
// platform super admin (ADR-0032), so the request goes through tn's admin session; owner
// is only used to look the role up.
func (a *api) createUser(owner session, tn tenant, role string) (core.User, string) {
	a.t.Helper()
	email := role + "-" + uuid.NewString()[:8] + "@" + tn.Slug + ".test"
	r := a.adminSession(tn).do(http.MethodPost, "/api/v1/users", map[string]any{
		"email": email, "full_name": "Test " + role, "password": password,
		"roles": []map[string]any{{"role_id": roleID(a.t, owner, role), "company_id": tn.CompanyID}},
	})
	want(a.t, r, http.StatusCreated)
	var u core.User
	r.json(a.t, &u)
	return u, email
}

// ---- tests ----

func TestHealthAndProblemShapes(t *testing.T) {
	a := newAPI(t)
	want(t, a.do(http.MethodGet, "/healthz", nil, nil), http.StatusOK)
	r := a.do(http.MethodGet, "/readyz", nil, nil)
	want(t, r, http.StatusOK)
	if r.header.Get("X-Request-Id") == "" || r.header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("request id or security headers missing: %v", r.header)
	}

	r = a.do(http.MethodGet, "/api/v1/nope", nil, nil)
	want(t, r, http.StatusNotFound)
	if p := r.problem(t); p.Code != "not_found" || p.Instance != "/api/v1/nope" {
		t.Fatalf("problem: %+v", p)
	}
	r = a.do(http.MethodDelete, "/api/v1/auth/login", nil, nil)
	want(t, r, http.StatusMethodNotAllowed)
	r.problem(t)

	for _, hdr := range []map[string]string{nil, {"Authorization": "Bearer not.a.token"}, {"Authorization": "Basic abc"}} {
		r = a.do(http.MethodGet, "/api/v1/users", nil, hdr)
		want(t, r, http.StatusUnauthorized)
		if p := r.problem(t); p.Code != "unauthorized" {
			t.Fatalf("problem: %+v", p)
		}
	}
}

func TestProvisioning(t *testing.T) {
	a := newAPI(t)

	r := a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{"tenant_name": "X", "slug": "xxx-yyy"}, nil)
	want(t, r, http.StatusForbidden)
	r.problem(t)
	r = a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{"tenant_name": "X", "slug": "xxx-yyy"},
		map[string]string{"X-Platform-Token": "wrong"})
	want(t, r, http.StatusForbidden)

	r = a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{
		"tenant_name": "", "slug": "Bad Slug!", "owner_name": "", "owner_email": "nope", "owner_password": password,
	}, map[string]string{"X-Platform-Token": platformToken})
	want(t, r, http.StatusUnprocessableEntity)
	p := r.problem(t)
	for _, f := range []string{"tenant_name", "slug", "owner_name", "owner_email"} {
		if p.Fields[f] == "" {
			t.Errorf("field error for %q missing: %v", f, p.Fields)
		}
	}

	tn := a.provision("Alpha")
	seedMu.Lock()
	gotTenant, ok := seeded[tn.CompanyID]
	seedMu.Unlock()
	if !ok || gotTenant != tn.TenantID {
		t.Fatalf("company seeder was not called for the first company (ok=%v tenant=%v)", ok, gotTenant)
	}

	// Same slug again: 409 with a field error.
	r = a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{
		"tenant_name": "Alpha 2", "slug": tn.Slug, "owner_name": "O", "owner_email": "o@alpha2.test", "owner_password": password,
	}, map[string]string{"X-Platform-Token": platformToken})
	want(t, r, http.StatusConflict)
	if p := r.problem(t); p.Code != "slug_taken" {
		t.Fatalf("problem: %+v", p)
	}

	s := a.ownerSession(tn)
	r = s.do(http.MethodGet, "/api/v1/auth/me", nil)
	want(t, r, http.StatusOK)
	var me auth.Me
	r.json(t, &me)
	if me.User.Email != tn.email || me.Tenant.Slug != tn.Slug || len(me.Companies) != 1 || me.Companies[0].ID != tn.CompanyID {
		t.Fatalf("me: %s", r.body)
	}
	if len(me.Permissions) != 1 || me.Permissions[0] != "*" {
		t.Fatalf("owner permissions: %v", me.Permissions)
	}
	// The owner wildcard leaves out creating companies (platform only) and managing users and roles
	// (the platform super admin's, ADR-0032); no module is off.
	if !slices.Equal(me.DeniedPermissions, []string{core.PermCompanyCreate, "core.role.create", "core.role.delete", "core.role.edit",
		"core.user.create", "core.user.edit", core.PermUserResetPassword}) {
		t.Fatalf("owner denied permissions: %v", me.DeniedPermissions)
	}

	// What provisioning created: HQ branch, MAIN warehouse, 7 system roles, 12 open periods.
	var branches page[core.Branch]
	r = s.do(http.MethodGet, "/api/v1/branches", nil)
	want(t, r, http.StatusOK)
	r.json(t, &branches)
	if len(branches.Items) != 1 || branches.Items[0].ID != tn.BranchID {
		t.Fatalf("branches: %s", r.body)
	}
	var whs page[core.Warehouse]
	r = s.do(http.MethodGet, "/api/v1/warehouses", nil)
	want(t, r, http.StatusOK)
	r.json(t, &whs)
	if len(whs.Items) != 1 || whs.Items[0].ID != tn.WarehouseID {
		t.Fatalf("warehouses: %s", r.body)
	}
	var roles page[core.Role]
	r = s.do(http.MethodGet, "/api/v1/roles", nil)
	r.json(t, &roles)
	if len(roles.Items) != len(core.DefaultRoles()) {
		t.Fatalf("%d roles, want %d", len(roles.Items), len(core.DefaultRoles()))
	}
	var periods page[core.FiscalPeriod]
	r = s.do(http.MethodGet, "/api/v1/fiscal-periods", nil)
	want(t, r, http.StatusOK)
	r.json(t, &periods)
	if len(periods.Items) != 12 {
		t.Fatalf("%d fiscal periods, want 12", len(periods.Items))
	}

	// A second company in the same tenant also runs the seeders. The owner cannot add it: the
	// platform operator does.
	r = s.do(http.MethodPost, "/api/v1/companies", map[string]any{"code": "SUB", "name": "Alpha Subsidiary", "base_currency": "USD"})
	want(t, r, http.StatusForbidden)
	c2 := a.addCompany(tn, core.CompanyInput{Code: "SUB", Name: "Alpha Subsidiary", BaseCurrency: "USD"})
	seedMu.Lock()
	_, ok = seeded[c2.ID]
	seedMu.Unlock()
	if !ok {
		t.Fatal("company seeder was not called for the second company")
	}
	var companies page[core.Company]
	r = s.do(http.MethodGet, "/api/v1/companies", nil)
	r.json(t, &companies)
	if len(companies.Items) != 2 {
		t.Fatalf("%d companies, want 2", len(companies.Items))
	}
}

func TestLoginFailurePathsAndHistory(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Login")
	owner := a.ownerSession(tn)
	inactive, inactiveEmail := a.createUser(owner, tn, "cashier")
	off := false
	want(t, a.adminSession(tn).do(http.MethodPut, "/api/v1/users/"+inactive.ID.String(), map[string]any{
		"email": inactiveEmail, "full_name": inactive.FullName, "is_active": off, "version": inactive.Version,
	}), http.StatusOK)

	cases := []struct{ name, slug, email, pw string }{
		{"wrong password", tn.Slug, tn.email, "the-wrong-password"},
		{"unknown email", tn.Slug, "nobody@" + tn.Slug + ".test", password},
		{"unknown tenant", "no-such-tenant-" + uuid.NewString()[:8], tn.email, password},
		{"inactive user", tn.Slug, inactiveEmail, password},
		{"empty password", tn.Slug, tn.email, ""},
	}
	var bodies []string
	for _, c := range cases {
		_, r := a.login(c.slug, c.email, c.pw)
		want(t, r, http.StatusUnauthorized)
		p := r.problem(t)
		bodies = append(bodies, p.Code+"|"+p.Detail)
	}
	for _, b := range bodies[1:] {
		if b != bodies[0] {
			t.Fatalf("login failures must be indistinguishable: %q vs %q", b, bodies[0])
		}
	}

	rows, err := a.db.Owner.Query(context.Background(),
		`SELECT coalesce(reason, ''), success, count(*) FROM audit.login_history WHERE tenant_id = $1 GROUP BY 1, 2`, tn.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for rows.Next() {
		var reason string
		var success bool
		var n int
		if err := rows.Scan(&reason, &success, &n); err != nil {
			t.Fatal(err)
		}
		if success {
			reason = "success"
		}
		got[reason] = n
	}
	rows.Close()
	for _, reason := range []string{"success", "wrong_password", "unknown_user", "inactive_user"} {
		if got[reason] == 0 {
			t.Errorf("no login_history row with reason %q: %v", reason, got)
		}
	}

	// Lockout: ten wrong passwords lock the account, even for the right password.
	victim, victimEmail := a.createUser(owner, tn, "cashier")
	_ = victim
	for i := 0; i < 10; i++ {
		_, r := a.login(tn.Slug, victimEmail, "the-wrong-password")
		want(t, r, http.StatusUnauthorized)
	}
	if _, r := a.login(tn.Slug, victimEmail, password); r.status != http.StatusUnauthorized {
		t.Fatalf("locked account signed in: status %d", r.status)
	}
}

func TestRefreshRotationAndReuseDetection(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Refresh")
	t1, r := a.login(tn.Slug, tn.email, password)
	want(t, r, http.StatusOK)
	if t1.TokenType != "Bearer" || t1.ExpiresIn != 900 || t1.AccessToken == "" || t1.RefreshToken == "" {
		t.Fatalf("tokens: %+v", t1)
	}
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("token response must not be cacheable")
	}

	refresh := func(tok string) (auth.Tokens, resp) {
		r := a.do(http.MethodPost, "/api/v1/auth/refresh", map[string]string{"refresh_token": tok}, nil)
		var out auth.Tokens
		if r.status == http.StatusOK {
			r.json(t, &out)
		}
		return out, r
	}
	t2, r := refresh(t1.RefreshToken)
	want(t, r, http.StatusOK)
	if t2.RefreshToken == t1.RefreshToken {
		t.Fatal("refresh token was not rotated")
	}
	want(t, session{a: a, token: t2.AccessToken}.do(http.MethodGet, "/api/v1/auth/me", nil), http.StatusOK)

	// Replaying the rotated token is theft: it fails and revokes the whole family, including t2.
	_, r = refresh(t1.RefreshToken)
	want(t, r, http.StatusUnauthorized)
	r.problem(t)
	_, r = refresh(t2.RefreshToken)
	want(t, r, http.StatusUnauthorized)

	// Another login is a separate family and is not affected.
	t3, r := a.login(tn.Slug, tn.email, password)
	want(t, r, http.StatusOK)
	t4, r := refresh(t3.RefreshToken)
	want(t, r, http.StatusOK)

	// Logout revokes the token.
	want(t, a.do(http.MethodPost, "/api/v1/auth/logout", map[string]string{"refresh_token": t4.RefreshToken}, nil), http.StatusNoContent)
	_, r = refresh(t4.RefreshToken)
	want(t, r, http.StatusUnauthorized)

	for _, bad := range []string{"", "garbage", uuid.NewString() + ".abc", tn.TenantID.String() + ".not-a-real-token"} {
		if _, r := refresh(bad); r.status != http.StatusUnauthorized {
			t.Fatalf("refresh with %q: status %d", bad, r.status)
		}
	}

	// Refresh tokens are stored hashed.
	var n int
	if err := a.db.Owner.QueryRow(context.Background(),
		`SELECT count(*) FROM core.refresh_tokens WHERE tenant_id = $1 AND token_hash = $2`, tn.TenantID, t3.RefreshToken).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("raw refresh token found in the database")
	}
}

func TestPermissionsAndCompanyScope(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Perm")
	owner := a.ownerSession(tn)
	cashierUser, cashierEmail := a.createUser(owner, tn, "cashier")

	tok, r := a.login(tn.Slug, cashierEmail, password)
	want(t, r, http.StatusOK)
	cashier := session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}

	// A cashier cannot manage users, roles, branches or read the audit log.
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/users"},
		{http.MethodPost, "/api/v1/users"},
		{http.MethodGet, "/api/v1/roles"},
		{http.MethodPost, "/api/v1/branches"},
		{http.MethodGet, "/api/v1/audit/log"},
		{http.MethodPost, "/api/v1/companies"},
		{http.MethodPost, "/api/v1/users/" + cashierUser.ID.String() + "/reset-password"},
	} {
		r := cashier.do(c.method, c.path, map[string]any{})
		want(t, r, http.StatusForbidden)
		if p := r.problem(t); p.Code != "forbidden" {
			t.Fatalf("%s %s: %+v", c.method, c.path, p)
		}
	}
	// It does see its own profile and company.
	r = cashier.do(http.MethodGet, "/api/v1/auth/me", nil)
	want(t, r, http.StatusOK)
	var me auth.Me
	r.json(t, &me)
	if len(me.Companies) != 1 || len(me.Permissions) == 0 || me.Permissions[0] == "*" {
		t.Fatalf("cashier me: %s", r.body)
	}

	// A second company: the cashier has no role there.
	c2 := a.addCompany(tn, core.CompanyInput{Code: "TWO", Name: "Second Company"})
	other := cashier
	other.company = c2.ID.String()
	r = other.do(http.MethodGet, "/api/v1/auth/me", nil)
	want(t, r, http.StatusForbidden)
	if p := r.problem(t); p.Code != "no_company_access" {
		t.Fatalf("problem: %+v", p)
	}
	var companies page[core.Company]
	r = session{a: a, token: tok.AccessToken}.do(http.MethodGet, "/api/v1/companies", nil)
	want(t, r, http.StatusOK)
	r.json(t, &companies)
	if len(companies.Items) != 1 || companies.Items[0].ID != tn.CompanyID {
		t.Fatalf("cashier sees companies it has no role in: %s", r.body)
	}

	// Bad company header and missing company header.
	bad := owner
	bad.company = "not-a-uuid"
	want(t, bad.do(http.MethodGet, "/api/v1/branches", nil), http.StatusUnprocessableEntity)
	none := owner
	none.company = ""
	r = none.do(http.MethodGet, "/api/v1/branches", nil)
	want(t, r, http.StatusUnprocessableEntity)
	if p := r.problem(t); p.Code != "company_required" {
		t.Fatalf("problem: %+v", p)
	}

	// Privilege escalation: someone who can edit users cannot hand out a role with more than they hold.
	want(t, a.adminSession(tn).do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "useradmin", "name": "User admin",
		"permissions": []string{core.PermUserView, core.PermUserEdit, core.PermRoleView}}), http.StatusCreated)
	_, managerEmail := a.createUser(owner, tn, "useradmin")
	mtok, r := a.login(tn.Slug, managerEmail, password)
	want(t, r, http.StatusOK)
	manager := session{a: a, token: mtok.AccessToken, company: tn.CompanyID.String()}
	r = manager.do(http.MethodPost, "/api/v1/users/"+cashierUser.ID.String()+"/roles", map[string]any{"role_id": roleID(t, owner, "owner")})
	want(t, r, http.StatusForbidden)
	if p := r.problem(t); p.Code != "privilege_escalation" {
		t.Fatalf("problem: %+v", p)
	}

	// Deactivating a user ends the access granted by tokens already issued.
	want(t, a.adminSession(tn).do(http.MethodPut, "/api/v1/users/"+cashierUser.ID.String(), map[string]any{
		"email": cashierEmail, "full_name": cashierUser.FullName, "is_active": false, "version": cashierUser.Version,
	}), http.StatusOK)
	if r := cashier.do(http.MethodGet, "/api/v1/auth/me", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("deactivated user still has access: status %d", r.status)
	}
}

func TestTenantIsolationThroughTheAPI(t *testing.T) {
	a := newAPI(t)
	ta, tb := a.provision("IsoA"), a.provision("IsoB")
	sa, sb := a.ownerSession(ta), a.ownerSession(tb)
	bUser, _ := a.createUser(sb, tb, "cashier")

	var users page[core.User]
	r := sa.do(http.MethodGet, "/api/v1/users", nil)
	want(t, r, http.StatusOK)
	r.json(t, &users)
	if len(users.Items) != 1 || users.Items[0].ID != ta.OwnerUserID {
		t.Fatalf("tenant A lists %d users: %s", len(users.Items), r.body)
	}
	for _, u := range users.Items {
		if u.ID == tb.OwnerUserID || u.ID == bUser.ID {
			t.Fatal("tenant A sees a user of tenant B")
		}
	}

	// Direct access by id: 404, never 403, so ids cannot be probed.
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/users/" + bUser.ID.String()},
		{http.MethodGet, "/api/v1/users/" + bUser.ID.String() + "/roles"},
		{http.MethodPut, "/api/v1/users/" + bUser.ID.String()},
		{http.MethodPost, "/api/v1/users/" + bUser.ID.String() + "/reset-password"},
		{http.MethodGet, "/api/v1/companies/" + tb.CompanyID.String()},
		{http.MethodPut, "/api/v1/branches/" + tb.BranchID.String()},
	} {
		body := map[string]any{"email": "x@x.test", "full_name": "X", "version": 1}
		switch {
		case strings.HasSuffix(c.path, "reset-password"):
			body = map[string]any{"password": password}
		case strings.Contains(c.path, "/branches/"):
			body = map[string]any{"code": "X", "name": "X", "version": 1}
		}
		r := a.adminSession(ta).do(c.method, c.path, body) // the super admin's session is bound to tenant A as well
		if r.status != http.StatusNotFound {
			t.Errorf("%s %s: status %d, want 404; body %s", c.method, c.path, r.status, r.body)
		}
	}

	// Tenant A's token with tenant B's company id.
	cross := sa
	cross.company = tb.CompanyID.String()
	r = cross.do(http.MethodGet, "/api/v1/branches", nil)
	if r.status != http.StatusForbidden && r.status != http.StatusNotFound {
		t.Fatalf("cross-tenant company header: status %d body %s", r.status, r.body)
	}
	// Assigning tenant B's role to tenant A's user fails.
	r = sa.do(http.MethodPost, "/api/v1/users/"+ta.OwnerUserID.String()+"/roles", map[string]any{"role_id": roleID(t, sb, "cashier")})
	if r.status < 400 {
		t.Fatalf("role of another tenant was assigned: %s", r.body)
	}

	// Same email can exist in both tenants, and each signs in to its own.
	want(t, a.adminSession(ta).do(http.MethodPost, "/api/v1/users", map[string]any{"email": "shared@example.test", "full_name": "Shared A", "password": password}), http.StatusCreated)
	want(t, a.adminSession(tb).do(http.MethodPost, "/api/v1/users", map[string]any{"email": "shared@example.test", "full_name": "Shared B", "password": password}), http.StatusCreated)
	tok, r := a.login(ta.Slug, "shared@example.test", password)
	want(t, r, http.StatusOK)
	r = session{a: a, token: tok.AccessToken}.do(http.MethodGet, "/api/v1/auth/me", nil)
	var me auth.Me
	r.json(t, &me)
	if me.Tenant.ID != ta.TenantID || me.User.FullName != "Shared A" {
		t.Fatalf("signed in to the wrong tenant: %s", r.body)
	}

	// The audit log is per tenant.
	var log page[map[string]any]
	r = sa.do(http.MethodGet, "/api/v1/audit/log?limit=200", nil)
	want(t, r, http.StatusOK)
	r.json(t, &log)
	if strings.Contains(string(r.body), tb.Slug) || strings.Contains(string(r.body), bUser.ID.String()) {
		t.Fatal("tenant A's audit log contains tenant B's rows")
	}
	if len(log.Items) == 0 {
		t.Fatal("tenant A's audit log is empty")
	}
}

func TestOptimisticLockAndAudit(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Lock")
	s := a.ownerSession(tn)

	r := s.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "B2", "name": "Second Branch"})
	want(t, r, http.StatusCreated)
	var b core.Branch
	r.json(t, &b)
	if b.Version != 1 {
		t.Fatalf("new record version %d", b.Version)
	}

	r = s.do(http.MethodPut, "/api/v1/branches/"+b.ID.String(), map[string]any{"code": "B2", "name": "Renamed", "version": 1})
	want(t, r, http.StatusOK)
	var b2 core.Branch
	r.json(t, &b2)
	if b2.Version != 2 || b2.Name != "Renamed" {
		t.Fatalf("after update: %s", r.body)
	}
	// A second editor still holding version 1 loses.
	r = s.do(http.MethodPut, "/api/v1/branches/"+b.ID.String(), map[string]any{"code": "B2", "name": "Stale write", "version": 1})
	want(t, r, http.StatusConflict)
	if p := r.problem(t); p.Code != "version_conflict" {
		t.Fatalf("problem: %+v", p)
	}
	r = s.do(http.MethodDelete, "/api/v1/branches/"+b.ID.String()+"?version=1", nil)
	want(t, r, http.StatusConflict)
	want(t, s.do(http.MethodDelete, "/api/v1/branches/"+b.ID.String(), nil), http.StatusUnprocessableEntity)

	// Duplicate code in the same company.
	r = s.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "B2", "name": "Again"})
	want(t, r, http.StatusConflict)
	r.problem(t)
	// Validation and unknown fields.
	r = s.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "", "name": ""})
	want(t, r, http.StatusUnprocessableEntity)
	if p := r.problem(t); len(p.Fields) == 0 {
		t.Fatalf("no field errors: %+v", p)
	}
	r = s.do(http.MethodPost, "/api/v1/branches", `{"code":"B3","name":"x","surprise":true}`)
	want(t, r, http.StatusUnprocessableEntity)
	if p := r.problem(t); p.Code != "unknown_field" {
		t.Fatalf("problem: %+v", p)
	}

	// Audit rows: create and update of that branch, with before and after.
	r = s.do(http.MethodGet, "/api/v1/audit/log?entity_id="+b.ID.String(), nil)
	want(t, r, http.StatusOK)
	var log page[struct {
		Action string          `json:"action"`
		Entity string          `json:"entity"`
		UserID *uuid.UUID      `json:"user_id"`
		Before json.RawMessage `json:"before"`
		After  json.RawMessage `json:"after"`
	}]
	r.json(t, &log)
	if len(log.Items) != 2 {
		t.Fatalf("%d audit rows for the branch, want 2: %s", len(log.Items), r.body)
	}
	upd, crt := log.Items[0], log.Items[1] // newest first
	if upd.Action != "update" || crt.Action != "create" || upd.UserID == nil || *upd.UserID != tn.OwnerUserID {
		t.Fatalf("audit rows: %s", r.body)
	}
	if !strings.Contains(string(upd.Before), "Second Branch") || !strings.Contains(string(upd.After), "Renamed") {
		t.Fatalf("audit before/after: %s", r.body)
	}

	// Keyset pagination of the audit log.
	r = s.do(http.MethodGet, "/api/v1/audit/log?limit=2", nil)
	var p1 page[struct {
		ID uuid.UUID `json:"id"`
	}]
	r.json(t, &p1)
	if len(p1.Items) != 2 || p1.NextCursor == "" {
		t.Fatalf("first page: %s", r.body)
	}
	r = s.do(http.MethodGet, "/api/v1/audit/log?limit=2&cursor="+p1.NextCursor, nil)
	want(t, r, http.StatusOK)
	var p2 page[struct {
		ID uuid.UUID `json:"id"`
	}]
	r.json(t, &p2)
	if len(p2.Items) == 0 || p2.Items[0].ID == p1.Items[0].ID || p2.Items[0].ID == p1.Items[1].ID {
		t.Fatalf("second page repeats the first: %s", r.body)
	}
	want(t, s.do(http.MethodGet, "/api/v1/audit/log?cursor=!!!", nil), http.StatusUnprocessableEntity)

	// The audit log is append-only for the application role.
	if _, err := a.db.App.Exec(context.Background(), `DELETE FROM audit.audit_log`); err == nil {
		t.Fatal("the application role could delete audit rows")
	}
}

func TestIdempotency(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Idem")
	s := a.ownerSession(tn)
	key := "key-" + uuid.NewString()
	body := map[string]any{"code": "IDEM", "name": "Created once"}

	r1 := s.do(http.MethodPost, "/api/v1/branches", body, "Idempotency-Key", key)
	want(t, r1, http.StatusCreated)
	if r1.header.Get("Idempotent-Replay") != "" {
		t.Fatal("first request marked as a replay")
	}
	r2 := s.do(http.MethodPost, "/api/v1/branches", body, "Idempotency-Key", key)
	want(t, r2, http.StatusCreated)
	if r2.header.Get("Idempotent-Replay") != "true" || !bytes.Equal(r1.body, r2.body) {
		t.Fatalf("replay differs: header %q\n first %s\nsecond %s", r2.header.Get("Idempotent-Replay"), r1.body, r2.body)
	}
	var n int
	if err := a.db.Owner.QueryRow(context.Background(),
		`SELECT count(*) FROM core.branches WHERE tenant_id = $1 AND code = 'IDEM'`, tn.TenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("%d branches created by two requests with one key", n)
	}

	// Same key, different body.
	r3 := s.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "OTHER", "name": "Different"}, "Idempotency-Key", key)
	want(t, r3, http.StatusUnprocessableEntity)
	if p := r3.problem(t); p.Code != "idempotency_key_reused" {
		t.Fatalf("problem: %+v", p)
	}

	// A client error is replayed too (the request was handled), a new key runs again.
	bad := map[string]any{"code": "", "name": ""}
	k2 := "key-" + uuid.NewString()
	want(t, s.do(http.MethodPost, "/api/v1/branches", bad, "Idempotency-Key", k2), http.StatusUnprocessableEntity)
	r := s.do(http.MethodPost, "/api/v1/branches", bad, "Idempotency-Key", k2)
	want(t, r, http.StatusUnprocessableEntity)
	if r.header.Get("Idempotent-Replay") != "true" {
		t.Fatal("stored 422 was not replayed")
	}

	// Keys are per tenant: another tenant can use the same key.
	other := a.provision("Idem2")
	so := a.ownerSession(other)
	r = so.do(http.MethodPost, "/api/v1/branches", body, "Idempotency-Key", key)
	want(t, r, http.StatusCreated)
	if r.header.Get("Idempotent-Replay") != "" {
		t.Fatal("another tenant received a replay of this tenant's response")
	}

	// Without a key every request runs.
	want(t, s.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "NOKEY", "name": "x"}), http.StatusCreated)
	want(t, s.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "NOKEY", "name": "x"}), http.StatusConflict)
}

func TestUsersRolesAndFiscalPeriods(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Admin")
	// Users and roles are the platform super admin's (ADR-0032); the account owner only reads them.
	owner := a.ownerSession(tn)
	wantCode(t, owner.do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "auditor", "name": "Auditor", "permissions": []string{core.PermAuditLogView}}),
		http.StatusForbidden, "forbidden")
	wantCode(t, owner.do(http.MethodPost, "/api/v1/users", map[string]any{"email": "nope@x.test", "full_name": "Nope", "password": password}),
		http.StatusForbidden, "forbidden")
	want(t, owner.do(http.MethodGet, "/api/v1/users", nil), http.StatusOK)
	want(t, owner.do(http.MethodGet, "/api/v1/roles", nil), http.StatusOK)
	s := a.adminSession(tn)

	// Custom role: create, update with version, the owner role is immutable.
	r := s.do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "auditor", "name": "Auditor", "permissions": []string{core.PermAuditLogView, core.PermUserView}})
	want(t, r, http.StatusCreated)
	var role core.Role
	r.json(t, &role)
	r = s.do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "bad", "name": "Bad", "permissions": []string{"no.such.permission"}})
	want(t, r, http.StatusUnprocessableEntity)
	r = s.do(http.MethodPut, "/api/v1/roles/"+role.ID.String(), map[string]any{"code": "auditor", "name": "Auditor", "permissions": []string{core.PermAuditLogView}, "version": role.Version + 5})
	want(t, r, http.StatusConflict)
	r = s.do(http.MethodPut, "/api/v1/roles/"+role.ID.String(), map[string]any{"code": "auditor", "name": "Auditor", "permissions": []string{core.PermAuditLogView}, "version": role.Version})
	want(t, r, http.StatusOK)
	ownerRole := roleID(t, s, "owner")
	r = s.do(http.MethodDelete, "/api/v1/roles/"+ownerRole.String(), nil)
	want(t, r, http.StatusConflict)
	if p := r.problem(t); p.Code != "system_role" {
		t.Fatalf("problem: %+v", p)
	}

	// A user with the custom role gets exactly its permissions; changing the role takes effect at once.
	u, email := a.createUser(s, tn, "auditor")
	tok, r := a.login(tn.Slug, email, password)
	want(t, r, http.StatusOK)
	auditor := session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}
	want(t, auditor.do(http.MethodGet, "/api/v1/audit/log", nil), http.StatusOK)
	want(t, auditor.do(http.MethodGet, "/api/v1/users", nil), http.StatusForbidden)

	// The user list carries each user's role assignments (the Users screen shows them).
	listedRoles := func() []core.RoleAssignment {
		t.Helper()
		var up page[core.User]
		r := s.do(http.MethodGet, "/api/v1/users", nil)
		want(t, r, http.StatusOK)
		r.json(t, &up)
		for _, x := range up.Items {
			if x.ID == u.ID {
				return x.Roles
			}
		}
		t.Fatalf("user %s not in the list: %s", u.ID, r.body)
		return nil
	}
	if got := listedRoles(); len(got) != 1 || got[0].RoleCode != "auditor" || got[0].RoleName != "Auditor" || got[0].CompanyID == nil || *got[0].CompanyID != tn.CompanyID {
		t.Fatalf("listed roles: %+v", got)
	}

	// Role in use cannot be deleted; after removing the assignment it can.
	want(t, s.do(http.MethodDelete, "/api/v1/roles/"+role.ID.String(), nil), http.StatusConflict)
	var ras page[core.RoleAssignment]
	r = s.do(http.MethodGet, "/api/v1/users/"+u.ID.String()+"/roles", nil)
	want(t, r, http.StatusOK)
	r.json(t, &ras)
	if len(ras.Items) != 1 || ras.Items[0].RoleCode != "auditor" {
		t.Fatalf("assignments: %s", r.body)
	}
	want(t, s.do(http.MethodDelete, "/api/v1/users/"+u.ID.String()+"/roles/"+ras.Items[0].ID.String(), nil), http.StatusNoContent)
	if r := auditor.do(http.MethodGet, "/api/v1/audit/log", nil); r.status != http.StatusForbidden {
		t.Fatalf("permission survived removal of the role: status %d", r.status)
	}
	if got := listedRoles(); len(got) != 0 {
		t.Fatalf("listed roles after removal: %+v", got)
	}
	want(t, s.do(http.MethodDelete, "/api/v1/roles/"+role.ID.String(), nil), http.StatusNoContent)

	// The only owner cannot be deactivated or lose the owner role.
	var me core.User
	r = s.do(http.MethodGet, "/api/v1/users/"+tn.OwnerUserID.String(), nil)
	want(t, r, http.StatusOK)
	r.json(t, &me)
	r = s.do(http.MethodPut, "/api/v1/users/"+me.ID.String(), map[string]any{"email": me.Email, "full_name": me.FullName, "is_active": false, "version": me.Version})
	want(t, r, http.StatusConflict)
	r = s.do(http.MethodGet, "/api/v1/users/"+me.ID.String()+"/roles", nil)
	r.json(t, &ras)
	r = s.do(http.MethodDelete, "/api/v1/users/"+me.ID.String()+"/roles/"+ras.Items[0].ID.String(), nil)
	want(t, r, http.StatusConflict)
	if p := r.problem(t); p.Code != "last_owner" {
		t.Fatalf("problem: %+v", p)
	}

	// Duplicate email, weak password, password reset ends sessions and changes the password.
	r = s.do(http.MethodPost, "/api/v1/users", map[string]any{"email": email, "full_name": "Dup", "password": password})
	want(t, r, http.StatusConflict)
	r = s.do(http.MethodPost, "/api/v1/users", map[string]any{"email": "weak@x.test", "full_name": "Weak", "password": "short"})
	want(t, r, http.StatusUnprocessableEntity)
	if p := r.problem(t); p.Code != "weak_password" {
		t.Fatalf("problem: %+v", p)
	}
	want(t, s.do(http.MethodPost, "/api/v1/users/"+u.ID.String()+"/reset-password", map[string]any{"password": "a-brand-new-password"}), http.StatusNoContent)
	if _, r := a.login(tn.Slug, email, password); r.status != http.StatusUnauthorized {
		t.Fatal("old password still works after a reset")
	}
	if _, r := a.login(tn.Slug, email, "a-brand-new-password"); r.status != http.StatusOK {
		t.Fatalf("new password rejected: %s", r.body)
	}
	if r := a.do(http.MethodPost, "/api/v1/auth/refresh", map[string]string{"refresh_token": tok.RefreshToken}, nil); r.status != http.StatusUnauthorized {
		t.Fatal("refresh token survived a password reset")
	}
	// Password hashes never leave the API.
	r = s.do(http.MethodGet, "/api/v1/users", nil)
	if strings.Contains(string(r.body), "argon2") || strings.Contains(string(r.body), "password") {
		t.Fatalf("user list exposes password data: %s", r.body)
	}

	// Users list: search and keyset pagination.
	var up page[core.User]
	r = s.do(http.MethodGet, "/api/v1/users?limit=1", nil)
	r.json(t, &up)
	if len(up.Items) != 1 || up.NextCursor == "" {
		t.Fatalf("first page of users: %s", r.body)
	}
	first := up.Items[0].ID
	r = s.do(http.MethodGet, "/api/v1/users?limit=1&cursor="+up.NextCursor, nil)
	r.json(t, &up)
	if len(up.Items) != 1 || up.Items[0].ID == first {
		t.Fatalf("second page of users: %s", r.body)
	}

	// Fiscal periods: close in order, reopen from the end.
	var periods page[core.FiscalPeriod]
	r = s.do(http.MethodGet, "/api/v1/fiscal-periods", nil)
	r.json(t, &periods)
	p1, p2 := periods.Items[0], periods.Items[1]
	r = s.do(http.MethodPost, "/api/v1/fiscal-periods/"+p2.ID.String()+"/close", nil)
	want(t, r, http.StatusConflict)
	if p := r.problem(t); p.Code != "earlier_period_open" {
		t.Fatalf("problem: %+v", p)
	}
	r = s.do(http.MethodPost, "/api/v1/fiscal-periods/"+p1.ID.String()+"/close", map[string]any{"soft": true})
	want(t, r, http.StatusOK)
	var fp core.FiscalPeriod
	r.json(t, &fp)
	if fp.Status != "soft_closed" {
		t.Fatalf("status %q", fp.Status)
	}
	r = s.do(http.MethodPost, "/api/v1/fiscal-periods/"+p1.ID.String()+"/close", nil)
	want(t, r, http.StatusOK)
	want(t, s.do(http.MethodPost, "/api/v1/fiscal-periods/"+p2.ID.String()+"/close", nil), http.StatusOK)
	r = s.do(http.MethodPost, "/api/v1/fiscal-periods/"+p1.ID.String()+"/reopen", nil)
	want(t, r, http.StatusConflict)
	if p := r.problem(t); p.Code != "later_period_closed" {
		t.Fatalf("problem: %+v", p)
	}
	want(t, s.do(http.MethodPost, "/api/v1/fiscal-periods/"+p2.ID.String()+"/reopen", nil), http.StatusOK)
	r = s.do(http.MethodPost, "/api/v1/fiscal-periods/"+p1.ID.String()+"/reopen", nil)
	want(t, r, http.StatusOK)
	r.json(t, &fp)
	if fp.Status != "open" {
		t.Fatalf("status %q", fp.Status)
	}

	// Warehouses: create under the HQ branch, stale update refused.
	r = s.do(http.MethodPost, "/api/v1/warehouses", map[string]any{"branch_id": tn.BranchID, "code": "WH2", "name": "Second Store"})
	want(t, r, http.StatusCreated)
	var wh core.Warehouse
	r.json(t, &wh)
	r = s.do(http.MethodPut, "/api/v1/warehouses/"+wh.ID.String(), map[string]any{"branch_id": tn.BranchID, "code": "WH2", "name": "Renamed", "version": wh.Version + 1})
	want(t, r, http.StatusConflict)
	r = s.do(http.MethodPut, "/api/v1/warehouses/"+wh.ID.String(), map[string]any{"branch_id": tn.BranchID, "code": "WH2", "name": "Renamed", "version": wh.Version})
	want(t, r, http.StatusOK)

	// Company update with a stale version.
	var c core.Company
	r = s.do(http.MethodGet, "/api/v1/companies/"+tn.CompanyID.String(), nil)
	want(t, r, http.StatusOK)
	r.json(t, &c)
	upd := map[string]any{"code": c.Code, "name": "Admin Traders Ltd", "base_currency": c.BaseCurrency, "timezone": c.Timezone, "version": c.Version}
	want(t, s.do(http.MethodPut, "/api/v1/companies/"+c.ID.String(), upd), http.StatusOK)
	r = s.do(http.MethodPut, "/api/v1/companies/"+c.ID.String(), upd)
	want(t, r, http.StatusConflict)
	if p := r.problem(t); p.Code != "version_conflict" {
		t.Fatalf("problem: %+v", p)
	}

	// Permission catalog.
	r = s.do(http.MethodGet, "/api/v1/permissions", nil)
	want(t, r, http.StatusOK)
	var perms page[string]
	r.json(t, &perms)
	if len(perms.Items) < 50 {
		t.Fatalf("permission catalog has only %d entries", len(perms.Items))
	}
}

func TestOutboxEventsFromTheAPIAreDispatched(t *testing.T) {
	a := newAPI(t)
	bus := events.NewInProcess()
	var mu sync.Mutex
	seen := map[string][]uuid.UUID{}
	bus.Subscribe("*", func(_ context.Context, e events.Event) error {
		mu.Lock()
		defer mu.Unlock()
		seen[e.Type] = append(seen[e.Type], e.TenantID)
		return nil
	})
	tn := a.provision("Outbox")
	if _, err := events.NewDispatcher(a.db.App, bus, nil).DispatchOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, id := range seen["platform.tenant.provisioned"] {
		if id == tn.TenantID {
			found = true
		}
	}
	if !found {
		t.Fatalf("platform.tenant.provisioned was not dispatched for the new tenant; saw %d event types", len(seen))
	}
}

// Every permission a mounted route requires must be in the core catalog; otherwise only the owner
// wildcard could ever reach that route and custom roles could not be given it. It must also belong
// to a module (or be declared always on), so the platform's module switches reach the route.
func TestEveryRequiredPermissionIsInCatalog(t *testing.T) {
	newAPI(t) // builds the router, which records the permissions passed to auth.Require/RequireAny
	var missing []string
	for _, p := range auth.RequiredPermissions() {
		if !core.IsPermission(p) {
			missing = append(missing, p)
		}
		if _, ok := auth.PermissionModules(p); !ok {
			missing = append(missing, p+" (no module in auth.permissionAreas)")
		}
	}
	if len(missing) > 0 {
		t.Fatalf("%d route permissions are not in core's catalog:\n%s", len(missing), strings.Join(missing, "\n"))
	}
}
