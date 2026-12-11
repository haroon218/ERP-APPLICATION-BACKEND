// Package metrics exposes process metrics in the Prometheus text exposition format (version 0.0.4)
// without a client library: HTTP request counts and latency histograms by route pattern and
// status, PostgreSQL pool statistics, outbox lag and job runs. GET /metrics serves them; see
// docs/runbooks/README.md for the alerts built on them.
package metrics

import (
	"bufio"
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultBuckets are the upper bounds, in seconds, of the request latency histogram.
var DefaultBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type httpKey struct {
	method, route, status string
}

type histogram struct {
	counts []uint64 // one per bucket, not cumulative
	sum    float64
	count  uint64
}

// Collector writes extra metric families at scrape time.
type Collector func(ctx context.Context, w *Writer) error

// Registry holds the metrics of one process.
type Registry struct {
	mu         sync.Mutex
	buckets    []float64
	http       map[httpKey]*histogram
	inFlight   int64
	start      time.Time
	collectors []namedCollector
	log        *slog.Logger
}

type namedCollector struct {
	name string
	fn   Collector
}

// New returns an empty registry with the default latency buckets.
func New() *Registry {
	return &Registry{buckets: DefaultBuckets, http: map[httpKey]*histogram{}, start: time.Now(), log: slog.Default()}
}

// SetLogger sets where collector failures are logged.
func (r *Registry) SetLogger(l *slog.Logger) {
	if l != nil {
		r.log = l
	}
}

// Register adds a collector run on every scrape. A collector that fails is reported as
// erp_collector_up{collector="name"} 0 and logged; the scrape still succeeds.
func (r *Registry) Register(name string, c Collector) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.collectors = append(r.collectors, namedCollector{name, c})
}

// Started marks a request as in flight; call Finished when it ends.
func (r *Registry) Started() {
	r.mu.Lock()
	r.inFlight++
	r.mu.Unlock()
}

// Finished ends what Started began.
func (r *Registry) Finished() {
	r.mu.Lock()
	r.inFlight--
	r.mu.Unlock()
}

// Observe records one finished request. route is the router pattern (/api/v1/items/{id}), never
// the raw path, so the number of series stays bounded; "" is recorded as "unmatched".
func (r *Registry) Observe(method, route string, status int, d time.Duration) {
	if route == "" {
		route = "unmatched"
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
	default:
		method = "OTHER"
	}
	k := httpKey{method, route, strconv.Itoa(status)}
	secs := d.Seconds()
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.http[k]
	if h == nil {
		h = &histogram{counts: make([]uint64, len(r.buckets))}
		r.http[k] = h
	}
	for i, b := range r.buckets {
		if secs <= b {
			h.counts[i]++
			break
		}
	}
	h.sum += secs
	h.count++
}

// Writer writes metric families in the text format.
type Writer struct {
	w    *bufio.Writer
	seen map[string]bool
}

// Family writes the HELP and TYPE lines of a metric once per scrape.
func (w *Writer) Family(name, typ, help string) {
	if w.seen[name] {
		return
	}
	w.seen[name] = true
	fmt.Fprintf(w.w, "# HELP %s %s\n# TYPE %s %s\n", name, escapeHelp(help), name, typ)
}

// Sample writes one sample. labels alternate name and value.
func (w *Writer) Sample(name string, value float64, labels ...string) {
	w.w.WriteString(name)
	if len(labels) >= 2 {
		w.w.WriteByte('{')
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				w.w.WriteByte(',')
			}
			fmt.Fprintf(w.w, "%s=\"%s\"", labels[i], escapeLabel(labels[i+1]))
		}
		w.w.WriteByte('}')
	}
	w.w.WriteByte(' ')
	w.w.WriteString(formatFloat(value))
	w.w.WriteByte('\n')
}

// Gauge writes a gauge family with one unlabelled sample.
func (w *Writer) Gauge(name, help string, v float64) {
	w.Family(name, "gauge", help)
	w.Sample(name, v)
}

// Counter writes a counter family with one unlabelled sample.
func (w *Writer) Counter(name, help string, v float64) {
	w.Family(name, "counter", help)
	w.Sample(name, v)
}

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

var helpEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
var labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func escapeHelp(s string) string  { return helpEscaper.Replace(s) }
func escapeLabel(s string) string { return labelEscaper.Replace(s) }

// WriteTo writes every metric of the registry and its collectors.
func (r *Registry) WriteTo(ctx context.Context, out io.Writer) error {
	w := &Writer{w: bufio.NewWriter(out), seen: map[string]bool{}}

	r.mu.Lock()
	keys := make([]httpKey, 0, len(r.http))
	for k := range r.http {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.route != b.route {
			return a.route < b.route
		}
		if a.method != b.method {
			return a.method < b.method
		}
		return a.status < b.status
	})
	type snap struct {
		k httpKey
		h histogram
	}
	snaps := make([]snap, len(keys))
	for i, k := range keys {
		h := r.http[k]
		snaps[i] = snap{k, histogram{counts: append([]uint64(nil), h.counts...), sum: h.sum, count: h.count}}
	}
	inFlight := r.inFlight
	collectors := append([]namedCollector(nil), r.collectors...)
	buckets := r.buckets
	r.mu.Unlock()

	w.Family("erp_http_requests_total", "counter", "HTTP requests by method, route pattern and status code.")
	for _, s := range snaps {
		w.Sample("erp_http_requests_total", float64(s.h.count), "method", s.k.method, "route", s.k.route, "status", s.k.status)
	}
	w.Family("erp_http_request_duration_seconds", "histogram", "HTTP request latency by method, route pattern and status code.")
	for _, s := range snaps {
		var cum uint64
		for i, b := range buckets {
			cum += s.h.counts[i]
			w.Sample("erp_http_request_duration_seconds_bucket", float64(cum), "method", s.k.method, "route", s.k.route, "status", s.k.status, "le", formatFloat(b))
		}
		w.Sample("erp_http_request_duration_seconds_bucket", float64(s.h.count), "method", s.k.method, "route", s.k.route, "status", s.k.status, "le", "+Inf")
		w.Sample("erp_http_request_duration_seconds_sum", s.h.sum, "method", s.k.method, "route", s.k.route, "status", s.k.status)
		w.Sample("erp_http_request_duration_seconds_count", float64(s.h.count), "method", s.k.method, "route", s.k.route, "status", s.k.status)
	}
	w.Gauge("erp_http_requests_in_flight", "HTTP requests being served now.", float64(inFlight))

	w.Gauge("erp_process_uptime_seconds", "Seconds since the process started.", time.Since(r.start).Seconds())
	w.Gauge("erp_go_goroutines", "Goroutines that currently exist.", float64(runtime.NumGoroutine()))
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	w.Gauge("erp_go_heap_alloc_bytes", "Bytes of allocated heap objects.", float64(ms.HeapAlloc))

	// Collectors write their own families; their health is written after them as one family (the
	// format does not allow a family to be split by others).
	up := make([]float64, len(collectors))
	for i, c := range collectors {
		up[i] = 1
		if err := c.fn(ctx, w); err != nil {
			up[i] = 0
			r.log.Warn("metrics collector failed", "collector", c.name, "error", err.Error())
		}
	}
	if len(collectors) > 0 {
		w.Family("erp_collector_up", "gauge", "1 when the collector worked on this scrape, 0 when it failed.")
		for i, c := range collectors {
			w.Sample("erp_collector_up", up[i], "collector", c.name)
		}
	}
	return w.w.Flush()
}

// ContentType is the media type of the text exposition format.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// Handler serves the registry. token, when set, must come as "Authorization: Bearer <token>".
// Without a token only loopback callers are served when allowLoopback is set, and nobody
// otherwise (404, so the endpoint is not advertised).
func (r *Registry) Handler(token string, allowLoopback bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !allowed(req, token, allowLoopback) {
			http.NotFound(w, req)
			return
		}
		ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
		defer cancel()
		w.Header().Set("Content-Type", ContentType)
		w.Header().Set("Cache-Control", "no-store")
		if err := r.WriteTo(ctx, w); err != nil {
			r.log.Warn("metrics write failed", "error", err.Error())
		}
	})
}

