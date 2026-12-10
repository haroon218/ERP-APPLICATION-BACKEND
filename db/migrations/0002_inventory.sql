-- +goose Up
CREATE TABLE inventory.uom_categories (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  code text NOT NULL,
  name text NOT NULL,
  UNIQUE (tenant_id, code)
);
SELECT core.enable_rls('inventory.uom_categories');

CREATE TABLE inventory.uoms (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  category_id uuid NOT NULL REFERENCES inventory.uom_categories(id),
  code text NOT NULL,
  name text NOT NULL,
  factor_to_ref numeric(20,10) NOT NULL DEFAULT 1 CHECK (factor_to_ref > 0),
  precision int NOT NULL DEFAULT 0 CHECK (precision BETWEEN 0 AND 6),
  rounding text NOT NULL DEFAULT 'half_up' CHECK (rounding IN ('half_up','down','up')),
  UNIQUE (tenant_id, code)
);
SELECT core.enable_rls('inventory.uoms');

CREATE TABLE inventory.item_categories (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  parent_id uuid REFERENCES inventory.item_categories(id),
  path text NOT NULL DEFAULT '/',
  code text NOT NULL,
  name text NOT NULL,
  attributes jsonb NOT NULL DEFAULT '[]',
  valuation_method text CHECK (valuation_method IN ('wavg','fifo','fefo','standard','specific')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz
);
CREATE UNIQUE INDEX item_categories_code_uq ON inventory.item_categories (tenant_id, company_id, code) WHERE deleted_at IS NULL;
CREATE INDEX item_categories_path_ix ON inventory.item_categories (tenant_id, company_id, path text_pattern_ops);
SELECT core.enable_rls('inventory.item_categories');

CREATE TABLE inventory.brands (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  UNIQUE (tenant_id, company_id, name)
);
SELECT core.enable_rls('inventory.brands');

CREATE TABLE inventory.items (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  description text,
  item_type text NOT NULL DEFAULT 'stockable' CHECK (item_type IN ('stockable','consumable','service','raw_material','semi_finished','finished_good','kit','combo','digital','asset','non_inventory')),
  category_id uuid REFERENCES inventory.item_categories(id),
  brand_id uuid REFERENCES inventory.brands(id),
  base_uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  purchase_uom_id uuid REFERENCES inventory.uoms(id),
  sales_uom_id uuid REFERENCES inventory.uoms(id),
  template_id uuid REFERENCES inventory.items(id),
  variant_values jsonb NOT NULL DEFAULT '{}',
  tracking text NOT NULL DEFAULT 'none' CHECK (tracking IN ('none','lot','serial')),
  has_expiry boolean NOT NULL DEFAULT false,
  shelf_life_days int,
  track_mode text NOT NULL DEFAULT 'qty_only' CHECK (track_mode IN ('qty_only','dual')),
  secondary_uom_id uuid REFERENCES inventory.uoms(id),
  std_qty2_per_qty numeric(20,10),
  count_method text NOT NULL DEFAULT 'weight_only' CHECK (count_method IN ('weight_only','sample','full','vendor_std','per_piece_tag')),
  valuation_method text CHECK (valuation_method IN ('wavg','fifo','fefo','standard','specific')),
  cost_by_lot boolean NOT NULL DEFAULT false,
  standard_cost numeric(20,10) NOT NULL DEFAULT 0,
  last_cost numeric(20,10) NOT NULL DEFAULT 0,
  sale_price numeric(20,10) NOT NULL DEFAULT 0,
  min_price numeric(20,10),
  hs_code text,
  reorder_level numeric(20,6),
  min_qty numeric(20,6),
  max_qty numeric(20,6),
  safety_stock numeric(20,6),
  lead_time_days int,
  weight numeric(20,6),
  volume numeric(20,6),
  is_purchased boolean NOT NULL DEFAULT true,
  is_sold boolean NOT NULL DEFAULT true,
  is_manufactured boolean NOT NULL DEFAULT false,
  features jsonb NOT NULL DEFAULT '{}',
  status text NOT NULL DEFAULT 'active' CHECK (status IN ('draft','active','blocked','discontinued')),
  custom jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz,
  CHECK (track_mode = 'qty_only' OR secondary_uom_id IS NOT NULL)
);
CREATE UNIQUE INDEX items_code_uq ON inventory.items (tenant_id, company_id, code) WHERE deleted_at IS NULL;
CREATE INDEX items_name_trgm ON inventory.items USING gin (name gin_trgm_ops);
CREATE INDEX items_category_ix ON inventory.items (tenant_id, company_id, category_id);
CREATE INDEX items_template_ix ON inventory.items (tenant_id, template_id) WHERE template_id IS NOT NULL;
SELECT core.enable_rls('inventory.items');

CREATE TABLE inventory.item_uoms (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  factor numeric(20,10) NOT NULL CHECK (factor > 0),
  is_purchase_default boolean NOT NULL DEFAULT false,
  is_sales_default boolean NOT NULL DEFAULT false,
  sale_price numeric(20,10),
  UNIQUE (tenant_id, item_id, uom_id)
);
SELECT core.enable_rls('inventory.item_uoms');

CREATE TABLE inventory.item_barcodes (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  uom_id uuid REFERENCES inventory.uoms(id),
  barcode text NOT NULL,
  kind text NOT NULL DEFAULT 'ean13' CHECK (kind IN ('ean13','upc','code128','qr','scale','tag')),
  serial_id uuid,
  UNIQUE (tenant_id, company_id, barcode)
);
SELECT core.enable_rls('inventory.item_barcodes');

CREATE TABLE inventory.item_vendors (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  party_id uuid NOT NULL REFERENCES core.parties(id),
  vendor_item_code text,
  last_price numeric(20,10),
  lead_time_days int,
  is_preferred boolean NOT NULL DEFAULT false,
  UNIQUE (tenant_id, item_id, party_id)
);
SELECT core.enable_rls('inventory.item_vendors');

CREATE TABLE inventory.price_lists (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  currency_code char(3) NOT NULL DEFAULT 'PKR',
  kind text NOT NULL DEFAULT 'sale' CHECK (kind IN ('sale','purchase')),
  branch_id uuid,
  valid_from date,
  valid_to date,
  is_default boolean NOT NULL DEFAULT false,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('inventory.price_lists');

CREATE TABLE inventory.price_list_items (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  price_list_id uuid NOT NULL REFERENCES inventory.price_lists(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  min_qty numeric(20,6) NOT NULL DEFAULT 0,
  price numeric(20,10) NOT NULL,
  valid_from date,
  valid_to date
);
CREATE INDEX price_list_items_ix ON inventory.price_list_items (tenant_id, price_list_id, item_id, uom_id, min_qty);
SELECT core.enable_rls('inventory.price_list_items');

CREATE TABLE inventory.reason_codes (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  kind text NOT NULL CHECK (kind IN ('damage','theft','expiry','found','correction','waste','sample')),
  account_role text NOT NULL,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('inventory.reason_codes');

CREATE TABLE inventory.lots (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_no text NOT NULL,
  vendor_id uuid REFERENCES core.parties(id),
  source_type text,
  source_id uuid,
  mfg_date date,
  expiry_date date,
  avg_qty2_per_qty numeric(20,10),
  attributes jsonb NOT NULL DEFAULT '{}',
  status text NOT NULL DEFAULT 'ok' CHECK (status IN ('ok','quarantine','blocked','expired')),
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, item_id, lot_no)
);
CREATE INDEX lots_expiry_ix ON inventory.lots (tenant_id, company_id, expiry_date) WHERE expiry_date IS NOT NULL;
SELECT core.enable_rls('inventory.lots');

CREATE TABLE inventory.serials (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  serial_no text NOT NULL,
  lot_id uuid,
  status text NOT NULL DEFAULT 'in_stock' CHECK (status IN ('in_stock','sold','returned','scrapped')),
  warehouse_id uuid,
  weight numeric(20,6),
  cost numeric(20,4) NOT NULL DEFAULT 0,
  warranty_until date,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, item_id, serial_no)
);
SELECT core.enable_rls('inventory.serials');

-- ---------- ledger ----------
CREATE SEQUENCE inventory.stock_move_seq;

CREATE TABLE inventory.stock_moves (
  id uuid NOT NULL,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  move_date date NOT NULL,
  posted_at timestamptz NOT NULL DEFAULT now(),
  seq bigint NOT NULL DEFAULT nextval('inventory.stock_move_seq'),
  item_id uuid NOT NULL,
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  serial_id uuid,
  warehouse_id uuid NOT NULL,
  bin_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  state text NOT NULL DEFAULT 'available' CHECK (state IN ('available','qc','damaged','in_transit','on_approval')),
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  unit_cost numeric(20,10) NOT NULL DEFAULT 0,
  value numeric(20,4) NOT NULL DEFAULT 0,
  pool_neutral boolean NOT NULL DEFAULT false,
  move_type text NOT NULL CHECK (move_type IN ('purchase','purchase_return','sale','sale_return','adjust_in','adjust_out','transfer_out','transfer_in','consume','produce','waste','approval_out','approval_in','opening','revalue','weight_variance','bin_move','state_change')),
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  source_line_id uuid,
  party_id uuid,
  reverses_move_id uuid,
  created_by uuid,
  PRIMARY KEY (id, move_date)
) PARTITION BY RANGE (move_date);
CREATE TABLE inventory.stock_moves_default PARTITION OF inventory.stock_moves DEFAULT;
SELECT core.ensure_partitions('inventory.stock_moves', date '2026-01-01', 36);
CREATE INDEX stock_moves_item_ix ON inventory.stock_moves (tenant_id, company_id, item_id, move_date, seq);
CREATE INDEX stock_moves_source_ix ON inventory.stock_moves (tenant_id, source_type, source_id);
CREATE INDEX stock_moves_lot_ix ON inventory.stock_moves (tenant_id, company_id, lot_id) WHERE lot_id <> '00000000-0000-0000-0000-000000000000';
CREATE INDEX stock_moves_posted_brin ON inventory.stock_moves USING brin (posted_at);
SELECT core.enable_rls('inventory.stock_moves');
CREATE TRIGGER stock_moves_append_only BEFORE UPDATE OR DELETE ON inventory.stock_moves
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

-- +goose StatementBegin
CREATE FUNCTION inventory.stock_moves_period_check() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM core.assert_period_open(NEW.tenant_id, NEW.company_id, NEW.move_date);
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER stock_moves_period BEFORE INSERT ON inventory.stock_moves
  FOR EACH ROW EXECUTE FUNCTION inventory.stock_moves_period_check();

CREATE TABLE inventory.stock_balances (
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  bin_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  state text NOT NULL DEFAULT 'available',
  qty numeric(20,6) NOT NULL DEFAULT 0,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  reserved_qty numeric(20,6) NOT NULL DEFAULT 0,
  allow_negative boolean NOT NULL DEFAULT false,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, company_id, item_id, lot_id, warehouse_id, bin_id, state),
  CONSTRAINT stock_balances_no_negative CHECK (allow_negative OR qty >= 0)
);
SELECT core.enable_rls('inventory.stock_balances');

CREATE TABLE inventory.cost_pools (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  qty numeric(20,6) NOT NULL DEFAULT 0,
  value numeric(20,4) NOT NULL DEFAULT 0,
  avg_cost numeric(20,10) NOT NULL DEFAULT 0,
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, item_id, lot_id)
);
SELECT core.enable_rls('inventory.cost_pools');

