-- +goose Up
CREATE TABLE acct.accounts (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  parent_id uuid REFERENCES acct.accounts(id),
  type text NOT NULL CHECK (type IN ('asset','liability','equity','income','expense')),
  subtype text NOT NULL DEFAULT 'other',
  is_group boolean NOT NULL DEFAULT false,
  is_control boolean NOT NULL DEFAULT false,
  currency_code char(3),
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('acct.accounts');

CREATE TABLE acct.account_roles (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  role text NOT NULL,
  category_id uuid,
  account_id uuid NOT NULL REFERENCES acct.accounts(id)
);
CREATE UNIQUE INDEX account_roles_uq ON acct.account_roles (tenant_id, company_id, role, coalesce(category_id, '00000000-0000-0000-0000-000000000000'::uuid));
SELECT core.enable_rls('acct.account_roles');

CREATE TABLE acct.journals (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  kind text NOT NULL DEFAULT 'auto' CHECK (kind IN ('auto','manual','reversal','opening','closing')),
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  memo text,
  reverses_journal_id uuid REFERENCES acct.journals(id),
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('posted')),
  currency_code char(3) NOT NULL DEFAULT 'PKR',
  exchange_rate numeric(20,10) NOT NULL DEFAULT 1,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX journals_date_ix ON acct.journals (tenant_id, company_id, doc_date);
CREATE INDEX journals_source_ix ON acct.journals (tenant_id, source_type, source_id);
SELECT core.enable_rls('acct.journals');
CREATE TRIGGER journals_append_only BEFORE UPDATE OR DELETE ON acct.journals
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

CREATE TABLE acct.journal_lines (
  id uuid NOT NULL,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  journal_id uuid NOT NULL,
  doc_date date NOT NULL,
  line_no int NOT NULL,
  account_id uuid NOT NULL,
  debit numeric(20,4) NOT NULL DEFAULT 0,
  credit numeric(20,4) NOT NULL DEFAULT 0,
  party_id uuid,
  cost_center_id uuid,
  project_id uuid,
  branch_id uuid,
  item_id uuid,
  memo text,
  PRIMARY KEY (id, doc_date),
  CONSTRAINT journal_lines_amounts CHECK (debit >= 0 AND credit >= 0 AND NOT (debit > 0 AND credit > 0))
) PARTITION BY RANGE (doc_date);
CREATE TABLE acct.journal_lines_default PARTITION OF acct.journal_lines DEFAULT;
SELECT core.ensure_partitions('acct.journal_lines', date '2026-01-01', 36);
CREATE INDEX journal_lines_account_ix ON acct.journal_lines (tenant_id, company_id, account_id, doc_date);
CREATE INDEX journal_lines_journal_ix ON acct.journal_lines (tenant_id, journal_id);
CREATE INDEX journal_lines_party_ix ON acct.journal_lines (tenant_id, company_id, party_id, doc_date) WHERE party_id IS NOT NULL;
SELECT core.enable_rls('acct.journal_lines');
CREATE TRIGGER journal_lines_append_only BEFORE UPDATE OR DELETE ON acct.journal_lines
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

-- A line may only be added in the transaction that created its journal, and never in a closed period.
-- +goose StatementBegin
CREATE FUNCTION acct.journal_line_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE j_xmin bigint; j_date date;
BEGIN
  SELECT xmin::text::bigint, doc_date INTO j_xmin, j_date FROM acct.journals WHERE id = NEW.journal_id;
  IF j_xmin IS NULL THEN
    RAISE EXCEPTION 'journal % does not exist', NEW.journal_id USING ERRCODE = 'foreign_key_violation';
  END IF;
  IF j_xmin <> (txid_current() % 4294967296) THEN
    RAISE EXCEPTION 'journal % is already posted: lines cannot be added', NEW.journal_id USING ERRCODE = 'restrict_violation';
  END IF;
  IF j_date <> NEW.doc_date THEN
    RAISE EXCEPTION 'journal line date must equal the journal date' USING ERRCODE = 'check_violation';
  END IF;
  PERFORM core.assert_period_open(NEW.tenant_id, NEW.company_id, NEW.doc_date);
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER journal_lines_guard BEFORE INSERT ON acct.journal_lines
  FOR EACH ROW EXECUTE FUNCTION acct.journal_line_guard();

-- Deferred to commit: every journal must balance and have at least two lines.
-- +goose StatementBegin
CREATE FUNCTION acct.journal_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE d numeric; c numeric; n int;
BEGIN
  SELECT coalesce(sum(debit), 0), coalesce(sum(credit), 0), count(*) INTO d, c, n
  FROM acct.journal_lines WHERE journal_id = NEW.id AND doc_date = NEW.doc_date;
  IF n < 2 OR d <> c THEN
    RAISE EXCEPTION 'journal % is not balanced: debit % credit % lines %', NEW.doc_no, d, c, n USING ERRCODE = 'check_violation';
  END IF;
  RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE CONSTRAINT TRIGGER journals_balanced AFTER INSERT ON acct.journals
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION acct.journal_balanced();

CREATE TABLE acct.gl_period_balances (
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  account_id uuid NOT NULL,
  period_start date NOT NULL,
  branch_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  debit numeric(20,4) NOT NULL DEFAULT 0,
  credit numeric(20,4) NOT NULL DEFAULT 0,
  PRIMARY KEY (tenant_id, company_id, account_id, period_start, branch_id)
);
SELECT core.enable_rls('acct.gl_period_balances');

CREATE SEQUENCE acct.party_ledger_seq;

CREATE TABLE acct.party_ledger (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  party_id uuid NOT NULL REFERENCES core.parties(id),
  side text NOT NULL CHECK (side IN ('ar','ap','loan')),
  doc_date date NOT NULL,
  due_date date,
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  doc_no text NOT NULL,
  description text,
  debit numeric(20,4) NOT NULL DEFAULT 0,
  credit numeric(20,4) NOT NULL DEFAULT 0,
  journal_id uuid NOT NULL,
  seq bigint NOT NULL DEFAULT nextval('acct.party_ledger_seq'),
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX party_ledger_ix ON acct.party_ledger (tenant_id, company_id, party_id, side, doc_date, seq);
SELECT core.enable_rls('acct.party_ledger');
CREATE TRIGGER party_ledger_append_only BEFORE UPDATE OR DELETE ON acct.party_ledger
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

CREATE TABLE acct.open_items (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  party_id uuid NOT NULL REFERENCES core.parties(id),
  side text NOT NULL CHECK (side IN ('ar','ap','loan')),
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  due_date date NOT NULL,
  amount numeric(20,4) NOT NULL,
  open_amount numeric(20,4) NOT NULL,
  installment_no int,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX open_items_open_ix ON acct.open_items (tenant_id, company_id, party_id, due_date) WHERE open_amount <> 0;
CREATE INDEX open_items_source_ix ON acct.open_items (tenant_id, source_type, source_id);
SELECT core.enable_rls('acct.open_items');

CREATE TABLE acct.payments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  direction text NOT NULL CHECK (direction IN ('in','out')),
  party_id uuid NOT NULL REFERENCES core.parties(id),
  method text NOT NULL CHECK (method IN ('cash','bank','card','cheque','wallet')),
  account_id uuid NOT NULL REFERENCES acct.accounts(id),
  amount numeric(20,4) NOT NULL CHECK (amount > 0),
  unallocated_amount numeric(20,4) NOT NULL DEFAULT 0,
  reference text,
  purpose text NOT NULL DEFAULT 'settlement' CHECK (purpose IN ('settlement','advance','loan_disbursement','loan_repayment')),
  source_type text,
  source_id uuid,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','posted','cancelled')),
  collected_by uuid,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX payments_date_ix ON acct.payments (tenant_id, company_id, doc_date, id);
CREATE INDEX payments_party_ix ON acct.payments (tenant_id, company_id, party_id, doc_date);
SELECT core.enable_rls('acct.payments');

CREATE TABLE acct.payment_allocations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  payment_id uuid NOT NULL REFERENCES acct.payments(id),
  open_item_id uuid NOT NULL REFERENCES acct.open_items(id),
  amount numeric(20,4) NOT NULL
);
CREATE INDEX payment_allocations_item_ix ON acct.payment_allocations (tenant_id, open_item_id);
SELECT core.enable_rls('acct.payment_allocations');

CREATE TABLE acct.expenses (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  paid_from_account_id uuid NOT NULL REFERENCES acct.accounts(id),
  party_id uuid REFERENCES core.parties(id),
  total numeric(20,4) NOT NULL,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','posted','cancelled')),
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
SELECT core.enable_rls('acct.expenses');

CREATE TABLE acct.expense_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  expense_id uuid NOT NULL REFERENCES acct.expenses(id),
  line_no int NOT NULL,
  account_id uuid NOT NULL REFERENCES acct.accounts(id),
  amount numeric(20,4) NOT NULL,
  memo text
);
SELECT core.enable_rls('acct.expense_lines');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
SELECT 1;
