-- +goose Up
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS citext;

CREATE SCHEMA IF NOT EXISTS platform;
CREATE SCHEMA IF NOT EXISTS core;
CREATE SCHEMA IF NOT EXISTS inventory;
CREATE SCHEMA IF NOT EXISTS wms;
CREATE SCHEMA IF NOT EXISTS purchase;
CREATE SCHEMA IF NOT EXISTS sales;
CREATE SCHEMA IF NOT EXISTS pos;
CREATE SCHEMA IF NOT EXISTS mfg;
CREATE SCHEMA IF NOT EXISTS acct;
CREATE SCHEMA IF NOT EXISTS hr;
CREATE SCHEMA IF NOT EXISTS payroll;
CREATE SCHEMA IF NOT EXISTS audit;

-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'erp_app') THEN
    CREATE ROLE erp_app LOGIN PASSWORD 'erp_app' NOSUPERUSER NOBYPASSRLS;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION core.current_tenant_id() RETURNS uuid LANGUAGE sql STABLE AS
$$ SELECT nullif(current_setting('app.tenant_id', true), '')::uuid $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION core.current_user_id() RETURNS uuid LANGUAGE sql STABLE AS
$$ SELECT nullif(current_setting('app.user_id', true), '')::uuid $$;
-- +goose StatementEnd

-- Enables and forces RLS with the tenant isolation policy.
-- +goose StatementBegin
CREATE FUNCTION core.enable_rls(tbl regclass) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  EXECUTE format('ALTER TABLE %s ENABLE ROW LEVEL SECURITY', tbl);
  EXECUTE format('ALTER TABLE %s FORCE ROW LEVEL SECURITY', tbl);
  EXECUTE format('CREATE POLICY tenant_isolation ON %s USING (tenant_id = core.current_tenant_id()) WITH CHECK (tenant_id = core.current_tenant_id())', tbl);
END $$;
-- +goose StatementEnd

-- Append-only guard for ledger tables.
-- +goose StatementBegin
CREATE FUNCTION core.reject_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION '% is append-only: % is not allowed', TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME, TG_OP
    USING ERRCODE = 'restrict_violation';
END $$;
-- +goose StatementEnd

-- Creates monthly partitions <table>_yYYYYmMM for a range of months.
-- +goose StatementBegin
CREATE FUNCTION core.ensure_partitions(parent regclass, from_month date, months int) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
  m date := date_trunc('month', from_month)::date;
  i int;
  sch text;
  tbl text;
  part text;
BEGIN
  SELECT n.nspname, c.relname INTO sch, tbl FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = parent;
  FOR i IN 0..months - 1 LOOP
    part := format('%s_y%sm%s', tbl, to_char(m, 'YYYY'), to_char(m, 'MM'));
    IF NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = sch AND c.relname = part) THEN
      EXECUTE format('CREATE TABLE %I.%I PARTITION OF %s FOR VALUES FROM (%L) TO (%L)', sch, part, parent, m, (m + interval '1 month')::date);
    END IF;
    m := (m + interval '1 month')::date;
  END LOOP;
END $$;
-- +goose StatementEnd

-- Grants the application role its privileges on everything that exists now.
-- +goose StatementBegin
CREATE FUNCTION core.grant_app() RETURNS void LANGUAGE plpgsql AS $$
DECLARE s text;
BEGIN
  FOREACH s IN ARRAY ARRAY['platform','core','inventory','wms','purchase','sales','pos','mfg','acct','hr','payroll','audit'] LOOP
    EXECUTE format('GRANT USAGE ON SCHEMA %I TO erp_app', s);
    EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %I TO erp_app', s);
    EXECUTE format('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %I TO erp_app', s);
    EXECUTE format('GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA %I TO erp_app', s);
  END LOOP;
END $$;
-- +goose StatementEnd

