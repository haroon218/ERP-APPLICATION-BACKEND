-- +goose Up
-- Future monthly partitions (KNOWN-ISSUES #11). The migrations create monthly partitions
-- <table>_yYYYYmMM for 36 months from January 2026; after that every row would fall into the
-- table's DEFAULT partition. A monthly global job (jobs/registry: platform.future_partitions) calls
-- core.ensure_future_partitions(24) so that every partitioned table always has partitions for the
-- next 24 months.
--
-- Only the owner of a table can add a partition to it, and the application role does not own the
-- tables, so the function is SECURITY DEFINER: it runs as the migration role. It touches no tenant
-- rows; it reads the catalog and creates tables.
--
-- A table counts as "monthly partitioned" when it is a top-level range-partitioned table in one of
-- the ERP schemas that already has at least one partition named <table>_yYYYYmMM. A month whose rows
-- already sit in the DEFAULT partition cannot get its own partition (PostgreSQL refuses, since
-- those rows would violate the new partition's range); such a month is reported as failed and the
-- other months and tables still get theirs. A lock that cannot be had within 5 seconds (the
-- partition needs a short exclusive lock on the parent) also fails that month only; the job retries.
--
-- This migration may be applied after later ones on an existing database (goose AllowMissing), so
-- it grants on its own function only.

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION core.ensure_future_partitions(months int)
RETURNS TABLE (parent text, partition_name text, status text, detail text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
SET lock_timeout = '5s'
AS $$
DECLARE
  t record;
  m date;
  first_month date := date_trunc('month', current_date)::date;
  i int;
  part text;
BEGIN
  IF months IS NULL OR months < 1 OR months > 120 THEN
    RAISE EXCEPTION 'core.ensure_future_partitions: months must be between 1 and 120, got %', months
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  FOR t IN
    SELECT c.oid::regclass AS rel, n.nspname AS sch, c.relname AS tbl
    FROM pg_partitioned_table pt
    JOIN pg_class c ON c.oid = pt.partrelid
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE NOT c.relispartition AND pt.partstrat = 'r'
      AND n.nspname IN ('platform','core','inventory','wms','purchase','sales','pos','mfg','acct','hr','payroll','audit')
      AND EXISTS (
        SELECT 1 FROM pg_inherits h JOIN pg_class p ON p.oid = h.inhrelid
        WHERE h.inhparent = c.oid AND p.relname ~ ('^' || c.relname || '_y[0-9]{4}m[0-9]{2}$'))
    ORDER BY n.nspname, c.relname
  LOOP
    m := first_month;
    FOR i IN 0..months - 1 LOOP
      part := format('%s_y%sm%s', t.tbl, to_char(m, 'YYYY'), to_char(m, 'MM'));
      IF NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
                     WHERE n.nspname = t.sch AND c.relname = part) THEN
        BEGIN
          EXECUTE format('CREATE TABLE %I.%I PARTITION OF %s FOR VALUES FROM (%L) TO (%L)',
                         t.sch, part, t.rel, m, (m + interval '1 month')::date);
          parent := t.rel::text; partition_name := t.sch || '.' || part; status := 'created'; detail := NULL;
          RETURN NEXT;
        EXCEPTION WHEN OTHERS THEN
          parent := t.rel::text; partition_name := t.sch || '.' || part; status := 'failed';
          detail := SQLSTATE || ': ' || SQLERRM;
          RETURN NEXT;
        END;
      END IF;
      m := (m + interval '1 month')::date;
    END LOOP;
  END LOOP;
  -- New partitions of the ledgers must not let the application role change rows either.
  PERFORM core.revoke_ledger_changes();
END $$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION core.ensure_future_partitions(int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION core.ensure_future_partitions(int) TO erp_app;

-- +goose Down
DROP FUNCTION IF EXISTS core.ensure_future_partitions(int);
