-- +goose Up
-- Point of sale (docs/10-pos.md). A POS receipt is a sales.invoices row of kind 'pos' with shift_id set
-- (ADR-0006); the tables here hold terminals, shifts, cash movements, held carts and offline sync.

CREATE TABLE pos.terminals (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid REFERENCES core.branches(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  code text NOT NULL,
  name text NOT NULL,
  -- printer settings: {"paper": "thermal80", "template_id": "...", "copies": 1, "open_drawer": true, "agent_url": "..."}
  printer jsonb NOT NULL DEFAULT '{}',
  -- the largest line discount a cashier may give without pos.discount.override (NULL = no POS limit)
  max_line_discount_pct numeric(9,4) CHECK (max_line_discount_pct IS NULL OR max_line_discount_pct BETWEEN 0 AND 100),
  -- a cash variance above this needs pos.shift.approve_variance at close (0 = any variance is allowed)
  variance_threshold numeric(20,4) NOT NULL DEFAULT 0 CHECK (variance_threshold >= 0),
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('pos.terminals');

CREATE TABLE pos.shifts (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  terminal_id uuid NOT NULL REFERENCES pos.terminals(id),
  shift_no int NOT NULL,
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open','closed')),
  business_date date NOT NULL,
  opening_float numeric(20,4) NOT NULL DEFAULT 0 CHECK (opening_float >= 0),
  opened_at timestamptz NOT NULL DEFAULT now(),
  opened_by uuid,
  closed_at timestamptz,
  closed_by uuid,
  expected_cash numeric(20,4),
  counted_cash numeric(20,4),
  variance numeric(20,4),
  denominations jsonb,
  variance_journal_id uuid,
  variance_approved_by uuid,
  z_report jsonb,
  notes text,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, terminal_id, shift_no)
);
-- One open shift per terminal (docs/04 §17).
CREATE UNIQUE INDEX shifts_one_open_uq ON pos.shifts (tenant_id, terminal_id) WHERE status = 'open';
CREATE INDEX shifts_company_ix ON pos.shifts (tenant_id, company_id, business_date, id);
SELECT core.enable_rls('pos.shifts');

-- Cash in (float top-up), out (petty payout) and drop (cash to the safe or the bank).
CREATE TABLE pos.cash_movements (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  shift_id uuid NOT NULL REFERENCES pos.shifts(id),
  kind text NOT NULL CHECK (kind IN ('in','out','drop')),
  amount numeric(20,4) NOT NULL CHECK (amount > 0),
  account_id uuid REFERENCES acct.accounts(id),
  reason text,
  journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX cash_movements_shift_ix ON pos.cash_movements (tenant_id, shift_id);
SELECT core.enable_rls('pos.cash_movements');

-- One row per receipt sold through the POS: what the customer handed over and the change given.
CREATE TABLE pos.receipts (
  invoice_id uuid PRIMARY KEY REFERENCES sales.invoices(id),
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  shift_id uuid NOT NULL REFERENCES pos.shifts(id),
  terminal_id uuid NOT NULL REFERENCES pos.terminals(id),
  cash_received numeric(20,4) NOT NULL DEFAULT 0,
  change_due numeric(20,4) NOT NULL DEFAULT 0,
  offline boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX receipts_shift_ix ON pos.receipts (tenant_id, shift_id);
SELECT core.enable_rls('pos.receipts');

-- Returns taken at a register, so the shift's expected cash knows about refunds.
CREATE TABLE pos.shift_returns (
  return_id uuid PRIMARY KEY REFERENCES sales.sales_returns(id),
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  shift_id uuid NOT NULL REFERENCES pos.shifts(id),
  invoice_id uuid NOT NULL REFERENCES sales.invoices(id),
  refund_method text NOT NULL,
  total numeric(20,4) NOT NULL DEFAULT 0,
  refunded numeric(20,4) NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX shift_returns_shift_ix ON pos.shift_returns (tenant_id, shift_id);
SELECT core.enable_rls('pos.shift_returns');

-- Voided receipts (cancelled in the same shift), for the Z report.
CREATE TABLE pos.voids (
  invoice_id uuid PRIMARY KEY REFERENCES sales.invoices(id),
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  shift_id uuid NOT NULL REFERENCES pos.shifts(id),
  reason text NOT NULL,
  voided_at timestamptz NOT NULL DEFAULT now(),
  voided_by uuid
);
CREATE INDEX voids_shift_ix ON pos.voids (tenant_id, shift_id);
SELECT core.enable_rls('pos.voids');

-- Held carts reserve nothing; recall re-prices them (docs/10 §3.5).
CREATE TABLE pos.held_carts (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  terminal_id uuid NOT NULL REFERENCES pos.terminals(id),
  shift_id uuid REFERENCES pos.shifts(id),
  table_id uuid,
  label text NOT NULL DEFAULT '',
  customer_id uuid REFERENCES core.parties(id),
  cart jsonb NOT NULL,
  status text NOT NULL DEFAULT 'held' CHECK (status IN ('held','resumed','discarded')),
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  closed_at timestamptz,
  closed_by uuid
);
CREATE INDEX held_carts_open_ix ON pos.held_carts (tenant_id, terminal_id, created_at, id) WHERE status = 'held';
SELECT core.enable_rls('pos.held_carts');

-- Offline sync: every receipt sent by a register is kept, whatever happened to it, so nothing is lost.
CREATE TABLE pos.sync_batches (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  terminal_id uuid REFERENCES pos.terminals(id),
  shift_id uuid REFERENCES pos.shifts(id),
  device_id text,
  received_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  total int NOT NULL DEFAULT 0,
  accepted int NOT NULL DEFAULT 0,
  duplicates int NOT NULL DEFAULT 0,
  failed int NOT NULL DEFAULT 0
);
SELECT core.enable_rls('pos.sync_batches');

CREATE TABLE pos.sync_items (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  batch_id uuid NOT NULL REFERENCES pos.sync_batches(id),
  seq int NOT NULL,
  client_uuid uuid,
  offline_at timestamptz,
  payload jsonb NOT NULL,
  status text NOT NULL CHECK (status IN ('accepted','duplicate','failed','resolved')),
  invoice_id uuid REFERENCES sales.invoices(id),
  error_code text,
  error_detail text,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX sync_items_batch_ix ON pos.sync_items (tenant_id, batch_id, seq);
CREATE INDEX sync_items_client_ix ON pos.sync_items (tenant_id, company_id, client_uuid);
CREATE INDEX sync_items_failed_ix ON pos.sync_items (tenant_id, company_id, created_at, id) WHERE status = 'failed';
SELECT core.enable_rls('pos.sync_items');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
DROP TABLE IF EXISTS pos.sync_items, pos.sync_batches, pos.held_carts, pos.voids, pos.shift_returns, pos.receipts,
  pos.cash_movements, pos.shifts, pos.terminals CASCADE;
