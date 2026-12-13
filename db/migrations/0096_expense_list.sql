-- +goose Up
-- Accounts → Expenses lists a company's expenses newest first (keyset on doc_date, id), and a cancelled
-- expense keeps who cancelled it and why next to its reversal journal.
CREATE INDEX expenses_list_ix ON acct.expenses (tenant_id, company_id, doc_date DESC, id DESC);
ALTER TABLE acct.expenses
  ADD COLUMN cancelled_at timestamptz,
  ADD COLUMN cancelled_by uuid,
  ADD COLUMN cancel_reason text;

-- +goose Down
ALTER TABLE acct.expenses DROP COLUMN cancel_reason, DROP COLUMN cancelled_by, DROP COLUMN cancelled_at;
DROP INDEX acct.expenses_list_ix;
