-- +goose Up
-- Coupons (R5, ADR-0042): a code the cashier types gives a percent or an amount off the bill. Kept apart from
-- inventory.promotions, which apply by themselves without a code. A use is recorded per receipt; a voided
-- receipt gives its use back.
CREATE TABLE pos.coupons (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL DEFAULT '',
  kind text NOT NULL CHECK (kind IN ('percent', 'amount')),
  value numeric(20,4) NOT NULL CHECK (value > 0),
  min_bill numeric(20,4) CHECK (min_bill > 0),
  max_uses int CHECK (max_uses > 0),
  valid_from date,
  valid_to date,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (kind <> 'percent' OR value <= 100),
  CHECK (valid_to IS NULL OR valid_from IS NULL OR valid_to >= valid_from)
);
CREATE UNIQUE INDEX coupons_code_ux ON pos.coupons (company_id, upper(code));
SELECT core.enable_rls('pos.coupons');

CREATE TABLE pos.coupon_uses (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  coupon_id uuid NOT NULL REFERENCES pos.coupons(id),
  invoice_id uuid NOT NULL UNIQUE,
  discount numeric(20,4) NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX coupon_uses_coupon_ix ON pos.coupon_uses (tenant_id, coupon_id);
SELECT core.enable_rls('pos.coupon_uses');

SELECT core.grant_app();

-- +goose Down
DROP TABLE pos.coupon_uses;
DROP TABLE pos.coupons;
