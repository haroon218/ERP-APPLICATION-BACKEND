package httpx

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

type observed struct {
	method, route string
	status        int
}

type fakeObserver struct {
	mu       sync.Mutex
	inFlight int
	seen     []observed
}

func (f *fakeObserver) Started()  { f.mu.Lock(); f.inFlight++; f.mu.Unlock() }
func (f *fakeObserver) Finished() { f.mu.Lock(); f.inFlight--; f.mu.Unlock() }
func (f *fakeObserver) Observe(method, route string, status int, _ time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, observed{method, route, status})
}

// TestMetricsMiddleware checks that requests are recorded by route pattern, not raw path, with
// the status the handler wrote (200 when it wrote none) and "" for unmatched paths.
func TestMetricsMiddleware(t *testing.T) {
	obs := &fakeObserver{}
	r := chi.NewRouter()
	r.Use(Metrics(obs))
	r.Get("/items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	r.Route("/api", func(r chi.Router) {
		r.Post("/orders", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	})
	for _, c := range []struct{ method, path string }{
		{"GET", "/items/0193a1b2-0000-7000-8000-000000000001"},
		{"GET", "/items/42"},
		{"POST", "/api/orders"},
		{"GET", "/nowhere/123"},
	} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c.method, c.path, nil))
	}
	want := []observed{
		{"GET", "/items/{id}", http.StatusTeapot},
		{"GET", "/items/{id}", http.StatusTeapot},
		{"POST", "/api/orders", http.StatusOK},
		{"GET", "", http.StatusNotFound},
	}
	if len(obs.seen) != len(want) {
		t.Fatalf("observed %+v", obs.seen)
	}
	for i, w := range want {
		if obs.seen[i] != w {
			t.Errorf("request %d: %+v, want %+v", i, obs.seen[i], w)
		}
	}
	if obs.inFlight != 0 {
		t.Errorf("in flight = %d", obs.inFlight)
	}
}
