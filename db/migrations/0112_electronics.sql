-- +goose Up
-- X7 (ADR-0052): electronics.
--   * Serial history: every step of a unit (bought, sold, returned, sale cancelled, warranty claim, sent to the
--     vendor, back from the vendor, replaced, delivered) is a row of inventory.serial_events (append-only).
--   * Warranty claims: a repair ticket for a unit sold, sent to the vendor on an RMA and delivered back.
--   * Accessories: items suggested at the till when an item is sold (a phone suggests its case and charger).
CREATE TABLE inventory.serial_events (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  serial_id uuid NOT NULL,
  item_id uuid NOT NULL,
  serial_no text NOT NULL,
  at timestamptz NOT NULL DEFAULT now(),
  kind text NOT NULL CHECK (kind IN ('purchased', 'purchase_cancelled', 'sold', 'sale_cancelled', 'returned',
    'claim_received', 'sent_to_vendor', 'back_from_vendor', 'replaced', 'replacement', 'claim_delivered', 'claim_cancelled')),
  doc_type text,
  doc_id uuid,
  doc_no text,
  party_id uuid,
  warehouse_id uuid,
  note text,
  created_by uuid
);
CREATE INDEX serial_events_serial_ix ON inventory.serial_events (serial_id, at, id);
CREATE INDEX serial_events_at_ix ON inventory.serial_events (tenant_id, company_id, at DESC);
SELECT core.enable_rls('inventory.serial_events');

-- The history of the units already recorded: their purchase and, when sold, their sale.
INSERT INTO inventory.serial_events (id, tenant_id, company_id, serial_id, item_id, serial_no, at, kind, doc_type, doc_id, doc_no, party_id, warehouse_id)
SELECT gen_random_uuid(), s.tenant_id, s.company_id, s.id, s.item_id, s.serial_no, coalesce(s.purchased_at, s.created_at), 'purchased',
       'vendor_bill', s.source_id, b.doc_no, b.vendor_id, s.warehouse_id
FROM inventory.serials s LEFT JOIN purchase.vendor_bills b ON b.id = s.source_id;
INSERT INTO inventory.serial_events (id, tenant_id, company_id, serial_id, item_id, serial_no, at, kind, doc_type, doc_id, doc_no, party_id, warehouse_id)
SELECT gen_random_uuid(), s.tenant_id, s.company_id, s.id, s.item_id, s.serial_no, s.sold_at, 'sold',
       'invoice', s.sold_invoice_id, v.doc_no, v.customer_id, s.warehouse_id
FROM inventory.serials s LEFT JOIN sales.invoices v ON v.id = s.sold_invoice_id
WHERE s.status = 'sold' AND s.sold_at IS NOT NULL;

CREATE TABLE inventory.warranty_claims (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  serial_id uuid NOT NULL REFERENCES inventory.serials(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  customer_id uuid,
  invoice_id uuid,
  received_on date NOT NULL,
  problem text NOT NULL,
  in_warranty boolean NOT NULL,
  warranty_until date,
  status text NOT NULL DEFAULT 'received' CHECK (status IN ('received', 'at_vendor', 'ready', 'delivered', 'cancelled')),
  vendor_id uuid,
  rma_no text,
  sent_on date,
  back_on date,
  outcome text CHECK (outcome IN ('repaired', 'replaced', 'rejected')),
  replacement_serial_id uuid REFERENCES inventory.serials(id),
  resolution text,
  delivered_on date,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1
);
CREATE INDEX warranty_claims_ix ON inventory.warranty_claims (tenant_id, company_id, created_at DESC, id DESC);
CREATE INDEX warranty_claims_serial_ix ON inventory.warranty_claims (serial_id);
SELECT core.enable_rls('inventory.warranty_claims');

CREATE TABLE inventory.item_accessories (
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  accessory_id uuid NOT NULL REFERENCES inventory.items(id),
  tenant_id uuid NOT NULL,
  sort int NOT NULL DEFAULT 0,
  PRIMARY KEY (item_id, accessory_id),
  CHECK (item_id <> accessory_id)
);
SELECT core.enable_rls('inventory.item_accessories');
-- Tills carry each item's accessories: a change goes out with the item.
CREATE TRIGGER item_accessories_pos_feed AFTER INSERT OR UPDATE OR DELETE ON inventory.item_accessories
  FOR EACH ROW EXECUTE FUNCTION pos.feed_item_child();

-- A floor supervisor runs warranty claims; a sales associate takes a unit in.
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}', (body->'permissions') || '["inventory.warranty.*"]'::jsonb)
WHERE code = 'supervisor';
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' = 'supervisor'
    THEN jsonb_set(x.r, '{permissions}', (x.r->'permissions') || '["inventory.warranty.*"]'::jsonb)
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "supervisor"}]';
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}', (body->'permissions') || '["inventory.warranty.view", "inventory.warranty.create"]'::jsonb)
WHERE code = 'sales_associate';
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' = 'sales_associate'
    THEN jsonb_set(x.r, '{permissions}', (x.r->'permissions') || '["inventory.warranty.view", "inventory.warranty.create"]'::jsonb)
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "sales_associate"}]';

SELECT core.grant_app();

-- +goose Down
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}',
  (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(body->'permissions') p WHERE p #>> '{}' NOT IN ('inventory.warranty.*')))
WHERE code = 'supervisor';
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' = 'supervisor'
    THEN jsonb_set(x.r, '{permissions}', (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(x.r->'permissions') p
      WHERE p #>> '{}' NOT IN ('inventory.warranty.*')))
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "supervisor"}]';
UPDATE platform.job_roles SET body = jsonb_set(body, '{permissions}',
  (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(body->'permissions') p WHERE p #>> '{}' NOT IN ('inventory.warranty.view', 'inventory.warranty.create')))
WHERE code = 'sales_associate';
UPDATE platform.industry_templates t SET payload = jsonb_set(t.payload, '{roles}', (
  SELECT jsonb_agg(CASE WHEN x.r->>'code' = 'sales_associate'
    THEN jsonb_set(x.r, '{permissions}', (SELECT coalesce(jsonb_agg(p), '[]'::jsonb) FROM jsonb_array_elements(x.r->'permissions') p
      WHERE p #>> '{}' NOT IN ('inventory.warranty.view', 'inventory.warranty.create')))
    ELSE x.r END ORDER BY x.ord)
  FROM jsonb_array_elements(t.payload->'roles') WITH ORDINALITY AS x(r, ord)))
WHERE jsonb_typeof(t.payload->'roles') = 'array' AND t.payload->'roles' @> '[{"code": "sales_associate"}]';
DROP TRIGGER IF EXISTS item_accessories_pos_feed ON inventory.item_accessories;
DROP TABLE inventory.item_accessories;
DROP TABLE inventory.warranty_claims;
DROP TABLE inventory.serial_events;
