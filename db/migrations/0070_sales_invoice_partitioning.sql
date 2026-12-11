-- +goose Up
-- sales.invoices and sales.invoice_lines are partitioned by month on doc_date (docs/04, ADR-0010).
--
-- On a partitioned table every unique key has to contain the partition key, so nothing can point
-- at invoices(id) alone any more and doc_no / client_uuid can no longer be unique on the table.
-- sales.invoice_keys is a narrow unpartitioned registry with one row per invoice
-- (id, doc_date, doc_no, client_uuid). It holds those unique keys, and a trigger on sales.invoices
-- fills it. Tables that refer to an invoice point at sales.invoice_keys(id). Tables that refer to
-- an invoice line carry the invoice date and point at sales.invoice_lines(id, doc_date). Lines
-- point at their invoice through (invoice_id, doc_date).
--
-- This runs after 0055 (POS), whose four foreign keys to sales.invoices it repoints itself.
-- Existing rows are moved: the old tables are renamed, new ones created, rows copied and checked,
-- then the old tables are dropped.

-- With RLS forced on these tables, a migration role that does not bypass RLS would copy nothing.
-- row_security = off turns that into an error instead.
SET LOCAL row_security = off;

-- 1. The key registry, filled from the existing invoices.
CREATE TABLE sales.invoice_keys (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_date date NOT NULL,
  doc_no text NOT NULL,
  client_uuid uuid
);
CREATE UNIQUE INDEX invoice_keys_doc_no_uq ON sales.invoice_keys (tenant_id, company_id, doc_no);
CREATE UNIQUE INDEX invoice_keys_client_uuid_uq ON sales.invoice_keys (tenant_id, company_id, client_uuid) WHERE client_uuid IS NOT NULL;
SELECT core.enable_rls('sales.invoice_keys');
INSERT INTO sales.invoice_keys (id, tenant_id, company_id, doc_date, doc_no, client_uuid)
SELECT id, tenant_id, company_id, doc_date, doc_no, client_uuid FROM sales.invoices;

-- 2. The old tables move aside; the new ones have the same columns, defaults and checks.
ALTER TABLE sales.invoices RENAME TO invoices_unpartitioned;
ALTER TABLE sales.invoice_lines RENAME TO invoice_lines_unpartitioned;

CREATE TABLE sales.invoices (LIKE sales.invoices_unpartitioned INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING STORAGE INCLUDING COMMENTS)
  PARTITION BY RANGE (doc_date);
CREATE TABLE sales.invoice_lines (LIKE sales.invoice_lines_unpartitioned INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING STORAGE INCLUDING COMMENTS)
  PARTITION BY RANGE (doc_date);
CREATE TABLE sales.invoices_default PARTITION OF sales.invoices DEFAULT;
CREATE TABLE sales.invoice_lines_default PARTITION OF sales.invoice_lines DEFAULT;

-- Monthly partitions from January 2026 (as inventory.stock_moves) to at least 24 months ahead,
-- widened to cover every month that already has invoices (within 2000 … ten years ahead; rows
-- outside that land in the default partition).
-- +goose StatementBegin
DO $$
DECLARE
  first_month date := date '2026-01-01';
  last_month  date := greatest(date '2028-12-01', date_trunc('month', current_date + interval '24 months')::date);
  lo date;
  hi date;
  months int;
BEGIN
  SELECT min(doc_date), max(doc_date) INTO lo, hi FROM sales.invoices_unpartitioned;
  IF lo IS NOT NULL THEN
    first_month := least(first_month, greatest(date_trunc('month', lo)::date, date '2000-01-01'));
    last_month := greatest(last_month, least(date_trunc('month', hi)::date, date_trunc('month', current_date + interval '10 years')::date));
  END IF;
  months := (extract(year FROM last_month)::int - extract(year FROM first_month)::int) * 12
          + (extract(month FROM last_month)::int - extract(month FROM first_month)::int) + 1;
  PERFORM core.ensure_partitions('sales.invoices', first_month, months);
  PERFORM core.ensure_partitions('sales.invoice_lines', first_month, months);
