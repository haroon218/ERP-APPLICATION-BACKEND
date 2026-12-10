-- +goose Up
-- ---------- recipes ----------
CREATE TABLE mfg.work_centers (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  capacity_per_day numeric(20,6) NOT NULL DEFAULT 0,
  labor_rate numeric(20,4) NOT NULL DEFAULT 0,
  machine_rate numeric(20,4) NOT NULL DEFAULT 0,
  overhead_rate numeric(20,4) NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('mfg.work_centers');

CREATE TABLE mfg.routings (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  code text NOT NULL,
  name text NOT NULL,
  is_default boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('mfg.routings');

CREATE TABLE mfg.routing_operations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  routing_id uuid NOT NULL REFERENCES mfg.routings(id) ON DELETE CASCADE,
  seq int NOT NULL,
  work_center_id uuid NOT NULL REFERENCES mfg.work_centers(id),
  description text,
  setup_minutes numeric(20,6) NOT NULL DEFAULT 0,
  run_minutes_per_unit numeric(20,6) NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, routing_id, seq)
);
SELECT core.enable_rls('mfg.routing_operations');

CREATE TABLE mfg.boms (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  code text NOT NULL,
  version int NOT NULL DEFAULT 1,
  kind text NOT NULL DEFAULT 'assembly' CHECK (kind IN ('assembly','virtual','disassembly','recipe')),
  output_qty numeric(20,6) NOT NULL DEFAULT 1 CHECK (output_qty > 0),
  output_uom_id uuid REFERENCES inventory.uoms(id),
  valid_from date,
  valid_to date,
  is_default boolean NOT NULL DEFAULT true,
  is_active boolean NOT NULL DEFAULT true,
  routing_id uuid REFERENCES mfg.routings(id),
  byproduct_method text NOT NULL DEFAULT 'none' CHECK (byproduct_method IN ('none','net_realisable','manual')),
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version_lock int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, item_id, version)
);
CREATE UNIQUE INDEX boms_default_uq ON mfg.boms (tenant_id, company_id, item_id) WHERE is_default AND is_active;
SELECT core.enable_rls('mfg.boms');

CREATE TABLE mfg.bom_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  bom_id uuid NOT NULL REFERENCES mfg.boms(id) ON DELETE CASCADE,
  line_no int NOT NULL,
  component_item_id uuid NOT NULL REFERENCES inventory.items(id),
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  qty2 numeric(20,6),
  scrap_pct numeric(9,4) NOT NULL DEFAULT 0 CHECK (scrap_pct >= 0),
  is_packing boolean NOT NULL DEFAULT false,
  count_in_net_weight boolean NOT NULL DEFAULT true,
  substitute_of uuid
);
CREATE INDEX bom_lines_bom_ix ON mfg.bom_lines (tenant_id, bom_id, line_no);
CREATE INDEX bom_lines_component_ix ON mfg.bom_lines (tenant_id, component_item_id);
SELECT core.enable_rls('mfg.bom_lines');

CREATE TABLE mfg.bom_charges (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  bom_id uuid NOT NULL REFERENCES mfg.boms(id) ON DELETE CASCADE,
  charge_type text NOT NULL CHECK (charge_type IN ('labor','packing','overhead','other')),
  description text,
  amount_per_unit numeric(20,4) NOT NULL CHECK (amount_per_unit >= 0),
  credit_role text NOT NULL DEFAULT 'wages_payable'
);
CREATE INDEX bom_charges_bom_ix ON mfg.bom_charges (tenant_id, bom_id);
SELECT core.enable_rls('mfg.bom_charges');

