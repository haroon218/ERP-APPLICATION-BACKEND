-- +goose Up
-- WMS reacts to events of purchase, sales and transfers (doc 05 §3). Events are delivered at least
-- once: a consumer records the event id here in the same transaction as the tasks it creates, so a
-- redelivered event creates nothing. note keeps what the consumer could not do (for example no
-- bin with room), since retrying would only fail again.
CREATE TABLE wms.processed_events (
  tenant_id uuid NOT NULL,
  event_id uuid NOT NULL,
  consumer text NOT NULL,
  company_id uuid,
  note text,
  processed_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, event_id, consumer)
);
SELECT core.enable_rls('wms.processed_events');

-- A shipment of a sales order posts the sales delivery in the same transaction.
ALTER TABLE wms.shipments ADD COLUMN delivery_id uuid, ADD COLUMN delivery_doc_no text;

-- Tasks are looked up by the document line they serve (GRN line, sales order line).
CREATE INDEX tasks_source_line_ix ON wms.tasks (tenant_id, source_line_id) WHERE source_line_id IS NOT NULL;

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
DROP INDEX IF EXISTS wms.tasks_source_line_ix;
ALTER TABLE wms.shipments DROP COLUMN IF EXISTS delivery_doc_no, DROP COLUMN IF EXISTS delivery_id;
DROP TABLE IF EXISTS wms.processed_events;
