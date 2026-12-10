-- +goose Up
-- core.grant_app() grants SELECT/INSERT/UPDATE/DELETE on every table and is called at the end of each
-- module migration, so it gave UPDATE/DELETE on the append-only ledgers back to erp_app every time.
-- It now revokes them itself, on the parent tables and on every partition (partitions are separate
-- tables for privilege checks when queried directly).

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION core.revoke_ledger_changes() RETURNS void LANGUAGE plpgsql AS $$
DECLARE t regclass; p regclass;
BEGIN
  FOREACH t IN ARRAY ARRAY[
    'inventory.stock_moves', 'acct.journals', 'acct.journal_lines', 'acct.party_ledger',
    'audit.audit_log', 'audit.login_history']::regclass[] LOOP
    FOR p IN SELECT relid FROM pg_partition_tree(t) LOOP
      EXECUTE format('REVOKE UPDATE, DELETE, TRUNCATE ON %s FROM erp_app', p);
    END LOOP;
  END LOOP;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION core.grant_app() RETURNS void LANGUAGE plpgsql AS $$
DECLARE s text;
BEGIN
  FOREACH s IN ARRAY ARRAY['platform','core','inventory','wms','purchase','sales','pos','mfg','acct','hr','payroll','audit'] LOOP
    EXECUTE format('GRANT USAGE ON SCHEMA %I TO erp_app', s);
    EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %I TO erp_app', s);
    EXECUTE format('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %I TO erp_app', s);
    EXECUTE format('GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA %I TO erp_app', s);
  END LOOP;
  PERFORM core.revoke_ledger_changes();
END $$;
-- +goose StatementEnd

-- core.ensure_partitions() creates new monthly partitions later; they must not get UPDATE/DELETE either.
SELECT core.revoke_ledger_changes();

-- +goose Down
SELECT 1;