CREATE TABLE inventory.cost_layers (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  cost_pool_id uuid NOT NULL REFERENCES inventory.cost_pools(id),
  received_date date NOT NULL,
  expiry_date date,
  seq bigint NOT NULL DEFAULT nextval('inventory.stock_move_seq'),
  source_move_id uuid,
  qty_in numeric(20,6) NOT NULL,
  qty_left numeric(20,6) NOT NULL,
  value_in numeric(20,4) NOT NULL,
  value_left numeric(20,4) NOT NULL
);
CREATE INDEX cost_layers_open_ix ON inventory.cost_layers (tenant_id, cost_pool_id, received_date, seq) WHERE qty_left > 0;
SELECT core.enable_rls('inventory.cost_layers');

CREATE TABLE inventory.stock_reservations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  item_id uuid NOT NULL,
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  warehouse_id uuid NOT NULL,
  qty numeric(20,6) NOT NULL,
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  source_line_id uuid,
  expires_at timestamptz,
  released_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX stock_reservations_open_ix ON inventory.stock_reservations (tenant_id, company_id, item_id) WHERE released_at IS NULL;
SELECT core.enable_rls('inventory.stock_reservations');

CREATE TABLE inventory.adjustments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  kind text NOT NULL CHECK (kind IN ('adjust','write_off','opening','count')),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  reason_code_id uuid REFERENCES inventory.reason_codes(id),
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','submitted','approved','posted','cancelled')),
  total_value numeric(20,4) NOT NULL DEFAULT 0,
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
CREATE INDEX adjustments_date_ix ON inventory.adjustments (tenant_id, company_id, doc_date, id);
SELECT core.enable_rls('inventory.adjustments');

