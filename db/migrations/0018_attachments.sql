-- +goose Up
-- Files attached to any record (docs/04 core.attachments, docs/15 "Uploads"). The bytes live in the
-- file store (internal/platform/storage) under an application-generated key; this table holds the
-- metadata. Deleting an attachment is a soft delete so the audit trail keeps who removed what.
CREATE TABLE core.attachments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL REFERENCES platform.tenants(id),
  company_id uuid NOT NULL REFERENCES core.companies(id),
  entity text NOT NULL CHECK (entity ~ '^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$'),
  entity_id uuid NOT NULL,
  file_name text NOT NULL CHECK (length(file_name) BETWEEN 1 AND 255),
  content_type text NOT NULL,
  size_bytes bigint NOT NULL CHECK (size_bytes >= 0),
  sha256 text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
  storage_key text NOT NULL UNIQUE,
  note text CHECK (note IS NULL OR length(note) <= 1000),
  created_by uuid REFERENCES core.users(id),
  created_at timestamptz NOT NULL DEFAULT now(),
  deleted_at timestamptz,
  deleted_by uuid REFERENCES core.users(id)
);
CREATE INDEX attachments_entity_ix ON core.attachments (tenant_id, company_id, entity, entity_id, created_at DESC, id DESC)
  WHERE deleted_at IS NULL;
SELECT core.enable_rls('core.attachments');

-- No DELETE: removal is the soft delete above.
GRANT SELECT, INSERT, UPDATE ON core.attachments TO erp_app;

-- +goose Down
DROP TABLE core.attachments;
