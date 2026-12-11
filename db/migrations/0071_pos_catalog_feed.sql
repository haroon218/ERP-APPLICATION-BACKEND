-- +goose Up
-- POS register catalog feed (docs/10 §8.1, §13): one row per catalog entity a register keeps offline
-- (item with its units, barcodes and prices; promotion; scale barcode format; sale price list).
-- Triggers on the source tables upsert the row with the id of the writing transaction, so
-- GET /pos/catalog?cursor= can return what changed since a register's last pull with a keyset on
-- (xid, entity, entity_id) and no OFFSET.
--
-- Why a transaction id and not updated_at: a register stores as its cursor the oldest transaction
-- still running when it read (pg_snapshot_xmin). Every transaction with a smaller id had finished, so
-- its changes were in that read; everything from that id up is read again next time. A timestamp
-- cursor loses the rows of a transaction that started before the read and committed after it.
-- Rows are upserted, so the table holds one row per entity and never grows with edits.

CREATE TABLE pos.catalog_feed (
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  entity text NOT NULL CHECK (entity IN ('item','promotion','scale_format','price_list')),
  entity_id uuid NOT NULL,
  -- pg_current_xact_id() of the last transaction that changed the entity (64-bit, never wraps)
  xid bigint NOT NULL,
  changed_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, entity, entity_id)
);
CREATE INDEX catalog_feed_keyset_ix ON pos.catalog_feed (tenant_id, company_id, xid, entity, entity_id);
SELECT core.enable_rls('pos.catalog_feed');

-- +goose StatementBegin
CREATE FUNCTION pos.touch_catalog(p_tenant uuid, p_company uuid, p_entity text, p_id uuid) RETURNS void LANGUAGE sql AS $$
  INSERT INTO pos.catalog_feed (tenant_id, company_id, entity, entity_id, xid, changed_at)
  VALUES (p_tenant, p_company, p_entity, p_id, pg_current_xact_id()::text::bigint, now())
  ON CONFLICT (tenant_id, entity, entity_id) DO UPDATE
    SET company_id = EXCLUDED.company_id, xid = EXCLUDED.xid, changed_at = EXCLUDED.changed_at
    WHERE pos.catalog_feed.xid IS DISTINCT FROM EXCLUDED.xid;
$$;
-- +goose StatementEnd

-- A table with tenant_id, company_id and id; TG_ARGV[0] is the entity.
-- +goose StatementBegin
CREATE FUNCTION pos.feed_row() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    PERFORM pos.touch_catalog(OLD.tenant_id, OLD.company_id, TG_ARGV[0], OLD.id);
  ELSE
    PERFORM pos.touch_catalog(NEW.tenant_id, NEW.company_id, TG_ARGV[0], NEW.id);
  END IF;
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- A child of inventory.items (item_id column): the change is a change of the item.
-- +goose StatementBegin
CREATE FUNCTION pos.feed_item_child() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  v_item uuid;
  v_tenant uuid;
  v_company uuid;
BEGIN
  IF TG_OP = 'DELETE' THEN
    v_item := OLD.item_id;
  ELSE
    v_item := NEW.item_id;
  END IF;
  SELECT tenant_id, company_id INTO v_tenant, v_company FROM inventory.items WHERE id = v_item;
  IF FOUND THEN
    PERFORM pos.touch_catalog(v_tenant, v_company, 'item', v_item);
  END IF;
  IF TG_OP = 'UPDATE' AND OLD.item_id IS DISTINCT FROM NEW.item_id THEN
    SELECT tenant_id, company_id INTO v_tenant, v_company FROM inventory.items WHERE id = OLD.item_id;
    IF FOUND THEN
      PERFORM pos.touch_catalog(v_tenant, v_company, 'item', OLD.item_id);
    END IF;
  END IF;
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- Items: only the columns a register uses. Posting updates last_cost and updated_at on every
-- receipt; that must not touch the feed (no extra write, no lock on the feed row in stock posting).
CREATE TRIGGER items_pos_feed_ins AFTER INSERT OR DELETE ON inventory.items
  FOR EACH ROW EXECUTE FUNCTION pos.feed_row('item');
CREATE TRIGGER items_pos_feed_upd AFTER UPDATE ON inventory.items
  FOR EACH ROW WHEN (
    (OLD.code, OLD.name, OLD.item_type, OLD.status, OLD.sale_price, OLD.min_price, OLD.base_uom_id, OLD.sales_uom_id,
     OLD.secondary_uom_id, OLD.track_mode, OLD.std_qty2_per_qty, OLD.tracking, OLD.category_id, OLD.is_sold, OLD.deleted_at)
    IS DISTINCT FROM
    (NEW.code, NEW.name, NEW.item_type, NEW.status, NEW.sale_price, NEW.min_price, NEW.base_uom_id, NEW.sales_uom_id,
     NEW.secondary_uom_id, NEW.track_mode, NEW.std_qty2_per_qty, NEW.tracking, NEW.category_id, NEW.is_sold, NEW.deleted_at))
  EXECUTE FUNCTION pos.feed_row('item');

CREATE TRIGGER item_uoms_pos_feed AFTER INSERT OR UPDATE OR DELETE ON inventory.item_uoms
  FOR EACH ROW EXECUTE FUNCTION pos.feed_item_child();
CREATE TRIGGER item_barcodes_pos_feed AFTER INSERT OR UPDATE OR DELETE ON inventory.item_barcodes
  FOR EACH ROW EXECUTE FUNCTION pos.feed_item_child();
CREATE TRIGGER price_list_items_pos_feed AFTER INSERT OR UPDATE OR DELETE ON inventory.price_list_items
  FOR EACH ROW EXECUTE FUNCTION pos.feed_item_child();

CREATE TRIGGER price_lists_pos_feed AFTER INSERT OR UPDATE OR DELETE ON inventory.price_lists
  FOR EACH ROW EXECUTE FUNCTION pos.feed_row('price_list');
CREATE TRIGGER promotions_pos_feed AFTER INSERT OR UPDATE OR DELETE ON inventory.promotions
  FOR EACH ROW EXECUTE FUNCTION pos.feed_row('promotion');
CREATE TRIGGER scale_formats_pos_feed AFTER INSERT OR UPDATE OR DELETE ON inventory.scale_barcode_formats
  FOR EACH ROW EXECUTE FUNCTION pos.feed_row('scale_format');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
DROP TRIGGER IF EXISTS scale_formats_pos_feed ON inventory.scale_barcode_formats;
DROP TRIGGER IF EXISTS promotions_pos_feed ON inventory.promotions;
DROP TRIGGER IF EXISTS price_lists_pos_feed ON inventory.price_lists;
DROP TRIGGER IF EXISTS price_list_items_pos_feed ON inventory.price_list_items;
DROP TRIGGER IF EXISTS item_barcodes_pos_feed ON inventory.item_barcodes;
DROP TRIGGER IF EXISTS item_uoms_pos_feed ON inventory.item_uoms;
DROP TRIGGER IF EXISTS items_pos_feed_upd ON inventory.items;
DROP TRIGGER IF EXISTS items_pos_feed_ins ON inventory.items;
DROP FUNCTION IF EXISTS pos.feed_item_child();
DROP FUNCTION IF EXISTS pos.feed_row();
DROP FUNCTION IF EXISTS pos.touch_catalog(uuid, uuid, text, uuid);
DROP TABLE IF EXISTS pos.catalog_feed;
