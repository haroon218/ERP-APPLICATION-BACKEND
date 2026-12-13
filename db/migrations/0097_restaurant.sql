-- +goose Up
-- Restaurant (ADR-0035): the dining tables of a company, at most one open order (held cart) per table,
-- and the service charge a register adds to a table's bill.
CREATE TABLE pos.tables (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  area text NOT NULL DEFAULT '',
  seats int NOT NULL DEFAULT 4 CHECK (seats > 0),
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  UNIQUE (company_id, code)
);
SELECT core.enable_rls('pos.tables');
SELECT core.grant_app();
CREATE UNIQUE INDEX held_carts_table_ux ON pos.held_carts (table_id) WHERE status = 'held' AND table_id IS NOT NULL;
ALTER TABLE pos.terminals
  ADD COLUMN service_charge_pct numeric(9,4) NOT NULL DEFAULT 0 CHECK (service_charge_pct >= 0 AND service_charge_pct <= 100);

-- +goose Down
ALTER TABLE pos.terminals DROP COLUMN service_charge_pct;
DROP INDEX pos.held_carts_table_ux;
DROP TABLE pos.tables;