END $$;
-- +goose StatementEnd

-- 3. Copy the rows. A line always carries the date of its invoice (the composite key needs it).
UPDATE sales.invoice_lines_unpartitioned l SET doc_date = v.doc_date
FROM sales.invoices_unpartitioned v WHERE v.id = l.invoice_id AND l.doc_date <> v.doc_date;

INSERT INTO sales.invoices SELECT * FROM sales.invoices_unpartitioned;
INSERT INTO sales.invoice_lines SELECT * FROM sales.invoice_lines_unpartitioned;

-- +goose StatementBegin
DO $$
BEGIN
  IF (SELECT (count(*), coalesce(sum(total), 0)) FROM sales.invoices) IS DISTINCT FROM (SELECT (count(*), coalesce(sum(total), 0)) FROM sales.invoices_unpartitioned)
  OR (SELECT (count(*), coalesce(sum(line_total), 0)) FROM sales.invoice_lines) IS DISTINCT FROM (SELECT (count(*), coalesce(sum(line_total), 0)) FROM sales.invoice_lines_unpartitioned)
  OR (SELECT count(*) FROM sales.invoice_keys) <> (SELECT count(*) FROM sales.invoices_unpartitioned) THEN
    RAISE EXCEPTION 'sales invoice partitioning: the copied rows do not match the originals';
  END IF;
END $$;
-- +goose StatementEnd

-- 4. Foreign keys from the old tables to other tables (company, customer, warehouse, item, unit,
-- sales order …) are recreated on the new tables with the same names.
-- +goose StatementBegin
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN
    SELECT c.conname, c.conrelid, pg_get_constraintdef(c.oid) AS def
    FROM pg_constraint c
    WHERE c.contype = 'f'
      AND c.conrelid IN ('sales.invoices_unpartitioned'::regclass, 'sales.invoice_lines_unpartitioned'::regclass)
      AND c.confrelid NOT IN ('sales.invoices_unpartitioned'::regclass, 'sales.invoice_lines_unpartitioned'::regclass)
    ORDER BY c.conname
  LOOP
    EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I %s',
      CASE WHEN r.conrelid = 'sales.invoices_unpartitioned'::regclass THEN 'sales.invoices' ELSE 'sales.invoice_lines' END,
      r.conname, r.def);
  END LOOP;
END $$;
-- +goose StatementEnd

-- 5. Foreign keys from other tables to the old ones (sales payments, returns, plans, deliveries,
-- commissions, components, profit adjustments; POS receipts, voids, shift returns, sync items) are
-- noted and dropped here, and recreated against the new keys in step 7.
CREATE TEMP TABLE sales_0070_refs (tbl regclass, conname name, col name, level text, not_null boolean) ON COMMIT DROP;

-- +goose StatementBegin
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN
    SELECT c.conrelid::regclass AS tbl, c.conname, a.attname AS col, a.attnotnull AS not_null,
      array_length(c.conkey, 1) AS n,
      CASE WHEN c.confrelid = 'sales.invoices_unpartitioned'::regclass THEN 'invoice' ELSE 'line' END AS level
    FROM pg_constraint c
    JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = c.conkey[1]
    WHERE c.contype = 'f' AND c.conparentid = 0
      AND c.confrelid IN ('sales.invoices_unpartitioned'::regclass, 'sales.invoice_lines_unpartitioned'::regclass)
      AND c.conrelid NOT IN ('sales.invoices_unpartitioned'::regclass, 'sales.invoice_lines_unpartitioned'::regclass)
    ORDER BY 1, 2
  LOOP
    IF r.n <> 1 THEN
      RAISE EXCEPTION 'sales invoice partitioning: % on % has % columns; only single-column references are handled', r.conname, r.tbl, r.n;
    END IF;
    INSERT INTO sales_0070_refs VALUES (r.tbl, r.conname, r.col, r.level, r.not_null);
    IF r.level = 'line' THEN
      -- The referencing table carries the date of the invoice the line belongs to.
      IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = r.tbl AND attname = 'invoice_doc_date' AND NOT attisdropped) THEN
        EXECUTE format('ALTER TABLE %s ADD COLUMN invoice_doc_date date', r.tbl);
        EXECUTE format('COMMENT ON COLUMN %s.invoice_doc_date IS %L', r.tbl, 'Date of the invoice of the referenced line (partition key of sales.invoice_lines). Added by migration 0070.');
      END IF;
      EXECUTE format('UPDATE %s x SET invoice_doc_date = l.doc_date FROM sales.invoice_lines_unpartitioned l WHERE l.id = x.%I AND x.invoice_doc_date IS DISTINCT FROM l.doc_date',
        r.tbl, r.col);
    END IF;
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', r.tbl, r.conname);
  END LOOP;
