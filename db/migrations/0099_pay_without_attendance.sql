-- +goose Up
-- A pay group that keeps no attendance (ADR-0036): monthly staff get the full salary; only days marked
-- absent or unpaid leave, and days outside employment, are unpaid. Off: a day without a punch is absent.
ALTER TABLE payroll.pay_groups ADD COLUMN pay_without_attendance boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE payroll.pay_groups DROP COLUMN pay_without_attendance;
