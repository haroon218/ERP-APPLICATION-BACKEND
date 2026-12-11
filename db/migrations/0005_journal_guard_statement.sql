-- +goose Up
-- Statement-level journal line guard.
--
-- 0003/0009 checked every inserted line with a BEFORE INSERT … FOR EACH ROW trigger: one lookup of
-- the journal, one xid check and one closed-period query per line. A 5,000-line payroll journal
-- spent 60% of its posting time there (docs/19 §8.1, P1). This trigger runs once per INSERT
-- statement over the transition table and checks each journal of the statement once.
--
-- The rules are the ones of acct.journal_line_guard (0009), unchanged:
--   1. the journal exists (and is visible: RLS applies, the function runs as the caller);
--   2. a line may be added only while the journal's creating transaction tree is in progress
--      (the journal row's xmin is this transaction or one of its subtransactions), using the same
--      signed 32-bit xid distance to rebuild the 64-bit xid;
--   3. every line's date equals the journal's date;
--   4. the period containing that date is open (core.assert_period_open).
-- An AFTER STATEMENT trigger that raises aborts the statement, so no row of a bad statement stays.
-- Transition tables are allowed for statement-level triggers on a partitioned table and see the rows
-- of every partition. acct.journal_line_guard() itself is left in place (0009 owns it); only its
-- trigger is replaced.

-- +goose StatementBegin
CREATE FUNCTION acct.journal_lines_guard_stmt() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  cur bigint := txid_current();
  r record;
  d bigint;
  full_xid bigint;
BEGIN
  FOR r IN
    SELECT g.journal_id, g.tenant_id, g.company_id, g.dmin, g.dmax,
           j.id AS jid, j.xmin::text::bigint AS j_xmin, j.doc_date AS j_date
    FROM (SELECT n.journal_id, n.tenant_id, n.company_id, min(n.doc_date) AS dmin, max(n.doc_date) AS dmax
          FROM new_lines n
          GROUP BY n.journal_id, n.tenant_id, n.company_id) g
    LEFT JOIN acct.journals j ON j.id = g.journal_id
  LOOP
    IF r.jid IS NULL THEN
      RAISE EXCEPTION 'journal % does not exist', r.journal_id USING ERRCODE = 'foreign_key_violation';
    END IF;
    IF r.j_xmin <> (cur % 4294967296) THEN
      -- Same as 0009: rebuild the 64-bit xid from the 32-bit xmin as a signed 32-bit distance from
      -- the top-level xid (subtransaction xids are a little ahead of it, older transactions behind).
      d := ((r.j_xmin - cur % 4294967296) % 4294967296 + 4294967296) % 4294967296;
      IF d >= 2147483648 THEN
        d := d - 4294967296;
      END IF;
      full_xid := cur + d;
      IF full_xid < 3
         OR pg_xact_status(full_xid::text::xid8) IS DISTINCT FROM 'in progress' THEN
        RAISE EXCEPTION 'journal % is already posted: lines cannot be added', r.journal_id USING ERRCODE = 'restrict_violation';
      END IF;
    END IF;
    IF r.dmin <> r.j_date OR r.dmax <> r.j_date THEN
      RAISE EXCEPTION 'journal line date must equal the journal date' USING ERRCODE = 'check_violation';
    END IF;
    PERFORM core.assert_period_open(r.tenant_id, r.company_id, r.j_date);
  END LOOP;
  RETURN NULL;
END $$;
-- +goose StatementEnd

DROP TRIGGER journal_lines_guard ON acct.journal_lines;
CREATE TRIGGER journal_lines_guard_stmt AFTER INSERT ON acct.journal_lines
  REFERENCING NEW TABLE AS new_lines
  FOR EACH STATEMENT EXECUTE FUNCTION acct.journal_lines_guard_stmt();

-- +goose Down
DROP TRIGGER IF EXISTS journal_lines_guard_stmt ON acct.journal_lines;
DROP FUNCTION IF EXISTS acct.journal_lines_guard_stmt();
CREATE TRIGGER journal_lines_guard BEFORE INSERT ON acct.journal_lines
  FOR EACH ROW EXECUTE FUNCTION acct.journal_line_guard();
