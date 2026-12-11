-- +goose Up
-- Accounting API and financial reports (docs/11-accounting.md, docs/13-reports-catalog.md §2.4–2.8).

-- 5130 Overhead Absorbed for companies created before the account joined the default chart.
-- New companies get it from acct.SeedCompany.
INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, type, subtype)
SELECT gen_random_uuid(), a.tenant_id, a.company_id, '5130', 'Overhead Absorbed', 'expense', 'cogs'
FROM acct.accounts a
WHERE a.code = '5120'
ON CONFLICT (tenant_id, company_id, code) DO NOTHING;

INSERT INTO acct.account_roles (id, tenant_id, company_id, role, account_id)
SELECT gen_random_uuid(), a.tenant_id, a.company_id, 'overhead_absorbed', a.id
FROM acct.accounts a
WHERE a.code = '5130'
ON CONFLICT DO NOTHING;

-- Journal list: newest first, keyset on (doc_date, id), optionally filtered by source type.
CREATE INDEX journals_keyset_ix ON acct.journals (tenant_id, company_id, doc_date, id);
CREATE INDEX journals_source_date_ix ON acct.journals (tenant_id, company_id, source_type, doc_date, id);
-- Reversal lookup (a journal is reversed at most once through the API).
CREATE INDEX journals_reverses_ix ON acct.journals (tenant_id, reverses_journal_id) WHERE reverses_journal_id IS NOT NULL;

-- General ledger and cash book: lines of one account in date order, keyset on (doc_date, id).
-- It covers every query journal_lines_account_ix (0003) served, which is dropped: one index fewer
-- to maintain for every posted line (a 5,000-line payroll journal writes 5,000 entries per index).
CREATE INDEX journal_lines_account_keyset_ix ON acct.journal_lines (tenant_id, company_id, account_id, doc_date, id);
DROP INDEX acct.journal_lines_account_ix;

-- AR / AP aging: open documents of one side of the sub-ledger.
CREATE INDEX open_items_side_open_ix ON acct.open_items (tenant_id, company_id, side, party_id, due_date) WHERE open_amount <> 0;

-- Account list keyset on code is served by UNIQUE (tenant_id, company_id, code).

-- +goose Down
DROP INDEX IF EXISTS acct.open_items_side_open_ix;
CREATE INDEX IF NOT EXISTS journal_lines_account_ix ON acct.journal_lines (tenant_id, company_id, account_id, doc_date);
DROP INDEX IF EXISTS acct.journal_lines_account_keyset_ix;
DROP INDEX IF EXISTS acct.journals_reverses_ix;
DROP INDEX IF EXISTS acct.journals_source_date_ix;
DROP INDEX IF EXISTS acct.journals_keyset_ix;
