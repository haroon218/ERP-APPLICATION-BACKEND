-- +goose Up
-- Sales returns without an invoice (manager permission sales.return.without_invoice): the goods
-- come back at the item's current cost, and the customer is refunded in cash or by bank, or gets a
-- credit note on account. Such a return has no invoice and its lines no invoice line.
ALTER TABLE sales.sales_returns ALTER COLUMN invoice_id DROP NOT NULL;
ALTER TABLE sales.sales_return_lines ALTER COLUMN invoice_line_id DROP NOT NULL;
-- A credit note needs a customer to hold it.
ALTER TABLE sales.sales_returns ADD CONSTRAINT sales_returns_credit_needs_customer_ck
  CHECK (invoice_id IS NOT NULL OR refund_method <> 'credit_account' OR customer_id IS NOT NULL);
CREATE INDEX sales_returns_no_invoice_ix ON sales.sales_returns (tenant_id, company_id, doc_date, id) WHERE invoice_id IS NULL;

-- +goose Down
-- Fails while returns without an invoice exist: posted documents are never deleted.
DROP INDEX IF EXISTS sales.sales_returns_no_invoice_ix;
ALTER TABLE sales.sales_returns DROP CONSTRAINT IF EXISTS sales_returns_credit_needs_customer_ck;
ALTER TABLE sales.sales_return_lines ALTER COLUMN invoice_line_id SET NOT NULL;
ALTER TABLE sales.sales_returns ALTER COLUMN invoice_id SET NOT NULL;
