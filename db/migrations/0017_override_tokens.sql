-- +goose Up
-- Supervisor PIN overrides, docs/15 §1. A supervisor's PIN (core.users.pin_hash, argon2id) approves
-- one restricted action for a cashier. The approval is a single-use token, valid for 60 seconds and
-- bound to the action, the document and the amount. Only the token's SHA-256 is stored. Rows are kept
-- after use as the record of who approved what.

CREATE TABLE core.override_tokens (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL REFERENCES platform.tenants(id),
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid NOT NULL REFERENCES core.branches(id),
  token_hash text NOT NULL UNIQUE,
  action text NOT NULL,                   -- the permission approved, e.g. pos.sale.void
  document_id uuid,                       -- NULL for actions without a document (open the drawer)
  amount numeric(20,4) NOT NULL DEFAULT 0 CHECK (amount >= 0),
  supervisor_id uuid NOT NULL REFERENCES core.users(id),
  requested_by uuid NOT NULL REFERENCES core.users(id),
  reason text,
  created_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL,
  consumed_at timestamptz,
  CHECK (expires_at > created_at)
);
CREATE INDEX override_tokens_supervisor_ix ON core.override_tokens (tenant_id, supervisor_id, created_at DESC);
CREATE INDEX override_tokens_document_ix ON core.override_tokens (tenant_id, document_id) WHERE document_id IS NOT NULL;
SELECT core.enable_rls('core.override_tokens');

GRANT SELECT, INSERT, UPDATE ON core.override_tokens TO erp_app;

-- +goose Down
DROP TABLE IF EXISTS core.override_tokens;