END $$;
-- +goose StatementEnd

-- 6. The old tables go; the new ones get their keys, indexes, row-level security and guards.
DROP TABLE sales.invoice_lines_unpartitioned;
DROP TABLE sales.invoices_unpartitioned;

ALTER TABLE sales.invoices ADD CONSTRAINT invoices_pkey PRIMARY KEY (id, doc_date);
ALTER TABLE sales.invoices ADD CONSTRAINT invoices_key_fkey FOREIGN KEY (id) REFERENCES sales.invoice_keys (id);
CREATE INDEX invoices_date_ix ON sales.invoices (tenant_id, company_id, doc_date, id);
CREATE INDEX invoices_customer_ix ON sales.invoices (tenant_id, company_id, customer_id, doc_date);
CREATE INDEX invoices_shift_ix ON sales.invoices (tenant_id, company_id, shift_id) WHERE shift_id IS NOT NULL;
-- Lookups by number and by offline id; uniqueness lives in sales.invoice_keys.
CREATE INDEX invoices_doc_no_ix ON sales.invoices (tenant_id, company_id, doc_no);
CREATE INDEX invoices_client_uuid_ix ON sales.invoices (tenant_id, company_id, client_uuid) WHERE client_uuid IS NOT NULL;
SELECT core.enable_rls('sales.invoices');

ALTER TABLE sales.invoice_lines ADD CONSTRAINT invoice_lines_pkey PRIMARY KEY (id, doc_date);
ALTER TABLE sales.invoice_lines ADD CONSTRAINT invoice_lines_invoice_fkey FOREIGN KEY (invoice_id, doc_date) REFERENCES sales.invoices (id, doc_date);
CREATE INDEX invoice_lines_doc_ix ON sales.invoice_lines (tenant_id, invoice_id);
CREATE INDEX invoice_lines_item_ix ON sales.invoice_lines (tenant_id, company_id, item_id, doc_date);
SELECT core.enable_rls('sales.invoice_lines');

-- The registry follows the invoice: written on insert, kept in step when the number or offline id
-- changes. An invoice never changes its id, date, tenant or company (its lines and every reference
-- depend on them).
-- +goose StatementBegin
CREATE FUNCTION sales.invoice_keys_sync() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    INSERT INTO sales.invoice_keys (id, tenant_id, company_id, doc_date, doc_no, client_uuid)
    VALUES (NEW.id, NEW.tenant_id, NEW.company_id, NEW.doc_date, NEW.doc_no, NEW.client_uuid);
    RETURN NEW;
  END IF;
  IF NEW.id <> OLD.id OR NEW.doc_date <> OLD.doc_date OR NEW.tenant_id <> OLD.tenant_id OR NEW.company_id <> OLD.company_id THEN
    RAISE EXCEPTION 'the id, date, tenant and company of invoice % cannot change', OLD.doc_no USING ERRCODE = 'restrict_violation';
  END IF;
  IF NEW.doc_no IS DISTINCT FROM OLD.doc_no OR NEW.client_uuid IS DISTINCT FROM OLD.client_uuid THEN
    UPDATE sales.invoice_keys SET doc_no = NEW.doc_no, client_uuid = NEW.client_uuid WHERE id = NEW.id;
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER invoices_keys_sync BEFORE INSERT OR UPDATE OF id, tenant_id, company_id, doc_date, doc_no, client_uuid ON sales.invoices
  FOR EACH ROW EXECUTE FUNCTION sales.invoice_keys_sync();
