// Package ratelimit throttles requests with token buckets (docs/16 §9). Limiter is the interface;
// Memory serves one API instance and Redis (redis.go) shares the buckets between instances
// (ADR-0004, ADR-0030). Middleware applies a rule to HTTP requests and writes the RateLimit-*
// headers; a rejected request gets 429 with Retry-After.
package ratelimit

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/erp/erp/internal/platform/httpx"
)

// Rule is a token bucket: Burst tokens at most, refilled at Limit tokens per Per.
type Rule struct {
	Name  string // part of the bucket key, so one key can be limited by several rules
	Limit int
	Per   time.Duration
	Burst int // 0 means Limit
}

// PerMinute returns a rule of n requests a minute with the given burst.
func PerMinute(name string, n, burst int) Rule {
	return Rule{Name: name, Limit: n, Per: time.Minute, Burst: burst}
}

// Off reports whether the rule limits nothing.
func (r Rule) Off() bool { return r.Limit <= 0 || r.Per <= 0 }

func (r Rule) burst() int {
	if r.Burst <= 0 {
		return r.Limit
	}
	return r.Burst
}

// rate is tokens per second.
func (r Rule) rate() float64 { return float64(r.Limit) / r.Per.Seconds() }

// Decision is the outcome of one Allow call.
type Decision struct {
	Allowed   bool
	Limit     int           // the bucket size
	Remaining int           // whole tokens left after this request
	Reset     time.Duration // until the bucket is full again
	// RetryAfter is how long to wait before one token is available (0 when allowed).
	RetryAfter time.Duration
}

// Limiter takes one token from the bucket of key under rule.
type Limiter interface {
	Allow(ctx context.Context, key string, rule Rule) (Decision, error)
}

// decide applies the token-bucket arithmetic shared by the implementations: tokens is the level
// after refill; it returns the decision and the new level.
func decide(rule Rule, tokens float64) (Decision, float64) {
	burst := float64(rule.burst())
	rate := rule.rate()
	d := Decision{Limit: rule.burst()}
	if tokens >= 1 {
		tokens--
		d.Allowed = true
	} else {
		d.RetryAfter = time.Duration((1 - tokens) / rate * float64(time.Second))
	}
	d.Remaining = int(math.Floor(tokens))
	d.Reset = time.Duration((burst - tokens) / rate * float64(time.Second))
	return d, tokens
}

// Memory keeps buckets in process memory.
type Memory struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	now     func() time.Time
	sweeps  int
}

type bucket struct {
	tokens float64
	at     time.Time
	full   time.Time // when the bucket is full again; after that it can be dropped
}

// NewMemory returns an empty in-memory limiter.
func NewMemory() *Memory {
	return &Memory{buckets: map[string]*bucket{}, now: time.Now}
}

// SetClock replaces the clock (tests).
func (m *Memory) SetClock(now func() time.Time) { m.now = now }

// Allow takes a token. It never fails.
func (m *Memory) Allow(_ context.Context, key string, rule Rule) (Decision, error) {
	if rule.Off() {
		return Decision{Allowed: true}, nil
	}
	k := rule.Name + "|" + key
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.sweeps++
	if m.sweeps >= 10000 || len(m.buckets) > 100000 {
		m.sweeps = 0
		for k, b := range m.buckets {
			if now.After(b.full) {
				delete(m.buckets, k)
			}
		}
	}
	b := m.buckets[k]
	if b == nil {
		b = &bucket{tokens: float64(rule.burst()), at: now}
		m.buckets[k] = b
	}
	elapsed := now.Sub(b.at).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(float64(rule.burst()), b.tokens+elapsed*rule.rate())
		b.at = now
	}
	d, left := decide(rule, b.tokens)
	b.tokens = left
	b.full = now.Add(d.Reset)
	return d, nil
}

// KeyFunc names the bucket of a request; "" skips the rule for that request.
type KeyFunc func(r *http.Request) string

// SetHeaders writes RateLimit-Limit, RateLimit-Remaining and RateLimit-Reset (seconds).
func SetHeaders(w http.ResponseWriter, d Decision) {
	h := w.Header()
	h.Set("RateLimit-Limit", strconv.Itoa(d.Limit))
	h.Set("RateLimit-Remaining", strconv.Itoa(max(d.Remaining, 0)))
	h.Set("RateLimit-Reset", strconv.Itoa(ceilSeconds(d.Reset)))
}

func ceilSeconds(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int(math.Ceil(d.Seconds()))
}

// Reject writes the 429 problem with Retry-After (whole seconds, at least 1).
func Reject(w http.ResponseWriter, r *http.Request, d Decision) {
	SetHeaders(w, d)
	w.Header().Set("Retry-After", strconv.Itoa(max(ceilSeconds(d.RetryAfter), 1)))
	httpx.Error(w, r, httpx.ErrRateLimited())
}

// Check applies rule to key and writes the 429 when the request is over the limit. It returns
// false when the request must stop. A limiter error lets the request through (fail open: the
// limits protect capacity, not data) and is logged by the caller's access log only.
func Check(l Limiter, w http.ResponseWriter, r *http.Request, key string, rule Rule) bool {
	if l == nil || key == "" || rule.Off() {
		return true
	}
	d, err := l.Allow(r.Context(), key, rule)
	if err != nil {
		return true
	}
	if !d.Allowed {
		Reject(w, r, d)
		return false
	}
	SetHeaders(w, d)
	return true
}

// Middleware limits requests by the bucket keyFn names.
func Middleware(l Limiter, rule Rule, keyFn KeyFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if l == nil || rule.Off() {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !Check(l, w, r, keyFn(r), rule) {
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
