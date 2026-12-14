-- +goose Up
-- X1 (ADR-0047): promotions at the till, and the mix-and-match kind (any N of the covered items for a price). Each receipt line a promotion paid for is recorded here, so the
-- promotions report shows what every promotion gave away; the discount itself is on the sales line.
ALTER TABLE inventory.promotions DROP CONSTRAINT promotions_kind_check;
ALTER TABLE inventory.promotions ADD CONSTRAINT promotions_kind_check CHECK (kind IN ('percent','fixed','buy_x_get_y','mix_match'));

CREATE TABLE pos.promotion_uses (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  promotion_id uuid NOT NULL REFERENCES inventory.promotions(id),
  invoice_id uuid NOT NULL,
  line_no int NOT NULL,
  item_id uuid NOT NULL,
  qty numeric(20,6) NOT NULL,
  discount numeric(20,4) NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (invoice_id, line_no)
);
CREATE INDEX promotion_uses_promotion_ix ON pos.promotion_uses (tenant_id, promotion_id);
SELECT core.enable_rls('pos.promotion_uses');

SELECT core.grant_app();

-- +goose Down
DROP TABLE pos.promotion_uses;
ALTER TABLE inventory.promotions DROP CONSTRAINT promotions_kind_check;
ALTER TABLE inventory.promotions ADD CONSTRAINT promotions_kind_check CHECK (kind IN ('percent','fixed','buy_x_get_y'));
