package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/cmd/api/server"
	"github.com/erp/erp/internal/platform/auth"
)

// ADR-0031: a fresh deployment seeds its first sign-in from ERP_ADMIN_*, once.
func TestSeedAdminFirstSignIn(t *testing.T) {
	a := newAPI(t)
	ctx := context.Background()
	slug := "seed-" + uuid.NewString()[:8]
	email := "admin@" + slug + ".test"
	seed := server.AdminSeed{
		Tenant: " " + strings.ToUpper(slug) + " ", Email: strings.ToUpper(email), Password: password,
		Name: "Super Admin", Company: "Seed Traders", Currency: "USD", Timezone: "UTC",
	}

	res, err := server.SeedAdmin(ctx, a.db.App, a.authSvc, seed)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TenantCreated || !res.OperatorCreated {
		t.Fatalf("first start created %+v, want both", res)
	}

	// The owner signs in on the web sign-in screen (company account, email, password) and holds the
	// owner role, which carries every permission.
	tok, r := a.login(slug, email, password)
	want(t, r, http.StatusOK)
	s := session{a: a, token: tok.AccessToken}
	want(t, s.do(http.MethodGet, "/api/v1/roles", nil), http.StatusOK)
	var currency string
	if err := a.db.Owner.QueryRow(ctx, `
		SELECT c.base_currency FROM core.companies c JOIN platform.tenants t ON t.id = c.tenant_id WHERE t.slug = $1`, slug).
		Scan(&currency); err != nil {
		t.Fatal(err)
	}
	if currency != "USD" {
		t.Fatalf("base currency %q, want USD", currency)
	}

	// The operator signs in on the platform endpoint and must enrol an authenticator first.
	r = a.do(http.MethodPost, "/api/v1/platform/auth/login", map[string]string{"email": email, "password": password}, nil)
	want(t, r, http.StatusOK)
	var pl auth.LoginResult
	r.json(t, &pl)
	if !pl.MFARequired || !pl.EnrollmentRequired || pl.MFAToken == "" {
		t.Fatalf("operator sign-in: %s", r.body)
	}

	// Every later start changes nothing: a different password in the environment does not reset it.
	seed.Password = "another-password-2"
	res, err = server.SeedAdmin(ctx, a.db.App, a.authSvc, seed)
	if err != nil {
		t.Fatal(err)
	}
	if res.TenantCreated || res.OperatorCreated {
		t.Fatalf("second start created %+v, want nothing", res)
	}
	if _, r := a.login(slug, email, "another-password-2"); r.status != http.StatusUnauthorized {
		t.Fatalf("the environment's new password signed in: status %d", r.status)
	}
	_, r = a.login(slug, email, password)
	want(t, r, http.StatusOK)

	// A bad value stops the start with the field named.
	bad := server.AdminSeed{Tenant: "seed-" + uuid.NewString()[:8], Email: "x@" + uuid.NewString()[:8] + ".test",
		Password: "short", Name: "Admin", Company: "Bad Co"}
	if _, err := server.SeedAdmin(ctx, a.db.App, a.authSvc, bad); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("short password: err = %v, want one naming the password", err)
	}
}
