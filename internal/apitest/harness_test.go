package apitest

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/cmd/api/server"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/testdb"
)

const (
	platformToken = "apitest-platform-token"
	password      = "a-strong-password-1"
)

func TestMain(m *testing.M) { testdb.Main(m) }

// api is the real server handler on a test database.
type api struct {
	t *testing.T
	h http.Handler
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
	return &api{t: t, h: h}
}

type resp struct {
	method, path string
	status       int
	header       http.Header
	body         []byte
}

func (r resp) decode(t *testing.T, dst any) {
	t.Helper()
	if err := json.Unmarshal(r.body, dst); err != nil {
		t.Fatalf("%s %s: decode %s: %v", r.method, r.path, r.body, err)
	}
}

func (a *api) do(method, path string, body any, headers map[string]string) resp {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			a.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return resp{method: method, path: path, status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
}

// session is a signed-in user working in one company.
type session struct {
	a       *api
	token   string
	company string
}

func (s session) do(method, path string, body any) resp {
	s.a.t.Helper()
	h := map[string]string{"Authorization": "Bearer " + s.token, "X-Company-Id": s.company}
	if method == http.MethodPost {
		h["Idempotency-Key"] = "k-" + uuid.NewString()
	}
	return s.a.do(method, path, body, h)
}

// call sends the request, fails the test unless the status is want, and decodes the body into dst.
func (s session) call(method, path string, body any, want int, dst any) resp {
	s.a.t.Helper()
	r := s.do(method, path, body)
	if r.status != want {
		s.a.t.Fatalf("%s %s: status %d, want %d; body %s", method, path, r.status, want, r.body)
	}
	if dst != nil {
		r.decode(s.a.t, dst)
	}
	return r
}

type provisioned struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	CompanyID   uuid.UUID `json:"company_id"`
	BranchID    uuid.UUID `json:"branch_id"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	OwnerUserID uuid.UUID `json:"owner_user_id"`
	Slug        string    `json:"slug"`
}

// signUp provisions a tenant through /platform/tenants and signs its owner in.
func (a *api) signUp(name string) (session, provisioned) {
	a.t.Helper()
	slug := strings.ToLower(name) + "-" + uuid.NewString()[:8]
	email := "owner@" + slug + ".test"
	r := a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{
		"tenant_name": name + " Traders", "slug": slug, "owner_name": name + " Owner",
		"owner_email": email, "owner_password": password,
	}, map[string]string{"X-Platform-Token": platformToken})
	if r.status != http.StatusCreated {
		a.t.Fatalf("provision: status %d; body %s", r.status, r.body)
	}
	var p provisioned
	r.decode(a.t, &p)
	if p.Slug == "" {
		p.Slug = slug
	}
	r = a.do(http.MethodPost, "/api/v1/auth/login", map[string]string{"tenant": slug, "email": email, "password": password}, nil)
	if r.status != http.StatusOK {
		a.t.Fatalf("login: status %d; body %s", r.status, r.body)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	r.decode(a.t, &tok)
	return session{a: a, token: tok.AccessToken, company: p.CompanyID.String()}, p
}

// page is the list envelope.
type page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
}

// dec reads a decimal string; the API sends money and quantities as strings.
func dec(t *testing.T, s string) decimal.Decimal {
	t.Helper()
	d, err := decimal.NewFromString(s)
	if err != nil {
		t.Fatalf("not a decimal: %q", s)
	}
	return d
}

// eq compares a decimal (string or decimal.Decimal) with the expected number.
func eq(t *testing.T, what string, got any, want string) {
	t.Helper()
	var g decimal.Decimal
	switch v := got.(type) {
	case string:
		g = dec(t, v)
	case decimal.Decimal:
		g = v
	case json.Number:
		g = dec(t, v.String())
	default:
		t.Fatalf("%s: unsupported type %T", what, got)
	}
	if !g.Equal(decimal.RequireFromString(want)) {
		t.Errorf("%s = %s, want %s", what, g.String(), want)
	}
}
