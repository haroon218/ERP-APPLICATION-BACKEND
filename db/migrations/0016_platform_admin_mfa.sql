-- +goose Up
-- Operator (platform admin) sign-in with mandatory two-factor, docs/15 §1. Operators are not tenant
-- data, so these tables have no tenant_id and no RLS.

ALTER TABLE platform.admins
  ADD COLUMN totp_secret text,                          -- sealed, like core.users.totp_secret
  ADD COLUMN totp_enabled_at timestamptz,
  ADD COLUMN totp_last_step bigint NOT NULL DEFAULT 0,
  ADD COLUMN recovery_codes_hash text[] NOT NULL DEFAULT '{}',
  ADD COLUMN login_failed_count int NOT NULL DEFAULT 0,
  ADD COLUMN login_locked_until timestamptz,
  ADD COLUMN last_login_at timestamptz;

CREATE TABLE platform.admin_login_history (
  id uuid PRIMARY KEY,
  admin_id uuid REFERENCES platform.admins(id),
  email text,
  occurred_at timestamptz NOT NULL DEFAULT now(),
  ip text,
  user_agent text,
  success boolean NOT NULL,
  reason text
);
CREATE INDEX admin_login_history_admin_ix ON platform.admin_login_history (admin_id, occurred_at DESC);
-- Append-only whatever grants later migrations hand out.
CREATE TRIGGER admin_login_history_append_only BEFORE UPDATE OR DELETE ON platform.admin_login_history
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

GRANT SELECT, INSERT ON platform.admin_login_history TO erp_app;

-- +goose Down
DROP TABLE IF EXISTS platform.admin_login_history;
ALTER TABLE platform.admins
  DROP COLUMN IF EXISTS last_login_at,
  DROP COLUMN IF EXISTS login_locked_until,
  DROP COLUMN IF EXISTS login_failed_count,
  DROP COLUMN IF EXISTS recovery_codes_hash,
  DROP COLUMN IF EXISTS totp_last_step,
  DROP COLUMN IF EXISTS totp_enabled_at,
  DROP COLUMN IF EXISTS totp_secret;
