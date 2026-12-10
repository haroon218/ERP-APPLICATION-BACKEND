-- +goose Up
-- Background jobs (internal/platform/jobs). Every run of a scheduled job for one company or one
-- tenant is recorded in core.job_runs (tenant data, RLS). A job that works across all tenants by
-- itself (reports.RunDue) records its runs in platform.job_runs, which holds no tenant data.
--
-- This migration may be applied after later ones on an existing database (goose AllowMissing), so
-- it grants on its own objects instead of calling core.grant_app(), which would re-grant on every
-- table created since.

CREATE TABLE core.job_runs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL REFERENCES platform.tenants(id),
  company_id uuid REFERENCES core.companies(id), -- NULL for a job that runs once per tenant
  job text NOT NULL,
  slot_at timestamptz NOT NULL,                  -- the scheduled time this run is for
  started_at timestamptz NOT NULL,
  finished_at timestamptz,
  status text NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'succeeded', 'failed', 'abandoned', 'skipped')),
  error text,
  rows bigint NOT NULL DEFAULT 0,
  worker text
);
-- The scheduler reads the last run of one job for one company (or tenant) under its advisory lock.
CREATE INDEX job_runs_last_ix ON core.job_runs (tenant_id, job, company_id, started_at DESC);
-- Runs a stopped worker left behind are found and closed before the next run.
CREATE INDEX job_runs_running_ix ON core.job_runs (tenant_id, job, company_id) WHERE status = 'running';
-- Run history of a tenant, newest first (keyset on started_at, id).
CREATE INDEX job_runs_recent_ix ON core.job_runs (tenant_id, started_at DESC, id DESC);
SELECT core.enable_rls('core.job_runs');

CREATE TABLE platform.job_runs (
  id uuid PRIMARY KEY,
  job text NOT NULL,
  slot_at timestamptz NOT NULL,
  started_at timestamptz NOT NULL,
  finished_at timestamptz,
  status text NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'succeeded', 'failed', 'abandoned', 'skipped')),
  error text,
  rows bigint NOT NULL DEFAULT 0,
  worker text
);
CREATE INDEX platform_job_runs_last_ix ON platform.job_runs (job, started_at DESC);

-- The scheduler runs without a tenant. This function lets it list the companies to run jobs for
-- (with their timezone) without reading any other tenant data; same pattern as
-- core.outbox_pending_tenants in 0010. Suspended, cancelled and purged tenants get no jobs.
-- +goose StatementBegin
CREATE FUNCTION core.job_targets() RETURNS TABLE (tenant_id uuid, company_id uuid, timezone text)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = core, pg_temp AS
$$ SELECT c.tenant_id, c.id, c.timezone
   FROM core.companies c JOIN platform.tenants t ON t.id = c.tenant_id
   WHERE c.deleted_at IS NULL AND t.status IN ('trial', 'active')
   ORDER BY c.tenant_id, c.id $$;
-- +goose StatementEnd

GRANT SELECT, INSERT, UPDATE, DELETE ON core.job_runs, platform.job_runs TO erp_app;
REVOKE ALL ON FUNCTION core.job_targets() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION core.job_targets() TO erp_app;

-- +goose Down
DROP FUNCTION IF EXISTS core.job_targets();
DROP TABLE IF EXISTS platform.job_runs;
DROP TABLE IF EXISTS core.job_runs;
