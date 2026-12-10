package wms

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/events"
)

// Events published by this module (through the transactional outbox, after commit).
const (
	EventASNCreated        = "wms.asn.created"
	EventASNReceived       = "wms.asn.received" // the ASN is complete or short closed
	EventQCPosted          = "wms.qc.posted"
	EventTaskCompleted     = "wms.task.completed" // done or closed short
	EventTasksCreated      = "wms.tasks.created"  // putaway, pick or replenishment tasks were created
	EventWaveReleased      = "wms.wave.released"
	EventPackagePacked     = "wms.package.packed"
	EventShipmentShipped   = "wms.shipment.dispatched"
	EventShipmentDelivered = "wms.shipment.delivered"
	EventCountPosted       = "wms.count.posted"
	EventTransferShipped   = "inventory.transfer.shipped"
	EventTransferReceived  = "inventory.transfer.received" // all or part of a transfer arrived
)

// record writes the audit row of a change and, when event is set, an outbox event with the same
// payload, both inside the business transaction.
func record(ctx context.Context, tx pgx.Tx, entity string, entityID uuid.UUID, action string, after any, event string) error {
	if err := audit.Write(ctx, tx, entity, entityID, action, nil, after); err != nil {
		return err
	}
	if event == "" {
		return nil
	}
	return events.Emit(ctx, tx, event, entity, entityID, after)
}

// emitTasksCreated publishes one event for a batch of new tasks, so handhelds and dashboards can
// refresh. Task creation is not audited row by row: the document that caused it is.
func emitTasksCreated(ctx context.Context, tx pgx.Tx, tasks []Task) error {
	if len(tasks) == 0 {
		return nil
	}
	taskIDs := make([]uuid.UUID, len(tasks))
	for i, t := range tasks {
		taskIDs[i] = t.ID
	}
	return events.Emit(ctx, tx, EventTasksCreated, "wms.warehouse", tasks[0].WarehouseID,
		map[string]any{"task_type": tasks[0].Type, "task_ids": taskIDs, "source_type": tasks[0].SourceType, "source_id": tasks[0].SourceID})
}