// InternalHandler serves the registry with no check, for a listener that is reachable only from
// inside (ERP_METRICS_ADDR bound to a private address).
func (r *Registry) InternalHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/metrics" {
			http.NotFound(w, req)
			return
		}
		ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
		defer cancel()
		w.Header().Set("Content-Type", ContentType)
		if err := r.WriteTo(ctx, w); err != nil {
			r.log.Warn("metrics write failed", "error", err.Error())
		}
	})
}

func allowed(req *http.Request, token string, allowLoopback bool) bool {
	if token != "" {
		got, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		return ok && subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
	}
	if !allowLoopback || req.Header.Get("X-Forwarded-For") != "" {
		return false // behind a proxy every caller looks local
	}
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		host = req.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ---- collectors ----

// PoolCollector reports the statistics of a pgx pool.
func PoolCollector(pool *pgxpool.Pool) Collector {
	return func(_ context.Context, w *Writer) error {
		if pool == nil {
			return nil
		}
		s := pool.Stat()
		w.Gauge("erp_db_pool_max_conns", "Largest number of connections the pool may open.", float64(s.MaxConns()))
		w.Gauge("erp_db_pool_total_conns", "Connections open now.", float64(s.TotalConns()))
		w.Gauge("erp_db_pool_acquired_conns", "Connections in use now.", float64(s.AcquiredConns()))
		w.Gauge("erp_db_pool_idle_conns", "Idle connections now.", float64(s.IdleConns()))
		w.Gauge("erp_db_pool_constructing_conns", "Connections being opened now.", float64(s.ConstructingConns()))
		w.Counter("erp_db_pool_acquire_total", "Connections handed out.", float64(s.AcquireCount()))
		w.Counter("erp_db_pool_acquire_wait_total", "Acquires that had to wait for a connection.", float64(s.EmptyAcquireCount()))
		w.Counter("erp_db_pool_acquire_canceled_total", "Acquires cancelled before a connection was free.", float64(s.CanceledAcquireCount()))
		w.Counter("erp_db_pool_acquire_seconds_total", "Time spent waiting for connections.", s.AcquireDuration().Seconds())
		return nil
	}
}

// OutboxCollector reports the outbox lag through core.outbox_stats (migration 0081), which returns
// counts only. maxAttempts is the dispatcher's (events.NewDispatcher uses 10).
func OutboxCollector(pool *pgxpool.Pool, maxAttempts int) Collector {
	return func(ctx context.Context, w *Writer) error {
		var pending, dead int64
		var oldest float64
		if err := pool.QueryRow(ctx, `SELECT pending, dead, oldest_pending_seconds FROM core.outbox_stats($1)`, maxAttempts).
			Scan(&pending, &dead, &oldest); err != nil {
			return err
		}
		w.Gauge("erp_outbox_pending_events", "Outbox events waiting to be published.", float64(pending))
		w.Gauge("erp_outbox_dead_events", "Outbox events that used up their attempts and will not be retried.", float64(dead))
		w.Gauge("erp_outbox_oldest_pending_seconds", "Age of the oldest outbox event still waiting (the outbox lag).", oldest)
		return nil
	}
}

// JobsCollector reports job runs by job and status over the last day through core.job_run_stats
// (migration 0081).
func JobsCollector(pool *pgxpool.Pool) Collector {
	return func(ctx context.Context, w *Writer) error {
		rows, err := pool.Query(ctx, `SELECT job, status, runs FROM core.job_run_stats(now() - interval '24 hours')`)
		if err != nil {
			return err
		}
		defer rows.Close()
		w.Family("erp_job_runs_24h", "gauge", "Job runs started in the last 24 hours by job and status.")
		for rows.Next() {
			var job, status string
			var n int64
			if err := rows.Scan(&job, &status, &n); err != nil {
				return err
			}
			w.Sample("erp_job_runs_24h", float64(n), "job", job, "status", status)
		}
		return rows.Err()
	}
}

// Standard returns a registry with the pool, outbox and job collectors of a process.
func Standard(pool *pgxpool.Pool, log *slog.Logger) *Registry {
	r := New()
	r.SetLogger(log)
	if pool != nil {
		r.Register("db_pool", PoolCollector(pool))
		r.Register("outbox", OutboxCollector(pool, 10))
		r.Register("jobs", JobsCollector(pool))
	}
	return r
}
