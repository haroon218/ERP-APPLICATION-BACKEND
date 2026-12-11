-- +goose Up
-- POS fiscal integration (docs/10 §10, ADR-0021): each posted POS receipt is submitted to the tax
-- authority's fiscal service (FBR in Pakistan, ZATCA in Saudi Arabia, or the mock in development)
-- and the fiscal number and QR payload it returns are kept for the receipt.
--
-- The outbox consumer of sales.invoice.posted queues one submission per receipt, with the receipt as
-- issued (document) and, for ZATCA, its place in the invoice chain. A scheduled job sends what is due
-- outside any database transaction, stores the answer, and retries temporary failures with backoff.

-- One row per company that reports receipts. Credentials (FBR bearer token, ZATCA
-- "binarySecurityToken:secret") are sealed with AES-256-GCM (key id inside the value) and are never
-- returned by the API.
CREATE TABLE pos.fiscal_settings (
  company_id uuid PRIMARY KEY REFERENCES core.companies(id),
  tenant_id uuid NOT NULL,
  provider text NOT NULL CHECK (provider IN ('mock','fbr','zatca')),
  endpoint text,
  pos_id text,             -- FBR POS ID / ZATCA EGS unit
  seller_name text,        -- defaults to the company's legal name
  seller_tax_id text,      -- defaults to the company's tax id (NTN / VAT number)
  credentials text,
  is_active boolean NOT NULL DEFAULT true,
  max_attempts int NOT NULL DEFAULT 10 CHECK (max_attempts BETWEEN 1 AND 100),
  -- The invoice chain (ZATCA): the counter and hash of the last receipt queued.
  chain_counter bigint NOT NULL DEFAULT 0,
  chain_hash text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1
);
SELECT core.enable_rls('pos.fiscal_settings');

CREATE TABLE pos.fiscal_submissions (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  invoice_id uuid NOT NULL REFERENCES sales.invoice_keys(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  provider text NOT NULL CHECK (provider IN ('mock','fbr','zatca')),
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','submitted','failed')),
  event_id uuid,           -- the outbox event that queued it
  document jsonb NOT NULL, -- the receipt as issued; every attempt sends exactly this
  counter bigint,          -- ZATCA invoice counter (ICV)
  prev_hash text,          -- ZATCA previous-invoice hash (PIH)
  invoice_hash text,
  attempts int NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  lease_until timestamptz, -- a worker is sending it until then
  fiscal_no text,
  qr_payload text,
  request jsonb,
  response jsonb,
  last_error text,
  created_at timestamptz NOT NULL DEFAULT now(),
  submitted_at timestamptz,
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, invoice_id)
);
CREATE INDEX fiscal_submissions_due_ix ON pos.fiscal_submissions (tenant_id, company_id, next_attempt_at) WHERE status = 'pending';
CREATE INDEX fiscal_submissions_list_ix ON pos.fiscal_submissions (tenant_id, company_id, id);
CREATE INDEX fiscal_submissions_status_ix ON pos.fiscal_submissions (tenant_id, company_id, status, id);
SELECT core.enable_rls('pos.fiscal_submissions');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
DROP TABLE IF EXISTS pos.fiscal_submissions;
DROP TABLE IF EXISTS pos.fiscal_settings;
