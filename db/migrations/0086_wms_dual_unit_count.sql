-- +goose Up
-- WMS stock counts of dual-unit items (ADR-0023). The counter enters both measures (pieces and
-- weight). system_qty2 is the second measure the system held when the count started;
-- counted_qty2 / recount_qty2 what was found (NULL: only the stock quantity was counted, and the
-- second measure follows at the standard ratio as before). On posting, variance_qty2 is the
-- change of the second measure, weight_variance the weight found beyond what the piece variance
-- explains (in the item's weight unit) and weight_variance_value what was posted to Weight
-- Variance for it (signed like the variance; zero when the weight is only the second measure).
ALTER TABLE wms.count_lines
  ADD COLUMN IF NOT EXISTS system_qty2 numeric(20,6) NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS recount_qty2 numeric(20,6),
  ADD COLUMN IF NOT EXISTS variance_qty2 numeric(20,6),
  ADD COLUMN IF NOT EXISTS weight_variance numeric(20,6),
  ADD COLUMN IF NOT EXISTS weight_variance_value numeric(20,4);

-- Counts still running get the second-measure snapshot they would have taken.
UPDATE wms.count_lines l SET system_qty2 = CASE WHEN l.bin_id <> '00000000-0000-0000-0000-000000000000' THEN
    coalesce((SELECT s.qty2 FROM wms.bin_stock s WHERE s.bin_id = l.bin_id AND s.item_id = l.item_id AND s.lot_id = l.lot_id AND s.state = 'available'), 0)
  ELSE
    coalesce((SELECT sum(b.qty2) FROM inventory.stock_balances b WHERE b.company_id = c.company_id AND b.warehouse_id = c.warehouse_id
              AND b.item_id = l.item_id AND b.lot_id = l.lot_id AND b.state = 'available'), 0)
    - coalesce((SELECT sum(s.qty2) FROM wms.bin_stock s WHERE s.company_id = c.company_id AND s.warehouse_id = c.warehouse_id
              AND s.item_id = l.item_id AND s.lot_id = l.lot_id AND s.state = 'available'), 0)
  END
FROM wms.counts c
WHERE c.id = l.count_id AND c.status IN ('draft', 'counting', 'review');

-- +goose Down
ALTER TABLE wms.count_lines DROP COLUMN IF EXISTS weight_variance_value, DROP COLUMN IF EXISTS weight_variance,
  DROP COLUMN IF EXISTS variance_qty2, DROP COLUMN IF EXISTS recount_qty2, DROP COLUMN IF EXISTS system_qty2;
