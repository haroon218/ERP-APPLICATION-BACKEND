package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

func TestProblemFor(t *testing.T) {
	v := apperr.Validation("invalid_input", "Some fields are not valid.")
	v.Fields = map[string]string{"name": "required"}
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"validation", v, 422, "invalid_input"},
		{"not found", apperr.NotFound("The item"), 404, "not_found"},
		{"conflict", apperr.Conflict("version_conflict", "changed"), 409, "version_conflict"},
		{"forbidden", apperr.Forbidden("forbidden", "no"), 403, "forbidden"},
		{"unauthorized", apperr.Unauthorized("sign in"), 401, "unauthorized"},
		{"no rows", pgx.ErrNoRows, 404, "not_found"},
		{"no identity", tenancy.ErrNoIdentity, 401, "unauthorized"},
		{"unique", &pgconn.PgError{Code: "23505"}, 409, "duplicate"},
		{"foreign key", &pgconn.PgError{Code: "23503"}, 409, "reference"},
		{"append only", &pgconn.PgError{Code: "23001"}, 409, "immutable"},
		{"check", &pgconn.PgError{Code: "23514"}, 422, "invalid_value"},
		{"rls", &pgconn.PgError{Code: "42501"}, 403, "forbidden"},
		{"unknown", errors.New("pq: secret internal detail"), 500, "internal"},
	}
	for _, c := range cases {
		p := ProblemFor(c.err)
		if p.Status != c.status || p.Code != c.code {
			t.Errorf("%s: got %d %q, want %d %q", c.name, p.Status, p.Code, c.status, c.code)
		}
		if p.Type == "" || p.Title == "" {
			t.Errorf("%s: type and title are required by RFC 7807: %+v", c.name, p)
		}
		if strings.Contains(p.Detail, "secret internal detail") {
			t.Errorf("%s: internal error text leaked to the client", c.name)
		}
	}
	if p := ProblemFor(v); p.Fields["name"] != "required" {
		t.Errorf("field errors lost: %+v", p)
	}
}

func TestErrorWritesProblemJSON(t *testing.T) {
	h := RequestContext(false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Error(w, r, apperr.Conflict("version_conflict", "Someone else changed this record."))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/things/1", nil))
	if rec.Code != 409 {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("content type %q", ct)
	}
	var p Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.Status != 409 || p.Code != "version_conflict" || p.Instance != "/api/v1/things/1" || p.RequestID == "" {
		t.Fatalf("problem body: %+v", p)
	}
	if rec.Header().Get("X-Request-Id") != p.RequestID {
		t.Fatalf("request id header %q does not match body %q", rec.Header().Get("X-Request-Id"), p.RequestID)
	}
}

func TestDecode(t *testing.T) {
	type in struct {
		Name string `json:"name"`
	}
	decode := func(body string) error {
		var v in
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		return Decode(httptest.NewRecorder(), r, &v)
	}
	if err := decode(`{"name":"a"}`); err != nil {
		t.Fatalf("valid body: %v", err)
	}
	for body, code := range map[string]string{
		`{"name":"a","extra":1}`: "unknown_field",
		`{"name":`:               "invalid_json",
		``:                       "invalid_json",
		`{"name":1}`:             "invalid_json",
		`{"name":"a"}{"x":1}`:    "invalid_json",
	} {
		if got := apperr.Code(decode(body)); got != code {
			t.Errorf("body %q: code %q, want %q", body, got, code)
		}
	}
	big := `{"name":"` + strings.Repeat("a", 2<<20) + `"}`
	if p := ProblemFor(decode(big)); p.Status != 413 && p.Status != 422 {
		t.Errorf("oversized body: status %d", p.Status)
	}
}

func TestCursorRoundTripAndLimit(t *testing.T) {
	type cur struct {
		At time.Time `json:"at"`
		N  int       `json:"n"`
	}
	want := cur{At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), N: 7}
	enc := EncodeCursor(want)
	var got cur
	ok, err := DecodeCursor(httptest.NewRequest(http.MethodGet, "/?cursor="+enc, nil), &got)
	if err != nil || !ok || !got.At.Equal(want.At) || got.N != 7 {
		t.Fatalf("round trip: ok=%v err=%v got=%+v", ok, err, got)
	}
	if ok, err := DecodeCursor(httptest.NewRequest(http.MethodGet, "/", nil), &got); ok || err != nil {
		t.Fatalf("no cursor: ok=%v err=%v", ok, err)
	}
	if _, err := DecodeCursor(httptest.NewRequest(http.MethodGet, "/?cursor=%21%21", nil), &got); apperr.Code(err) != "invalid_cursor" {
		t.Fatalf("bad cursor: %v", err)
	}
	lim := func(q string) (int, error) { return Limit(httptest.NewRequest(http.MethodGet, "/"+q, nil), 50, 200) }
	if n, _ := lim(""); n != 50 {
		t.Errorf("default limit %d", n)
	}
	if n, _ := lim("?limit=10"); n != 10 {
		t.Errorf("limit=10 gave %d", n)
	}
	if n, _ := lim("?limit=9999"); n != 200 {
		t.Errorf("limit above max gave %d", n)
	}
	if _, err := lim("?limit=abc"); apperr.Code(err) != "invalid_query" {
		t.Errorf("limit=abc: %v", err)
	}
}

func TestRecoverTurnsPanicInto500Problem(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Recover(log)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), `"code":"internal"`) || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
}

func TestSecurityHeadersAndCORS(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	h := SecurityHeaders(CORS([]string{"http://localhost:4200"})(ok))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "http://localhost:4200")
	h.ServeHTTP(rec, req)
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("X-Frame-Options") == "" {
		t.Fatalf("security headers missing: %v", rec.Header())
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:4200" {
		t.Fatalf("allowed origin not echoed: %v", rec.Header())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "http://evil.example")
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unknown origin was allowed: %v", rec.Header())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodOptions, "/", nil)
	req.Header.Set("Origin", "http://localhost:4200")
	req.Header.Set("Access-Control-Request-Method", "POST")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Idempotency-Key") {
		t.Fatalf("preflight: status %d headers %v", rec.Code, rec.Header())
	}
}

func TestRateLimiter(t *testing.T) {
	l := NewRateLimiter(2, time.Minute)
	if !l.Allow("a") || !l.Allow("a") {
		t.Fatal("first two attempts must pass")
	}
	if l.Allow("a") {
		t.Fatal("third attempt in the window must be refused")
	}
	if !l.Allow("b") {
		t.Fatal("another key must not be affected")
	}
	if p := ProblemFor(ErrRateLimited()); p.Status != http.StatusTooManyRequests {
		t.Fatalf("rate limit problem status %d", p.Status)
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.0.0.5:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	if got := ClientIP(r, false); got != "10.0.0.5" {
		t.Errorf("untrusted proxy: %q", got)
	}
	if got := ClientIP(r, true); got != "203.0.113.9" {
		t.Errorf("trusted proxy: %q", got)
	}
}
