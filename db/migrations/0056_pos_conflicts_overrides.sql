-- +goose Up
-- POS round 2 (docs/10 §3.6, §8.3; docs/15 "POS PIN override"):
--   * the offline-sync conflict review queue: a receipt rung up offline is posted as it was rung up
--     and every rule it broke is recorded here for a supervisor;
--   * receipts that cannot be posted yet (stock under the "block" policy) are held, not failed;
--   * no-sale drawer openings, and the supervisor who approved a void.
-- No table here points at sales.invoices directly (0070 partitions it): a posted receipt is reached
-- through pos.receipts(invoice_id).

ALTER TABLE pos.sync_items DROP CONSTRAINT sync_items_status_check;
ALTER TABLE pos.sync_items ADD CONSTRAINT sync_items_status_check
  CHECK (status IN ('accepted','duplicate','failed','resolved','held','dismissed'));
CREATE INDEX sync_items_held_ix ON pos.sync_items (tenant_id, company_id, client_uuid) WHERE status = 'held';

ALTER TABLE pos.sync_batches
  ADD COLUMN held int NOT NULL DEFAULT 0,
  ADD COLUMN conflicts int NOT NULL DEFAULT 0;

CREATE TABLE pos.sync_conflicts (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  sync_item_id uuid NOT NULL REFERENCES pos.sync_items(id),
  terminal_id uuid REFERENCES pos.terminals(id),
  shift_id uuid REFERENCES pos.shifts(id),
  client_uuid uuid NOT NULL,
  -- The posted receipt; NULL while the receipt is held.
  invoice_id uuid REFERENCES pos.receipts(invoice_id),
  code text NOT NULL CHECK (code IN ('PRICE_CHANGED','ITEM_BLOCKED','NEGATIVE_STOCK','CREDIT_LIMIT','DISCOUNT_LIMIT',
                                     'PERIOD_CLOSED','SHIFT_CLOSED')),
  line_no int NOT NULL DEFAULT 0, -- 0: the whole receipt
  item_id uuid REFERENCES inventory.items(id),
  details jsonb NOT NULL DEFAULT '{}',
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open','resolved')),
  resolution text CHECK (resolution IN ('accepted','posted','dismissed')),
  resolution_note text,
  resolved_at timestamptz,
  resolved_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  CHECK ((status = 'open') = (resolution IS NULL))
);
-- One open conflict per receipt, rule, line and item: a held receipt sent again does not queue twice.
CREATE UNIQUE INDEX sync_conflicts_open_uq ON pos.sync_conflicts
  (tenant_id, company_id, client_uuid, code, line_no, coalesce(item_id, '00000000-0000-0000-0000-000000000000'::uuid)) WHERE status = 'open';
CREATE INDEX sync_conflicts_queue_ix ON pos.sync_conflicts (tenant_id, company_id, status, created_at, id);
CREATE INDEX sync_conflicts_receipt_ix ON pos.sync_conflicts (tenant_id, company_id, client_uuid);
SELECT core.enable_rls('pos.sync_conflicts');

-- Drawer opened without a sale ("no sale"), with the supervisor when an override was used.
CREATE TABLE pos.drawer_opens (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  shift_id uuid NOT NULL REFERENCES pos.shifts(id),
  terminal_id uuid NOT NULL REFERENCES pos.terminals(id),
  reason text NOT NULL,
  opened_by uuid,
  approved_by uuid,
  override_id uuid,
  opened_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX drawer_opens_shift_ix ON pos.drawer_opens (tenant_id, shift_id);
SELECT core.enable_rls('pos.drawer_opens');

ALTER TABLE pos.voids
  ADD COLUMN approved_by uuid,
  ADD COLUMN override_id uuid;

SELECT core.grant_app();

-- +goose Down
ALTER TABLE pos.voids DROP COLUMN IF EXISTS override_id, DROP COLUMN IF EXISTS approved_by;
DROP TABLE IF EXISTS pos.drawer_opens, pos.sync_conflicts;
ALTER TABLE pos.sync_batches DROP COLUMN IF EXISTS conflicts, DROP COLUMN IF EXISTS held;
DROP INDEX IF EXISTS pos.sync_items_held_ix;
UPDATE pos.sync_items SET status = 'failed' WHERE status IN ('held','dismissed');
ALTER TABLE pos.sync_items DROP CONSTRAINT sync_items_status_check;
ALTER TABLE pos.sync_items ADD CONSTRAINT sync_items_status_check CHECK (status IN ('accepted','duplicate','failed','resolved'));
