-- +goose Up
-- The outbox dispatcher runs without a tenant. This function lets it discover which tenants have
-- pending events without reading any tenant data. The owner role must be able to bypass RLS
-- (superuser in dev; grant BYPASSRLS to the owner role in production).
-- +goose StatementBegin
CREATE FUNCTION core.outbox_pending_tenants(max_attempts int) RETURNS SETOF uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = core, pg_temp AS
$$ SELECT DISTINCT tenant_id FROM core.outbox WHERE published_at IS NULL AND attempts < max_attempts $$;
-- +goose StatementEnd

ALTER TABLE core.outbox ADD COLUMN last_error text;

CREATE TABLE core.user_mfa (
  user_id uuid PRIMARY KEY REFERENCES core.users(id),
  tenant_id uuid NOT NULL,
  recovery_codes_hash text[] NOT NULL DEFAULT '{}',
  pin_failed_count int NOT NULL DEFAULT 0,
  pin_locked_until timestamptz,
  login_failed_count int NOT NULL DEFAULT 0,
  login_locked_until timestamptz
);
SELECT core.enable_rls('core.user_mfa');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON audit.audit_log FROM erp_app;

-- +goose Down
SELECT 1;
