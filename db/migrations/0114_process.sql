-- +goose Up
-- X9 (ADR-0055): process manufacturing.
--   * A making recipe (a formula) may have by-product lines (is_byproduct): what also comes out of a batch. They
--     are valued by the recipe's byproduct_method; the new method 'share' makes them co-products that share the
--     batch cost with the main product by sales value.
--   * potency_pct on a recipe line: the strength the quantity is quoted at. A batch takes more of a weaker lot
--     and less of a stronger one (the lot's strength is in inventory.lots.attributes->>'potency_pct').
--   * planned_qty on a transformation: the batch size the ingredients were issued for; yield = made ÷ planned.
ALTER TABLE mfg.boms DROP CONSTRAINT IF EXISTS boms_byproduct_method_check;
ALTER TABLE mfg.boms ADD CONSTRAINT boms_byproduct_method_check CHECK (byproduct_method IN ('none', 'net_realisable', 'manual', 'share'));
ALTER TABLE mfg.bom_lines ADD COLUMN potency_pct numeric(9,4) CHECK (potency_pct > 0 AND potency_pct <= 100);
ALTER TABLE mfg.transformations ADD COLUMN planned_qty numeric(20,6);

-- +goose Down
ALTER TABLE mfg.transformations DROP COLUMN planned_qty;
ALTER TABLE mfg.bom_lines DROP COLUMN potency_pct;
UPDATE mfg.boms SET byproduct_method = 'none' WHERE byproduct_method = 'share';
ALTER TABLE mfg.boms DROP CONSTRAINT boms_byproduct_method_check;
ALTER TABLE mfg.boms ADD CONSTRAINT boms_byproduct_method_check CHECK (byproduct_method IN ('none', 'net_realisable', 'manual'));
