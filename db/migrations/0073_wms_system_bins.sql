-- +goose Up
-- System bins (doc 08 §2): every warehouse that runs WMS has RECV, QC, STAGE and DMG. They are
-- ordinary leaf bins flagged is_system; wms.EnsureSystemBinsTx creates them when a warehouse is
-- set up for WMS (POST /wms/warehouses/{id}/setup).
ALTER TABLE wms.bins ADD COLUMN is_system boolean NOT NULL DEFAULT false;

-- Backfill: warehouses that already run WMS (they have at least one bin) get the system bins whose
-- code is still free. A code already used by a bin of the warehouse is left alone.
INSERT INTO wms.bins (id, tenant_id, company_id, warehouse_id, level, depth, code, path, bin_type, is_system)
SELECT gen_random_uuid(), w.tenant_id, w.company_id, w.id, 'bin', 1, x.code, '/' || x.code || '/', x.bin_type, true
FROM core.warehouses w
CROSS JOIN (VALUES ('RECV', 'receiving'), ('QC', 'qc'), ('STAGE', 'staging'), ('DMG', 'damaged')) AS x(code, bin_type)
WHERE w.deleted_at IS NULL AND w.kind = 'normal'
  AND EXISTS (SELECT 1 FROM wms.bins b WHERE b.warehouse_id = w.id AND b.deleted_at IS NULL)
  AND NOT EXISTS (SELECT 1 FROM wms.bins b WHERE b.warehouse_id = w.id AND b.code = x.code AND b.deleted_at IS NULL);

-- +goose Down
ALTER TABLE wms.bins DROP COLUMN is_system;
