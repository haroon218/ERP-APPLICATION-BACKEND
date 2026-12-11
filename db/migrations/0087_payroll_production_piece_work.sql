-- +goose Up
-- Piece work from production output (docs/12 §4.3, ADR-0025): a work-order completion is paid once
-- per worker of its operations. Payroll records those rows when it computes a run; this index makes
-- the recording idempotent even when two runs compute at the same time.
CREATE UNIQUE INDEX piece_work_production_ux ON payroll.piece_work (tenant_id, transformation_id, employee_id)
  WHERE transformation_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS payroll.piece_work_production_ux;
