-- +goose Up
-- Manufacturing round 6 (ADR-0015): BOM effective dates, component substitutes, disassembly
-- recipes with by-products, and quality control of production output.
--
-- Effective dates. mfg.boms.valid_from / valid_to (from 0030) are now written and read: the recipe
-- used for a document is the version valid on the document date (the default version when it is
-- valid, otherwise the newest valid version).
ALTER TABLE mfg.boms
  ADD CONSTRAINT boms_validity_ck CHECK (valid_to IS NULL OR valid_from IS NULL OR valid_to >= valid_from);

-- An item may have one default making recipe (assembly, virtual, recipe) and one default
-- disassembly recipe (what it is cut or broken into) at the same time.
DROP INDEX IF EXISTS mfg.boms_default_uq;
CREATE UNIQUE INDEX boms_default_uq ON mfg.boms (tenant_id, company_id, item_id, (kind = 'disassembly')) WHERE is_default AND is_active;

-- Quality control: output of a recipe with qc_required (copied onto the work order when it is
-- planned) is received into stock state 'qc' and inspected to available or damaged.
ALTER TABLE mfg.boms
  ADD COLUMN IF NOT EXISTS qc_required boolean NOT NULL DEFAULT false;
ALTER TABLE mfg.work_orders
  ADD COLUMN IF NOT EXISTS qc_required boolean NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS qty_qc_pending numeric(20,6) NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS qty_qc_accepted numeric(20,6) NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS qty_qc_rejected numeric(20,6) NOT NULL DEFAULT 0;

-- Substitutes. A line with substitute_of set is used only when the primary line it points at is
-- short; its qty is what replaces the primary line's full qty. By-products of a disassembly
-- recipe are lines with is_byproduct; byproduct_value is their fixed value per unit
-- (byproduct_method 'manual').
ALTER TABLE mfg.bom_lines
  ADD COLUMN IF NOT EXISTS is_byproduct boolean NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS byproduct_value numeric(20,4) CHECK (byproduct_value >= 0);
ALTER TABLE mfg.bom_lines
  ADD CONSTRAINT bom_lines_substitute_fk FOREIGN KEY (substitute_of) REFERENCES mfg.bom_lines(id) ON DELETE CASCADE;

-- +goose Down
ALTER TABLE mfg.bom_lines DROP CONSTRAINT IF EXISTS bom_lines_substitute_fk;
ALTER TABLE mfg.bom_lines DROP COLUMN IF EXISTS byproduct_value, DROP COLUMN IF EXISTS is_byproduct;
ALTER TABLE mfg.work_orders
  DROP COLUMN IF EXISTS qty_qc_rejected, DROP COLUMN IF EXISTS qty_qc_accepted,
  DROP COLUMN IF EXISTS qty_qc_pending, DROP COLUMN IF EXISTS qc_required;
ALTER TABLE mfg.boms DROP COLUMN IF EXISTS qc_required;
DROP INDEX IF EXISTS mfg.boms_default_uq;
CREATE UNIQUE INDEX boms_default_uq ON mfg.boms (tenant_id, company_id, item_id) WHERE is_default AND is_active;
ALTER TABLE mfg.boms DROP CONSTRAINT IF EXISTS boms_validity_ck;
