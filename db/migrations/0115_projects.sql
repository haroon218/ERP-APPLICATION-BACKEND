-- +goose Up
-- X11 (ADR-0056): projects for construction and services. A project has a budget per cost type and a
-- bill of quantities (BOQ). Everything that happens on it is one row in projects.entries: materials
-- issued to site, subcontractor bills (with retention held back), timesheets, other costs, progress
-- bills to the customer by BOQ quantity (with retention held by the customer) and retention releases.
-- Each entry posts one journal; project profit and budget against actual are read from the entries.
CREATE SCHEMA projects;
GRANT USAGE ON SCHEMA projects TO erp_app;

CREATE TABLE projects.projects (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  customer_id uuid REFERENCES core.parties(id),
  warehouse_id uuid,                                  -- the store materials are issued from by default
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'closed')),
  start_date date,
  end_date date,
  contract_value numeric(20,4) NOT NULL DEFAULT 0 CHECK (contract_value >= 0),
  retention_pct numeric(9,4) NOT NULL DEFAULT 0 CHECK (retention_pct >= 0 AND retention_pct <= 100),
  budget_material numeric(20,4) NOT NULL DEFAULT 0 CHECK (budget_material >= 0),
  budget_labor numeric(20,4) NOT NULL DEFAULT 0 CHECK (budget_labor >= 0),
  budget_subcontract numeric(20,4) NOT NULL DEFAULT 0 CHECK (budget_subcontract >= 0),
  budget_other numeric(20,4) NOT NULL DEFAULT 0 CHECK (budget_other >= 0),
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('projects.projects');

CREATE TABLE projects.boq_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  project_id uuid NOT NULL REFERENCES projects.projects(id),
  line_no int NOT NULL,
  description text NOT NULL,
  uom text NOT NULL DEFAULT '',
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  rate numeric(20,4) NOT NULL CHECK (rate >= 0),
  billed_qty numeric(20,6) NOT NULL DEFAULT 0 CHECK (billed_qty >= 0)
);
CREATE INDEX boq_lines_ix ON projects.boq_lines (project_id, line_no);
SELECT core.enable_rls('projects.boq_lines');

CREATE TABLE projects.entries (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  project_id uuid NOT NULL REFERENCES projects.projects(id),
  kind text NOT NULL CHECK (kind IN ('material', 'subcontract', 'labor', 'expense', 'bill', 'retention_release', 'retention_bill')),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  party_id uuid REFERENCES core.parties(id),
  description text,
  amount numeric(20,4) NOT NULL DEFAULT 0,            -- the whole value, before retention
  retention numeric(20,4) NOT NULL DEFAULT 0,         -- the part held back
  hours numeric(20,6) NOT NULL DEFAULT 0,
  journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX entries_project_ix ON projects.entries (project_id, id);
CREATE INDEX entries_company_ix ON projects.entries (tenant_id, company_id, id);
SELECT core.enable_rls('projects.entries');

CREATE TABLE projects.entry_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  entry_id uuid NOT NULL REFERENCES projects.entries(id),
  line_no int NOT NULL,
  item_id uuid REFERENCES inventory.items(id),        -- material
  lot_id uuid,
  boq_line_id uuid REFERENCES projects.boq_lines(id), -- progress bill
  worker text,                                        -- timesheet
  qty numeric(20,6) NOT NULL DEFAULT 0,               -- quantity or hours
  rate numeric(20,10) NOT NULL DEFAULT 0,
  amount numeric(20,4) NOT NULL DEFAULT 0
);
CREATE INDEX entry_lines_ix ON projects.entry_lines (entry_id, line_no);
SELECT core.enable_rls('projects.entry_lines');

-- core.grant_app() does not know this schema.
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA projects TO erp_app;

-- The project manager runs projects; the site engineer records what happens on site.
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}', (body->'permissions') || '["projects.**", "reports.projects.view"]'::jsonb)
WHERE code = 'project_manager';
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}', (body->'permissions') || '["projects.project.view", "projects.entry.view", "projects.entry.create"]'::jsonb),
  modules = ARRAY['projects']
WHERE code = 'site_engineer';
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE x.r->>'code'
    WHEN 'project_manager' THEN jsonb_set(x.r, '{permissions}', (x.r->'permissions') || '["projects.**", "reports.projects.view"]'::jsonb)
    WHEN 'site_engineer' THEN jsonb_set(x.r, '{permissions}', (x.r->'permissions') || '["projects.project.view", "projects.entry.view", "projects.entry.create"]'::jsonb)
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array';
-- A construction company has a project manager too.
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (t.payload->'roles') || (SELECT body FROM platform.job_roles WHERE code = 'project_manager'))
WHERE t.code = 'construction' AND jsonb_typeof(t.payload->'roles') = 'array'
  AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(t.payload->'roles') r WHERE r->>'code' = 'project_manager');

-- +goose Down
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(x.r ORDER BY x.ord) FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)
  WHERE x.r->>'code' <> 'project_manager'))
WHERE t.code = 'construction' AND jsonb_typeof(t.payload->'roles') = 'array';
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}',
  (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(body->'permissions') p WHERE p #>> '{}' NOT LIKE '%projects.%'))
WHERE code IN ('project_manager', 'site_engineer');
UPDATE platform.job_roles SET modules = '{}' WHERE code = 'site_engineer';
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' IN ('project_manager', 'site_engineer')
    THEN jsonb_set(x.r, '{permissions}', (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(x.r->'permissions') p WHERE p #>> '{}' NOT LIKE '%projects.%'))
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array';
DROP TABLE projects.entry_lines;
DROP TABLE projects.entries;
DROP TABLE projects.boq_lines;
DROP TABLE projects.projects;
DROP SCHEMA projects;
