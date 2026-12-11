-- +goose Up
-- Webhooks (docs/16 §8, ADR-0028): a company subscribes an https URL to event types; outbox events
-- of those types are queued as deliveries and sent by the worker, signed with HMAC-SHA256 and
-- retried with back-off. Every attempt is logged.

-- Events remember the company of the transaction that emitted them, so a webhook only ever sees
-- its own company's events.
ALTER TABLE core.outbox ADD COLUMN company_id uuid;

CREATE TABLE core.webhooks (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
  url text NOT NULL CHECK (url LIKE 'https://%' AND length(url) <= 2000),
  events text[] NOT NULL CHECK (cardinality(events) BETWEEN 1 AND 50),
  -- The signing secret, sealed with the application key ring (AES-256-GCM, key id inside). During a
  -- rotation the previous secret keeps signing too until prev_secret_until.
  secret_sealed text NOT NULL,
  prev_secret_sealed text,
  prev_secret_until timestamptz,
  -- Cost and profit fields reach the receiver only when the creator could see them.
  include_cost boolean NOT NULL DEFAULT false,
  include_profit boolean NOT NULL DEFAULT false,
  is_active boolean NOT NULL DEFAULT true,
  failing_since timestamptz,          -- first failure of the current run of failures
  disabled_reason text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid NOT NULL REFERENCES core.users(id),
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  deleted_at timestamptz,
  version int NOT NULL DEFAULT 1
);
CREATE INDEX webhooks_company_ix ON core.webhooks (tenant_id, company_id, created_at DESC, id DESC) WHERE deleted_at IS NULL;
SELECT core.enable_rls('core.webhooks');

CREATE TABLE core.webhook_deliveries (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  webhook_id uuid NOT NULL REFERENCES core.webhooks(id),
  event_id uuid NOT NULL,
  event_type text NOT NULL,
  payload jsonb NOT NULL,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','succeeded','failed')),
  attempts int NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  last_status_code int,
  last_error text,
  last_attempt_at timestamptz,
  delivered_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
-- An event is queued once per webhook, however often the outbox delivers it.
CREATE UNIQUE INDEX webhook_deliveries_event_ux ON core.webhook_deliveries (tenant_id, webhook_id, event_id);
CREATE INDEX webhook_deliveries_due_ix ON core.webhook_deliveries (tenant_id, next_attempt_at, id) WHERE status = 'pending';
CREATE INDEX webhook_deliveries_list_ix ON core.webhook_deliveries (tenant_id, webhook_id, created_at DESC, id DESC);
SELECT core.enable_rls('core.webhook_deliveries');

-- The delivery log: one row per HTTP attempt (append-only in practice; pruned with the deliveries).
CREATE TABLE core.webhook_attempts (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  delivery_id uuid NOT NULL REFERENCES core.webhook_deliveries(id),
  attempt int NOT NULL,
  status_code int,
  error text,
  response text,
  duration_ms int NOT NULL,
  attempted_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX webhook_attempts_delivery_ix ON core.webhook_attempts (tenant_id, delivery_id, attempt);
SELECT core.enable_rls('core.webhook_attempts');

-- The delivery job runs without a tenant; this lists the tenants with deliveries due (tenant ids only).
-- +goose StatementBegin
CREATE FUNCTION core.webhook_pending_tenants(at timestamptz) RETURNS SETOF uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = core, pg_temp AS
$$ SELECT DISTINCT tenant_id FROM core.webhook_deliveries WHERE status = 'pending' AND next_attempt_at <= at $$;
-- +goose StatementEnd

SELECT core.grant_app();

-- +goose Down
DROP FUNCTION IF EXISTS core.webhook_pending_tenants(timestamptz);
DROP TABLE IF EXISTS core.webhook_attempts;
DROP TABLE IF EXISTS core.webhook_deliveries;
DROP TABLE IF EXISTS core.webhooks;
ALTER TABLE core.outbox DROP COLUMN IF EXISTS company_id;
