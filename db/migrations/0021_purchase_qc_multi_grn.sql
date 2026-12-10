-- +goose Up
-- Purchase: QC hold on receipt, rejection returns to the vendor, bills covering several receipts,
-- keyset-list indexes.
--
-- No data is rewritten: the new columns' defaults are already right for existing rows (nothing
-- pending QC, nothing rejected, so everything received counts as accepted).

-- Goods receipt lines: a line received with QC sits in stock state 'qc' until it is decided.
-- accepted = qty - qty_pending - qty_rejected; billable = accepted - qty_billed.
ALTER TABLE purchase.grn_lines
  ADD COLUMN qc_required boolean NOT NULL DEFAULT false,
  ADD COLUMN qty_pending numeric(20,6) NOT NULL DEFAULT 0,
  ADD COLUMN qty_rejected numeric(20,6) NOT NULL DEFAULT 0;
ALTER TABLE purchase.grn_lines DROP CONSTRAINT grn_lines_qc_status_check;
ALTER TABLE purchase.grn_lines ADD CONSTRAINT grn_lines_qc_status_check
  CHECK (qc_status IN ('pending','accepted','rejected','partial','quarantine'));
ALTER TABLE purchase.grn_lines ADD CONSTRAINT grn_lines_qc_qty_check
  CHECK (qty_pending >= 0 AND qty_rejected >= 0 AND qty_pending + qty_rejected <= qty
         AND qty_billed >= 0 AND qty_billed <= qty - qty_pending - qty_rejected);

-- A receipt whose goods were all rejected has nothing left to bill: 'closed'.
ALTER TABLE purchase.grns DROP CONSTRAINT grns_status_check;
ALTER TABLE purchase.grns ADD CONSTRAINT grns_status_check
  CHECK (status IN ('draft','qc_pending','posted','billed','closed','cancelled'));
DROP INDEX purchase.grns_unbilled_ix;
CREATE INDEX grns_unbilled_ix ON purchase.grns (tenant_id, company_id, vendor_id) WHERE status IN ('posted','qc_pending');

-- A return is either against a bill (debit note) or against a receipt (goods rejected at QC).
ALTER TABLE purchase.purchase_returns
  ALTER COLUMN vendor_bill_id DROP NOT NULL,
  ADD COLUMN grn_id uuid REFERENCES purchase.grns(id),
  ADD CONSTRAINT purchase_returns_source_check CHECK (vendor_bill_id IS NOT NULL OR grn_id IS NOT NULL);
ALTER TABLE purchase.purchase_return_lines
  ALTER COLUMN vendor_bill_line_id DROP NOT NULL,
  ADD COLUMN grn_line_id uuid REFERENCES purchase.grn_lines(id),
  ADD CONSTRAINT purchase_return_lines_source_check CHECK (vendor_bill_line_id IS NOT NULL OR grn_line_id IS NOT NULL);
CREATE INDEX purchase_returns_date_ix ON purchase.purchase_returns (tenant_id, company_id, doc_date, id);
CREATE INDEX purchase_returns_grn_ix ON purchase.purchase_returns (tenant_id, grn_id) WHERE grn_id IS NOT NULL;
CREATE INDEX purchase_return_lines_grn_line_ix ON purchase.purchase_return_lines (tenant_id, grn_line_id) WHERE grn_line_id IS NOT NULL;

-- Bill lines are looked up by receipt line (3-way match, value already cleared from GRNI).
CREATE INDEX vendor_bill_lines_grn_line_ix ON purchase.vendor_bill_lines (tenant_id, grn_line_id) WHERE grn_line_id IS NOT NULL;

-- Keyset lists ordered by (doc_date, id).
CREATE INDEX requisitions_date_ix ON purchase.requisitions (tenant_id, company_id, doc_date, id);
CREATE INDEX rfqs_date_ix ON purchase.rfqs (tenant_id, company_id, doc_date, id);

SELECT core.grant_app();

-- +goose Down
SELECT 1;
