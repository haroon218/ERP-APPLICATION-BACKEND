-- +goose Up
CREATE TABLE hr.departments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  parent_id uuid REFERENCES hr.departments(id),
  cost_center_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz
);
CREATE UNIQUE INDEX departments_code_uq ON hr.departments (tenant_id, company_id, code) WHERE deleted_at IS NULL;
SELECT core.enable_rls('hr.departments');

CREATE TABLE hr.designations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('hr.designations');

CREATE TABLE hr.grades (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('hr.grades');

CREATE TABLE hr.shifts (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  start_time time NOT NULL,
  end_time time NOT NULL,
  grace_minutes int NOT NULL DEFAULT 0 CHECK (grace_minutes >= 0),
  break_minutes int NOT NULL DEFAULT 0 CHECK (break_minutes >= 0),
  half_day_minutes int,
  is_night boolean NOT NULL DEFAULT false,
  ot_rules jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('hr.shifts');

CREATE TABLE hr.employees (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  party_id uuid NOT NULL REFERENCES core.parties(id),
  employee_no text NOT NULL,
  department_id uuid REFERENCES hr.departments(id),
  designation_id uuid REFERENCES hr.designations(id),
  grade_id uuid REFERENCES hr.grades(id),
  branch_id uuid REFERENCES core.branches(id),
  manager_id uuid REFERENCES hr.employees(id),
  join_date date NOT NULL,
  exit_date date,
  contract_type text NOT NULL DEFAULT 'permanent' CHECK (contract_type IN ('permanent','contract','probation','intern','daily')),
  pay_type text NOT NULL DEFAULT 'monthly' CHECK (pay_type IN ('monthly','daily','weekly','biweekly','semi_monthly','hourly','piece_rate','commission','contract')),
  pay_group_id uuid,
  default_shift_id uuid REFERENCES hr.shifts(id),
  weekly_off int[] NOT NULL DEFAULT '{0}',
  device_user_id text,
  bank jsonb NOT NULL DEFAULT '{}',
  documents jsonb NOT NULL DEFAULT '[]',
  status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','on_notice','exited')),
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  deleted_at timestamptz,
  CHECK (exit_date IS NULL OR exit_date >= join_date)
);
CREATE UNIQUE INDEX employees_no_uq ON hr.employees (tenant_id, company_id, employee_no) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX employees_party_uq ON hr.employees (tenant_id, party_id) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX employees_device_user_uq ON hr.employees (tenant_id, company_id, device_user_id) WHERE device_user_id IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX employees_group_ix ON hr.employees (tenant_id, company_id, pay_group_id) WHERE deleted_at IS NULL;
CREATE INDEX employees_department_ix ON hr.employees (tenant_id, company_id, department_id);
SELECT core.enable_rls('hr.employees');

CREATE TABLE hr.rosters (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  work_date date NOT NULL,
  shift_id uuid REFERENCES hr.shifts(id),
  is_off boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, employee_id, work_date)
);
CREATE INDEX rosters_date_ix ON hr.rosters (tenant_id, company_id, work_date);
SELECT core.enable_rls('hr.rosters');

CREATE TABLE hr.holidays (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid REFERENCES core.branches(id),
  holiday_date date NOT NULL,
  name text NOT NULL,
  pay_multiplier numeric(9,4) NOT NULL DEFAULT 2,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX holidays_uq ON hr.holidays (tenant_id, company_id, coalesce(branch_id, '00000000-0000-0000-0000-000000000000'::uuid), holiday_date);
SELECT core.enable_rls('hr.holidays');

-- Registered attendance devices (kiosk tablets, biometric terminals).
CREATE TABLE hr.devices (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid REFERENCES core.branches(id),
  device_id text NOT NULL,
  kind text NOT NULL CHECK (kind IN ('kiosk','biometric')),
  name text,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, device_id)
);
SELECT core.enable_rls('hr.devices');

-- Raw punches. Append-only; a review of a punch is a row in hr.attendance_log_reviews.
CREATE TABLE hr.attendance_logs (
  id uuid NOT NULL,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  employee_id uuid NOT NULL,
  punched_at timestamptz NOT NULL,
  direction text CHECK (direction IN ('in','out')),
  source text NOT NULL CHECK (source IN ('biometric','mobile','web','manual','kiosk')),
  lat numeric(10,7),
  lng numeric(10,7),
  selfie_file_id uuid,
  device_id text,
  ip text,
  needs_approval boolean NOT NULL DEFAULT false,
  flags text[] NOT NULL DEFAULT '{}',
  reason text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  PRIMARY KEY (id, punched_at)
) PARTITION BY RANGE (punched_at);
CREATE TABLE hr.attendance_logs_default PARTITION OF hr.attendance_logs DEFAULT;
SELECT core.ensure_partitions('hr.attendance_logs', date '2026-01-01', 36);
CREATE INDEX attendance_logs_emp_ix ON hr.attendance_logs (tenant_id, company_id, employee_id, punched_at);
CREATE INDEX attendance_logs_pending_ix ON hr.attendance_logs (tenant_id, company_id, punched_at) WHERE needs_approval;
SELECT core.enable_rls('hr.attendance_logs');
CREATE TRIGGER attendance_logs_append_only BEFORE UPDATE OR DELETE ON hr.attendance_logs
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

CREATE TABLE hr.attendance_log_reviews (
  log_id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  decision text NOT NULL CHECK (decision IN ('approved','rejected')),
  comment text,
  decided_by uuid,
  decided_at timestamptz NOT NULL DEFAULT now()
);
SELECT core.enable_rls('hr.attendance_log_reviews');

CREATE TABLE hr.attendance_days (
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  work_date date NOT NULL,
  shift_id uuid,
  first_in timestamptz,
  last_out timestamptz,
  worked_minutes int NOT NULL DEFAULT 0,
  late_minutes int NOT NULL DEFAULT 0,
  early_minutes int NOT NULL DEFAULT 0,
  ot_minutes int NOT NULL DEFAULT 0,
  ot_multiplier numeric(9,4) NOT NULL DEFAULT 1,
  status text NOT NULL CHECK (status IN ('present','absent','leave','unpaid_leave','holiday','weekly_off','half_day')),
  flags text[] NOT NULL DEFAULT '{}',
  locked boolean NOT NULL DEFAULT false,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, employee_id, work_date)
);
CREATE INDEX attendance_days_date_ix ON hr.attendance_days (tenant_id, company_id, work_date, employee_id);
SELECT core.enable_rls('hr.attendance_days');

