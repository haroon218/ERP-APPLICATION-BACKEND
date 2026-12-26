-- +goose Up
-- Foodpanda (Delivery Hero "Integration Middleware", direct integration). Foodpanda sends orders to
-- /api/v1/foodpanda/order/{remote_id}; the restaurant accepts or refuses them here; answers leave through
-- pos.foodpanda_calls, so an order is never lost to a bad connection.
CREATE TABLE pos.foodpanda_settings (
  company_id uuid PRIMARY KEY REFERENCES core.companies(id),
  tenant_id uuid NOT NULL,
  is_active boolean NOT NULL DEFAULT false,
  api_url text NOT NULL,
  username text NOT NULL DEFAULT '',
  password text,                              -- sealed
  secret text,                                -- sealed; signs what Foodpanda sends
  customer_id uuid NOT NULL,                  -- Foodpanda in the customers' ledger: what it owes
  fee_item_id uuid NOT NULL,                  -- the delivery fee of orders the restaurant delivers itself
  courier_pays boolean NOT NULL DEFAULT false, -- the Foodpanda rider pays cash when collecting
  version int NOT NULL DEFAULT 1,
  updated_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now()
);
SELECT core.enable_rls('pos.foodpanda_settings');

CREATE TABLE pos.foodpanda_outlets (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  remote_id text NOT NULL UNIQUE,             -- names the outlet in what Foodpanda sends, across all accounts
  chain_code text NOT NULL DEFAULT '',
  vendor_code text NOT NULL DEFAULT '',
  global_entity_id text NOT NULL DEFAULT 'FP_PK',
  terminal_id uuid NOT NULL REFERENCES pos.terminals(id), -- its open shift takes the orders
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX foodpanda_outlets_ix ON pos.foodpanda_outlets (tenant_id, company_id);
SELECT core.enable_rls('pos.foodpanda_outlets');

-- Which item a dish on Foodpanda is, where its remote code is not the item's code.
CREATE TABLE pos.foodpanda_items (
  company_id uuid NOT NULL REFERENCES core.companies(id),
  remote_key text NOT NULL,                   -- the remote code, or name:<name> for a dish without one
  tenant_id uuid NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  created_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (company_id, remote_key)
);
SELECT core.enable_rls('pos.foodpanda_items');

CREATE TABLE pos.foodpanda_orders (
  id uuid PRIMARY KEY,                        -- the remoteOrderId Foodpanda is given
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  outlet_id uuid NOT NULL REFERENCES pos.foodpanda_outlets(id),
  token text NOT NULL,
  code text NOT NULL,
  short_code text NOT NULL DEFAULT '',
  kind text NOT NULL CHECK (kind IN ('own_delivery', 'vendor_delivery', 'pickup')),
  status text NOT NULL DEFAULT 'waiting' CHECK (status IN ('waiting', 'accepted', 'picked_up', 'rejected', 'cancelled')),
  payload jsonb NOT NULL,                     -- the order as received
  is_test boolean NOT NULL DEFAULT false,
  expires_at timestamptz,
  received_at timestamptz NOT NULL DEFAULT now(),
  decided_at timestamptz,
  decided_by uuid,
  reject_reason text,
  ready_at timestamptz,
  courier_at timestamptz,
  picked_up_at timestamptz,
  cancelled_at timestamptz,
  cancel_seen_at timestamptz,
  ticket_id uuid,
  invoice_id uuid,
  note text,                                  -- what a person has to look at
  UNIQUE (company_id, token)
);
CREATE INDEX foodpanda_orders_recent_ix ON pos.foodpanda_orders (tenant_id, company_id, received_at DESC, id DESC);
CREATE INDEX foodpanda_orders_ticket_ix ON pos.foodpanda_orders (ticket_id) WHERE ticket_id IS NOT NULL;
CREATE INDEX foodpanda_orders_invoice_ix ON pos.foodpanda_orders (invoice_id) WHERE invoice_id IS NOT NULL;
SELECT core.enable_rls('pos.foodpanda_orders');

-- What has to be told to Foodpanda.
CREATE TABLE pos.foodpanda_calls (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  outlet_id uuid NOT NULL REFERENCES pos.foodpanda_outlets(id),
  order_id uuid REFERENCES pos.foodpanda_orders(id),
  kind text NOT NULL CHECK (kind IN ('accept', 'reject', 'prepared', 'picked_up', 'availability')),
  method text NOT NULL,
  url text NOT NULL,
  body jsonb,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'failed')),
  attempts int NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  lease_until timestamptz,
  give_up_at timestamptz NOT NULL,
  last_error text,
  created_at timestamptz NOT NULL DEFAULT now(),
  sent_at timestamptz
);
CREATE INDEX foodpanda_calls_due_ix ON pos.foodpanda_calls (next_attempt_at) WHERE status = 'pending';
CREATE INDEX foodpanda_calls_order_ix ON pos.foodpanda_calls (order_id, created_at DESC);
SELECT core.enable_rls('pos.foodpanda_calls');

