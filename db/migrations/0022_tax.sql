-- +goose Up
-- Tax engine (docs/11-accounting.md §8), owned by internal/modules/tax. The tables live in the acct
-- schema next to the ledgers they feed (docs/04-database-architecture.md §6 lists taxes there).
--
--   tax_codes             one tax (GST 17 %, further tax 3 %, withholding 4.5 %), its treatment and accounts
--   tax_rates             the rate of a code from a date on (rate changes are new rows, never edits of old ones)
--   tax_groups            the taxes charged together on a line, in order (GST then further tax)
--   tax_group_components
--   tax_settings          per company: rounding per line or per document, decimals, defaults
--   tax_assignments       which group an item, a category or a party gets; party exemption and withholding
--   tax_entries           the tax register: tax per document line and code, append-only

CREATE TABLE acct.tax_codes (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  -- tax: charged on sales and purchases (output and input tax); withholding: deducted from a payment.
  kind text NOT NULL DEFAULT 'tax' CHECK (kind IN ('tax','withholding')),
  treatment text NOT NULL DEFAULT 'standard' CHECK (treatment IN ('standard','zero_rated','exempt')),
  -- compound: computed on the base plus the taxes before it in the group.
  is_compound boolean NOT NULL DEFAULT false,
  -- recoverable: input tax can be claimed back; otherwise it is part of the cost of what was bought.
  is_recoverable boolean NOT NULL DEFAULT true,
  -- withholding codes: computed on the amount including tax (gross) or excluding it (net).
  withholding_base text NOT NULL DEFAULT 'gross' CHECK (withholding_base IN ('gross','net')),
  -- Account overrides; NULL uses the role (output: tax_payable, input: input_tax, withholding: wht_payable).
  sales_account_id uuid REFERENCES acct.accounts(id),
  purchase_account_id uuid REFERENCES acct.accounts(id),
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('acct.tax_codes');

CREATE TABLE acct.tax_rates (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  tax_code_id uuid NOT NULL REFERENCES acct.tax_codes(id),
  effective_from date NOT NULL,
  rate numeric(20,10) NOT NULL CHECK (rate >= 0 AND rate <= 100), -- percent
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  UNIQUE (tenant_id, tax_code_id, effective_from)
);
SELECT core.enable_rls('acct.tax_rates');

CREATE TABLE acct.tax_groups (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  region text,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('acct.tax_groups');

CREATE TABLE acct.tax_group_components (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  tax_group_id uuid NOT NULL REFERENCES acct.tax_groups(id),
  tax_code_id uuid NOT NULL REFERENCES acct.tax_codes(id),
  sort_order int NOT NULL,
  UNIQUE (tenant_id, tax_group_id, tax_code_id)
);
CREATE INDEX tax_group_components_group_ix ON acct.tax_group_components (tenant_id, tax_group_id, sort_order);
SELECT core.enable_rls('acct.tax_group_components');

CREATE TABLE acct.tax_settings (
  company_id uuid PRIMARY KEY REFERENCES core.companies(id),
  tenant_id uuid NOT NULL,
  rounding text NOT NULL DEFAULT 'line' CHECK (rounding IN ('line','document')),
  decimals int NOT NULL DEFAULT 2 CHECK (decimals BETWEEN 0 AND 4),
  sales_prices_include_tax boolean NOT NULL DEFAULT false,
  purchase_prices_include_tax boolean NOT NULL DEFAULT false,
  default_sales_group_id uuid REFERENCES acct.tax_groups(id),
  default_purchase_group_id uuid REFERENCES acct.tax_groups(id),
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1
);
SELECT core.enable_rls('acct.tax_settings');

CREATE TABLE acct.tax_assignments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  target_type text NOT NULL CHECK (target_type IN ('item','category','party')),
  target_id uuid NOT NULL,
  sales_group_id uuid REFERENCES acct.tax_groups(id),
  purchase_group_id uuid REFERENCES acct.tax_groups(id),
  -- Parties only: an exempt party is charged no tax (the lines are recorded as exempt).
  exempt boolean NOT NULL DEFAULT false,
  exemption_ref text,
  -- Parties only: withholding deducted from what is paid to (vendor) or by (customer) the party.
  withholding_code_id uuid REFERENCES acct.tax_codes(id),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, target_type, target_id)
);
CREATE INDEX tax_assignments_list_ix ON acct.tax_assignments (tenant_id, company_id, target_type, id);
SELECT core.enable_rls('acct.tax_assignments');

-- The tax register. One row per document line and tax code (and one per line for withholding).
-- Returns, credit notes and cancellations add negative rows; rows are never changed.
CREATE TABLE acct.tax_entries (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_date date NOT NULL,
  direction text NOT NULL CHECK (direction IN ('input','output')),
  kind text NOT NULL CHECK (kind IN ('tax','withholding')),
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  source_line_id uuid,
  doc_no text,
  party_id uuid,
  tax_code_id uuid NOT NULL REFERENCES acct.tax_codes(id),
  treatment text NOT NULL,
  rate numeric(20,10) NOT NULL,
  recoverable boolean NOT NULL DEFAULT true,
  base numeric(20,4) NOT NULL,
  amount numeric(20,4) NOT NULL,
  journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX tax_entries_date_ix ON acct.tax_entries (tenant_id, company_id, doc_date, id);
CREATE INDEX tax_entries_source_ix ON acct.tax_entries (tenant_id, source_type, source_id);
CREATE INDEX tax_entries_journal_ix ON acct.tax_entries (tenant_id, journal_id) WHERE journal_id IS NOT NULL;
CREATE INDEX tax_entries_code_ix ON acct.tax_entries (tenant_id, company_id, tax_code_id, doc_date);
SELECT core.enable_rls('acct.tax_entries');
CREATE TRIGGER tax_entries_append_only BEFORE UPDATE OR DELETE ON acct.tax_entries
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

-- Accounts and roles for companies that already have a chart. New companies get them from the tax
-- company seeder (tax.SeedCompany). Input tax uses 1450 Input Tax Receivable; withholding deducted
-- from vendors is owed to the tax authority (2310); withholding customers deduct from us is an asset (1460).
INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, type, subtype)
SELECT gen_random_uuid(), c.tenant_id, c.company_id, x.code, x.name, x.type, x.subtype
FROM (SELECT DISTINCT tenant_id, company_id FROM acct.accounts) c
CROSS JOIN (VALUES ('1450', 'Input Tax Receivable', 'asset', 'other'),
                   ('1460', 'Withholding Tax Receivable', 'asset', 'other'),
                   ('2310', 'Withholding Tax Payable', 'liability', 'tax')) AS x(code, name, type, subtype)
ON CONFLICT (tenant_id, company_id, code) DO NOTHING;

INSERT INTO acct.account_roles (id, tenant_id, company_id, role, account_id)
SELECT gen_random_uuid(), a.tenant_id, a.company_id, x.role, a.id
FROM acct.accounts a
JOIN (VALUES ('1450', 'input_tax'), ('1460', 'wht_receivable'), ('2310', 'wht_payable')) AS x(code, role) ON x.code = a.code
ON CONFLICT DO NOTHING;

SELECT core.grant_app();

-- +goose Down
SELECT 1;
