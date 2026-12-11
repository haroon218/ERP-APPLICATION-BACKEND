-- +goose Up
-- Output tax on sales documents (internal/modules/tax, ADR-0011).
--
-- Every amount column keeps its meaning: line_total is the line without tax, and profit and the
-- salesperson's commission are computed on it. The tax of a line sits beside it (tax_amount, which
-- 0025 already had on invoice lines) and the tax of the document in tax_total. total is what the
-- customer pays: the lines plus tax (plus rounding on an invoice). prices_include_tax records
-- whether the unit prices as entered included tax.
--
-- A line's tax_group_id is the group it was charged under (NULL: no tax). A sales order or
-- quotation line carries its group to the invoice, so the customer is invoiced the tax they were
-- quoted.
--
-- Documents without tax have zero or NULL in every new column and post exactly as before.
--
-- On a fresh database this runs before 0070 partitions the invoice tables; 0070 copies the new
-- column and its foreign key. On a database where 0070 already ran, the ALTERs apply to the
-- partitioned tables and reach every partition.

ALTER TABLE sales.invoices
  ADD COLUMN prices_include_tax boolean NOT NULL DEFAULT false;
ALTER TABLE sales.invoice_lines
  ADD COLUMN tax_group_id uuid REFERENCES acct.tax_groups(id);

ALTER TABLE sales.quotations
  ADD COLUMN prices_include_tax boolean NOT NULL DEFAULT false,
  ADD COLUMN tax_total numeric(20,4) NOT NULL DEFAULT 0;
ALTER TABLE sales.quotation_lines
  ADD COLUMN tax_group_id uuid REFERENCES acct.tax_groups(id),
  ADD COLUMN tax_amount numeric(20,4) NOT NULL DEFAULT 0;

ALTER TABLE sales.sales_orders
  ADD COLUMN prices_include_tax boolean NOT NULL DEFAULT false,
  ADD COLUMN tax_total numeric(20,4) NOT NULL DEFAULT 0;
ALTER TABLE sales.sales_order_lines
  ADD COLUMN tax_group_id uuid REFERENCES acct.tax_groups(id),
  ADD COLUMN tax_amount numeric(20,4) NOT NULL DEFAULT 0;

-- A return gives back the tax of what comes back: total = line totals + tax_total.
ALTER TABLE sales.sales_returns
  ADD COLUMN tax_total numeric(20,4) NOT NULL DEFAULT 0;
ALTER TABLE sales.sales_return_lines
  ADD COLUMN tax_amount numeric(20,4) NOT NULL DEFAULT 0;

SELECT core.grant_app();

-- +goose Down
ALTER TABLE sales.sales_return_lines DROP COLUMN IF EXISTS tax_amount;
ALTER TABLE sales.sales_returns DROP COLUMN IF EXISTS tax_total;
ALTER TABLE sales.sales_order_lines DROP COLUMN IF EXISTS tax_amount, DROP COLUMN IF EXISTS tax_group_id;
ALTER TABLE sales.sales_orders DROP COLUMN IF EXISTS tax_total, DROP COLUMN IF EXISTS prices_include_tax;
ALTER TABLE sales.quotation_lines DROP COLUMN IF EXISTS tax_amount, DROP COLUMN IF EXISTS tax_group_id;
ALTER TABLE sales.quotations DROP COLUMN IF EXISTS tax_total, DROP COLUMN IF EXISTS prices_include_tax;
ALTER TABLE sales.invoice_lines DROP COLUMN IF EXISTS tax_group_id;
ALTER TABLE sales.invoices DROP COLUMN IF EXISTS prices_include_tax;
