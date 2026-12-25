-- +goose Up
-- The order flow of a restaurant: whether an order must be accepted before it is cooked, by order type and by role;
-- the kitchen refusing a dish with a reason; what is sold out.
CREATE TABLE pos.order_settings (
  company_id uuid PRIMARY KEY REFERENCES core.companies(id),
  tenant_id uuid NOT NULL,
  rules jsonb NOT NULL,                       -- one per order type, checked by pos.SaveOrderSettings
  reject_reasons text[] NOT NULL,
  void_reasons text[] NOT NULL,
  updated_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now()
);
SELECT core.enable_rls('pos.order_settings');

ALTER TABLE pos.kitchen_tickets
  ADD COLUMN state text NOT NULL DEFAULT 'accepted' CHECK (state IN ('pending', 'accepted', 'rejected')),
  ADD COLUMN decided_at timestamptz, ADD COLUMN decided_by uuid,
  ADD COLUMN due_at timestamptz;
ALTER TABLE pos.kitchen_lines
  ADD COLUMN reject_reason text,
  ADD COLUMN rejected_at timestamptz,
  ADD COLUMN reject_seen_at timestamptz;      -- the till has read it
CREATE INDEX kitchen_lines_unseen_ix ON pos.kitchen_lines (tenant_id, company_id, ticket_id) WHERE rejected_at IS NOT NULL AND reject_seen_at IS NULL;

CREATE TABLE pos.sold_out (
  company_id uuid NOT NULL REFERENCES core.companies(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  tenant_id uuid NOT NULL,
  until timestamptz,                          -- null: until someone puts it back
  created_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (company_id, item_id)
);
SELECT core.enable_rls('pos.sold_out');

-- Whoever cooks can also accept, refuse and mark sold out: in existing accounts, and in the roles new ones get.
INSERT INTO core.role_permissions (tenant_id, role_id, permission)
SELECT p.tenant_id, p.role_id, x.permission
FROM core.role_permissions p CROSS JOIN (VALUES ('pos.kitchen.accept'), ('pos.kitchen.reject'), ('pos.kitchen.sold_out')) x(permission)
WHERE p.permission = 'pos.kitchen.prepare'
ON CONFLICT DO NOTHING;
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}', (body->'permissions') || '["pos.kitchen.accept", "pos.kitchen.reject", "pos.kitchen.sold_out"]')
WHERE code = 'kitchen';
UPDATE platform.industry_templates t SET payload = jsonb_set(payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN r->>'code' = 'kitchen'
    THEN jsonb_set(r, '{permissions}', (r->'permissions') || '["pos.kitchen.accept", "pos.kitchen.reject", "pos.kitchen.sold_out"]') ELSE r END ORDER BY n)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY x(r, n)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "kitchen"}]';

SELECT core.grant_app();

-- +goose Down
UPDATE platform.industry_templates t SET payload = jsonb_set(payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN r->>'code' = 'kitchen'
    THEN jsonb_set(r, '{permissions}', (r->'permissions') - ARRAY['pos.kitchen.accept', 'pos.kitchen.reject', 'pos.kitchen.sold_out']) ELSE r END ORDER BY n)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY x(r, n)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "kitchen"}]';
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}', (body->'permissions') - ARRAY['pos.kitchen.accept', 'pos.kitchen.reject', 'pos.kitchen.sold_out'])
WHERE code = 'kitchen';
DELETE FROM core.role_permissions WHERE permission IN ('pos.kitchen.accept', 'pos.kitchen.reject', 'pos.kitchen.sold_out');
DROP TABLE pos.sold_out;
DROP INDEX pos.kitchen_lines_unseen_ix;
ALTER TABLE pos.kitchen_lines DROP COLUMN reject_seen_at, DROP COLUMN rejected_at, DROP COLUMN reject_reason;
ALTER TABLE pos.kitchen_tickets DROP COLUMN due_at, DROP COLUMN decided_by, DROP COLUMN decided_at, DROP COLUMN state;
DROP TABLE pos.order_settings;
