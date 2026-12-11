-- +goose Up
-- POS, session 5 round 1 (docs/10 §4, §5, §7, §11; ADR-0020):
--   * posting mode shift_close: the receipt lines that wait for the shift's summary journal;
--   * stored value: gift cards and store-credit vouchers, with an append-only movement ledger;
--   * loyalty: the company's programme, one points account per customer and its movements;
--   * exchanges (a return and a new sale in one cart) and returns without a receipt;
--   * the new tenders and refund methods in the payment tables, and the accounts they post to.

-- ---------------------------------------------------------------------------------------------
-- Posting mode. A shift keeps the company's mode from the moment it opens, so changing the setting
-- never splits a shift between two modes.
ALTER TABLE pos.shifts
  ADD COLUMN posting_mode text NOT NULL DEFAULT 'per_sale' CHECK (posting_mode IN ('per_sale','shift_close')),
  ADD COLUMN journal_id uuid; -- the summary journal posted at close (shift_close)

-- In shift_close mode a receipt posts its stock, cost, tax, stored value and customer lines at once;
-- its revenue, discount, rounding and money lines are written here and summarised at close, by
-- account role (and item category for role overrides). A void appends the same lines reversed.
CREATE TABLE pos.shift_postings (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  shift_id uuid NOT NULL REFERENCES pos.shifts(id),
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  role text NOT NULL,
  category_id uuid,
  debit numeric(20,4) NOT NULL DEFAULT 0 CHECK (debit >= 0),
  credit numeric(20,4) NOT NULL DEFAULT 0 CHECK (credit >= 0),
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX shift_postings_shift_ix ON pos.shift_postings (tenant_id, shift_id, source_id);
SELECT core.enable_rls('pos.shift_postings');
CREATE TRIGGER shift_postings_append_only BEFORE UPDATE OR DELETE ON pos.shift_postings
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

-- ---------------------------------------------------------------------------------------------
-- Stored value: what the shop owes the holder of a gift card (sold for money) or a store-credit
-- voucher (issued by a refund). Balance = sum of the card's movements; both live on the
-- stored_value_liability account (2400).
CREATE TABLE pos.gift_cards (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  kind text NOT NULL CHECK (kind IN ('gift_card','store_credit')),
  code text NOT NULL,
  customer_id uuid REFERENCES core.parties(id), -- a voucher issued to a named customer
  issued_amount numeric(20,4) NOT NULL CHECK (issued_amount > 0),
  balance numeric(20,4) NOT NULL CHECK (balance >= 0),
  status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','blocked')),
  expires_on date,
  shift_id uuid REFERENCES pos.shifts(id),
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  issued_at timestamptz NOT NULL DEFAULT now(),
  issued_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, code)
);
CREATE INDEX gift_cards_customer_ix ON pos.gift_cards (tenant_id, company_id, customer_id) WHERE customer_id IS NOT NULL;
SELECT core.enable_rls('pos.gift_cards');

