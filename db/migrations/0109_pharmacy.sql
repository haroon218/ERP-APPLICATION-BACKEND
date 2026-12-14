-- +goose Up
-- X5 (ADR-0048): pharmacy. A medicine's drug details (generic / salt, strength, form, schedule, DRAP registration,
-- maximum retail price) sit next to the item; a sale of a prescription or controlled medicine carries the doctor
-- and patient (sales.prescriptions, one per invoice).
CREATE TABLE inventory.item_pharma (
  item_id uuid PRIMARY KEY REFERENCES inventory.items(id),
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  generic_name text NOT NULL DEFAULT '',
  strength text NOT NULL DEFAULT '',
  dosage_form text NOT NULL DEFAULT '',
  schedule text NOT NULL DEFAULT 'otc' CHECK (schedule IN ('otc','prescription','controlled')),
  drap_reg_no text NOT NULL DEFAULT '',
  -- Maximum retail price of one base unit (DRAP: no sale above the printed price). NULL = none printed.
  mrp numeric(20,4) CHECK (mrp IS NULL OR mrp > 0),
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid
);
CREATE INDEX item_pharma_generic_ix ON inventory.item_pharma (tenant_id, company_id, lower(generic_name), lower(strength));
SELECT core.enable_rls('inventory.item_pharma');

CREATE TABLE sales.prescriptions (
  invoice_id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_date date NOT NULL,
  doctor_name text NOT NULL,
  doctor_reg_no text NOT NULL DEFAULT '',
  patient_name text NOT NULL,
  patient_phone text NOT NULL DEFAULT '',
  rx_no text NOT NULL DEFAULT '',
  notes text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX prescriptions_date_ix ON sales.prescriptions (tenant_id, company_id, doc_date);
SELECT core.enable_rls('sales.prescriptions');

SELECT core.grant_app();

-- +goose Down
DROP TABLE sales.prescriptions;
DROP TABLE inventory.item_pharma;
