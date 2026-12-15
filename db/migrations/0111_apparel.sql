-- +goose Up
-- X6 (ADR-0051): apparel and footwear.
--   * Season and collection on items (a variant takes its style's).
--   * Markdowns: a lasting price cut by percent on a season, collection, category or items; every item's old and
--     new price is kept so the markdown can be undone.
ALTER TABLE inventory.items
  ADD COLUMN season text,
  ADD COLUMN collection text;
CREATE INDEX items_season_ix ON inventory.items (tenant_id, company_id, season) WHERE season IS NOT NULL;

CREATE TABLE inventory.markdowns (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  name text NOT NULL,
  percent numeric(20,10) NOT NULL CHECK (percent > 0 AND percent < 100),
  season text,
  collection text,
  category_id uuid,
  status text NOT NULL DEFAULT 'applied' CHECK (status IN ('applied', 'reverted')),
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  reverted_at timestamptz,
  reverted_by uuid
);
CREATE INDEX markdowns_ix ON inventory.markdowns (tenant_id, company_id, created_at DESC);
SELECT core.enable_rls('inventory.markdowns');

CREATE TABLE inventory.markdown_lines (
  markdown_id uuid NOT NULL REFERENCES inventory.markdowns(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  tenant_id uuid NOT NULL,
  old_price numeric(20,4) NOT NULL,
  new_price numeric(20,4) NOT NULL,
  PRIMARY KEY (markdown_id, item_id)
);
SELECT core.enable_rls('inventory.markdown_lines');

SELECT core.grant_app();

-- +goose Down
DROP TABLE inventory.markdown_lines;
DROP TABLE inventory.markdowns;
DROP INDEX inventory.items_season_ix;
ALTER TABLE inventory.items DROP COLUMN season, DROP COLUMN collection;
