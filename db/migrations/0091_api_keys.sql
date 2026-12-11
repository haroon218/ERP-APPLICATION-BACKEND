-- +goose Up
-- Public API keys (docs/15 §1, docs/16 §9, ADR-0028). A key is "erp_live_<prefix>_<secret>"; only
-- its SHA-256 is stored. It belongs to one company and acts as the user who created it, limited to
-- its scopes (a subset of the permission catalog) and to what that user may still do. Keys are
-- revoked, never deleted, so the audit trail keeps naming them.
CREATE TABLE core.api_keys (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
  prefix text NOT NULL CHECK (prefix ~ '^[a-z0-9]{12}$'),
  key_hash bytea NOT NULL CHECK (length(key_hash) = 32),
  scopes text[] NOT NULL CHECK (cardinality(scopes) > 0),
  rate_limit_per_min int NOT NULL DEFAULT 300 CHECK (rate_limit_per_min BETWEEN 1 AND 100000),
  allowed_ips cidr[] NOT NULL DEFAULT '{}',
  expires_at timestamptz,
  last_used_at timestamptz,
  last_used_ip text,
  revoked_at timestamptz,
  revoked_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid NOT NULL REFERENCES core.users(id)
);
-- The prefix finds the key before the tenant is known, so it is unique across tenants.
CREATE UNIQUE INDEX api_keys_prefix_ux ON core.api_keys (prefix);
CREATE INDEX api_keys_list_ix ON core.api_keys (tenant_id, company_id, created_at DESC, id DESC);
SELECT core.enable_rls('core.api_keys');

-- Authentication reads the tenant of a key prefix without a tenant context; this returns the tenant
-- id only (same pattern as core.outbox_pending_tenants). The key row itself is read under RLS.
-- +goose StatementBegin
CREATE FUNCTION core.api_key_tenant(p_prefix text) RETURNS uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = core, pg_temp AS
$$ SELECT tenant_id FROM core.api_keys WHERE prefix = p_prefix $$;
-- +goose StatementEnd

-- Actions taken with an API key are audited under the key (and its owner in user_id).
ALTER TABLE audit.audit_log ADD COLUMN api_key_id uuid;

SELECT core.grant_app();

-- +goose Down
ALTER TABLE audit.audit_log DROP COLUMN IF EXISTS api_key_id;
DROP FUNCTION IF EXISTS core.api_key_tenant(text);
DROP TABLE IF EXISTS core.api_keys;
