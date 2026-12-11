-- +goose Up
-- Inventory follow-ups from the WMS and jobs work.

-- WMS ListTransfers pages a company's transfers newest first (keyset on id).
CREATE INDEX IF NOT EXISTS transfers_list_ix ON inventory.transfers (tenant_id, company_id, id DESC);

-- The repost job runs per company (inventory.RunRepostQueueForCompany).
CREATE INDEX IF NOT EXISTS repost_queue_company_pending_ix ON inventory.repost_queue (tenant_id, company_id, created_at)
  WHERE status = 'pending';

-- Lot statuses are unchanged (ok, quarantine, blocked = on hold, expired): automatic picking takes
-- only ok lots, and lots past their expiry date are skipped by date or marked expired by
-- inventory.ExpireLots.

-- +goose Down
DROP INDEX IF EXISTS inventory.repost_queue_company_pending_ix;
DROP INDEX IF EXISTS inventory.transfers_list_ix;