CREATE TABLE hr.leave_types (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  is_paid boolean NOT NULL DEFAULT true,
  policy jsonb NOT NULL DEFAULT '{}',
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('hr.leave_types');

CREATE TABLE hr.leave_balances (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  leave_type_id uuid NOT NULL REFERENCES hr.leave_types(id),
  year int NOT NULL,
  opening numeric(9,2) NOT NULL DEFAULT 0,
  accrued numeric(9,2) NOT NULL DEFAULT 0,
  taken numeric(9,2) NOT NULL DEFAULT 0,
  encashed numeric(9,2) NOT NULL DEFAULT 0,
  lapsed numeric(9,2) NOT NULL DEFAULT 0,
  balance numeric(9,2) GENERATED ALWAYS AS (opening + accrued - taken - encashed - lapsed) STORED,
  accrued_through date,
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, employee_id, leave_type_id, year)
);
SELECT core.enable_rls('hr.leave_balances');

CREATE TABLE hr.leave_requests (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  leave_type_id uuid NOT NULL REFERENCES hr.leave_types(id),
  from_date date NOT NULL,
  to_date date NOT NULL,
  days numeric(9,2) NOT NULL,
  half_day boolean NOT NULL DEFAULT false,
  reason text,
  status text NOT NULL DEFAULT 'submitted' CHECK (status IN ('draft','submitted','approved','rejected','cancelled')),
  approved_by uuid,
  decided_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  CHECK (to_date >= from_date)
);
CREATE INDEX leave_requests_emp_ix ON hr.leave_requests (tenant_id, employee_id, from_date);
CREATE INDEX leave_requests_pending_ix ON hr.leave_requests (tenant_id, company_id) WHERE status = 'submitted';
SELECT core.enable_rls('hr.leave_requests');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON hr.attendance_logs, inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
SELECT 1;
