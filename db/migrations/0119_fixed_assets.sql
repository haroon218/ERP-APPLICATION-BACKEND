-- +goose Up
-- Fixed assets (module fixed_assets): asset categories with a depreciation method, the asset register,
-- the monthly depreciation run and disposal. An asset keeps the accounts it was posted to, so the
-- register always agrees with the ledger when a category or an account role is changed later.
CREATE TABLE acct.asset_categories (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL CHECK (name <> ''),
  method text NOT NULL CHECK (method IN ('none', 'straight_line', 'reducing_balance')),
  life_months int NOT NULL DEFAULT 0 CHECK (life_months BETWEEN 0 AND 1200),
  yearly_rate numeric(9,4) NOT NULL DEFAULT 0 CHECK (yearly_rate >= 0 AND yearly_rate <= 100),
  asset_account_id uuid REFERENCES acct.accounts(id),        -- null = the account role
  accumulated_account_id uuid REFERENCES acct.accounts(id),
  expense_account_id uuid REFERENCES acct.accounts(id),
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  CHECK (method <> 'straight_line' OR life_months > 0),
  CHECK (method <> 'reducing_balance' OR yearly_rate > 0)
);
CREATE UNIQUE INDEX asset_categories_uq ON acct.asset_categories (tenant_id, company_id, lower(name));
SELECT core.enable_rls('acct.asset_categories');

CREATE TABLE acct.fixed_assets (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL CHECK (name <> ''),
  category_id uuid NOT NULL REFERENCES acct.asset_categories(id),
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'active', 'disposed', 'cancelled')),
  serial_no text,
  tag text,
  branch_id uuid,
  warehouse_id uuid,
  custodian text,
  project_id uuid,
  notes text,
  purchase_date date NOT NULL,
  in_service_date date NOT NULL,
  cost numeric(20,4) NOT NULL CHECK (cost > 0),
  salvage numeric(20,4) NOT NULL DEFAULT 0 CHECK (salvage >= 0 AND salvage <= cost),
  -- the method is copied from the category, so a later change of the category does not restate the asset
  method text NOT NULL CHECK (method IN ('none', 'straight_line', 'reducing_balance')),
  life_months int NOT NULL DEFAULT 0,
  yearly_rate numeric(9,4) NOT NULL DEFAULT 0,
  acquisition text NOT NULL CHECK (acquisition IN ('paid', 'credit', 'opening')),
  paid_from_account_id uuid REFERENCES acct.accounts(id),
  vendor_id uuid REFERENCES core.parties(id),
  due_date date,
  opening_date date,                                         -- opening balance: depreciation goes on from here
  opening_accumulated numeric(20,4) NOT NULL DEFAULT 0 CHECK (opening_accumulated >= 0),
  -- set when the acquisition is posted
  posted_on date,
  journal_id uuid,
  asset_account_id uuid REFERENCES acct.accounts(id),
  accumulated_account_id uuid REFERENCES acct.accounts(id),
  expense_account_id uuid REFERENCES acct.accounts(id),
  -- set when it is sold or scrapped
  disposal_kind text CHECK (disposal_kind IN ('sale', 'scrap')),
  disposed_on date,
  proceeds numeric(20,4) NOT NULL DEFAULT 0 CHECK (proceeds >= 0),
  proceeds_account_id uuid REFERENCES acct.accounts(id),
  disposal_accumulated numeric(20,4) NOT NULL DEFAULT 0,
  gain numeric(20,4) NOT NULL DEFAULT 0,                     -- negative = loss
  disposal_note text,
  disposal_journal_id uuid,
  -- set when the acquisition is cancelled
  cancel_reason text,
  cancelled_at timestamptz,
  reversal_journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code),
  CHECK (opening_accumulated <= cost - salvage),
  CHECK (status IN ('draft', 'cancelled') OR journal_id IS NOT NULL),
  CHECK ((status = 'disposed') = (disposed_on IS NOT NULL))
);
CREATE INDEX fixed_assets_list_ix ON acct.fixed_assets (tenant_id, company_id, status, id);
CREATE INDEX fixed_assets_category_ix ON acct.fixed_assets (category_id);
SELECT core.enable_rls('acct.fixed_assets');

CREATE TABLE acct.depreciation_runs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  month date NOT NULL CHECK (extract(day FROM month) = 1),
  posted_on date NOT NULL,
  amount numeric(20,4) NOT NULL,
  asset_count int NOT NULL,
  journal_id uuid NOT NULL,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('posted', 'undone')),
  undone_at timestamptz,
  undone_by uuid,
  undo_reason text,
  reversal_journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX depreciation_runs_ix ON acct.depreciation_runs (tenant_id, company_id, id);
SELECT core.enable_rls('acct.depreciation_runs');

-- One row per asset and month. run_id is null for the last days charged by a disposal.
CREATE TABLE acct.depreciation_entries (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  asset_id uuid NOT NULL REFERENCES acct.fixed_assets(id),
  run_id uuid REFERENCES acct.depreciation_runs(id),
  month date NOT NULL CHECK (extract(day FROM month) = 1),
  posted_on date NOT NULL,
  amount numeric(20,4) NOT NULL CHECK (amount > 0),
  accumulated numeric(20,4) NOT NULL,                        -- depreciation so far, this month included
  journal_id uuid NOT NULL,
  undone boolean NOT NULL DEFAULT false
);
-- An asset is charged once for a month, whatever the code does.
CREATE UNIQUE INDEX depreciation_entries_uq ON acct.depreciation_entries (asset_id, month) WHERE NOT undone;
CREATE INDEX depreciation_entries_run_ix ON acct.depreciation_entries (run_id);
CREATE INDEX depreciation_entries_date_ix ON acct.depreciation_entries (tenant_id, company_id, posted_on) WHERE NOT undone;
SELECT core.enable_rls('acct.depreciation_entries');

SELECT core.grant_app();

-- +goose Down
DROP TABLE acct.depreciation_entries;
DROP TABLE acct.depreciation_runs;
DROP TABLE acct.fixed_assets;
DROP TABLE acct.asset_categories;
