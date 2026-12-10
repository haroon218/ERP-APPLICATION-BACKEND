-- +goose Up
-- Operational reports: scheduled report runs and the indexes the report queries need
-- (docs/13-reports-catalog.md, query plans in docs/19-performance-and-query-optimization.md).

-- A schedule runs one report with saved filters on a cron expression and records each run.
-- params holds the report filters; relative ranges ("range": "last_month") are resolved at run time.
CREATE TABLE core.report_schedules (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  report_id text NOT NULL,
  saved_view_id uuid,
  params jsonb NOT NULL DEFAULT '{}',
  cron text NOT NULL,
  timezone text NOT NULL DEFAULT 'UTC',
  format text NOT NULL DEFAULT 'csv' CHECK (format IN ('csv')),
  recipients jsonb NOT NULL DEFAULT '[]',
  owner_id uuid NOT NULL REFERENCES core.users(id),
  is_active boolean NOT NULL DEFAULT true,
  last_run_at timestamptz,
  next_run_at timestamptz NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1
);
CREATE INDEX report_schedules_due_ix ON core.report_schedules (tenant_id, next_run_at) WHERE is_active;
CREATE INDEX report_schedules_company_ix ON core.report_schedules (tenant_id, company_id, name, id);
SELECT core.enable_rls('core.report_schedules');

-- One row per run. The rendered file is kept in output (CSV text) until real delivery exists.
CREATE TABLE core.report_runs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  schedule_id uuid REFERENCES core.report_schedules(id),
  report_id text NOT NULL,
  params jsonb NOT NULL DEFAULT '{}',
  started_at timestamptz NOT NULL,
  finished_at timestamptz,
  status text NOT NULL CHECK (status IN ('running','done','failed')),
  row_count int NOT NULL DEFAULT 0,
  bytes int NOT NULL DEFAULT 0,
  output text,
  error text,
  delivered_to jsonb NOT NULL DEFAULT '[]'
);
CREATE INDEX report_runs_schedule_ix ON core.report_runs (tenant_id, schedule_id, started_at DESC, id);
SELECT core.enable_rls('core.report_runs');

-- The schedule worker runs without a tenant. This lists the tenants with a due schedule without
-- reading any tenant data (same pattern as core.outbox_pending_tenants in 0010).
-- +goose StatementBegin
CREATE FUNCTION core.report_schedules_due_tenants(at timestamptz) RETURNS SETOF uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = core, pg_temp AS
$$ SELECT DISTINCT tenant_id FROM core.report_schedules WHERE is_active AND next_run_at <= at $$;
-- +goose StatementEnd

-- Movement summary and dashboard queries scan one company's moves in a date range.
CREATE INDEX stock_moves_date_ix ON inventory.stock_moves (tenant_id, company_id, move_date, item_id);
-- Purchases by vendor / item and price history read bill lines by item and bills by date.
CREATE INDEX vendor_bill_lines_item_bill_ix ON purchase.vendor_bill_lines (tenant_id, item_id, vendor_bill_id);
CREATE INDEX purchase_return_lines_item_ix ON purchase.purchase_return_lines (tenant_id, item_id);
-- Item Story: combo components sold, by component item.
CREATE INDEX invoice_line_components_item_ix ON sales.invoice_line_components (tenant_id, item_id);
-- Item Story "used in": transformation outputs by transformation are covered by
-- transformation_outputs_doc_ix; the reverse lookup by item already exists.

SELECT core.grant_app();

-- +goose Down
DROP INDEX IF EXISTS sales.invoice_line_components_item_ix;
DROP INDEX IF EXISTS purchase.purchase_return_lines_item_ix;
DROP INDEX IF EXISTS purchase.vendor_bill_lines_item_bill_ix;
DROP INDEX IF EXISTS inventory.stock_moves_date_ix;
DROP FUNCTION IF EXISTS core.report_schedules_due_tenants(timestamptz);
DROP TABLE IF EXISTS core.report_runs;
DROP TABLE IF EXISTS core.report_schedules;
