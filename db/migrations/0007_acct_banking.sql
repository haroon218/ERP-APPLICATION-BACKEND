-- +goose Up
-- Banking (docs/11-accounting.md §7): bank-account register, cheques, bank statements and
-- reconciliation.

-- Register details of a cash, bank or wallet GL account. The row's id is the GL account's id, so the
-- ids the API already returned for /acct/bank-accounts (the account ids) stay valid.
CREATE TABLE acct.bank_accounts (
  id uuid PRIMARY KEY REFERENCES acct.accounts(id),
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  kind text NOT NULL CHECK (kind IN ('cash','bank','wallet')),
  bank_name text,
  branch_name text,
  account_title text,
  account_number text,
  iban text,
  -- Reconciliation starts here: book lines before it count as cleared, and the statement balance is
  -- statement_opening_balance (the bank's balance the day before) plus the imported lines.
  reconcile_from date,
  statement_opening_balance numeric(20,4),
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1
);
CREATE INDEX bank_accounts_company_ix ON acct.bank_accounts (tenant_id, company_id);
SELECT core.enable_rls('acct.bank_accounts');

-- Cheques received from customers and issued to vendors.
--   in:  received → deposited (posts the receipt) → cleared | bounced;  received → cancelled
--   out: issued (posts the payment) → cleared | bounced;  issued → cancelled (stop payment)
-- A bounce or stop-payment posts a counter-entry and a new open item for the amount.
CREATE TABLE acct.cheques (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  direction text NOT NULL CHECK (direction IN ('in','out')),
  party_id uuid NOT NULL REFERENCES core.parties(id),
  cheque_no text NOT NULL,
  drawn_on text NOT NULL DEFAULT '',
  amount numeric(20,4) NOT NULL CHECK (amount > 0),
  doc_date date NOT NULL,
  cheque_date date NOT NULL,
  bank_account_id uuid REFERENCES acct.accounts(id),
  status text NOT NULL CHECK (status IN ('received','deposited','issued','cleared','bounced','cancelled')),
  payment_id uuid REFERENCES acct.payments(id),
  journal_id uuid REFERENCES acct.journals(id),
  deposit_date date,
  cleared_date date,
  cleared_statement_line_id uuid,
  returned_date date,
  return_journal_id uuid REFERENCES acct.journals(id),
  return_reason text,
  allocations jsonb,
  reference text,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
-- One live cheque per direction, drawee bank and number.
CREATE UNIQUE INDEX cheques_number_uq ON acct.cheques (tenant_id, company_id, direction, drawn_on, cheque_no) WHERE status <> 'cancelled';
CREATE INDEX cheques_register_ix ON acct.cheques (tenant_id, company_id, cheque_date, id);
CREATE INDEX cheques_status_ix ON acct.cheques (tenant_id, company_id, status, cheque_date, id);
CREATE INDEX cheques_journal_ix ON acct.cheques (tenant_id, journal_id) WHERE journal_id IS NOT NULL;
CREATE INDEX cheques_return_journal_ix ON acct.cheques (tenant_id, return_journal_id) WHERE return_journal_id IS NOT NULL;
CREATE INDEX cheques_statement_line_ix ON acct.cheques (tenant_id, cleared_statement_line_id) WHERE cleared_statement_line_id IS NOT NULL;
CREATE INDEX cheques_party_ix ON acct.cheques (tenant_id, company_id, party_id, cheque_date);
SELECT core.enable_rls('acct.cheques');

-- One imported statement file.
CREATE TABLE acct.bank_statement_imports (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  bank_account_id uuid NOT NULL REFERENCES acct.accounts(id),
  file_name text,
  line_count int NOT NULL,
  skipped_count int NOT NULL,
  date_from date,
  date_to date,
  closing_balance numeric(20,4),
  imported_at timestamptz NOT NULL DEFAULT now(),
  imported_by uuid
);
CREATE INDEX bank_statement_imports_ix ON acct.bank_statement_imports (tenant_id, bank_account_id, imported_at);
SELECT core.enable_rls('acct.bank_statement_imports');

-- Statement lines. amount > 0 is money into the bank, < 0 money out. A line matches at most one book
-- line (a journal line on the bank's GL account) and a book line at most one statement line.
-- journal_lines is partitioned by date, so the match keeps the line's id and date (no foreign key).
CREATE TABLE acct.bank_statement_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  bank_account_id uuid NOT NULL REFERENCES acct.accounts(id),
  import_id uuid NOT NULL REFERENCES acct.bank_statement_imports(id),
  line_no int NOT NULL,
  txn_date date NOT NULL,
  description text NOT NULL DEFAULT '',
  reference text NOT NULL DEFAULT '',
  amount numeric(20,4) NOT NULL CHECK (amount <> 0),
  balance numeric(20,4),
  fingerprint text NOT NULL,
  matched_line_id uuid,
  matched_line_date date,
  matched_journal_id uuid REFERENCES acct.journals(id),
  match_kind text CHECK (match_kind IN ('auto','manual','journal')),
  matched_at timestamptz,
  matched_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  CHECK ((matched_line_id IS NULL) = (matched_line_date IS NULL))
);
-- Re-importing an overlapping statement skips the lines already there.
CREATE UNIQUE INDEX bank_statement_lines_fp_uq ON acct.bank_statement_lines (tenant_id, bank_account_id, fingerprint);
CREATE UNIQUE INDEX bank_statement_lines_match_uq ON acct.bank_statement_lines (tenant_id, matched_line_id) WHERE matched_line_id IS NOT NULL;
CREATE INDEX bank_statement_lines_date_ix ON acct.bank_statement_lines (tenant_id, company_id, bank_account_id, txn_date, id);
CREATE INDEX bank_statement_lines_open_ix ON acct.bank_statement_lines (tenant_id, bank_account_id, txn_date) WHERE matched_line_id IS NULL;
CREATE INDEX bank_statement_lines_journal_ix ON acct.bank_statement_lines (tenant_id, matched_journal_id) WHERE matched_journal_id IS NOT NULL;
SELECT core.enable_rls('acct.bank_statement_lines');

SELECT core.grant_app();

-- +goose Down
DROP TABLE IF EXISTS acct.bank_statement_lines;
DROP TABLE IF EXISTS acct.bank_statement_imports;
DROP TABLE IF EXISTS acct.cheques;
DROP TABLE IF EXISTS acct.bank_accounts;
