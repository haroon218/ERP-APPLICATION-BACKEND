-- +goose Up
-- Manufacturing round 5: standard costing of work orders, and planning data for MRP.
--
-- Standard costing. A work order is costed at standard when its product is valued at standard
-- (inventory.items.valuation_method = 'standard') or when it is created with costing = 'standard'.
-- Its good output then enters stock at the standard unit cost (the item's standard_cost, or the
-- work order's rolled-up standard when the item has none), and the difference to actual cost is
-- posted to Production Variance in the completion's journal. variance_posted adds up what the work
-- order has posted to Production Variance: completion variances and, on close, unused work in
-- progress. mfg.transformations.variance is the variance of one posting, so that every document
-- still adds up: input_cost + charge_cost = output_cost + waste_cost + loss_cost + variance.
ALTER TABLE mfg.work_orders
  ADD COLUMN IF NOT EXISTS costing text NOT NULL DEFAULT 'actual' CHECK (costing IN ('actual', 'standard')),
  ADD COLUMN IF NOT EXISTS variance_posted numeric(20,4) NOT NULL DEFAULT 0;
ALTER TABLE mfg.transformations
  ADD COLUMN IF NOT EXISTS variance numeric(20,4) NOT NULL DEFAULT 0;

-- Planning data. lead_time_days, safety_stock and max_qty already exist on the item.
--   lot_sizing     lot_for_lot: order the net shortage; order_up_to: order up to max_qty
--   min_order_qty  a smaller order is raised to this
--   order_multiple an order is rounded up to a multiple of this (pack or batch size)
ALTER TABLE inventory.items
  ADD COLUMN IF NOT EXISTS lot_sizing text NOT NULL DEFAULT 'lot_for_lot' CHECK (lot_sizing IN ('lot_for_lot', 'order_up_to')),
  ADD COLUMN IF NOT EXISTS min_order_qty numeric(20,6) CHECK (min_order_qty >= 0),
  ADD COLUMN IF NOT EXISTS order_multiple numeric(20,6) CHECK (order_multiple > 0);

-- MRP suggestions carry when to place the order (need date minus lead time) and the net shortage
-- before lot sizing.
ALTER TABLE mfg.mrp_suggestions
  ADD COLUMN IF NOT EXISTS order_date date,
  ADD COLUMN IF NOT EXISTS lead_time_days int NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS net_qty numeric(20,6);

-- Open purchase order lines by item, for MRP supply.
CREATE INDEX IF NOT EXISTS purchase_order_lines_item_ix ON purchase.purchase_order_lines (tenant_id, item_id);

-- +goose Down
DROP INDEX IF EXISTS purchase.purchase_order_lines_item_ix;
ALTER TABLE mfg.mrp_suggestions DROP COLUMN IF EXISTS net_qty, DROP COLUMN IF EXISTS lead_time_days, DROP COLUMN IF EXISTS order_date;
ALTER TABLE inventory.items DROP COLUMN IF EXISTS order_multiple, DROP COLUMN IF EXISTS min_order_qty, DROP COLUMN IF EXISTS lot_sizing;
ALTER TABLE mfg.transformations DROP COLUMN IF EXISTS variance;
ALTER TABLE mfg.work_orders DROP COLUMN IF EXISTS variance_posted, DROP COLUMN IF EXISTS costing;
