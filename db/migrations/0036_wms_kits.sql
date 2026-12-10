-- +goose Up
-- A kit is assembled in the warehouse: its components are picked to a staging bin, then the
-- manufacturing module consumes them and produces the kit item (wms.Kitter).
CREATE TABLE wms.kits (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  doc_no text NOT NULL,
  kit_item_id uuid NOT NULL REFERENCES inventory.items(id),
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  staging_bin_id uuid REFERENCES wms.bins(id),
  status text NOT NULL DEFAULT 'picking' CHECK (status IN ('picking','done','cancelled')),
  assembly_id uuid,
  assembly_doc_no text,
  done_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX kits_open_ix ON wms.kits (tenant_id, company_id, warehouse_id) WHERE status = 'picking';
SELECT core.enable_rls('wms.kits');

-- An inspection line of goods received from a vendor refers to its goods receipt line: the
-- decision is the purchase module's (ADR-0009); WMS only moves the bin stock.
ALTER TABLE wms.qc_inspection_lines ADD COLUMN grn_line_id uuid REFERENCES purchase.grn_lines(id);
CREATE INDEX qc_inspection_lines_grn_ix ON wms.qc_inspection_lines (grn_line_id) WHERE grn_line_id IS NOT NULL;

-- Lists are paged by id (UUIDv7, so newest first is id DESC).
CREATE INDEX asns_list_ix ON wms.asns (tenant_id, company_id, id DESC);
CREATE INDEX shipments_list_ix ON wms.shipments (tenant_id, company_id, id DESC);
CREATE INDEX counts_list_ix ON wms.counts (tenant_id, company_id, id DESC);
CREATE INDEX tasks_list_ix ON wms.tasks (tenant_id, company_id, warehouse_id, id DESC);

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
DROP INDEX IF EXISTS wms.tasks_list_ix, wms.counts_list_ix, wms.shipments_list_ix, wms.asns_list_ix, wms.qc_inspection_lines_grn_ix;
ALTER TABLE wms.qc_inspection_lines DROP COLUMN IF EXISTS grn_line_id;
DROP TABLE IF EXISTS wms.kits;
