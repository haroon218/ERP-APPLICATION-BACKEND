-- +goose Up
-- X12 (ADR-0057): services companies. Time and costs on a project can be billed on to the customer: a timesheet
-- line has a bill rate, an entry knows what it will be billed for and which bill took it (kind time_bill).
-- Recurring invoices: a template that makes the same invoice every week, month, quarter or year.
ALTER TABLE projects.entries DROP CONSTRAINT entries_kind_check;
ALTER TABLE projects.entries ADD CONSTRAINT entries_kind_check
  CHECK (kind IN ('material', 'subcontract', 'labor', 'expense', 'bill', 'retention_release', 'retention_bill', 'time_bill'));
ALTER TABLE projects.entries
  ADD COLUMN billable_amount numeric(20,4) NOT NULL DEFAULT 0 CHECK (billable_amount >= 0),
  ADD COLUMN billed_by uuid REFERENCES projects.entries(id);
CREATE INDEX entries_unbilled_ix ON projects.entries (project_id) WHERE billable_amount > 0 AND billed_by IS NULL;
ALTER TABLE projects.entry_lines ADD COLUMN bill_rate numeric(20,4) NOT NULL DEFAULT 0 CHECK (bill_rate >= 0);

CREATE TABLE sales.recurring_invoices (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  customer_id uuid NOT NULL REFERENCES core.parties(id),
  warehouse_id uuid NOT NULL,
  frequency text NOT NULL CHECK (frequency IN ('weekly', 'monthly', 'quarterly', 'yearly')),
  next_date date NOT NULL,
  end_date date,
  is_active boolean NOT NULL DEFAULT true,
  lines jsonb NOT NULL,                 -- [{item_id, qty, unit_price?, note?}]
  invoices int NOT NULL DEFAULT 0,      -- how many it has made
  last_invoice_id uuid,
  last_error text,                      -- why the last run could not make its invoice
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1
);
CREATE INDEX recurring_invoices_due_ix ON sales.recurring_invoices (tenant_id, company_id, next_date) WHERE is_active;
SELECT core.enable_rls('sales.recurring_invoices');
SELECT core.grant_app();
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA projects TO erp_app;

-- +goose Down
DROP TABLE sales.recurring_invoices;
ALTER TABLE projects.entry_lines DROP COLUMN bill_rate;
DROP INDEX projects.entries_unbilled_ix;
ALTER TABLE projects.entries DROP COLUMN billed_by, DROP COLUMN billable_amount;
DELETE FROM projects.entry_lines WHERE entry_id IN (SELECT id FROM projects.entries WHERE kind = 'time_bill');
DELETE FROM projects.entries WHERE kind = 'time_bill';
ALTER TABLE projects.entries DROP CONSTRAINT entries_kind_check;
ALTER TABLE projects.entries ADD CONSTRAINT entries_kind_check
  CHECK (kind IN ('material', 'subcontract', 'labor', 'expense', 'bill', 'retention_release', 'retention_bill'));
