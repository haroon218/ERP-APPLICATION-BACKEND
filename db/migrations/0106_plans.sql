-- +goose Up
-- S2 (ADR-0045): subscription plans the super admin gives an account. limits: users, branches, registers and
-- companies an account may have (a missing key = no limit); features: the modules its companies may switch on
-- (empty = every module). An account without a plan has no limits (every account made before plans).
ALTER TABLE platform.plans
  ADD COLUMN description text NOT NULL DEFAULT '',
  ADD COLUMN sort_order int NOT NULL DEFAULT 100,
  ADD COLUMN active boolean NOT NULL DEFAULT true;

INSERT INTO platform.plans (id, code, name, description, price, sort_order, limits, features) VALUES
('01937a10-0000-7000-8000-000000000001', 'starter', 'Starter', 'One shop or restaurant: the till, quick flows and credit.', 0, 10,
 '{"users": 5, "branches": 1, "registers": 2, "companies": 1}',
 ARRAY['quick_flows', 'pos', 'restaurant', 'credit', 'assembly']),
('01937a10-0000-7000-8000-000000000002', 'business', 'Business', 'A growing business: orders, warehouses, HR and payroll.', 0, 20,
 '{"users": 25, "branches": 5, "registers": 10, "companies": 3}',
 ARRAY['quick_flows', 'purchase_advanced', 'sales_advanced', 'pos', 'restaurant', 'wms', 'assembly', 'credit', 'hr', 'payroll',
       'projects', 'fixed_assets']),
('01937a10-0000-7000-8000-000000000003', 'enterprise', 'Enterprise', 'Everything, no limits.', 0, 30, '{}', '{}')
ON CONFLICT (code) DO NOTHING;

ALTER TABLE platform.tenants ADD COLUMN status_reason text;

SELECT core.grant_app();

-- +goose Down
ALTER TABLE platform.tenants DROP COLUMN status_reason;
UPDATE platform.tenants SET plan_id = NULL;
DELETE FROM platform.plans WHERE code IN ('starter', 'business', 'enterprise');
ALTER TABLE platform.plans DROP COLUMN active, DROP COLUMN sort_order, DROP COLUMN description;
