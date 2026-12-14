-- +goose Up
-- Kitchens (R4, ADR-0041). Stations (Kitchen, Bar, Grill…) with routes by item or category; kitchen tickets kept on
-- the server with a number per company and business day; each line has its station and status (new → preparing →
-- ready → served). Taking back a dish the kitchen already has is logged in kitchen_voids (append-only).
CREATE TABLE pos.kitchen_stations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  sort int NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (company_id, name)
);
SELECT core.enable_rls('pos.kitchen_stations');

CREATE TABLE pos.kitchen_routes (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  station_id uuid NOT NULL REFERENCES pos.kitchen_stations(id) ON DELETE CASCADE,
  category_id uuid,
  item_id uuid,
  CHECK ((category_id IS NULL) <> (item_id IS NULL))
);
CREATE UNIQUE INDEX kitchen_routes_category_ux ON pos.kitchen_routes (company_id, category_id) WHERE category_id IS NOT NULL;
CREATE UNIQUE INDEX kitchen_routes_item_ux ON pos.kitchen_routes (company_id, item_id) WHERE item_id IS NOT NULL;
SELECT core.enable_rls('pos.kitchen_routes');

CREATE TABLE pos.kitchen_tickets (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  business_date date NOT NULL,
  ticket_no int NOT NULL,
  terminal_id uuid NOT NULL,
  shift_id uuid NOT NULL,
  table_id uuid,
  label text NOT NULL DEFAULT '',
  order_type text CHECK (order_type IN ('dine_in', 'takeaway', 'delivery')),
  covers int CHECK (covers >= 0),
  created_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (company_id, business_date, ticket_no)
);
CREATE INDEX kitchen_tickets_recent_ix ON pos.kitchen_tickets (tenant_id, company_id, created_at DESC);
SELECT core.enable_rls('pos.kitchen_tickets');

CREATE TABLE pos.kitchen_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  ticket_id uuid NOT NULL REFERENCES pos.kitchen_tickets(id),
  line_no int NOT NULL,
  station_id uuid REFERENCES pos.kitchen_stations(id),
  item_id uuid,
  name text NOT NULL,
  detail text NOT NULL DEFAULT '',
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  uom text NOT NULL DEFAULT '',
  voided_qty numeric(20,6) NOT NULL DEFAULT 0 CHECK (voided_qty >= 0 AND voided_qty <= qty),
  status text NOT NULL DEFAULT 'new' CHECK (status IN ('new', 'preparing', 'ready', 'served', 'voided')),
  started_at timestamptz,
  ready_at timestamptz,
  served_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (ticket_id, line_no)
);
CREATE INDEX kitchen_lines_open_ix ON pos.kitchen_lines (tenant_id, company_id, status) WHERE status IN ('new', 'preparing', 'ready');
SELECT core.enable_rls('pos.kitchen_lines');

CREATE TABLE pos.kitchen_voids (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  line_id uuid NOT NULL REFERENCES pos.kitchen_lines(id),
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  reason text NOT NULL,
  status_at_void text NOT NULL,
  voided_by uuid,
  approved_by uuid,
  override_id uuid,
  created_at timestamptz NOT NULL DEFAULT now()
);
SELECT core.enable_rls('pos.kitchen_voids');
CREATE TRIGGER kitchen_voids_append_only BEFORE UPDATE OR DELETE ON pos.kitchen_voids
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

SELECT core.grant_app();

-- +goose Down
DROP TABLE pos.kitchen_voids;
DROP TABLE pos.kitchen_lines;
DROP TABLE pos.kitchen_tickets;
DROP TABLE pos.kitchen_routes;
DROP TABLE pos.kitchen_stations;
