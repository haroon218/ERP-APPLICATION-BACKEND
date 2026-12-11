-- +goose Up
-- Year-end close (docs/11-accounting.md §10): a closing journal zeroes every income and expense
-- account into Retained Earnings at the last day of the fiscal year. Reopening posts the reversal of
-- the closing journal. One active (closed) row per company and fiscal year; a reopened row stays as
-- history and the year can be closed again.
CREATE TABLE acct.year_closings (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  fiscal_year_id uuid REFERENCES core.fiscal_years(id),
  start_date date NOT NULL,
  end_date date NOT NULL,
  status text NOT NULL CHECK (status IN ('closed','reopened')),
  closing_journal_id uuid REFERENCES acct.journals(id),
  reopen_journal_id uuid REFERENCES acct.journals(id),
  net_profit numeric(20,4) NOT NULL,
  memo text,
  closed_at timestamptz NOT NULL DEFAULT now(),
  closed_by uuid,
  reopened_at timestamptz,
  reopened_by uuid,
  reopen_reason text,
  version int NOT NULL DEFAULT 1,
  CHECK (end_date > start_date)
);
CREATE UNIQUE INDEX year_closings_active_uq ON acct.year_closings (tenant_id, company_id, start_date) WHERE status = 'closed';
CREATE INDEX year_closings_list_ix ON acct.year_closings (tenant_id, company_id, start_date DESC, id);
-- acct.Post refuses a date inside a closed year: (company, status, end_date) finds it.
CREATE INDEX year_closings_check_ix ON acct.year_closings (tenant_id, company_id, end_date) WHERE status = 'closed';
SELECT core.enable_rls('acct.year_closings');
SELECT core.grant_app();

-- +goose Down
DROP TABLE IF EXISTS acct.year_closings;
