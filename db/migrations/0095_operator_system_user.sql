-- +goose Up
-- The platform operator manages an account through a system user of that account (ADR-0032): its
-- actions are written by a real core.users row (created_by, audit), it reaches every company with
-- every permission, it cannot sign in with a password and it is not listed with the account's users.
ALTER TABLE core.users ADD COLUMN is_system boolean NOT NULL DEFAULT false;
CREATE UNIQUE INDEX users_one_system_user ON core.users (tenant_id) WHERE is_system;

-- +goose Down
DROP INDEX core.users_one_system_user;
ALTER TABLE core.users DROP COLUMN is_system;