-- ---------- platform (not tenant scoped, no RLS) ----------
CREATE TABLE platform.plans (
  id uuid PRIMARY KEY,
  code text NOT NULL UNIQUE,
  name text NOT NULL,
  price numeric(20,4) NOT NULL DEFAULT 0,
  limits jsonb NOT NULL DEFAULT '{}',
  features text[] NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE platform.tenants (
  id uuid PRIMARY KEY,
  name text NOT NULL,
  slug text NOT NULL UNIQUE,
  status text NOT NULL DEFAULT 'active' CHECK (status IN ('trial','active','suspended','cancelled','purged')),
  plan_id uuid REFERENCES platform.plans(id),
  trial_ends_at timestamptz,
  settings jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE platform.tenant_features (
  tenant_id uuid NOT NULL REFERENCES platform.tenants(id),
  feature text NOT NULL,
  enabled boolean NOT NULL,
  PRIMARY KEY (tenant_id, feature)
);

CREATE TABLE platform.admins (
  id uuid PRIMARY KEY,
  email citext NOT NULL UNIQUE,
  password_hash text NOT NULL,
  full_name text NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE platform.impersonations (
  id uuid PRIMARY KEY,
  admin_id uuid NOT NULL REFERENCES platform.admins(id),
  tenant_id uuid NOT NULL REFERENCES platform.tenants(id),
  user_id uuid,
  reason text NOT NULL,
  started_at timestamptz NOT NULL DEFAULT now(),
  ended_at timestamptz
);

CREATE TABLE platform.industry_templates (
  code text PRIMARY KEY,
  name text NOT NULL,
  payload jsonb NOT NULL DEFAULT '{}'
);

-- ---------- core ----------
CREATE TABLE core.companies (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL REFERENCES platform.tenants(id),
  code text NOT NULL,
  name text NOT NULL,
  legal_name text,
  base_currency char(3) NOT NULL DEFAULT 'PKR',
  tax_id text,
  country char(2),
  timezone text NOT NULL DEFAULT 'Asia/Karachi',
  industry_template text,
  fiscal_year_start_month int NOT NULL DEFAULT 1 CHECK (fiscal_year_start_month BETWEEN 1 AND 12),
  settings jsonb NOT NULL DEFAULT '{}',
  brand_color text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz,
  UNIQUE (tenant_id, code)
);
SELECT core.enable_rls('core.companies');

CREATE TABLE core.branches (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  address jsonb NOT NULL DEFAULT '{}',
  phone text,
  settings jsonb NOT NULL DEFAULT '{}',
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('core.branches');

CREATE TABLE core.warehouses (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid NOT NULL REFERENCES core.branches(id),
  code text NOT NULL,
  name text NOT NULL,
  kind text NOT NULL DEFAULT 'normal' CHECK (kind IN ('normal','transit','virtual')),
  bin_depth int NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('core.warehouses');

CREATE TABLE core.users (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL REFERENCES platform.tenants(id),
  email citext NOT NULL,
  password_hash text NOT NULL,
  full_name text NOT NULL,
  phone text,
  locale text NOT NULL DEFAULT 'en',
  totp_secret text,
  pin_hash text,
  is_active boolean NOT NULL DEFAULT true,
  last_login_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz,
  UNIQUE (tenant_id, email)
);
SELECT core.enable_rls('core.users');

CREATE TABLE core.roles (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  code text NOT NULL,
  name text NOT NULL,
  is_system boolean NOT NULL DEFAULT false,
  limits jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, code)
);
SELECT core.enable_rls('core.roles');

CREATE TABLE core.role_permissions (
  tenant_id uuid NOT NULL,
  role_id uuid NOT NULL REFERENCES core.roles(id) ON DELETE CASCADE,
  permission text NOT NULL,
  PRIMARY KEY (role_id, permission)
);
SELECT core.enable_rls('core.role_permissions');

CREATE TABLE core.user_roles (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  user_id uuid NOT NULL REFERENCES core.users(id),
  role_id uuid NOT NULL REFERENCES core.roles(id),
  company_id uuid REFERENCES core.companies(id),
  branch_id uuid REFERENCES core.branches(id),
  warehouse_id uuid REFERENCES core.warehouses(id),
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX user_roles_user_ix ON core.user_roles (tenant_id, user_id);
SELECT core.enable_rls('core.user_roles');

CREATE TABLE core.refresh_tokens (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  user_id uuid NOT NULL REFERENCES core.users(id),
  token_hash text NOT NULL UNIQUE,
  family_id uuid NOT NULL,
  expires_at timestamptz NOT NULL,
  revoked_at timestamptz,
  replaced_by uuid,
  ip text,
  user_agent text,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX refresh_tokens_family_ix ON core.refresh_tokens (tenant_id, family_id);
SELECT core.enable_rls('core.refresh_tokens');

CREATE TABLE core.currencies (
  tenant_id uuid NOT NULL,
  code char(3) NOT NULL,
  name text NOT NULL,
  symbol text NOT NULL,
  decimals int NOT NULL DEFAULT 2,
  PRIMARY KEY (tenant_id, code)
);
SELECT core.enable_rls('core.currencies');

CREATE TABLE core.fiscal_years (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  start_date date NOT NULL,
  end_date date NOT NULL,
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open','closed')),
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, name)
);
SELECT core.enable_rls('core.fiscal_years');

CREATE TABLE core.fiscal_periods (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  fiscal_year_id uuid NOT NULL REFERENCES core.fiscal_years(id),
  period_no int NOT NULL,
  start_date date NOT NULL,
  end_date date NOT NULL,
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open','soft_closed','closed')),
  UNIQUE (tenant_id, company_id, start_date)
);
SELECT core.enable_rls('core.fiscal_periods');

-- Rejects ledger rows dated inside a closed period.
-- +goose StatementBegin
CREATE FUNCTION core.assert_period_open(p_tenant uuid, p_company uuid, p_date date) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM core.fiscal_periods
             WHERE tenant_id = p_tenant AND company_id = p_company
               AND p_date BETWEEN start_date AND end_date AND status = 'closed') THEN
    RAISE EXCEPTION 'period containing % is closed', p_date USING ERRCODE = 'check_violation';
  END IF;
END $$;
-- +goose StatementEnd

CREATE TABLE core.number_series (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_type text NOT NULL,
  prefix text NOT NULL,
  pad int NOT NULL DEFAULT 6,
  next_no bigint NOT NULL DEFAULT 1,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX number_series_uq ON core.number_series (tenant_id, company_id, coalesce(branch_id, '00000000-0000-0000-0000-000000000000'::uuid), doc_type);
SELECT core.enable_rls('core.number_series');

CREATE TABLE core.payment_terms (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  due_days int NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('core.payment_terms');

CREATE TABLE core.parties (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  kind text NOT NULL DEFAULT 'person' CHECK (kind IN ('person','organisation')),
  is_customer boolean NOT NULL DEFAULT false,
  is_vendor boolean NOT NULL DEFAULT false,
  is_employee boolean NOT NULL DEFAULT false,
  phone text,
  whatsapp text,
  email text,
  tax_id text,
  intercompany_company_id uuid,
  custom jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz
);
CREATE UNIQUE INDEX parties_code_uq ON core.parties (tenant_id, company_id, code) WHERE deleted_at IS NULL;
CREATE INDEX parties_name_trgm ON core.parties USING gin (name gin_trgm_ops);
CREATE INDEX parties_phone_ix ON core.parties (tenant_id, company_id, phone);
SELECT core.enable_rls('core.parties');

CREATE TABLE core.customer_profiles (
  party_id uuid PRIMARY KEY REFERENCES core.parties(id),
  tenant_id uuid NOT NULL,
  price_list_id uuid,
  credit_limit numeric(20,4) NOT NULL DEFAULT 0,
  credit_days int NOT NULL DEFAULT 0,
  credit_policy text NOT NULL DEFAULT 'warn' CHECK (credit_policy IN ('warn','block')),
  salesperson_id uuid
);
SELECT core.enable_rls('core.customer_profiles');

CREATE TABLE core.vendor_profiles (
  party_id uuid PRIMARY KEY REFERENCES core.parties(id),
  tenant_id uuid NOT NULL,
  credit_days int NOT NULL DEFAULT 0,
  lead_time_days int NOT NULL DEFAULT 0
);
SELECT core.enable_rls('core.vendor_profiles');

CREATE TABLE core.custom_field_defs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid,
  entity text NOT NULL,
  key text NOT NULL,
  label text NOT NULL,
  data_type text NOT NULL CHECK (data_type IN ('text','number','date','dropdown','file')),
  options jsonb NOT NULL DEFAULT '[]',
  required boolean NOT NULL DEFAULT false,
  show_in_list boolean NOT NULL DEFAULT false,
  sort_order int NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, entity, key)
);
SELECT core.enable_rls('core.custom_field_defs');

CREATE TABLE core.document_links (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  from_type text NOT NULL,
  from_id uuid NOT NULL,
  to_type text NOT NULL,
  to_id uuid NOT NULL,
  relation text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX document_links_from_ix ON core.document_links (tenant_id, from_type, from_id);
CREATE INDEX document_links_to_ix ON core.document_links (tenant_id, to_type, to_id);
SELECT core.enable_rls('core.document_links');

CREATE TABLE core.notes (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  entity text NOT NULL,
  entity_id uuid NOT NULL,
  body text NOT NULL,
  is_system boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX notes_entity_ix ON core.notes (tenant_id, entity, entity_id, created_at);
SELECT core.enable_rls('core.notes');

CREATE TABLE core.outbox (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  event_type text NOT NULL,
  aggregate_type text NOT NULL,
  aggregate_id uuid NOT NULL,
  payload jsonb NOT NULL DEFAULT '{}',
  occurred_at timestamptz NOT NULL DEFAULT now(),
  published_at timestamptz,
  attempts int NOT NULL DEFAULT 0
);
CREATE INDEX outbox_pending_ix ON core.outbox (occurred_at) WHERE published_at IS NULL;
SELECT core.enable_rls('core.outbox');

CREATE TABLE core.idempotency_keys (
  tenant_id uuid NOT NULL,
  key text NOT NULL,
  request_hash text NOT NULL,
  response_status int,
  response_body jsonb,
  created_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, key)
);
SELECT core.enable_rls('core.idempotency_keys');

CREATE TABLE core.notifications (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid,
  user_id uuid,
  kind text NOT NULL,
  title text NOT NULL,
  body text,
  entity text,
  entity_id uuid,
  read_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX notifications_unread_ix ON core.notifications (tenant_id, user_id) WHERE read_at IS NULL;
SELECT core.enable_rls('core.notifications');

-- ---------- audit ----------
CREATE TABLE audit.audit_log (
  id uuid NOT NULL,
  tenant_id uuid NOT NULL,
  company_id uuid,
  occurred_at timestamptz NOT NULL DEFAULT now(),
  user_id uuid,
  impersonator_id uuid,
  entity text NOT NULL,
  entity_id uuid,
  action text NOT NULL,
  before jsonb,
  after jsonb,
  ip text,
  user_agent text,
  request_id text,
  PRIMARY KEY (id, occurred_at)
) PARTITION BY RANGE (occurred_at);
CREATE TABLE audit.audit_log_default PARTITION OF audit.audit_log DEFAULT;
SELECT core.ensure_partitions('audit.audit_log', date '2026-01-01', 36);
CREATE INDEX audit_log_entity_ix ON audit.audit_log (tenant_id, entity, entity_id, occurred_at);
CREATE INDEX audit_log_user_ix ON audit.audit_log (tenant_id, user_id, occurred_at);
SELECT core.enable_rls('audit.audit_log');
CREATE TRIGGER audit_log_append_only BEFORE UPDATE OR DELETE ON audit.audit_log
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

CREATE TABLE audit.login_history (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  user_id uuid,
  email text,
  occurred_at timestamptz NOT NULL DEFAULT now(),
  ip text,
  user_agent text,
  success boolean NOT NULL,
  reason text
);
SELECT core.enable_rls('audit.login_history');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON audit.audit_log FROM erp_app;

-- +goose Down
DROP SCHEMA audit, payroll, hr, acct, mfg, pos, sales, purchase, wms, inventory, core, platform CASCADE;
