-- +goose Up
-- Masters and stock-document additions (M2 / M3): scale barcodes, variants, promotions,
-- party addresses and contacts, customer groups, import jobs, reorder suggestions.

CREATE TABLE inventory.scale_barcode_formats (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  prefix text NOT NULL,
  item_digits int NOT NULL CHECK (item_digits BETWEEN 1 AND 10),
  value_digits int NOT NULL CHECK (value_digits BETWEEN 1 AND 10),
  value_kind text NOT NULL CHECK (value_kind IN ('weight','price')),
  decimals int NOT NULL DEFAULT 3 CHECK (decimals BETWEEN 0 AND 6),
  has_check_digit boolean NOT NULL DEFAULT true,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, prefix)
);
SELECT core.enable_rls('inventory.scale_barcode_formats');

CREATE TABLE inventory.item_attributes (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('inventory.item_attributes');

CREATE TABLE inventory.item_attribute_values (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  attribute_id uuid NOT NULL REFERENCES inventory.item_attributes(id) ON DELETE CASCADE,
  value text NOT NULL,
  sort_order int NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, attribute_id, value)
);
SELECT core.enable_rls('inventory.item_attribute_values');

CREATE TABLE inventory.promotions (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  kind text NOT NULL CHECK (kind IN ('percent','fixed','buy_x_get_y')),
  rule jsonb NOT NULL DEFAULT '{}',
  valid_from date,
  valid_to date,
  priority int NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1
);
CREATE INDEX promotions_active_ix ON inventory.promotions (tenant_id, company_id, priority DESC) WHERE is_active;
SELECT core.enable_rls('inventory.promotions');

CREATE TABLE inventory.reorder_suggestions (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  warehouse_id uuid,
  on_hand numeric(20,6) NOT NULL,
  reorder_level numeric(20,6) NOT NULL,
  suggested_qty numeric(20,6) NOT NULL,
  vendor_id uuid REFERENCES core.parties(id),
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open','ordered','dismissed')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX reorder_suggestions_open_uq ON inventory.reorder_suggestions (tenant_id, company_id, item_id) WHERE status = 'open';
SELECT core.enable_rls('inventory.reorder_suggestions');

-- Adjustments: cancellation and source bookkeeping.
ALTER TABLE inventory.adjustments
  ADD COLUMN cancelled_at timestamptz,
  ADD COLUMN cancelled_by uuid,
  ADD COLUMN cancel_reason text,
  ADD COLUMN journal_id uuid;
ALTER TABLE inventory.adjustment_lines
  ADD COLUMN entered_qty numeric(20,6),
  ADD COLUMN entered_uom_id uuid REFERENCES inventory.uoms(id);

-- Stock ledger keyset by sequence (item movement card across dates).
CREATE INDEX stock_moves_item_seq_ix ON inventory.stock_moves (tenant_id, company_id, item_id, seq);

-- ---------- parties ----------
CREATE TABLE core.customer_groups (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  price_list_id uuid REFERENCES inventory.price_lists(id),
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('core.customer_groups');

ALTER TABLE core.customer_profiles
  ADD COLUMN customer_group_id uuid REFERENCES core.customer_groups(id),
  ADD COLUMN payment_term_id uuid REFERENCES core.payment_terms(id);
ALTER TABLE core.vendor_profiles
  ADD COLUMN payment_term_id uuid REFERENCES core.payment_terms(id);

CREATE TABLE core.party_addresses (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  party_id uuid NOT NULL REFERENCES core.parties(id),
  label text NOT NULL DEFAULT 'Main',
  line1 text NOT NULL,
  line2 text,
  city text,
  region text,
  country char(2),
  postal_code text,
  is_default boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX party_addresses_party_ix ON core.party_addresses (tenant_id, party_id);
SELECT core.enable_rls('core.party_addresses');

CREATE TABLE core.party_contacts (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  party_id uuid NOT NULL REFERENCES core.parties(id),
  name text NOT NULL,
  role text,
  phone text,
  email text,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX party_contacts_party_ix ON core.party_contacts (tenant_id, party_id);
SELECT core.enable_rls('core.party_contacts');

CREATE INDEX parties_phone_trgm ON core.parties USING gin (phone gin_trgm_ops);
CREATE INDEX parties_list_ix ON core.parties (tenant_id, company_id, name, id) WHERE deleted_at IS NULL;
CREATE INDEX items_list_ix ON inventory.items (tenant_id, company_id, name, id) WHERE deleted_at IS NULL;

-- ---------- import wizard ----------
CREATE TABLE core.import_jobs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  entity text NOT NULL CHECK (entity IN ('items','parties','opening_stock')),
  file_name text,
  content text NOT NULL,
  status text NOT NULL DEFAULT 'uploaded' CHECK (status IN ('uploaded','validated','committed','failed')),
  total_rows int NOT NULL DEFAULT 0,
  ok_rows int NOT NULL DEFAULT 0,
  error_rows int NOT NULL DEFAULT 0,
  errors jsonb NOT NULL DEFAULT '[]',
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  committed_at timestamptz
);
CREATE INDEX import_jobs_company_ix ON core.import_jobs (tenant_id, company_id, created_at);
SELECT core.enable_rls('core.import_jobs');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
SELECT 1;
