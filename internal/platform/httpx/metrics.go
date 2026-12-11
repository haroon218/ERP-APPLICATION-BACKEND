package httpx

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

// RequestObserver records finished requests; *metrics.Registry implements it.
type RequestObserver interface {
	Started()
	Finished()
	Observe(method, route string, status int, d time.Duration)
}

// Metrics records every request's count and latency by method, chi route pattern (not the raw
// path, so ids do not create new series) and status. Mount it on the root router, before the
// routes; the pattern is read after the handler ran, when chi has filled it in.
func Metrics(obs RequestObserver) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			obs.Started()
			defer obs.Finished()
			sw := &statusWriter{ResponseWriter: w}
			defer func() {
				status := sw.status
				if status == 0 {
					status = http.StatusOK
				}
				if rec := recover(); rec != nil {
					obs.Observe(r.Method, routePattern(r), http.StatusInternalServerError, time.Since(start))
					panic(rec)
				}
				obs.Observe(r.Method, routePattern(r), status, time.Since(start))
			}()
			next.ServeHTTP(sw, r)
		})
	}
}

func routePattern(r *http.Request) string {
	if rc := chi.RouteContext(r.Context()); rc != nil {
		return rc.RoutePattern()
	}
	return ""
}
