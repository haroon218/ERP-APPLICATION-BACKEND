-- +goose Up
-- Links an employee to their login, so staff can punch, ask for leave and see their own payslip
-- without HR permissions. Grants are table-level, so core.grant_app() is not called again here
-- (calling it would re-open UPDATE/DELETE on the append-only ledgers).
ALTER TABLE hr.employees ADD COLUMN user_id uuid REFERENCES core.users(id);
CREATE UNIQUE INDEX employees_user_uq ON hr.employees (tenant_id, user_id) WHERE user_id IS NOT NULL AND deleted_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS hr.employees_user_uq;
ALTER TABLE hr.employees DROP COLUMN IF EXISTS user_id;