-- The dishes Foodpanda was told are not available.
CREATE TABLE pos.foodpanda_unavailable (
  outlet_id uuid NOT NULL REFERENCES pos.foodpanda_outlets(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  tenant_id uuid NOT NULL,
  remote_code text NOT NULL,
  until timestamptz,
  PRIMARY KEY (outlet_id, item_id)
);
SELECT core.enable_rls('pos.foodpanda_unavailable');

-- Foodpanda's requests name an outlet before the tenant is known, and the sender looks for work across tenants;
-- these return ids only (the pattern of core.api_key_tenant).
-- +goose StatementBegin
CREATE FUNCTION pos.foodpanda_outlet(p_remote_id text) RETURNS TABLE (tenant_id uuid, company_id uuid, outlet_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pos, pg_temp AS
$$ SELECT o.tenant_id, o.company_id, o.id FROM pos.foodpanda_outlets o WHERE o.remote_id = p_remote_id AND o.is_active $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION pos.foodpanda_due() RETURNS TABLE (tenant_id uuid, company_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pos, pg_temp AS
$$ SELECT DISTINCT c.tenant_id, c.company_id FROM pos.foodpanda_calls c
   WHERE c.status = 'pending' AND c.next_attempt_at <= now() AND (c.lease_until IS NULL OR c.lease_until < now()) LIMIT 100 $$;
-- +goose StatementEnd

ALTER TABLE pos.kitchen_tickets DROP CONSTRAINT kitchen_tickets_order_type_check,
  ADD CONSTRAINT kitchen_tickets_order_type_check CHECK (order_type IN ('dine_in', 'takeaway', 'delivery', 'foodpanda'));

-- Whoever sets up kitchens sets up Foodpanda; a floor supervisor gets every till right but the set-up ones.
INSERT INTO core.role_permissions (tenant_id, role_id, permission)
SELECT tenant_id, role_id, 'pos.foodpanda.manage' FROM core.role_permissions WHERE permission = 'pos.kitchen.setup'
ON CONFLICT DO NOTHING;
UPDATE platform.job_roles SET body = jsonb_set(body, '{except}', (body->'except') || '["pos.foodpanda.manage"]') WHERE code = 'supervisor';
UPDATE platform.industry_templates t SET payload = jsonb_set(payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN r->>'code' = 'supervisor' THEN jsonb_set(r, '{except}', (r->'except') || '["pos.foodpanda.manage"]') ELSE r END ORDER BY n)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY x(r, n)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "supervisor"}]';

-- An order paid in cash on delivery by a customer with an account can come back: the rider owes nothing for it.
ALTER TABLE sales.sales_returns DROP CONSTRAINT IF EXISTS sales_returns_refund_method_check;
ALTER TABLE sales.sales_returns ADD CONSTRAINT sales_returns_refund_method_check
  CHECK (refund_method IN ('credit_account','cash','bank','store_credit','exchange','cod'));

SELECT core.grant_app();

-- +goose Down
ALTER TABLE sales.sales_returns DROP CONSTRAINT IF EXISTS sales_returns_refund_method_check;
ALTER TABLE sales.sales_returns ADD CONSTRAINT sales_returns_refund_method_check
  CHECK (refund_method IN ('credit_account','cash','bank','store_credit','exchange')) NOT VALID;
UPDATE platform.industry_templates t SET payload = jsonb_set(payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN r->>'code' = 'supervisor' THEN jsonb_set(r, '{except}', (r->'except') - 'pos.foodpanda.manage') ELSE r END ORDER BY n)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY x(r, n)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "supervisor"}]';
UPDATE platform.job_roles SET body = jsonb_set(body, '{except}', (body->'except') - 'pos.foodpanda.manage') WHERE code = 'supervisor';
DELETE FROM core.role_permissions WHERE permission = 'pos.foodpanda.manage';
UPDATE pos.kitchen_tickets SET order_type = 'delivery' WHERE order_type = 'foodpanda';
ALTER TABLE pos.kitchen_tickets DROP CONSTRAINT kitchen_tickets_order_type_check,
  ADD CONSTRAINT kitchen_tickets_order_type_check CHECK (order_type IN ('dine_in', 'takeaway', 'delivery'));
DROP FUNCTION pos.foodpanda_due();
DROP FUNCTION pos.foodpanda_outlet(text);
DROP TABLE pos.foodpanda_unavailable;
DROP TABLE pos.foodpanda_calls;
DROP TABLE pos.foodpanda_orders;
DROP TABLE pos.foodpanda_items;
DROP TABLE pos.foodpanda_outlets;
DROP TABLE pos.foodpanda_settings;
