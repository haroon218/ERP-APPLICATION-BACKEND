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

-- core.grant_app() grants full DML on every table, which silently gave UPDATE and DELETE on the
-- audit log back to the application role each time a later migration called it. From here on the
-- function itself keeps the audit log append-only, so no migration has to remember the REVOKE.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION core.grant_app() RETURNS void LANGUAGE plpgsql AS $$
DECLARE s text;
BEGIN
  FOREACH s IN ARRAY ARRAY['platform','core','inventory','wms','purchase','sales','pos','mfg','acct','hr','payroll','audit'] LOOP
    EXECUTE format('GRANT USAGE ON SCHEMA %I TO erp_app', s);
    EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %I TO erp_app', s);
    EXECUTE format('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %I TO erp_app', s);
    EXECUTE format('GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA %I TO erp_app', s);
  END LOOP;
  REVOKE UPDATE, DELETE, TRUNCATE ON audit.audit_log, audit.login_history FROM erp_app;
END $$;
-- +goose StatementEnd

SELECT core.grant_app();

-- +goose Down
SELECT 1;
