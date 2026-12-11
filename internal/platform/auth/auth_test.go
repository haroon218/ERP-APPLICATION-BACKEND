package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

func TestHashAndVerifyPassword(t *testing.T) {
	const pw = "correct horse battery"
	h1, err := HashPassword(pw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h1, "$argon2id$v=19$") {
		t.Fatalf("hash is not argon2id PHC: %q", h1)
	}
	h2, _ := HashPassword(pw)
	if h1 == h2 {
		t.Fatal("two hashes of the same password are equal: salt is not random")
	}
	if ok, err := VerifyPassword(h1, pw); err != nil || !ok {
		t.Fatalf("correct password rejected: ok=%v err=%v", ok, err)
	}
	if ok, _ := VerifyPassword(h1, pw+"x"); ok {
		t.Fatal("wrong password accepted")
	}
	if ok, err := VerifyPassword("not-a-hash", pw); ok || err == nil {
		t.Fatalf("malformed hash: ok=%v err=%v", ok, err)
	}
}

func TestValidatePassword(t *testing.T) {
	if err := ValidatePassword("short"); apperr.Code(err) != "weak_password" {
		t.Fatalf("short password: got %v", err)
	}
	if err := ValidatePassword("long enough password"); err != nil {
		t.Fatalf("good password rejected: %v", err)
	}
}

func testService(t *testing.T) *Service {
	t.Helper()
	s, err := NewService(nil, []byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewServiceRejectsShortSecret(t *testing.T) {
	if _, err := NewService(nil, []byte("short"), time.Minute, time.Hour, nil); err == nil {
		t.Fatal("short secret accepted")
	}
}

func TestAccessTokenRoundTrip(t *testing.T) {
	s := testService(t)
	tenantID, userID := uuid.New(), uuid.New()
	tok, err := s.issueAccess(tenantID, userID, uuid.Nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotT, gotU, err := s.ParseAccess(tok)
	if err != nil || gotT != tenantID || gotU != userID {
		t.Fatalf("parse: tenant=%v user=%v err=%v", gotT, gotU, err)
	}
}

func TestAccessTokenExpires(t *testing.T) {
	s := testService(t)
	s.Now = func() time.Time { return time.Now().Add(-16 * time.Minute) }
	tok, err := s.issueAccess(uuid.New(), uuid.New(), uuid.Nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = time.Now
	if _, _, err := s.ParseAccess(tok); err == nil {
		t.Fatal("token issued 16 minutes ago with a 15 minute lifetime was accepted")
	}
}

func TestAccessTokenWrongSecretAndGarbage(t *testing.T) {
	s := testService(t)
	tok, _ := s.issueAccess(uuid.New(), uuid.New(), uuid.Nil, nil)
	other, _ := NewService(nil, []byte("ffffffffffffffffffffffffffffffff"), time.Minute, time.Hour, nil)
	if _, _, err := other.ParseAccess(tok); err == nil {
		t.Fatal("token signed with another secret was accepted")
	}
	for _, bad := range []string{"", "abc", "a.b.c", tok + "x"} {
		if _, _, err := s.ParseAccess(bad); err == nil {
			t.Fatalf("garbage token %q accepted", bad)
		}
	}
	// alg=none must be refused.
	none := "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0.eyJzdWIiOiJ4In0."
	if _, _, err := s.ParseAccess(none); err == nil {
		t.Fatal("unsigned token accepted")
	}
}

func TestRefreshTokenHelpers(t *testing.T) {
	a, _ := randomToken(32)
	b, _ := randomToken(32)
	if a == b || len(a) < 40 {
		t.Fatalf("random tokens are weak: %q %q", a, b)
	}
	if hashToken(a) == hashToken(b) || hashToken(a) != hashToken(a) || len(hashToken(a)) != 64 {
		t.Fatal("hashToken is not a stable sha256 hex")
	}
	id := uuid.New()
	if got, ok := splitRefresh(id.String() + "." + a); !ok || got != id {
		t.Fatalf("splitRefresh: %v %v", got, ok)
	}
	for _, bad := range []string{"", "nodot", "not-a-uuid." + a, id.String() + "."} {
		if _, ok := splitRefresh(bad); ok {
			t.Fatalf("splitRefresh accepted %q", bad)
		}
	}
}

func serve(ctx context.Context, mw func(http.Handler) http.Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx)
	mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })).ServeHTTP(rec, req)
	return rec
}

func TestRequirePermissionMiddleware(t *testing.T) {
	with := func(perms ...string) context.Context {
		m := map[string]bool{}
		for _, p := range perms {
			m[p] = true
		}
		return tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: uuid.New(), UserID: uuid.New(), Permissions: m})
	}
	if rec := serve(with("sales.invoice.view"), Require("sales.invoice.view")); rec.Code != http.StatusNoContent {
		t.Fatalf("holder of the permission: status %d", rec.Code)
	}
	if rec := serve(with("*"), Require("anything.at.all")); rec.Code != http.StatusNoContent {
		t.Fatalf("owner wildcard: status %d", rec.Code)
	}
	rec := serve(with("sales.invoice.view"), Require("sales.invoice.post"))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"forbidden"`) ||
		!strings.HasPrefix(rec.Header().Get("Content-Type"), "application/problem+json") {
		t.Fatalf("missing permission: status %d type %q body %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	if rec := serve(with(), Require("sales.invoice.view")); rec.Code != http.StatusForbidden {
		t.Fatalf("empty permission set: status %d", rec.Code)
	}
	if rec := serve(context.Background(), Require("sales.invoice.view")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no identity: status %d", rec.Code)
	}
	if rec := serve(with("b"), RequireAny("a", "b")); rec.Code != http.StatusNoContent {
		t.Fatalf("RequireAny with one match: status %d", rec.Code)
	}
	if rec := serve(with("c"), RequireAny("a", "b")); rec.Code != http.StatusForbidden {
		t.Fatalf("RequireAny with no match: status %d", rec.Code)
	}
	if rec := serve(with("a"), RequireCompany); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "company_required") {
		t.Fatalf("RequireCompany without a company: status %d body %s", rec.Code, rec.Body)
	}
}

func TestScope(t *testing.T) {
	b1, b2, w1 := uuid.New(), uuid.New(), uuid.New()
	s := Scope{BranchIDs: []uuid.UUID{b1}, AllWarehouses: true}
	if !s.InBranch(b1) || s.InBranch(b2) {
		t.Fatal("branch scope wrong")
	}
	if !s.InWarehouse(w1) {
		t.Fatal("AllWarehouses must allow any warehouse")
	}
}
