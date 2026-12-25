-- +goose Up
-- Set-up records that could only be added can now be corrected and removed. Removing is soft: past attendance,
-- payslips and reports keep the names. A removed code can be used again, so uniqueness covers live rows only.
ALTER TABLE hr.designations
  ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now(), ADD COLUMN updated_by uuid,
  ADD COLUMN version int NOT NULL DEFAULT 1, ADD COLUMN deleted_at timestamptz,
  DROP CONSTRAINT designations_tenant_id_company_id_code_key;
CREATE UNIQUE INDEX designations_code_uq ON hr.designations (tenant_id, company_id, code) WHERE deleted_at IS NULL;
ALTER TABLE hr.grades
  ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now(), ADD COLUMN updated_by uuid,
  ADD COLUMN version int NOT NULL DEFAULT 1, ADD COLUMN deleted_at timestamptz,
  DROP CONSTRAINT grades_tenant_id_company_id_code_key;
CREATE UNIQUE INDEX grades_code_uq ON hr.grades (tenant_id, company_id, code) WHERE deleted_at IS NULL;
ALTER TABLE hr.shifts ADD COLUMN deleted_at timestamptz, DROP CONSTRAINT shifts_tenant_id_company_id_code_key;
CREATE UNIQUE INDEX shifts_code_uq ON hr.shifts (tenant_id, company_id, code) WHERE deleted_at IS NULL;
ALTER TABLE hr.leave_types ADD COLUMN deleted_at timestamptz, DROP CONSTRAINT leave_types_tenant_id_company_id_code_key;
CREATE UNIQUE INDEX leave_types_code_uq ON hr.leave_types (tenant_id, company_id, code) WHERE deleted_at IS NULL;
ALTER TABLE hr.holidays
  ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now(), ADD COLUMN updated_by uuid,
  ADD COLUMN version int NOT NULL DEFAULT 1, ADD COLUMN deleted_at timestamptz;
DROP INDEX hr.holidays_uq;
CREATE UNIQUE INDEX holidays_uq ON hr.holidays (tenant_id, company_id, coalesce(branch_id, '00000000-0000-0000-0000-000000000000'::uuid), holiday_date)
  WHERE deleted_at IS NULL;

-- Pay groups can be switched off once nobody is paid through them any more.
ALTER TABLE payroll.pay_groups ADD COLUMN is_active boolean NOT NULL DEFAULT true;

-- The gate register: who is inside now, and who came earlier.
CREATE INDEX gate_entries_list_ix ON wms.gate_entries (tenant_id, company_id, id);

-- Serial numbers can come in on a goods receipt against an order; units in a quality check cannot be sold yet.
ALTER TABLE inventory.serials ADD COLUMN source_line_id uuid,
  DROP CONSTRAINT serials_status_check,
  ADD CONSTRAINT serials_status_check CHECK (status IN ('in_stock','sold','returned','scrapped','qc'));
CREATE INDEX serials_source_line_ix ON inventory.serials (source_line_id) WHERE source_line_id IS NOT NULL;

-- +goose Down
UPDATE inventory.serials SET status = 'in_stock' WHERE status = 'qc';
ALTER TABLE inventory.serials DROP COLUMN source_line_id,
  DROP CONSTRAINT serials_status_check,
  ADD CONSTRAINT serials_status_check CHECK (status IN ('in_stock','sold','returned','scrapped'));
DROP INDEX wms.gate_entries_list_ix;
ALTER TABLE payroll.pay_groups DROP COLUMN is_active;
DROP INDEX hr.holidays_uq;
DELETE FROM hr.holidays WHERE deleted_at IS NOT NULL;
CREATE UNIQUE INDEX holidays_uq ON hr.holidays (tenant_id, company_id, coalesce(branch_id, '00000000-0000-0000-0000-000000000000'::uuid), holiday_date);
ALTER TABLE hr.holidays DROP COLUMN updated_at, DROP COLUMN updated_by, DROP COLUMN version, DROP COLUMN deleted_at;
UPDATE hr.leave_types SET code = code || '~' || id WHERE deleted_at IS NOT NULL;
DROP INDEX hr.leave_types_code_uq;
ALTER TABLE hr.leave_types DROP COLUMN deleted_at, ADD UNIQUE (tenant_id, company_id, code);
UPDATE hr.shifts SET code = code || '~' || id WHERE deleted_at IS NOT NULL;
DROP INDEX hr.shifts_code_uq;
ALTER TABLE hr.shifts DROP COLUMN deleted_at, ADD UNIQUE (tenant_id, company_id, code);
UPDATE hr.grades SET code = code || '~' || id WHERE deleted_at IS NOT NULL;
DROP INDEX hr.grades_code_uq;
ALTER TABLE hr.grades DROP COLUMN updated_at, DROP COLUMN updated_by, DROP COLUMN version, DROP COLUMN deleted_at, ADD UNIQUE (tenant_id, company_id, code);
UPDATE hr.designations SET code = code || '~' || id WHERE deleted_at IS NOT NULL;
DROP INDEX hr.designations_code_uq;
ALTER TABLE hr.designations DROP COLUMN updated_at, DROP COLUMN updated_by, DROP COLUMN version, DROP COLUMN deleted_at, ADD UNIQUE (tenant_id, company_id, code);
