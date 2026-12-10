-- +goose Up
-- Cancelling a posted transformation, and indexes for the keyset-paginated lists.
ALTER TABLE mfg.transformations
  ADD COLUMN cancelled_at timestamptz,
  ADD COLUMN cancelled_by uuid,
  ADD COLUMN cancel_reason text,
  ADD COLUMN reversal_journal_id uuid;

CREATE INDEX transformations_kind_date_ix ON mfg.transformations (tenant_id, company_id, kind, doc_date, id);
CREATE INDEX subcontract_orders_date_ix ON mfg.subcontract_orders (tenant_id, company_id, doc_date, id);
CREATE INDEX boms_item_ix ON mfg.boms (tenant_id, company_id, item_id, id);

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
DROP INDEX IF EXISTS mfg.boms_item_ix;
DROP INDEX IF EXISTS mfg.subcontract_orders_date_ix;
DROP INDEX IF EXISTS mfg.transformations_kind_date_ix;
ALTER TABLE mfg.transformations
  DROP COLUMN IF EXISTS reversal_journal_id,
  DROP COLUMN IF EXISTS cancel_reason,
  DROP COLUMN IF EXISTS cancelled_by,
  DROP COLUMN IF EXISTS cancelled_at;
