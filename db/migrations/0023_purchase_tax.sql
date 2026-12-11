-- +goose Up
-- Tax on purchase documents (internal/modules/tax). Every amount column keeps its meaning: line_total
-- is the line excluding tax (what goes into stock), the tax of a line sits beside it. Documents
-- without tax have zero in every new column and post exactly as before.

ALTER TABLE purchase.purchase_orders
  ADD COLUMN prices_include_tax boolean NOT NULL DEFAULT false,
  ADD COLUMN tax_total numeric(20,4) NOT NULL DEFAULT 0;          -- total = lines + tax_total

ALTER TABLE purchase.purchase_order_lines
  ADD COLUMN tax_group_id uuid REFERENCES acct.tax_groups(id),     -- NULL: no tax
  ADD COLUMN tax_amount numeric(20,4) NOT NULL DEFAULT 0;

-- A receipt line carries the tax group of its order line (or the one given on receipt) to the bill.
ALTER TABLE purchase.grn_lines
  ADD COLUMN tax_group_id uuid REFERENCES acct.tax_groups(id);

-- total = subtotal + freight_total + tax_total; the vendor is owed total − wht_total.
ALTER TABLE purchase.vendor_bills
  ADD COLUMN prices_include_tax boolean NOT NULL DEFAULT false,
  ADD COLUMN withholding_code_id uuid REFERENCES acct.tax_codes(id),
  ADD COLUMN wht_total numeric(20,4) NOT NULL DEFAULT 0;

ALTER TABLE purchase.vendor_bill_lines
  ADD COLUMN tax_group_id uuid REFERENCES acct.tax_groups(id),
  ADD COLUMN tax_amount numeric(20,4) NOT NULL DEFAULT 0,         -- all tax on the line
  ADD COLUMN tax_recoverable numeric(20,4) NOT NULL DEFAULT 0,    -- of it, input tax (the rest is in the cost)
  ADD COLUMN wht_amount numeric(20,4) NOT NULL DEFAULT 0;         -- withholding on the line

-- total = line totals + tax_total (the debit note); the vendor owes back total − wht_total.
ALTER TABLE purchase.purchase_returns
  ADD COLUMN tax_total numeric(20,4) NOT NULL DEFAULT 0,
  ADD COLUMN wht_total numeric(20,4) NOT NULL DEFAULT 0;

ALTER TABLE purchase.purchase_return_lines
  ADD COLUMN tax_amount numeric(20,4) NOT NULL DEFAULT 0,
  ADD COLUMN tax_recoverable numeric(20,4) NOT NULL DEFAULT 0,
  ADD COLUMN wht_amount numeric(20,4) NOT NULL DEFAULT 0;

-- Tax on a charge (a freight invoice with sales tax): stock_amount + cogs_amount = total + tax_amount − tax_recoverable.
ALTER TABLE inventory.landed_costs
  ADD COLUMN tax_group_id uuid REFERENCES acct.tax_groups(id),
  ADD COLUMN tax_amount numeric(20,4) NOT NULL DEFAULT 0,
  ADD COLUMN tax_recoverable numeric(20,4) NOT NULL DEFAULT 0;

SELECT core.grant_app();

-- +goose Down
SELECT 1;
