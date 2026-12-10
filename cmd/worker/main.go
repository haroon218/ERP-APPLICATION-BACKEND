// Command worker runs background work outside the API process: today, the outbox dispatcher.
// The API process also runs a dispatcher; rows are taken with FOR UPDATE SKIP LOCKED, so both can run.
//
// Event handlers are in-process subscribers. A module that reacts to events registers them on the
// bus in subscribers (below) so the worker and the API deliver to the same handlers.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/erp/erp/internal/platform/config"
	"github.com/erp/erp/internal/platform/db"
	"github.com/erp/erp/internal/platform/events"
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

	bus := events.NewInProcess()
	for _, sub := range subscribers {
		sub(bus)
	}
	log.Info("worker started", "outbox_interval", cfg.OutboxInterval.String())
	events.NewDispatcher(pool, bus, log).Run(ctx, cfg.OutboxInterval)
	log.Info("worker stopped")
	return nil
}
