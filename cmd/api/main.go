// Command api serves the ERP HTTP API.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/erp/erp/cmd/api/server"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/pos/foodpanda"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/cache"
	"github.com/erp/erp/internal/platform/config"
	"github.com/erp/erp/internal/platform/db"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/metrics"
	"github.com/erp/erp/internal/platform/ratelimit"
	"github.com/erp/erp/internal/platform/storage"
	"github.com/erp/erp/internal/wiring"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("api stopped", "error", err.Error())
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

	ownerURL, appURL := cfg.DBOwnerURL, cfg.DBAppURL
	if cfg.Embedded() {
		log.Info("starting embedded PostgreSQL", "dir", cfg.EmbeddedDir, "port", cfg.EmbeddedPort)
		emb, err := db.StartEmbedded(cfg.EmbeddedDir, cfg.EmbeddedPort, true)
		if err != nil {
			return err
		}
		defer emb.Stop()
		ownerURL, appURL = emb.OwnerURL(), emb.AppURL()
	}
	if cfg.Embedded() {
		if err := db.Migrate(ownerURL); err != nil {
			return err
		}
	} else if err := db.MigrateHosted(ctx, ownerURL, appURL, log); err != nil {
		// The app login gets the password of ERP_DB_URL (ADR-0031).
		return err
	}
	pool, err := db.Connect(ctx, appURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Cache, rate-limit buckets and event bus: in-memory by default, Redis and NATS by config
	// (ERP_CACHE, ERP_BUS; ADR-0030).
	var c cache.Cache = cache.NewMemory(0)
	var limiter ratelimit.Limiter = ratelimit.NewMemory()
	if cfg.Cache == "redis" {
		rc, err := cache.DialRedis(ctx, cfg.RedisURL)
		if err != nil {
			return err
		}
		defer rc.Close()
		c, limiter = &cache.Redis{Client: rc, Log: log}, ratelimit.NewRedis(rc)
	}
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
	if nb, ok := bus.(*events.NATS); ok {
		if err := nb.Start(ctx); err != nil {
			return err
		}
	}
	var limits *server.RateLimits
	if cfg.RateLimits {
		l := server.DefaultRateLimits()
		l.Limiter = limiter
		l.IP.Limit, l.User.Limit = cfg.RateIPPerMin, cfg.RateUserPerMin
		l.IP.Burst, l.User.Burst = min(l.IP.Burst, cfg.RateIPPerMin), min(l.User.Burst, cfg.RateUserPerMin)
		limits = &l
	}
	authSvc, err := auth.NewService(pool, cfg.JWTSecret, cfg.AccessTTL, cfg.RefreshTTL, c)
	if err != nil {
		return err
	}
	if cfg.SeedAdmin() {
		res, err := server.SeedAdmin(ctx, pool, authSvc, server.AdminSeed{
			Tenant: cfg.AdminTenant, Email: cfg.AdminEmail, Password: cfg.AdminPassword, Name: cfg.AdminName,
			Company: cfg.AdminCompany, Currency: cfg.AdminCurrency, Timezone: cfg.AdminTimezone,
		})
		if err != nil {
			return err
		}
		log.Info("first sign-in checked", "company_account", cfg.AdminTenant, "email", cfg.AdminEmail,
			"company_created", res.TenantCreated, "operator_created", res.OperatorCreated)
	}
	deps := httpx.Deps{Pool: pool, Log: log, Cache: c, Bus: bus}
	files, err := storage.NewLocal(cfg.FilesDir)
	if err != nil {
		return err
	}

	// Reference data patch (ADR-0033): adds the units, reason codes, accounts, roles and fiscal year a
	// newer release brings to every existing company. It runs beside the server, so start-up and health
	// checks do not wait for it.
	patchDone := make(chan struct{})
	go func() {
		defer close(patchDone)
		if !cfg.PatchData {
			return
		}
		start := time.Now()
		res, err := core.PatchReferenceData(ctx, pool, log, core.PatchOptions{Now: start})
		if err != nil {
			log.Warn("reference data patch stopped", "err", err)
			return
		}
		log.Info("reference data patched", "accounts", res.Tenants, "companies", res.Companies, "failed", res.Failed,
			"took", time.Since(start).Round(time.Millisecond).String())
	}()

	dispatcherDone := make(chan struct{})
	go func() {
		defer close(dispatcherDone)
		events.NewDispatcher(pool, bus, log).Run(ctx, cfg.OutboxInterval)
	}()

	foodpanda.AllowLocal = func() bool { return !cfg.Production() }
	foodpandaDone := make(chan struct{})
	go func() {
		defer close(foodpandaDone)
		pos.RunFoodpanda(ctx, pool, log, 5*time.Second)
	}()

	// Metrics: on the public listener behind a bearer token (or loopback only outside production),
	// or on a separate internal listener when ERP_METRICS_ADDR is set.
	var reg *metrics.Registry
	if cfg.MetricsEnabled {
		reg = metrics.Standard(pool, log)
	}
	srv := &http.Server{
		Addr: cfg.HTTPAddr,
		Handler: server.New(server.Options{
			Deps: deps, Auth: authSvc, PlatformToken: cfg.PlatformToken, AllowedOrigins: cfg.AllowedOrigins,
			TrustProxy: os.Getenv("ERP_TRUST_PROXY") == "true",
			Files:      files, MaxUploadBytes: cfg.UploadMaxBytes,
			Metrics: reg, MetricsPublic: cfg.MetricsAddr == "", MetricsToken: cfg.MetricsToken, MetricsLoopback: !cfg.Production(),
			RateLimits: limits,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errc := make(chan error, 2)
	go func() {
		log.Info("api listening", "addr", cfg.HTTPAddr, "env", cfg.Env)
		errc <- srv.ListenAndServe()
	}()
	var metricsSrv *http.Server
	if reg != nil && cfg.MetricsAddr != "" {
		metricsSrv = &http.Server{Addr: cfg.MetricsAddr, Handler: reg.InternalHandler(), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			log.Info("metrics listening", "addr", cfg.MetricsAddr)
			errc <- metricsSrv.ListenAndServe()
		}()
	}

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("shutting down")
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = srv.Shutdown(shutCtx)
	if metricsSrv != nil {
		_ = metricsSrv.Shutdown(shutCtx)
	}
	stop()
	<-dispatcherDone
	<-foodpandaDone
	<-patchDone
	return err
}
