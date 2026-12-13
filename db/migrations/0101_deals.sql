-- +goose Up
-- Deals (R2, ADR-0039): a deal is a non-stock item with a fixed price whose groups are slots ("any 1 drink",
-- "2 pizzas from the list"). Slot options are items: each chosen one is a zero-price child line of the sale
-- (stock and cost per part); an upgrade charge is added to the deal's price. Slots belong to one deal, so two
-- deals may each have a "Drink" slot; menu choice groups (kind choice) keep a company-wide unique name.
ALTER TABLE inventory.modifier_groups
  ADD COLUMN kind text NOT NULL DEFAULT 'choice' CHECK (kind IN ('choice', 'slot')),
  ADD COLUMN deal_item_id uuid REFERENCES inventory.items(id),
  ADD CONSTRAINT modifier_groups_slot_deal CHECK ((kind = 'slot') = (deal_item_id IS NOT NULL));
ALTER TABLE inventory.modifier_groups DROP CONSTRAINT modifier_groups_company_id_name_key;
CREATE UNIQUE INDEX modifier_groups_choice_name_ux ON inventory.modifier_groups (company_id, name) WHERE kind = 'choice';
CREATE UNIQUE INDEX modifier_groups_slot_name_ux ON inventory.modifier_groups (deal_item_id, name) WHERE kind = 'slot';

-- When a deal may be sold: days of the week as bits (Monday = 1 … Sunday = 64; 127 = every day), an optional
-- time of day window in the company's time zone (from > to runs past midnight) and optional first and last dates.
CREATE TABLE inventory.deals (
  item_id uuid PRIMARY KEY REFERENCES inventory.items(id),
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  days smallint NOT NULL DEFAULT 127 CHECK (days BETWEEN 1 AND 127),
  from_time time,
  to_time time,
  valid_from date,
  valid_to date,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK ((from_time IS NULL) = (to_time IS NULL)),
  CHECK (valid_to IS NULL OR valid_from IS NULL OR valid_to >= valid_from)
);
CREATE INDEX deals_company_ix ON inventory.deals (tenant_id, company_id);
SELECT core.enable_rls('inventory.deals');

-- A deal part's share of the deal's revenue (without tax), split by the parts' list prices, so sales by item
-- can count what each part earned; the deal line itself keeps the money.
ALTER TABLE sales.invoice_lines ADD COLUMN deal_share numeric(20,4);

SELECT core.grant_app();

-- +goose Down
ALTER TABLE sales.invoice_lines DROP COLUMN deal_share;
DROP TABLE inventory.deals;
DROP INDEX inventory.modifier_groups_slot_name_ux;
DROP INDEX inventory.modifier_groups_choice_name_ux;
DELETE FROM inventory.item_modifier_groups l USING inventory.modifier_groups g WHERE g.id = l.group_id AND g.kind = 'slot';
DELETE FROM inventory.modifier_options o USING inventory.modifier_groups g WHERE g.id = o.group_id AND g.kind = 'slot';
DELETE FROM inventory.modifier_groups WHERE kind = 'slot';
ALTER TABLE inventory.modifier_groups ADD CONSTRAINT modifier_groups_company_id_name_key UNIQUE (company_id, name);
ALTER TABLE inventory.modifier_groups DROP CONSTRAINT modifier_groups_slot_deal, DROP COLUMN deal_item_id, DROP COLUMN kind;
