-- +goose Up
-- Serial numbers / IMEI (ADR-0035, electronics): which bill brought a unit in and which invoice sold it,
-- and a lookup by serial alone (a warranty claim starts from the IMEI on the box).
ALTER TABLE inventory.serials
  ADD COLUMN purchased_at date,
  ADD COLUMN source_id uuid,
  ADD COLUMN sold_invoice_id uuid,
  ADD COLUMN sold_at date;
CREATE INDEX serials_no_ix ON inventory.serials (tenant_id, company_id, serial_no);
CREATE INDEX serials_sold_ix ON inventory.serials (sold_invoice_id) WHERE sold_invoice_id IS NOT NULL;
CREATE INDEX serials_source_ix ON inventory.serials (source_id) WHERE source_id IS NOT NULL;

-- +goose Down
DROP INDEX inventory.serials_source_ix;
DROP INDEX inventory.serials_sold_ix;
DROP INDEX inventory.serials_no_ix;
ALTER TABLE inventory.serials DROP COLUMN sold_at, DROP COLUMN sold_invoice_id, DROP COLUMN source_id, DROP COLUMN purchased_at;