-- Posted documents are never deleted, only cancelled (references to the registry rely on it).
CREATE TRIGGER invoices_no_delete BEFORE DELETE ON sales.invoices FOR EACH ROW EXECUTE FUNCTION core.reject_change();
CREATE TRIGGER invoice_lines_no_delete BEFORE DELETE ON sales.invoice_lines FOR EACH ROW EXECUTE FUNCTION core.reject_change();

-- 7. References come back: to the registry for an invoice, to (id, doc_date) for a line.
-- +goose StatementBegin
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN SELECT * FROM sales_0070_refs ORDER BY tbl::text, conname LOOP
    IF r.level = 'invoice' THEN
      EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I FOREIGN KEY (%I) REFERENCES sales.invoice_keys (id)', r.tbl, r.conname, r.col);
    ELSE
      IF r.not_null THEN
        EXECUTE format('ALTER TABLE %s ALTER COLUMN invoice_doc_date SET NOT NULL', r.tbl);
      END IF;
      EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I FOREIGN KEY (%I, invoice_doc_date) REFERENCES sales.invoice_lines (id, doc_date)',
        r.tbl, r.conname, r.col);
    END IF;
  END LOOP;
END $$;
-- +goose StatementEnd

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
-- Back to plain tables with PRIMARY KEY (id), the unique doc_no and client_uuid keys and the
-- original foreign keys (same names, single column, to sales.invoices(id) / sales.invoice_lines(id)).
SET LOCAL row_security = off;

ALTER TABLE sales.invoices RENAME TO invoices_partitioned;
ALTER TABLE sales.invoice_lines RENAME TO invoice_lines_partitioned;
CREATE TABLE sales.invoices (LIKE sales.invoices_partitioned INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING STORAGE INCLUDING COMMENTS);
CREATE TABLE sales.invoice_lines (LIKE sales.invoice_lines_partitioned INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING STORAGE INCLUDING COMMENTS);
INSERT INTO sales.invoices SELECT * FROM sales.invoices_partitioned;
INSERT INTO sales.invoice_lines SELECT * FROM sales.invoice_lines_partitioned;

-- +goose StatementBegin
DO $$
BEGIN
  IF (SELECT (count(*), coalesce(sum(total), 0)) FROM sales.invoices) IS DISTINCT FROM (SELECT (count(*), coalesce(sum(total), 0)) FROM sales.invoices_partitioned)
  OR (SELECT (count(*), coalesce(sum(line_total), 0)) FROM sales.invoice_lines) IS DISTINCT FROM (SELECT (count(*), coalesce(sum(line_total), 0)) FROM sales.invoice_lines_partitioned) THEN
    RAISE EXCEPTION 'sales invoice partitioning (down): the copied rows do not match the originals';
  END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN
    SELECT c.conname, c.conrelid, pg_get_constraintdef(c.oid) AS def
    FROM pg_constraint c
    WHERE c.contype = 'f' AND c.conparentid = 0
      AND c.conrelid IN ('sales.invoices_partitioned'::regclass, 'sales.invoice_lines_partitioned'::regclass)
      AND c.confrelid NOT IN ('sales.invoices_partitioned'::regclass, 'sales.invoice_lines_partitioned'::regclass, 'sales.invoice_keys'::regclass)
    ORDER BY c.conname
  LOOP
    EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I %s',
      CASE WHEN r.conrelid = 'sales.invoices_partitioned'::regclass THEN 'sales.invoices' ELSE 'sales.invoice_lines' END,
      r.conname, r.def);
  END LOOP;
