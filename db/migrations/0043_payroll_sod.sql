-- +goose Up
-- Maker-checker for payroll (M10 round 2):
--  * runs remember who computed and who posted them (approved_by already exists), so the same
--    person cannot compute and approve, or approve and post, without payroll.run.override_sod;
--  * a salary change is a revision that someone other than its proposer approves; only approved
--    revisions reach payroll.employee_salaries.
-- Grants are given on the new table only: core.grant_app() is not called, because it would re-open
-- UPDATE/DELETE on the append-only ledgers.

ALTER TABLE payroll.runs ADD COLUMN computed_by uuid, ADD COLUMN posted_by uuid;

CREATE TABLE payroll.salary_revisions (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  employee_id uuid NOT NULL REFERENCES hr.employees(id),
  structure_id uuid NOT NULL REFERENCES payroll.structures(id),
  effective_from date NOT NULL,
  "values" jsonb NOT NULL DEFAULT '{}',
  rate numeric(20,4) NOT NULL DEFAULT 0 CHECK (rate >= 0),
  arrears_pay_date date,
  reason text CHECK (reason IS NULL OR length(reason) <= 500),
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','approved','rejected')),
  arrears numeric(20,4),
  proposed_by uuid,
  proposed_at timestamptz NOT NULL DEFAULT now(),
  decided_by uuid,
  decided_at timestamptz,
  decision_comment text CHECK (decision_comment IS NULL OR length(decision_comment) <= 500),
  version int NOT NULL DEFAULT 1
);
CREATE INDEX salary_revisions_list_ix ON payroll.salary_revisions (tenant_id, company_id, id);
CREATE INDEX salary_revisions_emp_ix ON payroll.salary_revisions (tenant_id, employee_id, id);
CREATE INDEX salary_revisions_pending_ix ON payroll.salary_revisions (tenant_id, company_id, id) WHERE status = 'pending';
SELECT core.enable_rls('payroll.salary_revisions');
GRANT SELECT, INSERT, UPDATE ON payroll.salary_revisions TO erp_app;

ALTER TABLE payroll.employee_salaries
  ADD COLUMN revision_id uuid REFERENCES payroll.salary_revisions(id),
  ADD COLUMN approved_by uuid;

-- Keyset list indexes.
CREATE INDEX loans_list_ix ON payroll.loans (tenant_id, company_id, id);
CREATE INDEX holidays_list_ix ON hr.holidays (tenant_id, company_id, holiday_date, id);
CREATE INDEX leave_requests_list_ix ON hr.leave_requests (tenant_id, company_id, from_date, id);

-- +goose Down
DROP INDEX IF EXISTS hr.leave_requests_list_ix;
DROP INDEX IF EXISTS hr.holidays_list_ix;
DROP INDEX IF EXISTS payroll.loans_list_ix;
ALTER TABLE payroll.employee_salaries DROP COLUMN IF EXISTS approved_by, DROP COLUMN IF EXISTS revision_id;
DROP TABLE IF EXISTS payroll.salary_revisions;
ALTER TABLE payroll.runs DROP COLUMN IF EXISTS posted_by, DROP COLUMN IF EXISTS computed_by;
