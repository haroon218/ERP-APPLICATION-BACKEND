package ratelimit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// testBucket runs the token-bucket contract against any Limiter.
func testBucket(t *testing.T, l Limiter, advance func(time.Duration)) {
	t.Helper()
	ctx := context.Background()
	rule := PerMinute("api", 60, 3) // one token a second, burst 3
	for i := 0; i < 3; i++ {
		d, err := l.Allow(ctx, "u1", rule)
		if err != nil || !d.Allowed || d.Limit != 3 || d.Remaining != 2-i {
			t.Fatalf("request %d: %+v, %v", i+1, d, err)
		}
	}
	d, _ := l.Allow(ctx, "u1", rule)
	if d.Allowed || d.RetryAfter <= 0 || d.RetryAfter > time.Second || d.Remaining != 0 {
		t.Fatalf("4th request: %+v, want rejected with a retry within a second", d)
	}
	// Another key and another rule on the same key have their own buckets.
	if d, _ := l.Allow(ctx, "u2", rule); !d.Allowed {
		t.Fatalf("other key: %+v", d)
	}
	if d, _ := l.Allow(ctx, "u1", PerMinute("pin", 5, 5)); !d.Allowed {
		t.Fatalf("other rule: %+v", d)
	}
	// A second later one token is back, and only one.
	advance(1100 * time.Millisecond)
	if d, _ := l.Allow(ctx, "u1", rule); !d.Allowed {
		t.Fatalf("after refill: %+v", d)
	}
	if d, _ := l.Allow(ctx, "u1", rule); d.Allowed {
		t.Fatalf("second request after one refill: %+v", d)
	}
	// After a long pause the bucket is full again, never fuller than the burst.
	advance(time.Hour)
	for i := 0; i < 3; i++ {
		if d, _ := l.Allow(ctx, "u1", rule); !d.Allowed {
			t.Fatalf("full bucket, request %d: %+v", i+1, d)
		}
	}
	if d, _ := l.Allow(ctx, "u1", rule); d.Allowed {
		t.Fatalf("burst exceeded after a pause: %+v", d)
	}
	// A rule with no limit lets everything through.
	if d, _ := l.Allow(ctx, "u1", Rule{}); !d.Allowed {
		t.Fatalf("off rule: %+v", d)
	}
}

func TestMemoryTokenBucket(t *testing.T) {
	clk := &fakeClock{t: time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)}
	m := NewMemory()
	m.SetClock(clk.now)
	testBucket(t, m, clk.advance)
}

func TestMiddlewareHeadersAnd429(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	m := NewMemory()
	m.SetClock(clk.now)
	h := Middleware(m, PerMinute("ip", 2, 2), func(r *http.Request) string { return r.RemoteAddr })(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	call := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
		return rec
	}
	if rec := call(); rec.Code != http.StatusNoContent || rec.Header().Get("RateLimit-Limit") != "2" || rec.Header().Get("RateLimit-Remaining") != "1" {
		t.Fatalf("first: %d %v", rec.Code, rec.Header())
	}
	call()
	rec := call()
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "30" || rec.Header().Get("RateLimit-Remaining") != "0" {
		t.Fatalf("third: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("429 content type %q", ct)
	}
}
