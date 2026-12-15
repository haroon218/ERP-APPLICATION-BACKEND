-- +goose Up
-- X2 (ADR-0049): wholesale and distribution.
--   * Credit hold: a customer's credit policy may be "hold": an order over the limit (or with overdue invoices) is
--     saved on hold and waits for a release instead of being refused.
--   * Routes and van sales: a route has a salesperson, a van (a warehouse), visit days and its customers in visit
--     order; a sale made on a route remembers it.
--   * Salesperson targets per month.
--   * Trade schemes: promotions limited to customer groups, given on sales as a discount or free goods; every use
--     is recorded.
ALTER TABLE core.customer_profiles DROP CONSTRAINT customer_profiles_credit_policy_check;
ALTER TABLE core.customer_profiles ADD CONSTRAINT customer_profiles_credit_policy_check CHECK (credit_policy IN ('warn','block','hold'));

ALTER TABLE sales.sales_orders
  ADD COLUMN hold_reason text,
  ADD COLUMN released_by uuid,
  ADD COLUMN released_at timestamptz;

ALTER TABLE sales.routes
  ADD COLUMN salesperson_id uuid,
  ADD COLUMN warehouse_id uuid REFERENCES core.warehouses(id),
  -- Visit days as bits, Monday = 1 … Sunday = 64 (127: every day).
  ADD COLUMN days int NOT NULL DEFAULT 127 CHECK (days BETWEEN 0 AND 127),
  ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();

CREATE TABLE sales.route_customers (
  route_id uuid NOT NULL REFERENCES sales.routes(id),
  party_id uuid NOT NULL REFERENCES core.parties(id),
  tenant_id uuid NOT NULL,
  seq int NOT NULL DEFAULT 0,
  PRIMARY KEY (route_id, party_id)
);
CREATE INDEX route_customers_party_ix ON sales.route_customers (tenant_id, party_id);
SELECT core.enable_rls('sales.route_customers');

ALTER TABLE sales.invoices ADD COLUMN route_id uuid;

CREATE TABLE sales.targets (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  salesperson_id uuid NOT NULL,
  month date NOT NULL CHECK (extract(day FROM month) = 1),
  amount numeric(20,4) NOT NULL CHECK (amount >= 0),
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  UNIQUE (tenant_id, company_id, salesperson_id, month)
);
SELECT core.enable_rls('sales.targets');

CREATE TABLE sales.scheme_uses (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  promotion_id uuid NOT NULL,
  invoice_id uuid NOT NULL,
  doc_date date NOT NULL,
  customer_id uuid,
  line_no int NOT NULL,
  item_id uuid NOT NULL,
  qty numeric(20,6) NOT NULL,
  discount numeric(20,4) NOT NULL DEFAULT 0,
  free_qty numeric(20,6) NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX scheme_uses_ix ON sales.scheme_uses (tenant_id, company_id, doc_date, promotion_id);
SELECT core.enable_rls('sales.scheme_uses');

-- A wholesale sales rep sells from the van (on credit within the limit) and sees routes and targets.
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}',
  (body->'permissions') || '["sales.quick_sale.post", "sales.order.post", "sales.credit.sell_on_credit", "sales.route.view", "sales.target.view"]'::jsonb)
WHERE code = 'sales_rep';
-- The templates keep their own copy of their roles (ADR-0046): the same change there.
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' = 'sales_rep'
    THEN jsonb_set(x.r, '{permissions}', (x.r->'permissions') || '["sales.quick_sale.post", "sales.order.post", "sales.credit.sell_on_credit", "sales.route.view", "sales.target.view"]'::jsonb)
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "sales_rep"}]';

SELECT core.grant_app();

-- +goose Down
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}',
  (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(body->'permissions') p
   WHERE p #>> '{}' NOT IN ('sales.quick_sale.post', 'sales.order.post', 'sales.credit.sell_on_credit', 'sales.route.view', 'sales.target.view')))
WHERE code = 'sales_rep';
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' = 'sales_rep'
    THEN jsonb_set(x.r, '{permissions}', (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(x.r->'permissions') p
      WHERE p #>> '{}' NOT IN ('sales.quick_sale.post', 'sales.order.post', 'sales.credit.sell_on_credit', 'sales.route.view', 'sales.target.view')))
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "sales_rep"}]';
DROP TABLE sales.scheme_uses;
DROP TABLE sales.targets;
ALTER TABLE sales.invoices DROP COLUMN route_id;
DROP TABLE sales.route_customers;
ALTER TABLE sales.routes DROP COLUMN salesperson_id, DROP COLUMN warehouse_id, DROP COLUMN days, DROP COLUMN updated_at;
ALTER TABLE sales.sales_orders DROP COLUMN hold_reason, DROP COLUMN released_by, DROP COLUMN released_at;
ALTER TABLE core.customer_profiles DROP CONSTRAINT customer_profiles_credit_policy_check;
ALTER TABLE core.customer_profiles ADD CONSTRAINT customer_profiles_credit_policy_check CHECK (credit_policy IN ('warn','block'));
