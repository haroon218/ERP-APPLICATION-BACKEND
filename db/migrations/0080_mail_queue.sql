-- +goose Up
-- Outgoing e-mail. Business transactions (notification rules, scheduled reports) queue messages
-- here; the worker's mail job sends them through the configured mailer (internal/platform/mailer)
-- outside any business transaction, retrying with back-off. A scheduled report's CSV is attached
-- from core.report_runs.output (report_run_id), so the file is not stored twice.
CREATE TABLE core.mail_queue (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid,
  to_addr text NOT NULL,
  subject text NOT NULL,
  body text NOT NULL,
  report_run_id uuid REFERENCES core.report_runs(id) ON DELETE SET NULL,
  rule_id uuid,
  event_id uuid,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','sent','failed')),
  attempts int NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  last_error text,
  created_at timestamptz NOT NULL DEFAULT now(),
  sent_at timestamptz
);
CREATE INDEX mail_queue_pending_ix ON core.mail_queue (tenant_id, next_attempt_at, id) WHERE status = 'pending';
CREATE INDEX mail_queue_company_ix ON core.mail_queue (tenant_id, company_id, created_at DESC, id DESC);
SELECT core.enable_rls('core.mail_queue');

-- The mail job runs without a tenant. This lists the tenants with mail to send without reading any
-- tenant data (same pattern as core.outbox_pending_tenants in 0010).
-- +goose StatementBegin
CREATE FUNCTION core.mail_pending_tenants(at timestamptz) RETURNS SETOF uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = core, pg_temp AS
$$ SELECT DISTINCT tenant_id FROM core.mail_queue WHERE status = 'pending' AND next_attempt_at <= at $$;
-- +goose StatementEnd

SELECT core.grant_app();

-- +goose Down
DROP FUNCTION IF EXISTS core.mail_pending_tenants(timestamptz);
DROP TABLE IF EXISTS core.mail_queue;
