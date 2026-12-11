-- +goose Up
-- "Pull next task" (wms.PullNextTask): the unassigned open tasks of a warehouse in priority order,
-- claimed with FOR UPDATE SKIP LOCKED.
CREATE INDEX tasks_pull_ix ON wms.tasks (tenant_id, warehouse_id, priority, created_at, id)
  WHERE status = 'open' AND assigned_to IS NULL;

-- +goose Down
DROP INDEX wms.tasks_pull_ix;
