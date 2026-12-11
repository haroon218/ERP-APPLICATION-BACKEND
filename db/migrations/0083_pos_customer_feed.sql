-- +goose Up
-- POS customer delta feed (docs/10 §8.1 store "customers", §13 GET /pos/customers?cursor=).
-- The same design as the catalog feed (0071): one row per customer, upserted with the id of the
-- writing transaction by triggers on everything a register keeps of a customer:
--   * the party (code, name, phone, the customer flag, deletion),
--   * its customer profile (credit limit, credit days, credit policy, price list),
--   * its khata (acct.party_ledger, side ar): a sale, payment or return changes the balance,
--   * its loyalty account (pos.loyalty_accounts, 0082): points earned or redeemed.
-- A register pulls GET /pos/customers with the cursor it kept and gets every customer whose row
-- changed since, by keyset on (xid, party_id). Rows are upserted, so the table holds one row per
-- customer and never grows with edits.

CREATE TABLE pos.customer_feed (
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  party_id uuid NOT NULL,
  -- pg_current_xact_id() of the last transaction that changed the customer (64-bit, never wraps)
  xid bigint NOT NULL,
  changed_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, party_id)
);
CREATE INDEX customer_feed_keyset_ix ON pos.customer_feed (tenant_id, company_id, xid, party_id);
SELECT core.enable_rls('pos.customer_feed');

-- +goose StatementBegin
CREATE FUNCTION pos.touch_customer(p_tenant uuid, p_company uuid, p_party uuid) RETURNS void LANGUAGE sql AS $$
  INSERT INTO pos.customer_feed (tenant_id, company_id, party_id, xid, changed_at)
  VALUES (p_tenant, p_company, p_party, pg_current_xact_id()::text::bigint, now())
  ON CONFLICT (tenant_id, party_id) DO UPDATE
    SET company_id = EXCLUDED.company_id, xid = EXCLUDED.xid, changed_at = EXCLUDED.changed_at
    WHERE pos.customer_feed.xid IS DISTINCT FROM EXCLUDED.xid;
$$;
-- +goose StatementEnd

-- core.parties: a customer, or a party that stops (or starts) being one.
-- +goose StatementBegin
CREATE FUNCTION pos.feed_party() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    IF OLD.is_customer THEN
      PERFORM pos.touch_customer(OLD.tenant_id, OLD.company_id, OLD.id);
    END IF;
  ELSIF NEW.is_customer OR (TG_OP = 'UPDATE' AND OLD.is_customer) THEN
    PERFORM pos.touch_customer(NEW.tenant_id, NEW.company_id, NEW.id);
  END IF;
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- A table with tenant_id and party_id but no company_id (core.customer_profiles): the company comes
-- from the party.
-- +goose StatementBegin
CREATE FUNCTION pos.feed_party_child() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  v_party uuid;
  v_tenant uuid;
  v_company uuid;
BEGIN
  IF TG_OP = 'DELETE' THEN
    v_party := OLD.party_id;
  ELSE
    v_party := NEW.party_id;
  END IF;
  SELECT tenant_id, company_id INTO v_tenant, v_company FROM core.parties WHERE id = v_party;
  IF FOUND THEN
    PERFORM pos.touch_customer(v_tenant, v_company, v_party);
  END IF;
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- A table with tenant_id, company_id and party_id (the khata, the loyalty account).
-- +goose StatementBegin
CREATE FUNCTION pos.feed_party_row() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pos.touch_customer(NEW.tenant_id, NEW.company_id, NEW.party_id);
  RETURN NULL;
END $$;
-- +goose StatementEnd

CREATE TRIGGER parties_pos_feed_ins AFTER INSERT OR DELETE ON core.parties
  FOR EACH ROW EXECUTE FUNCTION pos.feed_party();
CREATE TRIGGER parties_pos_feed_upd AFTER UPDATE ON core.parties
  FOR EACH ROW WHEN (
    (OLD.code, OLD.name, OLD.phone, OLD.whatsapp, OLD.email, OLD.tax_id, OLD.is_customer, OLD.deleted_at)
    IS DISTINCT FROM
    (NEW.code, NEW.name, NEW.phone, NEW.whatsapp, NEW.email, NEW.tax_id, NEW.is_customer, NEW.deleted_at))
  EXECUTE FUNCTION pos.feed_party();
CREATE TRIGGER customer_profiles_pos_feed AFTER INSERT OR UPDATE OR DELETE ON core.customer_profiles
  FOR EACH ROW EXECUTE FUNCTION pos.feed_party_child();
-- Only the customer side of the khata: a vendor's bills do not concern the register.
CREATE TRIGGER party_ledger_pos_feed AFTER INSERT ON acct.party_ledger
  FOR EACH ROW WHEN (NEW.side = 'ar') EXECUTE FUNCTION pos.feed_party_row();
CREATE TRIGGER loyalty_accounts_pos_feed AFTER INSERT OR UPDATE ON pos.loyalty_accounts
  FOR EACH ROW EXECUTE FUNCTION pos.feed_party_row();

-- Customers that exist already are in the feed from the start, so a delta pull right after this
-- migration (a register that kept an older cursor) sees them.
INSERT INTO pos.customer_feed (tenant_id, company_id, party_id, xid)
SELECT p.tenant_id, p.company_id, p.id, pg_current_xact_id()::text::bigint
FROM core.parties p WHERE p.is_customer
ON CONFLICT DO NOTHING;

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
DROP TRIGGER IF EXISTS loyalty_accounts_pos_feed ON pos.loyalty_accounts;
DROP TRIGGER IF EXISTS party_ledger_pos_feed ON acct.party_ledger;
DROP TRIGGER IF EXISTS customer_profiles_pos_feed ON core.customer_profiles;
DROP TRIGGER IF EXISTS parties_pos_feed_upd ON core.parties;
DROP TRIGGER IF EXISTS parties_pos_feed_ins ON core.parties;
DROP FUNCTION IF EXISTS pos.feed_party_row();
DROP FUNCTION IF EXISTS pos.feed_party_child();
DROP FUNCTION IF EXISTS pos.feed_party();
DROP FUNCTION IF EXISTS pos.touch_customer(uuid, uuid, uuid);
DROP TABLE IF EXISTS pos.customer_feed;
