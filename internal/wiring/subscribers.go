// Package wiring holds the cross-module setup shared by the API and the worker processes.
//
// Both processes run an outbox dispatcher and take events with FOR UPDATE SKIP LOCKED, so either one
// may deliver a given event. Every event consumer must therefore be registered in both, through
// Subscribe; registering it in only one would let the other process take the event and drop it.
package wiring

import (
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/notify"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/platform/events"
)

// Subscribe registers every module's event consumers on the bus.
func Subscribe(bus events.Bus, pool *pgxpool.Pool) {
	wms.Subscribe(bus, pool)
	pos.Subscribe(bus, pool)          // fiscal submissions of POS receipts (ADR-0021)
	notify.Subscribe(bus, pool)       // notification rules (every event type)
	core.SubscribeWebhooks(bus, pool) // webhook deliveries (every event type)
}
