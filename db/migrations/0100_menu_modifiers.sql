-- +goose Up
-- Menu modifiers (R1, ADR-0038): choice groups with options, attached to items. A variation (Small /
-- Regular / Large) is a required single-choice group; add-ons are optional multi-choice groups; a deal's
-- slots are groups whose options are items. An option may sell a stock item (a child line of the sale);
-- otherwise its price is added to the item's price.
CREATE TABLE inventory.modifier_groups (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  min_choices int NOT NULL DEFAULT 0 CHECK (min_choices >= 0),
  -- 0 = no upper limit
  max_choices int NOT NULL DEFAULT 1 CHECK (max_choices >= 0),
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (max_choices = 0 OR max_choices >= min_choices),
  UNIQUE (company_id, name)
);
SELECT core.enable_rls('inventory.modifier_groups');

CREATE TABLE inventory.modifier_options (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  group_id uuid NOT NULL REFERENCES inventory.modifier_groups(id),
  name text NOT NULL,
  sort int NOT NULL DEFAULT 0,
  -- price added per unit of the item it is chosen on (0 = free choice)
  price numeric(20,4) NOT NULL DEFAULT 0 CHECK (price >= 0),
  -- a stock item this option sells (extra cheese, the drink of a deal); NULL = price/instruction only
  item_id uuid REFERENCES inventory.items(id),
  qty numeric(20,6) NOT NULL DEFAULT 1 CHECK (qty > 0),
  is_active boolean NOT NULL DEFAULT true
);
CREATE INDEX modifier_options_group_ix ON inventory.modifier_options (tenant_id, group_id, sort);
SELECT core.enable_rls('inventory.modifier_options');

CREATE TABLE inventory.item_modifier_groups (
  tenant_id uuid NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  group_id uuid NOT NULL REFERENCES inventory.modifier_groups(id),
  sort int NOT NULL DEFAULT 0,
  PRIMARY KEY (item_id, group_id)
);
CREATE INDEX item_modifier_groups_group_ix ON inventory.item_modifier_groups (tenant_id, group_id);
SELECT core.enable_rls('inventory.item_modifier_groups');

-- A sale line made by a modifier option points at the line it was chosen on; any line may carry a note
-- (the chosen price-only options and the cook's instruction) that the receipt and kitchen ticket print.
ALTER TABLE sales.invoice_lines
  ADD COLUMN parent_line_id uuid,
  ADD COLUMN modifier_option_id uuid,
  ADD COLUMN note text;

SELECT core.grant_app();

-- +goose Down
ALTER TABLE sales.invoice_lines DROP COLUMN note, DROP COLUMN modifier_option_id, DROP COLUMN parent_line_id;
DROP TABLE inventory.item_modifier_groups;
DROP TABLE inventory.modifier_options;
DROP TABLE inventory.modifier_groups;
