-- +goose Up
-- Manufacturing, session 5 round 1 (ADR-0022).
--
-- Work-order close. Materials issued by hand go to work in progress; each output report relieves
-- them at the recipe's proportion of what was reported (qty_consumed / cost_consumed), never more
-- than was issued. On close the unused rest comes back to stock at the cost it was issued at
-- (qty_returned / cost_returned); qty_issued, cost_issued and work_orders.wip_issued are then net
-- of returns, and what is still in work in progress goes to Production Variance.
ALTER TABLE mfg.work_order_materials
  ADD COLUMN IF NOT EXISTS qty_consumed numeric(20,6) NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS cost_consumed numeric(20,4) NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS qty_returned numeric(20,6) NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS cost_returned numeric(20,4) NOT NULL DEFAULT 0;
ALTER TABLE mfg.work_orders
  ADD COLUMN IF NOT EXISTS wip_returned numeric(20,4) NOT NULL DEFAULT 0;

-- Orders issued by hand before this migration relieved work in progress as a whole: spread what
-- they relieved over their materials in proportion to what each cost.
UPDATE mfg.work_order_materials m
SET qty_consumed = round(m.qty_issued * w.wip_relieved / w.wip_issued, 6),
    cost_consumed = round(m.cost_issued * w.wip_relieved / w.wip_issued, 4)
FROM mfg.work_orders w
WHERE w.id = m.work_order_id AND NOT w.backflush AND w.wip_issued > 0 AND w.wip_relieved > 0 AND m.qty_issued > 0;

-- MRP. Items are planned level by level by their low-level code (0 = no recipe uses the item; a
-- component is one level below the lowest product that uses it). The planner turns suggestions
-- into a draft purchase order (purchase_order_id) or a planned work order (work_order_id); the
-- suggestion is then accepted. mrp_runs.source tells a run started by a user from the nightly job.
ALTER TABLE mfg.mrp_suggestions
  ADD COLUMN IF NOT EXISTS low_level_code int NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS vendor_id uuid,
  ADD COLUMN IF NOT EXISTS purchase_order_id uuid,
  ADD COLUMN IF NOT EXISTS work_order_id uuid,
  ADD COLUMN IF NOT EXISTS converted_at timestamptz;
ALTER TABLE mfg.mrp_runs
  ADD COLUMN IF NOT EXISTS source text NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'job'));
CREATE INDEX IF NOT EXISTS mrp_runs_company_ix ON mfg.mrp_runs (tenant_id, company_id, run_date DESC, id DESC);

-- Subcontracting. On the final receipt, material sent that the goods did not use is returned to
-- stock (qty_returned) or is a shortage at the vendor (qty_short): absorbed into the cost of the
-- goods, written off to Loss – Theft and Shrinkage, or charged back to the vendor by a debit note
-- (Dr Accounts Payable). shortage_value is what the shortage cost; debit_note_no numbers the
-- charge-back.
ALTER TABLE mfg.subcontract_orders
  ADD COLUMN IF NOT EXISTS shortage_action text CHECK (shortage_action IN ('absorb', 'write_off', 'charge_back')),
  ADD COLUMN IF NOT EXISTS shortage_value numeric(20,4) NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS debit_note_no text;
ALTER TABLE mfg.subcontract_order_lines
  ADD COLUMN IF NOT EXISTS qty_returned numeric(20,6) NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS qty_short numeric(20,6) NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE mfg.subcontract_order_lines DROP COLUMN IF EXISTS qty_short, DROP COLUMN IF EXISTS qty_returned;
ALTER TABLE mfg.subcontract_orders DROP COLUMN IF EXISTS debit_note_no, DROP COLUMN IF EXISTS shortage_value, DROP COLUMN IF EXISTS shortage_action;
DROP INDEX IF EXISTS mfg.mrp_runs_company_ix;
ALTER TABLE mfg.mrp_runs DROP COLUMN IF EXISTS source;
ALTER TABLE mfg.mrp_suggestions DROP COLUMN IF EXISTS converted_at, DROP COLUMN IF EXISTS work_order_id, DROP COLUMN IF EXISTS purchase_order_id,
  DROP COLUMN IF EXISTS vendor_id, DROP COLUMN IF EXISTS low_level_code;
ALTER TABLE mfg.work_orders DROP COLUMN IF EXISTS wip_returned;
ALTER TABLE mfg.work_order_materials DROP COLUMN IF EXISTS cost_returned, DROP COLUMN IF EXISTS qty_returned,
  DROP COLUMN IF EXISTS cost_consumed, DROP COLUMN IF EXISTS qty_consumed;
