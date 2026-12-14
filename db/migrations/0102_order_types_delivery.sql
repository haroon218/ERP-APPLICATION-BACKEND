-- +goose Up
-- Order types and delivery (R3, ADR-0040). A till sale says how the order is served: dine-in (a table and its
-- guests), takeaway, or delivery. A delivery has the customer's phone and address, a zone whose charge is a
-- service item (so the charge sells at its list price), a rider, and a status. Cash on delivery is booked to
-- "Cash with Riders" and moves into a drawer when the rider settles.
ALTER TABLE sales.invoices
  ADD COLUMN order_type text CHECK (order_type IN ('dine_in', 'takeaway', 'delivery')),
  ADD COLUMN table_id uuid,
  ADD COLUMN covers int CHECK (covers >= 0);

CREATE TABLE pos.delivery_zones (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  -- the service item that carries the charge (its sale price is the charge)
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  charge numeric(20,4) NOT NULL DEFAULT 0 CHECK (charge >= 0),
  -- orders of at least this much (before the charge) deliver free; NULL = never free
  free_above numeric(20,4) CHECK (free_above > 0),
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (company_id, name)
);
SELECT core.enable_rls('pos.delivery_zones');

CREATE TABLE pos.riders (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  phone text,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (company_id, name)
);
SELECT core.enable_rls('pos.riders');

CREATE TABLE pos.deliveries (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  invoice_id uuid NOT NULL UNIQUE,
  doc_no text NOT NULL,
  shift_id uuid NOT NULL,
  customer_id uuid,
  customer_name text NOT NULL DEFAULT '',
  phone text NOT NULL,
  address text NOT NULL,
  zone_id uuid REFERENCES pos.delivery_zones(id),
  rider_id uuid REFERENCES pos.riders(id),
  charge numeric(20,4) NOT NULL DEFAULT 0,
  total numeric(20,4) NOT NULL,
  -- what the rider collects at the door (0 = paid at the counter or online)
  cod_amount numeric(20,4) NOT NULL DEFAULT 0 CHECK (cod_amount >= 0),
  status text NOT NULL DEFAULT 'preparing' CHECK (status IN ('preparing', 'out', 'delivered', 'returned')),
  notes text,
  out_at timestamptz,
  delivered_at timestamptz,
  returned_at timestamptz,
  return_reason text,
  -- the cash movement that put the rider's cash in a drawer
  settled_movement_id uuid,
  settled_at timestamptz,
  created_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX deliveries_open_ix ON pos.deliveries (tenant_id, company_id, status, created_at);
CREATE INDEX deliveries_phone_ix ON pos.deliveries (tenant_id, company_id, phone, created_at DESC);
CREATE INDEX deliveries_rider_ix ON pos.deliveries (tenant_id, rider_id) WHERE settled_at IS NULL;
SELECT core.enable_rls('pos.deliveries');

-- Cash on delivery is a tender of its own.
ALTER TABLE acct.payments DROP CONSTRAINT IF EXISTS payments_method_check;
ALTER TABLE acct.payments ADD CONSTRAINT payments_method_check
  CHECK (method IN ('cash','bank','card','cheque','wallet','gift_card','store_credit','points','exchange','cod'));
ALTER TABLE sales.invoice_payments DROP CONSTRAINT IF EXISTS invoice_payments_method_check;
ALTER TABLE sales.invoice_payments ADD CONSTRAINT invoice_payments_method_check
  CHECK (method IN ('cash','bank','card','cheque','wallet','advance','credit_note','gift_card','store_credit','points','exchange','cod'));

SELECT core.grant_app();

-- +goose Down
ALTER TABLE sales.invoice_payments DROP CONSTRAINT IF EXISTS invoice_payments_method_check;
ALTER TABLE sales.invoice_payments ADD CONSTRAINT invoice_payments_method_check
  CHECK (method IN ('cash','bank','card','cheque','wallet','advance','credit_note','gift_card','store_credit','points','exchange'));
ALTER TABLE acct.payments DROP CONSTRAINT IF EXISTS payments_method_check;
ALTER TABLE acct.payments ADD CONSTRAINT payments_method_check
  CHECK (method IN ('cash','bank','card','cheque','wallet','gift_card','store_credit','points','exchange'));
DROP TABLE pos.deliveries;
DROP TABLE pos.riders;
DROP TABLE pos.delivery_zones;
ALTER TABLE sales.invoices DROP COLUMN covers, DROP COLUMN table_id, DROP COLUMN order_type;
