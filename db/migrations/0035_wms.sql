-- +goose Up
CREATE TABLE wms.bins (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  parent_id uuid REFERENCES wms.bins(id),
  level text NOT NULL CHECK (level IN ('zone','aisle','rack','shelf','bin')),
  depth int NOT NULL DEFAULT 1,
  code text NOT NULL,
  path text NOT NULL,
  bin_type text NOT NULL DEFAULT 'bulk' CHECK (bin_type IN ('pick','bulk','reserve','receiving','staging','qc','returns','damaged')),
  capacity_qty numeric(20,6),
  capacity_weight numeric(20,6),
  capacity_volume numeric(20,6),
  pick_sequence int NOT NULL DEFAULT 0,
  frozen boolean NOT NULL DEFAULT false,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz
);
CREATE UNIQUE INDEX bins_code_uq ON wms.bins (tenant_id, warehouse_id, code) WHERE deleted_at IS NULL;
CREATE INDEX bins_path_ix ON wms.bins (tenant_id, warehouse_id, path text_pattern_ops);
CREATE INDEX bins_type_ix ON wms.bins (tenant_id, warehouse_id, bin_type, pick_sequence) WHERE level = 'bin' AND deleted_at IS NULL;
SELECT core.enable_rls('wms.bins');

-- Bin-level stock. The stock ledger (inventory.stock_balances) holds quantity per item, lot,
-- warehouse and state; this table says in which bin that quantity sits. Stock that is in the
-- ledger but in no bin is "unassigned" (received, not yet put away).
CREATE TABLE wms.bin_stock (
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  bin_id uuid NOT NULL REFERENCES wms.bins(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  state text NOT NULL DEFAULT 'available' CHECK (state IN ('available','qc','damaged','in_transit','on_approval')),
  qty numeric(20,6) NOT NULL DEFAULT 0 CHECK (qty >= 0),
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, company_id, bin_id, item_id, lot_id, state)
);
CREATE INDEX bin_stock_item_ix ON wms.bin_stock (tenant_id, company_id, warehouse_id, item_id, lot_id, state) WHERE qty > 0;
SELECT core.enable_rls('wms.bin_stock');

CREATE TABLE wms.putaway_rules (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  priority int NOT NULL DEFAULT 100,
  item_id uuid REFERENCES inventory.items(id),
  category_id uuid REFERENCES inventory.item_categories(id),
  strategy text NOT NULL CHECK (strategy IN ('fixed_bin','consolidate','nearest_empty','by_category')),
  bin_id uuid REFERENCES wms.bins(id),
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  CHECK (strategy <> 'fixed_bin' OR bin_id IS NOT NULL)
);
CREATE INDEX putaway_rules_ix ON wms.putaway_rules (tenant_id, warehouse_id, priority) WHERE is_active;
SELECT core.enable_rls('wms.putaway_rules');

