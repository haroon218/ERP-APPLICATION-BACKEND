-- +goose Up
-- Indexes for the third set of operational reports (docs/13-reports-catalog.md §3.7, 3.9, 3.11,
-- 3.12; notes in docs/19-performance-and-query-optimization.md, "Reports round 3").

-- payroll.register, payroll.salary_sheet and payroll.statutory select payslips whose period starts
-- in a range (the existing indexes are by run and by employee).
CREATE INDEX payslips_period_ix ON payroll.payslips (tenant_id, company_id, period_start, run_id);

-- hr.leave_balances lists a company's balances for one year.
CREATE INDEX leave_balances_year_ix ON hr.leave_balances (tenant_id, company_id, year);

-- credit.vendor_payables lists open payables by due date with keyset (due_date, id); the existing
-- open-items index starts with the party.
CREATE INDEX open_items_side_due_ix ON acct.open_items (tenant_id, company_id, side, due_date, id) WHERE open_amount <> 0;

-- credit.installments lists every installment (paid ones too) by due date with keyset (due_date, id).
CREATE INDEX installments_date_ix ON sales.installments (tenant_id, company_id, due_date, id);

-- profit.loss reads stock written off (adjustments out, waste) by date. Indexes on the partitioned
-- parent cascade to every monthly partition.
CREATE INDEX stock_moves_loss_ix ON inventory.stock_moves (tenant_id, company_id, move_date) WHERE move_type IN ('adjust_out', 'waste');

-- mfg.mrp_shortage finds the latest finished run of a company.
CREATE INDEX mrp_runs_date_ix ON mfg.mrp_runs (tenant_id, company_id, run_date, id);

-- +goose Down
DROP INDEX IF EXISTS mfg.mrp_runs_date_ix;
DROP INDEX IF EXISTS inventory.stock_moves_loss_ix;
DROP INDEX IF EXISTS sales.installments_date_ix;
DROP INDEX IF EXISTS acct.open_items_side_due_ix;
DROP INDEX IF EXISTS hr.leave_balances_year_ix;
DROP INDEX IF EXISTS payroll.payslips_period_ix;
