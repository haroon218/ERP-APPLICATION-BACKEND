-- +goose Up
-- X4 (ADR-0053): bakery.
--   * Pre-orders: a custom cake (or any order made for a customer) with a pickup time and a deposit taken now; at
--     pickup it is sold to the customer, the deposit (an advance on the customer's account) is used first and the
--     rest is paid.
--   * Bakes take their expiry from the item's shelf life (or the company's default) — no schema change.
CREATE TABLE sales.preorders (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  warehouse_id uuid NOT NULL,
  doc_no text NOT NULL,
  customer_id uuid NOT NULL REFERENCES core.parties(id),
  pickup_at timestamptz NOT NULL,
  message text,
  notes text,
  total numeric(20,4) NOT NULL DEFAULT 0,
  deposit numeric(20,4) NOT NULL DEFAULT 0 CHECK (deposit >= 0),
  deposit_payment_id uuid,
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'collected', 'cancelled')),
  invoice_id uuid,
  collected_at timestamptz,
  cancelled_at timestamptz,
  cancel_reason text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1
);
CREATE INDEX preorders_pickup_ix ON sales.preorders (tenant_id, company_id, pickup_at, id);
CREATE INDEX preorders_open_ix ON sales.preorders (tenant_id, company_id, status) WHERE status = 'open';
SELECT core.enable_rls('sales.preorders');

CREATE TABLE sales.preorder_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  preorder_id uuid NOT NULL REFERENCES sales.preorders(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  unit_price numeric(20,4) NOT NULL CHECK (unit_price >= 0),
  line_total numeric(20,4) NOT NULL,
  note text
);
CREATE INDEX preorder_lines_ix ON sales.preorder_lines (preorder_id, line_no);
SELECT core.enable_rls('sales.preorder_lines');

-- The counter takes pre-orders and hands them over; the supervisor also cancels.
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}', (body->'permissions') || '["sales.preorder.*"]'::jsonb)
WHERE code IN ('supervisor', 'sales_associate');
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' IN ('supervisor', 'sales_associate')
    THEN jsonb_set(x.r, '{permissions}', (x.r->'permissions') || '["sales.preorder.*"]'::jsonb)
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array'
  AND (t.payload->'roles' @> '[{"code": "supervisor"}]' OR t.payload->'roles' @> '[{"code": "sales_associate"}]');
-- Production writes off what is stale at day end.
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}', (body->'permissions') || '["inventory.adjustment.write_off", "inventory.reason_code.view"]'::jsonb)
WHERE code = 'production';
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' = 'production'
    THEN jsonb_set(x.r, '{permissions}', (x.r->'permissions') || '["inventory.adjustment.write_off", "inventory.reason_code.view"]'::jsonb)
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "production"}]';

SELECT core.grant_app();

-- +goose Down
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}',
  (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(body->'permissions') p
   WHERE p #>> '{}' NOT IN ('sales.preorder.*', 'inventory.adjustment.write_off', 'inventory.reason_code.view')))
WHERE code IN ('supervisor', 'sales_associate', 'production');
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' IN ('supervisor', 'sales_associate', 'production')
    THEN jsonb_set(x.r, '{permissions}', (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(x.r->'permissions') p
      WHERE p #>> '{}' NOT IN ('sales.preorder.*', 'inventory.adjustment.write_off', 'inventory.reason_code.view')))
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array';
DROP TABLE sales.preorder_lines;
DROP TABLE sales.preorders;