CREATE TABLE wms.asns (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  vendor_id uuid REFERENCES core.parties(id),
  source_type text,
  source_id uuid,
  expected_date date,
  over_pct numeric(9,4) NOT NULL DEFAULT 0 CHECK (over_pct >= 0),
  under_pct numeric(9,4) NOT NULL DEFAULT 0 CHECK (under_pct >= 0),
  status text NOT NULL DEFAULT 'expected' CHECK (status IN ('expected','arrived','receiving','received','short_closed','cancelled')),
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX asns_open_ix ON wms.asns (tenant_id, company_id, warehouse_id, expected_date) WHERE status IN ('expected','arrived','receiving');
SELECT core.enable_rls('wms.asns');

CREATE TABLE wms.asn_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  asn_id uuid NOT NULL REFERENCES wms.asns(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_no text,
  source_line_id uuid,
  qty_expected numeric(20,6) NOT NULL CHECK (qty_expected > 0),
  qty_received numeric(20,6) NOT NULL DEFAULT 0
);
CREATE INDEX asn_lines_doc_ix ON wms.asn_lines (tenant_id, asn_id);
SELECT core.enable_rls('wms.asn_lines');

CREATE TABLE wms.gate_entries (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  asn_id uuid REFERENCES wms.asns(id),
  doc_no text NOT NULL,
  vehicle_no text NOT NULL,
  driver_name text,
  driver_phone text,
  time_in timestamptz NOT NULL DEFAULT now(),
  time_out timestamptz,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  UNIQUE (tenant_id, company_id, doc_no)
);
SELECT core.enable_rls('wms.gate_entries');

CREATE TABLE wms.qc_inspections (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  source_type text,
  source_id uuid,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','posted','cancelled')),
  inspector_id uuid,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  UNIQUE (tenant_id, company_id, doc_no)
);
SELECT core.enable_rls('wms.qc_inspections');

CREATE TABLE wms.qc_inspection_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  inspection_id uuid NOT NULL REFERENCES wms.qc_inspections(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  bin_id uuid REFERENCES wms.bins(id),
  qty_accepted numeric(20,6) NOT NULL DEFAULT 0 CHECK (qty_accepted >= 0),
  qty_rejected numeric(20,6) NOT NULL DEFAULT 0 CHECK (qty_rejected >= 0),
  qty_quarantined numeric(20,6) NOT NULL DEFAULT 0 CHECK (qty_quarantined >= 0),
  reason text
);
CREATE INDEX qc_inspection_lines_doc_ix ON wms.qc_inspection_lines (tenant_id, inspection_id);
SELECT core.enable_rls('wms.qc_inspection_lines');

CREATE TABLE wms.waves (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  doc_no text NOT NULL,
  strategy text NOT NULL CHECK (strategy IN ('single','batch','wave','zone','cluster')),
  status text NOT NULL DEFAULT 'released' CHECK (status IN ('planned','released','done','cancelled')),
  zone_bin_id uuid REFERENCES wms.bins(id),
  released_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
SELECT core.enable_rls('wms.waves');

CREATE TABLE wms.tasks (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  task_type text NOT NULL CHECK (task_type IN ('putaway','pick','replenish','count','pack')),
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open','assigned','in_progress','short','done','cancelled')),
  priority int NOT NULL DEFAULT 100,
  assigned_to uuid,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  state text NOT NULL DEFAULT 'available',
  from_bin_id uuid REFERENCES wms.bins(id),
  to_bin_id uuid REFERENCES wms.bins(id),
  suggested_bin_id uuid REFERENCES wms.bins(id),
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  qty_done numeric(20,6) NOT NULL DEFAULT 0 CHECK (qty_done >= 0),
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  wave_id uuid REFERENCES wms.waves(id),
  tote text,
  cross_dock boolean NOT NULL DEFAULT false,
  source_type text,
  source_id uuid,
  source_line_id uuid,
  started_at timestamptz,
  done_at timestamptz,
  done_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1
);
CREATE INDEX tasks_worker_open_ix ON wms.tasks (tenant_id, assigned_to, priority, created_at) WHERE status IN ('open','assigned','in_progress');
CREATE INDEX tasks_open_ix ON wms.tasks (tenant_id, company_id, warehouse_id, task_type) WHERE status IN ('open','assigned','in_progress');
CREATE INDEX tasks_source_ix ON wms.tasks (tenant_id, source_type, source_id);
CREATE INDEX tasks_wave_ix ON wms.tasks (tenant_id, wave_id) WHERE wave_id IS NOT NULL;
CREATE INDEX tasks_done_ix ON wms.tasks (tenant_id, company_id, done_at) WHERE done_at IS NOT NULL;
CREATE UNIQUE INDEX tasks_one_open_replenish_uq ON wms.tasks (tenant_id, item_id, to_bin_id)
  WHERE task_type = 'replenish' AND status IN ('open','assigned','in_progress');
SELECT core.enable_rls('wms.tasks');

CREATE TABLE wms.shipments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  source_type text,
  source_id uuid,
  carrier text,
  vehicle_no text,
  tracking_no text,
  status text NOT NULL DEFAULT 'dispatched' CHECK (status IN ('dispatched','delivered','cancelled')),
  dispatched_at timestamptz NOT NULL DEFAULT now(),
  delivered_at timestamptz,
  pod_ref text,
  received_by text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX shipments_date_ix ON wms.shipments (tenant_id, company_id, doc_date, id);
SELECT core.enable_rls('wms.shipments');

CREATE TABLE wms.packages (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  doc_no text NOT NULL,
  source_type text,
  source_id uuid,
  wave_id uuid REFERENCES wms.waves(id),
  bin_id uuid REFERENCES wms.bins(id),
  carton_type text,
  weight numeric(20,6),
  length numeric(20,6),
  width numeric(20,6),
  height numeric(20,6),
  tracking_no text,
  status text NOT NULL DEFAULT 'packed' CHECK (status IN ('packed','shipped','cancelled')),
  shipment_id uuid REFERENCES wms.shipments(id),
  packed_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX packages_source_ix ON wms.packages (tenant_id, source_type, source_id);
SELECT core.enable_rls('wms.packages');

CREATE TABLE wms.package_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  package_id uuid NOT NULL REFERENCES wms.packages(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  qty2 numeric(20,6) NOT NULL DEFAULT 0
);
CREATE INDEX package_lines_doc_ix ON wms.package_lines (tenant_id, package_id);
SELECT core.enable_rls('wms.package_lines');

CREATE TABLE wms.counts (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  scheduled_date date,
  kind text NOT NULL CHECK (kind IN ('cycle','full')),
  is_blind boolean NOT NULL DEFAULT false,
  frozen boolean NOT NULL DEFAULT false,
  tolerance_pct numeric(9,4) NOT NULL DEFAULT 0 CHECK (tolerance_pct >= 0),
  status text NOT NULL DEFAULT 'counting' CHECK (status IN ('draft','counting','review','posted','cancelled')),
  posted_at timestamptz,
  posted_by uuid,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX counts_due_ix ON wms.counts (tenant_id, company_id, scheduled_date) WHERE status IN ('draft','counting','review');
SELECT core.enable_rls('wms.counts');

CREATE TABLE wms.count_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  count_id uuid NOT NULL REFERENCES wms.counts(id),
  line_no int NOT NULL,
  -- zero UUID = stock that is in the ledger but in no bin
  bin_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  system_qty numeric(20,6) NOT NULL DEFAULT 0,
  counted_qty numeric(20,6),
  recount_qty numeric(20,6),
  counted_qty2 numeric(20,6),
  variance numeric(20,6),
  variance_value numeric(20,4),
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','counted','recount','final')),
  counted_by uuid,
  counted_at timestamptz
);
CREATE INDEX count_lines_doc_ix ON wms.count_lines (tenant_id, count_id);
SELECT core.enable_rls('wms.count_lines');

CREATE TABLE wms.replenishment_rules (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  pick_bin_id uuid NOT NULL REFERENCES wms.bins(id),
  min_qty numeric(20,6) NOT NULL CHECK (min_qty >= 0),
  max_qty numeric(20,6) NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, item_id, pick_bin_id),
  CHECK (max_qty > min_qty)
);
SELECT core.enable_rls('wms.replenishment_rules');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
DROP TABLE IF EXISTS wms.replenishment_rules, wms.count_lines, wms.counts, wms.package_lines, wms.packages, wms.shipments,
  wms.tasks, wms.waves, wms.qc_inspection_lines, wms.qc_inspections, wms.gate_entries, wms.asn_lines, wms.asns,
  wms.putaway_rules, wms.bin_stock, wms.bins CASCADE;
