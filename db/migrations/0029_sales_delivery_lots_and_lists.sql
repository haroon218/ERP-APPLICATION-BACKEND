-- +goose Up
-- A delivery line records the lot it took (sales.DeliverOrderTx). WMS ships one line per lot, so an
-- order line can now have several delivery lines. NULL means the line took several lots (FEFO) or
-- the item has none. The stock moves keep the full lot detail either way.
ALTER TABLE sales.delivery_lines ADD COLUMN lot_id uuid REFERENCES inventory.lots(id);
CREATE INDEX delivery_lines_order_line_ix ON sales.delivery_lines (tenant_id, sales_order_line_id);

-- Keyset lists, newest first, for quotations, sales orders, deliveries and returns
-- (GET /sales/quotations, /orders, /deliveries, /returns). The lists can also filter by customer.
CREATE INDEX deliveries_date_ix ON sales.deliveries (tenant_id, company_id, doc_date, id);
CREATE INDEX deliveries_customer_ix ON sales.deliveries (tenant_id, company_id, customer_id, doc_date, id);
CREATE INDEX quotations_customer_ix ON sales.quotations (tenant_id, company_id, customer_id, doc_date, id);
CREATE INDEX sales_orders_customer_ix ON sales.sales_orders (tenant_id, company_id, customer_id, doc_date, id);
CREATE INDEX sales_returns_customer_ix ON sales.sales_returns (tenant_id, company_id, customer_id, doc_date, id);

-- +goose Down
DROP INDEX IF EXISTS sales.sales_returns_customer_ix;
DROP INDEX IF EXISTS sales.sales_orders_customer_ix;
DROP INDEX IF EXISTS sales.quotations_customer_ix;
DROP INDEX IF EXISTS sales.deliveries_customer_ix;
DROP INDEX IF EXISTS sales.deliveries_date_ix;
DROP INDEX IF EXISTS sales.delivery_lines_order_line_ix;
ALTER TABLE sales.delivery_lines DROP COLUMN IF EXISTS lot_id;
