-- +goose Up
-- The journal line guard compared the journal row's xmin with txid_current(). A journal created inside
-- a savepoint (e.g. a per-row savepoint in a CSV import) has the subtransaction's xid as xmin, so its
-- own lines were rejected as "already posted".
--
-- New rule: a line may be added only while the journal's creating transaction is still in progress.
-- Rows of other in-progress transactions are invisible here (MVCC), so "in progress" can only mean
-- this transaction or one of its subtransactions. pg_xact_status() returns 'in progress' for the
-- current transaction tree, and 'committed' for a journal posted earlier.

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION acct.journal_line_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  j_xmin bigint;
  j_date date;
  cur bigint := txid_current();
  d bigint;
  full_xid bigint;
BEGIN
  SELECT xmin::text::bigint, doc_date INTO j_xmin, j_date FROM acct.journals WHERE id = NEW.journal_id;
  IF j_xmin IS NULL THEN
    RAISE EXCEPTION 'journal % does not exist', NEW.journal_id USING ERRCODE = 'foreign_key_violation';
  END IF;
  IF j_xmin <> (cur % 4294967296) THEN
    -- Rebuild the 64-bit xid from the 32-bit xmin as a signed 32-bit distance from the top-level
    -- xid: subtransaction xids are a little ahead of it, older transactions are behind it. This is
    -- correct across epoch boundaries for any xid within 2^31 of now (the wraparound horizon).
    d := ((j_xmin - cur % 4294967296) % 4294967296 + 4294967296) % 4294967296;
    IF d >= 2147483648 THEN
      d := d - 4294967296;
    END IF;
    full_xid := cur + d;
    IF full_xid < 3
       OR pg_xact_status(full_xid::text::xid8) IS DISTINCT FROM 'in progress' THEN
      RAISE EXCEPTION 'journal % is already posted: lines cannot be added', NEW.journal_id USING ERRCODE = 'restrict_violation';
    END IF;
  END IF;
  IF j_date <> NEW.doc_date THEN
    RAISE EXCEPTION 'journal line date must equal the journal date' USING ERRCODE = 'check_violation';
  END IF;
  PERFORM core.assert_period_open(NEW.tenant_id, NEW.company_id, NEW.doc_date);
  RETURN NEW;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION acct.journal_line_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE j_xmin bigint; j_date date;
BEGIN
  SELECT xmin::text::bigint, doc_date INTO j_xmin, j_date FROM acct.journals WHERE id = NEW.journal_id;
  IF j_xmin IS NULL THEN
    RAISE EXCEPTION 'journal % does not exist', NEW.journal_id USING ERRCODE = 'foreign_key_violation';
  END IF;
  IF j_xmin <> (txid_current() % 4294967296) THEN
    RAISE EXCEPTION 'journal % is already posted: lines cannot be added', NEW.journal_id USING ERRCODE = 'restrict_violation';
  END IF;
  IF j_date <> NEW.doc_date THEN
    RAISE EXCEPTION 'journal line date must equal the journal date' USING ERRCODE = 'check_violation';
  END IF;
  PERFORM core.assert_period_open(NEW.tenant_id, NEW.company_id, NEW.doc_date);
  RETURN NEW;
END $$;
-- +goose StatementEnd
