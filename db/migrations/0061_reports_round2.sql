-- +goose Up
-- Indexes for the second set of operational reports (docs/13-reports-catalog.md §3.2–3.4, 3.6,
-- 3.10; query plans in docs/19-performance-and-query-optimization.md, "Reports round 2").

-- inventory.transfers and inventory.weight_variances: date-range lists with keyset (doc_date, id).
CREATE INDEX transfers_date_ix ON inventory.transfers (tenant_id, company_id, doc_date, id);
CREATE INDEX weight_variances_date_ix ON inventory.weight_variances (tenant_id, company_id, doc_date, id);

-- wms.count_variance lists counts by date; wms.dispatch and wms.inbound_outbound count the packages
-- of each shipment.
CREATE INDEX counts_date_ix ON wms.counts (tenant_id, company_id, doc_date, id);
CREATE INDEX packages_shipment_ix ON wms.packages (tenant_id, shipment_id) WHERE shipment_id IS NOT NULL;

-- pos.shift_variance: closed shifts with keyset (closed_at, id).
CREATE INDEX shifts_closed_ix ON pos.shifts (tenant_id, company_id, closed_at, id) WHERE status = 'closed';

-- audit.user_activity and audit.deleted_voided read the log newest first by time; the partial index
-- keeps the deleted/cancelled list small. Indexes on the partitioned parent cascade to every
-- monthly partition.
CREATE INDEX audit_log_time_ix ON audit.audit_log (tenant_id, occurred_at, id);
CREATE INDEX audit_log_removed_ix ON audit.audit_log (tenant_id, occurred_at, id) WHERE action IN ('delete', 'cancel');

-- audit.login_history had no index at all.
CREATE INDEX login_history_time_ix ON audit.login_history (tenant_id, occurred_at, id);
CREATE INDEX login_history_user_ix ON audit.login_history (tenant_id, user_id, occurred_at);

-- +goose Down
DROP INDEX IF EXISTS audit.login_history_user_ix;
DROP INDEX IF EXISTS audit.login_history_time_ix;
DROP INDEX IF EXISTS audit.audit_log_removed_ix;
DROP INDEX IF EXISTS audit.audit_log_time_ix;
DROP INDEX IF EXISTS pos.shifts_closed_ix;
DROP INDEX IF EXISTS wms.packages_shipment_ix;
DROP INDEX IF EXISTS wms.counts_date_ix;
DROP INDEX IF EXISTS inventory.weight_variances_date_ix;
DROP INDEX IF EXISTS inventory.transfers_date_ix;
