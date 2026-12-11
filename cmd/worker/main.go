// Command worker runs background work outside the API process:
//   - the outbox dispatcher (the API process also runs one; rows are taken with FOR UPDATE SKIP
//     LOCKED, so both can run);
//   - the job scheduler (internal/platform/jobs) with the module jobs from jobs/registry. Several
//     workers can run side by side: advisory locks and the job_runs records keep each slot to one run.
//
// Event handlers are in-process subscribers. A module that reacts to events registers them on the
// bus in subscribers (below) so the worker and the API deliver to the same handlers.
//
// Environment (besides internal/platform/config):
//
//	ERP_JOBS_INTERVAL     how often the scheduler looks for due jobs (default 30s)
//	ERP_JOBS_CONCURRENCY  how many job runs go at once (default 4)
//	ERP_JOBS              "off" runs only the outbox dispatcher
//	ERP_WORKER_METRICS_ADDR  serves the job and posting duration histograms (/metrics) on this
//	                         internal address, e.g. 127.0.0.1:9091 (off when empty or ERP_METRICS=off)
//
// ERP_BUS=nats delivers events through NATS JetStream instead of in process (ADR-0030).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/notify"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/config"
	"github.com/erp/erp/internal/platform/db"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/jobs"
	"github.com/erp/erp/internal/platform/jobs/registry"
	"github.com/erp/erp/internal/platform/mailer"
	"github.com/erp/erp/internal/platform/metrics"
	"github.com/erp/erp/internal/wiring"
)

// subscribers lists functions that register event handlers on the bus.
var subscribers = []func(bus events.Bus){}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("worker stopped", "error", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	appURL := cfg.DBAppURL
	if cfg.Embedded() {
		emb, err := db.StartEmbedded(cfg.EmbeddedDir, cfg.EmbeddedPort, true)
		if err != nil {
			return err
		}
		defer emb.Stop()
		if err := db.Migrate(emb.OwnerURL()); err != nil {
			return err
		}
		appURL = emb.AppURL()
	}
	pool, err := db.Connect(ctx, appURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	var bus events.Bus = events.NewInProcess()
	if cfg.Bus == "nats" {
		nb, err := events.DialNATS(ctx, cfg.NATSURL, &events.NATS{Stream: cfg.NATSStream, Log: log})
		if err != nil {
			return err
		}
		defer nb.Close()
		bus = nb
	}
	wiring.Subscribe(bus, pool)
	for _, sub := range subscribers {
		sub(bus)
	}
	if nb, ok := bus.(*events.NATS); ok {
		if err := nb.Start(ctx); err != nil {
			return err
		}
	}

	var reg *metrics.Registry
	if cfg.MetricsEnabled {
		reg = metrics.Standard(pool, log)
	}
	keys, err := auth.KeyringFromEnv(cfg.JWTSecret)
	if err != nil {
		return err
	}

	var sched *jobs.Scheduler
	jobsInterval := envDur("ERP_JOBS_INTERVAL", 30*time.Second)
	if os.Getenv("ERP_JOBS") != "off" {
		sched = jobs.New(pool, log)
		sched.Concurrency = envInt("ERP_JOBS_CONCURRENCY", 4)
		if reg != nil {
			sched.Observer = reg
		}
		webhooks := core.WebhookJob(&core.WebhookSender{Pool: pool, Keys: keys, Log: log})
		if err := sched.Register(append(registry.Standard(pool), notify.MailJob(pool, mailer.FromEnv(log)), webhooks)...); err != nil {
			return err
		}
	}

	log.Info("worker started", "outbox_interval", cfg.OutboxInterval.String(),
		"jobs", sched != nil, "jobs_interval", jobsInterval.String())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		events.NewDispatcher(pool, bus, log).Run(ctx, cfg.OutboxInterval)
	}()
	if sched != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sched.Run(ctx, jobsInterval)
		}()
	}
	if addr := os.Getenv("ERP_WORKER_METRICS_ADDR"); reg != nil && addr != "" {
		msrv := &http.Server{Addr: addr, Handler: reg.InternalHandler(), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			log.Info("worker metrics listening", "addr", addr)
			if err := msrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("worker metrics listener failed", "error", err)
			}
		}()
		defer func() {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = msrv.Shutdown(sctx)
		}()
	}
	wg.Wait()
	log.Info("worker stopped")
	return nil
}

func envDur(k string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return def
}
