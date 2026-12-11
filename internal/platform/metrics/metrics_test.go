package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func scrape(t *testing.T, r *Registry) string {
	t.Helper()
	var sb strings.Builder
	if err := r.WriteTo(context.Background(), &sb); err != nil {
		t.Fatal(err)
	}
	return sb.String()
}

func TestHistogramAndCounters(t *testing.T) {
	r := New()
	r.Observe("GET", "/api/v1/items/{id}", 200, 3*time.Millisecond)
	r.Observe("GET", "/api/v1/items/{id}", 200, 300*time.Millisecond)
	r.Observe("GET", "/api/v1/items/{id}", 404, 20*time.Second) // above the last bucket
	r.Observe("BREW", "", 418, time.Millisecond)
	r.Started()
	out := scrape(t, r)

	for _, want := range []string{
		"# TYPE erp_http_requests_total counter\n",
		`erp_http_requests_total{method="GET",route="/api/v1/items/{id}",status="200"} 2` + "\n",
		`erp_http_requests_total{method="GET",route="/api/v1/items/{id}",status="404"} 1` + "\n",
		`erp_http_requests_total{method="OTHER",route="unmatched",status="418"} 1` + "\n",
		"# TYPE erp_http_request_duration_seconds histogram\n",
		`erp_http_request_duration_seconds_bucket{method="GET",route="/api/v1/items/{id}",status="200",le="0.005"} 1` + "\n",
		`erp_http_request_duration_seconds_bucket{method="GET",route="/api/v1/items/{id}",status="200",le="0.25"} 1` + "\n",
		`erp_http_request_duration_seconds_bucket{method="GET",route="/api/v1/items/{id}",status="200",le="0.5"} 2` + "\n",
		`erp_http_request_duration_seconds_bucket{method="GET",route="/api/v1/items/{id}",status="200",le="+Inf"} 2` + "\n",
		`erp_http_request_duration_seconds_count{method="GET",route="/api/v1/items/{id}",status="200"} 2` + "\n",
		`erp_http_request_duration_seconds_sum{method="GET",route="/api/v1/items/{id}",status="200"} 0.30`,
		`erp_http_request_duration_seconds_bucket{method="GET",route="/api/v1/items/{id}",status="404",le="10"} 0` + "\n",
		`erp_http_request_duration_seconds_bucket{method="GET",route="/api/v1/items/{id}",status="404",le="+Inf"} 1` + "\n",
		"erp_http_requests_in_flight 1\n",
		"# TYPE erp_process_uptime_seconds gauge\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	r.Finished()
	if !strings.Contains(scrape(t, r), "erp_http_requests_in_flight 0\n") {
		t.Error("in-flight gauge did not go back to 0")
	}
}

func TestCollectorsAndEscaping(t *testing.T) {
	r := New()
	r.Register("good", func(_ context.Context, w *Writer) error {
		w.Family("erp_test_value", "gauge", "A value with a \\ and\na new line.")
		w.Sample("erp_test_value", 1.5, "name", `say "hi"`+"\n")
		return nil
	})
	r.Register("bad", func(context.Context, *Writer) error { return errors.New("database down") })
	out := scrape(t, r)
	for _, want := range []string{
		"# HELP erp_test_value A value with a \\\\ and\\na new line.\n",
		`erp_test_value{name="say \"hi\"\n"} 1.5` + "\n",
		`erp_collector_up{collector="good"} 1` + "\n",
		`erp_collector_up{collector="bad"} 0` + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	// Every family is announced once.
	if strings.Count(out, "# TYPE erp_collector_up ") != 1 {
		t.Error("erp_collector_up announced more than once")
	}
}

func TestHandlerProtection(t *testing.T) {
	r := New()
	get := func(h http.Handler, remote, auth, xff string) int {
		req := httptest.NewRequest("GET", "/metrics", nil)
		req.RemoteAddr = remote
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code == http.StatusOK && w.Header().Get("Content-Type") != ContentType {
			t.Errorf("content type %q", w.Header().Get("Content-Type"))
		}
		return w.Code
	}
	tok := r.Handler("scrape-token-0123456789", false)
	if c := get(tok, "10.0.0.5:4000", "Bearer scrape-token-0123456789", ""); c != http.StatusOK {
		t.Errorf("right token: %d", c)
	}
	if c := get(tok, "127.0.0.1:4000", "Bearer wrong", ""); c != http.StatusNotFound {
		t.Errorf("wrong token: %d", c)
	}
	if c := get(tok, "127.0.0.1:4000", "", ""); c != http.StatusNotFound {
		t.Errorf("no token: %d", c)
	}
	loop := r.Handler("", true)
	if c := get(loop, "127.0.0.1:4000", "", ""); c != http.StatusOK {
		t.Errorf("loopback: %d", c)
	}
	if c := get(loop, "[::1]:4000", "", ""); c != http.StatusOK {
		t.Errorf("loopback v6: %d", c)
	}
	if c := get(loop, "192.168.1.9:4000", "", ""); c != http.StatusNotFound {
		t.Errorf("remote without token: %d", c)
	}
	if c := get(loop, "127.0.0.1:4000", "", "203.0.113.7"); c != http.StatusNotFound {
		t.Errorf("proxied request: %d", c)
	}
	if c := get(r.Handler("", false), "127.0.0.1:4000", "", ""); c != http.StatusNotFound {
		t.Errorf("production without token: %d", c)
	}
	in := r.InternalHandler()
	if c := get(in, "10.1.1.1:4000", "", ""); c != http.StatusOK {
		t.Errorf("internal listener: %d", c)
	}
}

// observer is a RequestObserver double for the middleware test in httpx; here it checks that the
// registry satisfies the interface shape the middleware expects.
var _ interface {
	Started()
	Finished()
	Observe(method, route string, status int, d time.Duration)
} = (*Registry)(nil)