END $$;
-- +goose StatementEnd

CREATE TEMP TABLE sales_0070_refs (tbl regclass, conname name, col name, level text, drop_col boolean) ON COMMIT DROP;

-- +goose StatementBegin
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN
    SELECT c.conrelid::regclass AS tbl, c.conname, a.attname AS col,
      CASE WHEN c.confrelid = 'sales.invoice_keys'::regclass THEN 'invoice' ELSE 'line' END AS level,
      coalesce(col_description(c.conrelid, d.attnum) LIKE '%Added by migration 0070.', false) AS drop_col
    FROM pg_constraint c
    JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = c.conkey[1]
    LEFT JOIN pg_attribute d ON d.attrelid = c.conrelid AND d.attname = 'invoice_doc_date' AND NOT d.attisdropped
    WHERE c.contype = 'f' AND c.conparentid = 0
      AND c.confrelid IN ('sales.invoice_keys'::regclass, 'sales.invoice_lines_partitioned'::regclass)
      AND c.conrelid NOT IN ('sales.invoices_partitioned'::regclass, 'sales.invoice_lines_partitioned'::regclass)
    ORDER BY 1, 2
  LOOP
    INSERT INTO sales_0070_refs VALUES (r.tbl, r.conname, r.col, r.level, r.drop_col);
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', r.tbl, r.conname);
  END LOOP;
END $$;
-- +goose StatementEnd

DROP TABLE sales.invoice_lines_partitioned;
DROP TABLE sales.invoices_partitioned;
DROP TABLE sales.invoice_keys;
DROP FUNCTION sales.invoice_keys_sync();

ALTER TABLE sales.invoices ADD CONSTRAINT invoices_pkey PRIMARY KEY (id);
ALTER TABLE sales.invoices ADD CONSTRAINT invoices_tenant_id_company_id_doc_no_key UNIQUE (tenant_id, company_id, doc_no);
CREATE INDEX invoices_date_ix ON sales.invoices (tenant_id, company_id, doc_date, id);
CREATE INDEX invoices_customer_ix ON sales.invoices (tenant_id, company_id, customer_id, doc_date);
CREATE INDEX invoices_shift_ix ON sales.invoices (tenant_id, company_id, shift_id) WHERE shift_id IS NOT NULL;
CREATE UNIQUE INDEX invoices_client_uuid_uq ON sales.invoices (tenant_id, company_id, client_uuid) WHERE client_uuid IS NOT NULL;
SELECT core.enable_rls('sales.invoices');

ALTER TABLE sales.invoice_lines ADD CONSTRAINT invoice_lines_pkey PRIMARY KEY (id);
ALTER TABLE sales.invoice_lines ADD CONSTRAINT invoice_lines_invoice_id_fkey FOREIGN KEY (invoice_id) REFERENCES sales.invoices (id);
CREATE INDEX invoice_lines_doc_ix ON sales.invoice_lines (tenant_id, invoice_id);
CREATE INDEX invoice_lines_item_ix ON sales.invoice_lines (tenant_id, company_id, item_id, doc_date);
SELECT core.enable_rls('sales.invoice_lines');

-- +goose StatementBegin
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN SELECT * FROM sales_0070_refs ORDER BY tbl::text, conname LOOP
    IF r.level = 'invoice' THEN
      EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I FOREIGN KEY (%I) REFERENCES sales.invoices (id)', r.tbl, r.conname, r.col);
    ELSE
      EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I FOREIGN KEY (%I) REFERENCES sales.invoice_lines (id)', r.tbl, r.conname, r.col);
      IF r.drop_col THEN
        EXECUTE format('ALTER TABLE %s DROP COLUMN invoice_doc_date', r.tbl);
      END IF;
    END IF;
  END LOOP;
END $$;
-- +goose StatementEnd

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;