CREATE TABLE pos.gift_card_txns (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  card_id uuid NOT NULL REFERENCES pos.gift_cards(id),
  kind text NOT NULL CHECK (kind IN ('issue','redeem','reversal')),
  amount numeric(20,4) NOT NULL CHECK (amount <> 0), -- + adds value, − uses it
  balance_after numeric(20,4) NOT NULL CHECK (balance_after >= 0),
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  shift_id uuid REFERENCES pos.shifts(id),
  -- how a sold card was paid for (cash, card, wallet, bank, cheque); null for other movements
  method text,
  reference text,
  journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX gift_card_txns_card_ix ON pos.gift_card_txns (tenant_id, card_id, created_at, id);
CREATE INDEX gift_card_txns_source_ix ON pos.gift_card_txns (tenant_id, source_type, source_id);
SELECT core.enable_rls('pos.gift_card_txns');
CREATE TRIGGER gift_card_txns_append_only BEFORE UPDATE OR DELETE ON pos.gift_card_txns
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

-- ---------------------------------------------------------------------------------------------
-- Loyalty (docs/10 §11). Points are earned on a named customer's receipt and redeemed as a tender.
-- They are a liability carried at the programme's point value: value = points × point_value.
CREATE TABLE pos.loyalty_programs (
  company_id uuid PRIMARY KEY REFERENCES core.companies(id),
  tenant_id uuid NOT NULL,
  -- points earned per unit of currency of the receipt's net sales (without tax, less points used)
  points_per_unit numeric(20,6) NOT NULL CHECK (points_per_unit >= 0),
  -- what one point is worth when redeemed
  point_value numeric(20,4) NOT NULL CHECK (point_value > 0),
  min_redeem_points numeric(20,4) NOT NULL DEFAULT 0 CHECK (min_redeem_points >= 0),
  is_active boolean NOT NULL DEFAULT true,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1
);
SELECT core.enable_rls('pos.loyalty_programs');

CREATE TABLE pos.loyalty_accounts (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  party_id uuid NOT NULL REFERENCES core.parties(id),
  points numeric(20,4) NOT NULL DEFAULT 0 CHECK (points >= 0),
  value numeric(20,4) NOT NULL DEFAULT 0 CHECK (value >= 0),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, party_id)
);
SELECT core.enable_rls('pos.loyalty_accounts');