CREATE TABLE inventory.adjustment_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  adjustment_id uuid NOT NULL REFERENCES inventory.adjustments(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  qty_delta numeric(20,6) NOT NULL,
  qty2_delta numeric(20,6) NOT NULL DEFAULT 0,
  unit_cost numeric(20,10),
  value numeric(20,4) NOT NULL DEFAULT 0,
  reason_code_id uuid REFERENCES inventory.reason_codes(id),
  note text
);
CREATE INDEX adjustment_lines_doc_ix ON inventory.adjustment_lines (tenant_id, adjustment_id);
SELECT core.enable_rls('inventory.adjustment_lines');

CREATE TABLE inventory.transfers (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  from_warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  to_warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','shipped','partially_received','received','cancelled')),
  shipped_at timestamptz,
  received_at timestamptz,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
SELECT core.enable_rls('inventory.transfers');

CREATE TABLE inventory.transfer_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  transfer_id uuid NOT NULL REFERENCES inventory.transfers(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  qty_received numeric(20,6) NOT NULL DEFAULT 0
);
SELECT core.enable_rls('inventory.transfer_lines');

CREATE TABLE inventory.weight_variances (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  doc_date date NOT NULL,
  item_id uuid NOT NULL,
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  source_line_id uuid,
  expected_qty2 numeric(20,6) NOT NULL,
  actual_qty2 numeric(20,6) NOT NULL,
  diff_qty2 numeric(20,6) NOT NULL,
  value numeric(20,4) NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX weight_variances_item_ix ON inventory.weight_variances (tenant_id, company_id, item_id, doc_date);
SELECT core.enable_rls('inventory.weight_variances');

CREATE TABLE inventory.repost_queue (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  cost_pool_id uuid NOT NULL REFERENCES inventory.cost_pools(id),
  from_date date NOT NULL,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','running','done','failed')),
  error text,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX repost_queue_pending_ix ON inventory.repost_queue (created_at) WHERE status = 'pending';
SELECT core.enable_rls('inventory.repost_queue');

CREATE TABLE inventory.daily_stock_snapshot (
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  snapshot_date date NOT NULL,
  item_id uuid NOT NULL,
  warehouse_id uuid NOT NULL,
  qty numeric(20,6) NOT NULL,
  value numeric(20,4) NOT NULL,
  PRIMARY KEY (tenant_id, company_id, snapshot_date, item_id, warehouse_id)
);
SELECT core.enable_rls('inventory.daily_stock_snapshot');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves FROM erp_app;
REVOKE UPDATE, DELETE ON audit.audit_log FROM erp_app;

-- +goose Down
SELECT 1;
