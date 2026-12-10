-- +goose Up
CREATE TABLE payroll.components (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL CHECK (code ~ '^[A-Z][A-Z0-9_]*$'),
  name text NOT NULL,
  kind text NOT NULL CHECK (kind IN ('earning','deduction','employer_contribution')),
  calc text NOT NULL CHECK (calc IN ('fixed','formula','input')),
  formula text CHECK (formula IS NULL OR length(formula) <= 500),
  taxable boolean NOT NULL DEFAULT false,
  account_role text NOT NULL,
  sort_order int NOT NULL DEFAULT 0,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code),
  CHECK (calc <> 'formula' OR formula IS NOT NULL)
);
SELECT core.enable_rls('payroll.components');

CREATE TABLE payroll.structures (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('payroll.structures');

CREATE TABLE payroll.structure_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  structure_id uuid NOT NULL REFERENCES payroll.structures(id) ON DELETE CASCADE,
  component_id uuid NOT NULL REFERENCES payroll.components(id),
  default_value numeric(20,4),
  formula_override text CHECK (formula_override IS NULL OR length(formula_override) <= 500),
  sort_order int NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, structure_id, component_id)
);
SELECT core.enable_rls('payroll.structure_lines');

CREATE TABLE payroll.pay_groups (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  frequency text NOT NULL CHECK (frequency IN ('monthly','semi_monthly','biweekly','weekly','daily')),
  country char(2) NOT NULL DEFAULT 'PK',
  tax_year_start_month int NOT NULL DEFAULT 7 CHECK (tax_year_start_month BETWEEN 1 AND 12),
  net_rounding numeric(20,4) NOT NULL DEFAULT 0 CHECK (net_rounding >= 0),
  calendar jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('payroll.pay_groups');

ALTER TABLE hr.employees ADD CONSTRAINT employees_pay_group_fk FOREIGN KEY (pay_group_id) REFERENCES payroll.pay_groups(id);

CREATE TABLE payroll.employee_salaries (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  structure_id uuid NOT NULL REFERENCES payroll.structures(id),
  effective_from date NOT NULL,
  "values" jsonb NOT NULL DEFAULT '{}',
  rate numeric(20,4) NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  UNIQUE (tenant_id, employee_id, effective_from)
);
SELECT core.enable_rls('payroll.employee_salaries');

CREATE TABLE payroll.tax_slabs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  country char(2) NOT NULL,
  tax_year int NOT NULL,
  from_amount numeric(20,4) NOT NULL,
  to_amount numeric(20,4),
  fixed numeric(20,4) NOT NULL DEFAULT 0,
  rate numeric(9,6) NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, company_id, country, tax_year, from_amount)
);
SELECT core.enable_rls('payroll.tax_slabs');

CREATE TABLE payroll.loans (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  kind text NOT NULL CHECK (kind IN ('loan','advance')),
  principal numeric(20,4) NOT NULL CHECK (principal > 0),
  disbursed_on date NOT NULL,
  paid_from_account_id uuid NOT NULL REFERENCES acct.accounts(id),
  installment_amount numeric(20,4) NOT NULL CHECK (installment_amount > 0),
  start_period date NOT NULL,
  outstanding numeric(20,4) NOT NULL CHECK (outstanding >= 0),
  status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','settled','cancelled')),
  journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX loans_emp_ix ON payroll.loans (tenant_id, employee_id) WHERE status = 'active';
SELECT core.enable_rls('payroll.loans');

CREATE TABLE payroll.loan_installments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  loan_id uuid NOT NULL REFERENCES payroll.loans(id),
  employee_id uuid NOT NULL,
  due_period date NOT NULL,
  amount numeric(20,4) NOT NULL,
  paid_amount numeric(20,4) NOT NULL DEFAULT 0,
  payslip_id uuid,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','partly_paid','paid','skipped'))
);
CREATE INDEX loan_installments_due_ix ON payroll.loan_installments (tenant_id, employee_id, due_period) WHERE status IN ('pending','partly_paid');
SELECT core.enable_rls('payroll.loan_installments');