CREATE TABLE pos.loyalty_txns (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  account_id uuid NOT NULL REFERENCES pos.loyalty_accounts(id),
  kind text NOT NULL CHECK (kind IN ('earn','redeem','reversal','revalue')),
  points numeric(20,4) NOT NULL, -- signed
  value numeric(20,4) NOT NULL,  -- signed, in money
  points_after numeric(20,4) NOT NULL CHECK (points_after >= 0),
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  shift_id uuid REFERENCES pos.shifts(id),
  journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX loyalty_txns_account_ix ON pos.loyalty_txns (tenant_id, account_id, created_at, id);
CREATE INDEX loyalty_txns_source_ix ON pos.loyalty_txns (tenant_id, source_type, source_id);
SELECT core.enable_rls('pos.loyalty_txns');
CREATE TRIGGER loyalty_txns_append_only BEFORE UPDATE OR DELETE ON pos.loyalty_txns
  FOR EACH ROW EXECUTE FUNCTION core.reject_change();

-- ---------------------------------------------------------------------------------------------
-- Exchanges and returns without a receipt (docs/10 §5).
-- A return taken at the register may have no receipt (permission pos.return.no_receipt).
ALTER TABLE pos.shift_returns
  ALTER COLUMN invoice_id DROP NOT NULL,
  ADD COLUMN no_receipt boolean NOT NULL DEFAULT false,
  ADD COLUMN exchange_id uuid;

-- An exchange: a return and a new sale in one cart. The return's credit pays for the new sale
-- through the POS clearing account; what is left over is paid out (cash or a store-credit voucher).
CREATE TABLE pos.exchanges (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  shift_id uuid NOT NULL REFERENCES pos.shifts(id),
  return_id uuid NOT NULL REFERENCES sales.sales_returns(id),
  invoice_id uuid REFERENCES sales.invoice_keys(id), -- the new sale (none when everything came back)
  credit numeric(20,4) NOT NULL DEFAULT 0,      -- what the return gave back as exchange credit
  applied numeric(20,4) NOT NULL DEFAULT 0,     -- used on the new sale
  refunded numeric(20,4) NOT NULL DEFAULT 0,    -- the rest, paid out
  refund_method text,                           -- cash or store_credit
  net_due numeric(20,4) NOT NULL DEFAULT 0,     -- new sale − return: > 0 paid by the customer, < 0 paid out
  journal_id uuid,                              -- the pay-out of the rest
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX exchanges_shift_ix ON pos.exchanges (tenant_id, shift_id);
SELECT core.enable_rls('pos.exchanges');

-- ---------------------------------------------------------------------------------------------
-- New tenders and refund methods. gift_card, store_credit and points draw on stored value;
-- exchange draws on the credit of a return in the same cart.
ALTER TABLE acct.payments DROP CONSTRAINT IF EXISTS payments_method_check;
ALTER TABLE acct.payments ADD CONSTRAINT payments_method_check
  CHECK (method IN ('cash','bank','card','cheque','wallet','gift_card','store_credit','points','exchange'));
ALTER TABLE sales.invoice_payments DROP CONSTRAINT IF EXISTS invoice_payments_method_check;
ALTER TABLE sales.invoice_payments ADD CONSTRAINT invoice_payments_method_check
  CHECK (method IN ('cash','bank','card','cheque','wallet','advance','credit_note','gift_card','store_credit','points','exchange'));
ALTER TABLE sales.sales_returns DROP CONSTRAINT IF EXISTS sales_returns_refund_method_check;
ALTER TABLE sales.sales_returns ADD CONSTRAINT sales_returns_refund_method_check
  CHECK (refund_method IN ('credit_account','cash','bank','store_credit','exchange'));

-- Accounts and roles for companies that already have a chart. New companies get them from
-- acct.SeedCompany (default chart). A code already used by an account of another type is left alone.
INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, type, subtype)
SELECT gen_random_uuid(), c.tenant_id, c.company_id, x.code, x.name, x.type, x.subtype
FROM (SELECT DISTINCT tenant_id, company_id FROM acct.accounts) c
CROSS JOIN (VALUES ('1240', 'POS Sales Clearing', 'asset', 'other'),
                   ('2400', 'Gift Cards and Store Credit', 'liability', 'other'),
                   ('6390', 'Loyalty Points Expense', 'expense', 'operating')) AS x(code, name, type, subtype)
ON CONFLICT (tenant_id, company_id, code) DO NOTHING;

INSERT INTO acct.account_roles (id, tenant_id, company_id, role, account_id)
SELECT gen_random_uuid(), a.tenant_id, a.company_id, x.role, a.id
FROM acct.accounts a
JOIN (VALUES ('1240', 'pos_clearing', 'asset'),
             ('2400', 'stored_value_liability', 'liability'),
             ('6390', 'loyalty_expense', 'expense')) AS x(code, role, type)
  ON x.code = a.code AND x.type = a.type
ON CONFLICT DO NOTHING;

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
-- The accounts and roles stay: they belong to the default chart and may carry postings.
DROP TABLE IF EXISTS pos.exchanges;
ALTER TABLE pos.shift_returns DROP COLUMN IF EXISTS exchange_id, DROP COLUMN IF EXISTS no_receipt;
DROP TABLE IF EXISTS pos.loyalty_txns, pos.loyalty_accounts, pos.loyalty_programs;
DROP TABLE IF EXISTS pos.gift_card_txns, pos.gift_cards;
DROP TABLE IF EXISTS pos.shift_postings;
ALTER TABLE pos.shifts DROP COLUMN IF EXISTS journal_id, DROP COLUMN IF EXISTS posting_mode;
ALTER TABLE sales.sales_returns DROP CONSTRAINT IF EXISTS sales_returns_refund_method_check;
ALTER TABLE sales.sales_returns ADD CONSTRAINT sales_returns_refund_method_check CHECK (refund_method IN ('credit_account','cash','bank'));
ALTER TABLE sales.invoice_payments DROP CONSTRAINT IF EXISTS invoice_payments_method_check;
ALTER TABLE sales.invoice_payments ADD CONSTRAINT invoice_payments_method_check
  CHECK (method IN ('cash','bank','card','cheque','wallet','advance','credit_note'));
ALTER TABLE acct.payments DROP CONSTRAINT IF EXISTS payments_method_check;
ALTER TABLE acct.payments ADD CONSTRAINT payments_method_check CHECK (method IN ('cash','bank','card','cheque','wallet'));
