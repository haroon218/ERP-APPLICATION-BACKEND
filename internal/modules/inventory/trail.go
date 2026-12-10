package inventory

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
)

// Events published by this module (docs/16 naming: <module>.<resource>.<event>).
const (
	EventItemCreated        = "inventory.item.created"
	EventItemUpdated        = "inventory.item.updated"
	EventItemDeleted        = "inventory.item.deleted"
	EventStockChanged       = "inventory.stock.changed"
	EventStockLow           = "inventory.stock.low"
	EventAdjustmentPosted   = "inventory.adjustment.posted"
	EventAdjustmentCanceled = "inventory.adjustment.cancelled"
	EventPriceChanged       = "inventory.price.changed"
	EventImportCommitted    = "core.import.committed"
)

// trail writes the audit row and, when event is not empty, the outbox event of a change, both in
// the business transaction so they commit or roll back with it.
func trail(ctx context.Context, tx pgx.Tx, entity string, entityID uuid.UUID, action string, before, after any, event string, payload any) error {
	if err := audit.Write(ctx, tx, entity, entityID, action, before, after); err != nil {
		return err
	}
	if event == "" {
		return nil
	}
	return events.Emit(ctx, tx, event, entity, entityID, payload)
}

// stockChanged publishes inventory.stock.changed for every item a document moved.
func stockChanged(ctx context.Context, tx pgx.Tx, sourceType string, sourceID uuid.UUID, itemIDs []uuid.UUID) error {
	for _, itemID := range itemIDs {
		if err := events.Emit(ctx, tx, EventStockChanged, "inventory.item", itemID,
			map[string]any{"item_id": itemID, "source_type": sourceType, "source_id": sourceID}); err != nil {
			return err
		}
	}
	return nil
}

// Permissions checked inside use cases (the HTTP layer checks the route's own permission).
const (
	PermEditPrice   = "inventory.item.edit_price"
	PermWriteOff    = "inventory.adjustment.write_off"
	PermOpeningPost = "inventory.opening.post"
	PermCostView    = "inventory.cost.view"
)