CREATE TABLE payroll.runs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  pay_group_id uuid NOT NULL REFERENCES payroll.pay_groups(id),
  kind text NOT NULL DEFAULT 'regular' CHECK (kind IN ('regular','final')),
  employee_id uuid REFERENCES hr.employees(id),
  period_start date NOT NULL,
  period_end date NOT NULL,
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','computed','approved','posted','paid','reversed')),
  employee_count int NOT NULL DEFAULT 0,
  gross numeric(20,4) NOT NULL DEFAULT 0,
  deductions numeric(20,4) NOT NULL DEFAULT 0,
  employer_contributions numeric(20,4) NOT NULL DEFAULT 0,
  net numeric(20,4) NOT NULL DEFAULT 0,
  error_count int NOT NULL DEFAULT 0,
  journal_id uuid,
  payment_journal_id uuid,
  reversal_journal_id uuid,
  computed_at timestamptz,
  approved_by uuid,
  approved_at timestamptz,
  posted_at timestamptz,
  paid_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no),
  CHECK (period_end >= period_start),
  CHECK (kind <> 'final' OR employee_id IS NOT NULL)
);
CREATE UNIQUE INDEX runs_regular_period_uq ON payroll.runs (tenant_id, pay_group_id, period_start) WHERE kind = 'regular' AND status <> 'reversed';
CREATE INDEX runs_date_ix ON payroll.runs (tenant_id, company_id, period_start, id);
SELECT core.enable_rls('payroll.runs');

-- One-off amounts for input components: bonus, arrears, commission, contract lump sum, leave encashment.
-- A row with run_id NULL is picked up by the employee's next run whose period covers effective_date.
CREATE TABLE payroll.inputs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  code text NOT NULL,
  amount numeric(20,4) NOT NULL,
  effective_date date NOT NULL,
  note text,
  run_id uuid REFERENCES payroll.runs(id),
  consumed boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX inputs_pending_ix ON payroll.inputs (tenant_id, company_id, employee_id, effective_date) WHERE NOT consumed;
SELECT core.enable_rls('payroll.inputs');

CREATE TABLE payroll.payslips (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  run_id uuid NOT NULL REFERENCES payroll.runs(id) ON DELETE CASCADE,
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  party_id uuid NOT NULL,
  department_id uuid,
  period_start date NOT NULL,
  period_end date NOT NULL,
  gross numeric(20,4) NOT NULL DEFAULT 0,
  deductions numeric(20,4) NOT NULL DEFAULT 0,
  employer_contributions numeric(20,4) NOT NULL DEFAULT 0,
  net numeric(20,4) NOT NULL DEFAULT 0,
  taxable_gross numeric(20,4) NOT NULL DEFAULT 0,
  tax numeric(20,4) NOT NULL DEFAULT 0,
  vars jsonb NOT NULL DEFAULT '{}',
  error text,
  UNIQUE (tenant_id, run_id, employee_id)
);
CREATE INDEX payslips_run_ix ON payroll.payslips (tenant_id, run_id);
CREATE INDEX payslips_emp_ix ON payroll.payslips (tenant_id, employee_id, period_start);
SELECT core.enable_rls('payroll.payslips');

CREATE TABLE payroll.payslip_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  payslip_id uuid NOT NULL REFERENCES payroll.payslips(id) ON DELETE CASCADE,
  component_id uuid,
  code text NOT NULL,
  name text NOT NULL,
  kind text NOT NULL CHECK (kind IN ('earning','deduction','employer_contribution')),
  amount numeric(20,4) NOT NULL,
  account_role text NOT NULL,
  taxable boolean NOT NULL DEFAULT false,
  formula text,
  inputs jsonb NOT NULL DEFAULT '{}',
  sort_order int NOT NULL DEFAULT 0
);
CREATE INDEX payslip_lines_slip_ix ON payroll.payslip_lines (tenant_id, payslip_id);
SELECT core.enable_rls('payroll.payslip_lines');

CREATE TABLE payroll.piece_work (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  work_date date NOT NULL,
  item_id uuid,
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  rate numeric(20,4) NOT NULL CHECK (rate >= 0),
  amount numeric(20,4) NOT NULL,
  transformation_id uuid,
  note text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX piece_work_emp_ix ON payroll.piece_work (tenant_id, company_id, employee_id, work_date);
SELECT core.enable_rls('payroll.piece_work');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON hr.attendance_logs, inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
SELECT 1;