-- ---------- work orders ----------
CREATE TABLE mfg.work_orders (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  bom_id uuid NOT NULL REFERENCES mfg.boms(id),
  routing_id uuid REFERENCES mfg.routings(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  qty_planned numeric(20,6) NOT NULL CHECK (qty_planned > 0),
  qty_done numeric(20,6) NOT NULL DEFAULT 0,
  qty_scrap numeric(20,6) NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'planned' CHECK (status IN ('planned','released','in_progress','done','closed','cancelled')),
  planned_start date,
  planned_end date,
  sales_order_line_id uuid,
  backflush boolean NOT NULL DEFAULT true,
  wip_issued numeric(20,4) NOT NULL DEFAULT 0,
  wip_relieved numeric(20,4) NOT NULL DEFAULT 0,
  standard_cost numeric(20,4) NOT NULL DEFAULT 0,
  actual_cost numeric(20,4) NOT NULL DEFAULT 0,
  variance numeric(20,4) NOT NULL DEFAULT 0,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX work_orders_open_ix ON mfg.work_orders (tenant_id, company_id, status) WHERE status IN ('planned','released','in_progress');
CREATE INDEX work_orders_date_ix ON mfg.work_orders (tenant_id, company_id, doc_date, id);
SELECT core.enable_rls('mfg.work_orders');

CREATE TABLE mfg.work_order_materials (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  work_order_id uuid NOT NULL REFERENCES mfg.work_orders(id) ON DELETE CASCADE,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  qty_required numeric(20,6) NOT NULL,
  qty_issued numeric(20,6) NOT NULL DEFAULT 0,
  cost_issued numeric(20,4) NOT NULL DEFAULT 0
);
CREATE INDEX work_order_materials_wo_ix ON mfg.work_order_materials (tenant_id, work_order_id);
SELECT core.enable_rls('mfg.work_order_materials');

CREATE TABLE mfg.work_order_operations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  work_order_id uuid NOT NULL REFERENCES mfg.work_orders(id) ON DELETE CASCADE,
  operation_seq int NOT NULL,
  work_center_id uuid NOT NULL REFERENCES mfg.work_centers(id),
  planned_minutes numeric(20,6) NOT NULL DEFAULT 0,
  actual_minutes numeric(20,6) NOT NULL DEFAULT 0,
  charged_minutes numeric(20,6) NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','in_progress','done')),
  worker_id uuid,
  UNIQUE (tenant_id, work_order_id, operation_seq)
);
SELECT core.enable_rls('mfg.work_order_operations');

-- ---------- transformations: assemble, unpack, break bulk, mix, repack, work-order output ----------
CREATE TABLE mfg.transformations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  kind text NOT NULL CHECK (kind IN ('assemble','disassemble','break_bulk','mix','repack','work_order','subcontract')),
  bom_id uuid REFERENCES mfg.boms(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  alloc_method text NOT NULL DEFAULT 'qty' CHECK (alloc_method IN ('qty','weight','sales_value','manual')),
  input_cost numeric(20,4) NOT NULL DEFAULT 0,
  charge_cost numeric(20,4) NOT NULL DEFAULT 0,
  output_cost numeric(20,4) NOT NULL DEFAULT 0,
  waste_cost numeric(20,4) NOT NULL DEFAULT 0,
  loss_cost numeric(20,4) NOT NULL DEFAULT 0,
  yield_pct numeric(9,4) NOT NULL DEFAULT 100,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','posted','cancelled')),
  work_order_id uuid REFERENCES mfg.work_orders(id),
  ref_transformation_id uuid REFERENCES mfg.transformations(id),
  journal_id uuid,
  notes text,
  posted_at timestamptz,
  posted_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX transformations_date_ix ON mfg.transformations (tenant_id, company_id, doc_date, id);
CREATE INDEX transformations_wo_ix ON mfg.transformations (tenant_id, work_order_id) WHERE work_order_id IS NOT NULL;
SELECT core.enable_rls('mfg.transformations');

CREATE TABLE mfg.transformation_inputs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  transformation_id uuid NOT NULL REFERENCES mfg.transformations(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  entered_qty numeric(20,6) NOT NULL,
  entered_uom_id uuid REFERENCES inventory.uoms(id),
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  unit_cost numeric(20,10) NOT NULL DEFAULT 0,
  cost_total numeric(20,4) NOT NULL DEFAULT 0
);
CREATE INDEX transformation_inputs_doc_ix ON mfg.transformation_inputs (tenant_id, transformation_id, line_no);
CREATE INDEX transformation_inputs_item_ix ON mfg.transformation_inputs (tenant_id, item_id);
SELECT core.enable_rls('mfg.transformation_inputs');

CREATE TABLE mfg.transformation_outputs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  transformation_id uuid NOT NULL REFERENCES mfg.transformations(id),
  line_no int NOT NULL,
  item_id uuid REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  entered_qty numeric(20,6) NOT NULL,
  entered_uom_id uuid REFERENCES inventory.uoms(id),
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  is_waste boolean NOT NULL DEFAULT false,
  waste_absorbs_cost boolean NOT NULL DEFAULT false,
  alloc_basis numeric(20,6) NOT NULL DEFAULT 0,
  unit_cost numeric(20,10) NOT NULL DEFAULT 0,
  cost_total numeric(20,4) NOT NULL DEFAULT 0,
  reason_code_id uuid REFERENCES inventory.reason_codes(id),
  CHECK (is_waste OR item_id IS NOT NULL)
);
CREATE INDEX transformation_outputs_doc_ix ON mfg.transformation_outputs (tenant_id, transformation_id, line_no);
CREATE INDEX transformation_outputs_item_ix ON mfg.transformation_outputs (tenant_id, item_id, lot_id);
SELECT core.enable_rls('mfg.transformation_outputs');

CREATE TABLE mfg.transformation_charges (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  transformation_id uuid NOT NULL REFERENCES mfg.transformations(id),
  line_no int NOT NULL,
  charge_type text NOT NULL CHECK (charge_type IN ('labor','packing','overhead','other')),
  description text,
  amount numeric(20,4) NOT NULL CHECK (amount >= 0),
  credit_role text,
  credit_account_id uuid REFERENCES acct.accounts(id),
  party_id uuid REFERENCES core.parties(id),
  to_loss boolean NOT NULL DEFAULT false,
  loss_role text
);
CREATE INDEX transformation_charges_doc_ix ON mfg.transformation_charges (tenant_id, transformation_id);
SELECT core.enable_rls('mfg.transformation_charges');

CREATE TABLE mfg.lot_genealogy (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  parent_lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  parent_item_id uuid NOT NULL,
  child_lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  child_item_id uuid NOT NULL,
  transformation_id uuid NOT NULL REFERENCES mfg.transformations(id),
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  cost numeric(20,4) NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX lot_genealogy_child_ix ON mfg.lot_genealogy (tenant_id, company_id, child_lot_id, child_item_id);
CREATE INDEX lot_genealogy_parent_ix ON mfg.lot_genealogy (tenant_id, company_id, parent_lot_id, parent_item_id);
CREATE INDEX lot_genealogy_doc_ix ON mfg.lot_genealogy (tenant_id, transformation_id);
SELECT core.enable_rls('mfg.lot_genealogy');

-- ---------- MRP ----------
CREATE TABLE mfg.mrp_runs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  run_date date NOT NULL,
  horizon_days int NOT NULL DEFAULT 30,
  status text NOT NULL DEFAULT 'done' CHECK (status IN ('running','done','failed')),
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
SELECT core.enable_rls('mfg.mrp_runs');

CREATE TABLE mfg.mrp_suggestions (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  mrp_run_id uuid NOT NULL REFERENCES mfg.mrp_runs(id) ON DELETE CASCADE,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  kind text NOT NULL CHECK (kind IN ('purchase','produce')),
  qty numeric(20,6) NOT NULL,
  need_date date NOT NULL,
  source jsonb NOT NULL DEFAULT '{}',
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open','accepted','dismissed'))
);
CREATE INDEX mrp_suggestions_run_ix ON mfg.mrp_suggestions (tenant_id, mrp_run_id);
SELECT core.enable_rls('mfg.mrp_suggestions');

-- ---------- subcontracting ----------
CREATE TABLE mfg.subcontract_orders (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  vendor_id uuid NOT NULL REFERENCES core.parties(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  qty_ordered numeric(20,6) NOT NULL CHECK (qty_ordered > 0),
  qty_received numeric(20,6) NOT NULL DEFAULT 0,
  fee_per_unit numeric(20,4) NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','sent','partially_received','received','cancelled')),
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
SELECT core.enable_rls('mfg.subcontract_orders');

CREATE TABLE mfg.subcontract_order_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  subcontract_order_id uuid NOT NULL REFERENCES mfg.subcontract_orders(id) ON DELETE CASCADE,
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  qty_consumed numeric(20,6) NOT NULL DEFAULT 0
);
CREATE INDEX subcontract_order_lines_ix ON mfg.subcontract_order_lines (tenant_id, subcontract_order_id);
SELECT core.enable_rls('mfg.subcontract_order_lines');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
SELECT 1;
