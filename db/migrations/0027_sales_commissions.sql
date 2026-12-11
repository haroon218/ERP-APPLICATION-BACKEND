-- +goose Up
-- Sales commissions (docs/09-sales.md). A rule gives a salesperson (or everyone) a rate in percent
-- of the net sale or of the profit, for one item, one category or everything. Posting an invoice
-- writes one commission row per line that a rule covers and accrues it in the invoice journal
-- (Dr Sales Commission / Cr Commission Payable). Returns and cancellations write negative rows,
-- so the commission is always net of returns. sales.commissions is append-only.

-- A role that does not bypass RLS must fail here rather than seed nothing.
SET LOCAL row_security = off;

ALTER TABLE sales.commission_rules
  ADD COLUMN item_id uuid REFERENCES inventory.items(id),
  ADD COLUMN name text NOT NULL DEFAULT '',
  ADD COLUMN created_by uuid,
  ADD COLUMN deactivated_at timestamptz,
  ADD COLUMN deactivated_by uuid,
  ADD CONSTRAINT commission_rules_rate_ck CHECK (rate >= 0 AND rate <= 100),
  ADD CONSTRAINT commission_rules_scope_ck CHECK (item_id IS NULL OR category_id IS NULL);
-- One active rule per scope (salesperson or everyone × item, category or everything).
CREATE UNIQUE INDEX commission_rules_scope_uq ON sales.commission_rules (tenant_id, company_id,
  coalesce(salesperson_id, '00000000-0000-0000-0000-000000000000'::uuid),
  coalesce(item_id, '00000000-0000-0000-0000-000000000000'::uuid),
  coalesce(category_id, '00000000-0000-0000-0000-000000000000'::uuid)) WHERE is_active;
CREATE INDEX commission_rules_company_ix ON sales.commission_rules (tenant_id, company_id, created_at, id);

ALTER TABLE sales.commissions
  ADD COLUMN invoice_line_id uuid REFERENCES sales.invoice_lines(id),
  ADD COLUMN invoice_doc_date date,
  ADD COLUMN item_id uuid,
  ADD COLUMN rule_id uuid REFERENCES sales.commission_rules(id),
  ADD COLUMN basis text NOT NULL DEFAULT 'revenue' CHECK (basis IN ('revenue','profit')),
  ADD COLUMN source_type text NOT NULL DEFAULT 'sales.invoice',
  ADD COLUMN source_id uuid,
  ADD COLUMN source_no text,
  ADD COLUMN journal_id uuid;
UPDATE sales.commissions c SET invoice_doc_date = v.doc_date, source_id = c.invoice_id
FROM sales.invoices v WHERE v.id = c.invoice_id;
CREATE INDEX commissions_invoice_ix ON sales.commissions (tenant_id, invoice_id);
CREATE INDEX commissions_line_ix ON sales.commissions (tenant_id, invoice_line_id) WHERE invoice_line_id IS NOT NULL;
CREATE INDEX commissions_date_ix ON sales.commissions (tenant_id, company_id, doc_date, id);
CREATE TRIGGER commissions_append_only BEFORE UPDATE OR DELETE ON sales.commissions
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

-- Accounts and roles for companies that already have a chart (the default chart has 2250 and 6120;
-- older charts may not). New companies get them from acct.SeedCompany and sales.SeedCompany.
-- A code already used by an account of another type is left alone.
INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, type, subtype)
SELECT gen_random_uuid(), c.tenant_id, c.company_id, x.code, x.name, x.type, x.subtype
FROM (SELECT DISTINCT tenant_id, company_id FROM acct.accounts) c
CROSS JOIN (VALUES ('2250', 'Commission Payable', 'liability', 'other'),
                   ('6120', 'Sales Commission', 'expense', 'operating')) AS x(code, name, type, subtype)
ON CONFLICT (tenant_id, company_id, code) DO NOTHING;

INSERT INTO acct.account_roles (id, tenant_id, company_id, role, account_id)
SELECT gen_random_uuid(), a.tenant_id, a.company_id, x.role, a.id
FROM acct.accounts a
JOIN (VALUES ('2250', 'commission_payable', 'liability'), ('6120', 'commission_expense', 'expense')) AS x(code, role, type)
  ON x.code = a.code AND x.type = a.type
ON CONFLICT DO NOTHING;

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
-- The accounts and roles stay: they belong to the default chart and may carry postings.
DROP TRIGGER IF EXISTS commissions_append_only ON sales.commissions;
DROP INDEX IF EXISTS sales.commissions_date_ix;
DROP INDEX IF EXISTS sales.commissions_line_ix;
DROP INDEX IF EXISTS sales.commissions_invoice_ix;
ALTER TABLE sales.commissions
  DROP COLUMN IF EXISTS journal_id,
  DROP COLUMN IF EXISTS source_no,
  DROP COLUMN IF EXISTS source_id,
  DROP COLUMN IF EXISTS source_type,
  DROP COLUMN IF EXISTS basis,
  DROP COLUMN IF EXISTS rule_id,
  DROP COLUMN IF EXISTS item_id,
  DROP COLUMN IF EXISTS invoice_doc_date,
  DROP COLUMN IF EXISTS invoice_line_id;
DROP INDEX IF EXISTS sales.commission_rules_company_ix;
DROP INDEX IF EXISTS sales.commission_rules_scope_uq;
ALTER TABLE sales.commission_rules
  DROP CONSTRAINT IF EXISTS commission_rules_scope_ck,
  DROP CONSTRAINT IF EXISTS commission_rules_rate_ck,
  DROP COLUMN IF EXISTS deactivated_by,
  DROP COLUMN IF EXISTS deactivated_at,
  DROP COLUMN IF EXISTS created_by,
  DROP COLUMN IF EXISTS name,
  DROP COLUMN IF EXISTS item_id;
