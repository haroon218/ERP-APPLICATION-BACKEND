-- +goose Up
-- Sales fact tables. POS receipts, Quick Sales and full invoices share sales.invoices (ADR-0006).
-- Monthly partitioning of invoices / invoice_lines is deferred (see KNOWN-ISSUES).

CREATE TABLE sales.routes (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  code text NOT NULL,
  name text NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, company_id, code)
);
SELECT core.enable_rls('sales.routes');

CREATE TABLE sales.quotations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  valid_until date,
  customer_id uuid NOT NULL REFERENCES core.parties(id),
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','sent','accepted','rejected','expired','converted','cancelled')),
  total numeric(20,4) NOT NULL DEFAULT 0,
  notes text,
  custom jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX quotations_date_ix ON sales.quotations (tenant_id, company_id, doc_date, id);
SELECT core.enable_rls('sales.quotations');

CREATE TABLE sales.quotation_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  quotation_id uuid NOT NULL REFERENCES sales.quotations(id) ON DELETE CASCADE,
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  entered_qty numeric(20,6) NOT NULL,
  entered_uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  unit_price numeric(20,10) NOT NULL,
  discount numeric(20,4) NOT NULL DEFAULT 0,
  line_total numeric(20,4) NOT NULL
);
CREATE INDEX quotation_lines_doc_ix ON sales.quotation_lines (tenant_id, quotation_id);
SELECT core.enable_rls('sales.quotation_lines');

CREATE TABLE sales.sales_orders (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  customer_id uuid NOT NULL REFERENCES core.parties(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  quotation_id uuid REFERENCES sales.quotations(id),
  status text NOT NULL DEFAULT 'confirmed' CHECK (status IN ('draft','on_hold','confirmed','picking','partially_delivered','delivered','closed','cancelled')),
  total numeric(20,4) NOT NULL DEFAULT 0,
  expected_date date,
  notes text,
  custom jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX sales_orders_date_ix ON sales.sales_orders (tenant_id, company_id, doc_date, id);
CREATE INDEX sales_orders_open_ix ON sales.sales_orders (tenant_id, company_id, customer_id) WHERE status IN ('confirmed','picking','partially_delivered','on_hold');
SELECT core.enable_rls('sales.sales_orders');

CREATE TABLE sales.sales_order_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  sales_order_id uuid NOT NULL REFERENCES sales.sales_orders(id) ON DELETE CASCADE,
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  entered_qty numeric(20,6) NOT NULL,
  entered_uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  uom_factor numeric(20,10) NOT NULL DEFAULT 1,
  qty numeric(20,6) NOT NULL,
  qty_delivered numeric(20,6) NOT NULL DEFAULT 0,
  qty_invoiced numeric(20,6) NOT NULL DEFAULT 0,
  unit_price numeric(20,10) NOT NULL,
  discount numeric(20,4) NOT NULL DEFAULT 0,
  line_total numeric(20,4) NOT NULL
);
CREATE INDEX sales_order_lines_doc_ix ON sales.sales_order_lines (tenant_id, sales_order_id);
SELECT core.enable_rls('sales.sales_order_lines');

CREATE TABLE sales.invoices (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  posted_at timestamptz NOT NULL DEFAULT now(),
  kind text NOT NULL DEFAULT 'quick' CHECK (kind IN ('invoice','quick','pos')),
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','posted','cancelled')),
  customer_id uuid REFERENCES core.parties(id),
  salesperson_id uuid,
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  shift_id uuid,
  price_list_id uuid,
  sales_order_id uuid REFERENCES sales.sales_orders(id),
  approval_note_id uuid,
  subtotal numeric(20,4) NOT NULL DEFAULT 0,
  discount_total numeric(20,4) NOT NULL DEFAULT 0,
  tax_total numeric(20,4) NOT NULL DEFAULT 0,
  rounding numeric(20,4) NOT NULL DEFAULT 0,
  total numeric(20,4) NOT NULL DEFAULT 0,
  paid_amount numeric(20,4) NOT NULL DEFAULT 0,
  credit_amount numeric(20,4) NOT NULL DEFAULT 0,
  cost_total numeric(20,4) NOT NULL DEFAULT 0,
  profit numeric(20,4) NOT NULL DEFAULT 0,
  due_date date,
  below_cost boolean NOT NULL DEFAULT false,
  journal_id uuid,
  notes text,
  custom jsonb NOT NULL DEFAULT '{}',
  client_uuid uuid,
  offline_at timestamptz,
  sync_conflicts jsonb,
  cancelled_at timestamptz,
  cancelled_by uuid,
  cancel_reason text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX invoices_date_ix ON sales.invoices (tenant_id, company_id, doc_date, id);
CREATE INDEX invoices_customer_ix ON sales.invoices (tenant_id, company_id, customer_id, doc_date);
CREATE INDEX invoices_shift_ix ON sales.invoices (tenant_id, company_id, shift_id) WHERE shift_id IS NOT NULL;
CREATE UNIQUE INDEX invoices_client_uuid_uq ON sales.invoices (tenant_id, company_id, client_uuid) WHERE client_uuid IS NOT NULL;
SELECT core.enable_rls('sales.invoices');

CREATE TABLE sales.invoice_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  invoice_id uuid NOT NULL REFERENCES sales.invoices(id),
  doc_date date NOT NULL,
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid,
  serial_id uuid,
  entered_qty numeric(20,6) NOT NULL,
  entered_uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  uom_factor numeric(20,10) NOT NULL DEFAULT 1,
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  price_uom_id uuid REFERENCES inventory.uoms(id),
  price_basis text NOT NULL DEFAULT 'qty' CHECK (price_basis IN ('qty','qty2')),
  priced_qty numeric(20,6) NOT NULL DEFAULT 0,
  unit_price numeric(20,10) NOT NULL DEFAULT 0,
  discount numeric(20,4) NOT NULL DEFAULT 0,
  tax_amount numeric(20,4) NOT NULL DEFAULT 0,
  line_total numeric(20,4) NOT NULL DEFAULT 0,
  unit_cost numeric(20,10) NOT NULL DEFAULT 0,
  cost_total numeric(20,4) NOT NULL DEFAULT 0,
  profit numeric(20,4) NOT NULL DEFAULT 0,
  is_free boolean NOT NULL DEFAULT false,
  below_cost boolean NOT NULL DEFAULT false,
  from_state text NOT NULL DEFAULT 'available',
  returned_qty numeric(20,6) NOT NULL DEFAULT 0,
  returned_amount numeric(20,4) NOT NULL DEFAULT 0,
  returned_cost numeric(20,4) NOT NULL DEFAULT 0,
  delivery_line_id uuid,
  CONSTRAINT invoice_lines_returned_ck CHECK (returned_qty >= 0 AND returned_qty <= qty)
);
CREATE INDEX invoice_lines_doc_ix ON sales.invoice_lines (tenant_id, invoice_id);
CREATE INDEX invoice_lines_item_ix ON sales.invoice_lines (tenant_id, company_id, item_id, doc_date);
SELECT core.enable_rls('sales.invoice_lines');

CREATE TABLE sales.invoice_line_components (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  invoice_line_id uuid NOT NULL REFERENCES sales.invoice_lines(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  cost numeric(20,4) NOT NULL DEFAULT 0
);
CREATE INDEX invoice_line_components_line_ix ON sales.invoice_line_components (tenant_id, invoice_line_id);
SELECT core.enable_rls('sales.invoice_line_components');

CREATE TABLE sales.invoice_payments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  invoice_id uuid NOT NULL REFERENCES sales.invoices(id),
  method text NOT NULL CHECK (method IN ('cash','bank','card','cheque','wallet','advance','credit_note')),
  amount numeric(20,4) NOT NULL,
  reference text,
  payment_id uuid
);
CREATE INDEX invoice_payments_doc_ix ON sales.invoice_payments (tenant_id, invoice_id);
SELECT core.enable_rls('sales.invoice_payments');

CREATE TABLE sales.sales_returns (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  invoice_id uuid NOT NULL REFERENCES sales.invoices(id),
  customer_id uuid REFERENCES core.parties(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  refund_method text NOT NULL DEFAULT 'credit_account' CHECK (refund_method IN ('credit_account','cash','bank')),
  total numeric(20,4) NOT NULL DEFAULT 0,
  cost_total numeric(20,4) NOT NULL DEFAULT 0,
  reason text,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','posted','cancelled')),
  journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX sales_returns_date_ix ON sales.sales_returns (tenant_id, company_id, doc_date, id);
CREATE INDEX sales_returns_invoice_ix ON sales.sales_returns (tenant_id, invoice_id);
SELECT core.enable_rls('sales.sales_returns');

CREATE TABLE sales.sales_return_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  sales_return_id uuid NOT NULL REFERENCES sales.sales_returns(id),
  doc_date date NOT NULL,
  line_no int NOT NULL,
  invoice_line_id uuid NOT NULL REFERENCES sales.invoice_lines(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid,
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  unit_price numeric(20,10) NOT NULL DEFAULT 0,
  line_total numeric(20,4) NOT NULL DEFAULT 0,
  unit_cost numeric(20,10) NOT NULL DEFAULT 0,
  cost_total numeric(20,4) NOT NULL DEFAULT 0
);
CREATE INDEX sales_return_lines_doc_ix ON sales.sales_return_lines (tenant_id, sales_return_id);
CREATE INDEX sales_return_lines_item_ix ON sales.sales_return_lines (tenant_id, company_id, item_id, doc_date);
SELECT core.enable_rls('sales.sales_return_lines');

CREATE TABLE sales.loans (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  party_id uuid NOT NULL REFERENCES core.parties(id),
  principal numeric(20,4) NOT NULL CHECK (principal > 0),
  method text NOT NULL DEFAULT 'cash',
  paid_from_account_id uuid NOT NULL REFERENCES acct.accounts(id),
  journal_id uuid,
  notes text,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('posted','cancelled')),
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX loans_party_ix ON sales.loans (tenant_id, company_id, party_id, doc_date);
SELECT core.enable_rls('sales.loans');

CREATE TABLE sales.loan_schedule (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  loan_id uuid NOT NULL REFERENCES sales.loans(id),
  installment_no int NOT NULL,
  due_date date NOT NULL,
  amount numeric(20,4) NOT NULL,
  open_item_id uuid NOT NULL REFERENCES acct.open_items(id),
  UNIQUE (tenant_id, loan_id, installment_no)
);
SELECT core.enable_rls('sales.loan_schedule');

CREATE TABLE sales.installment_plans (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  invoice_id uuid REFERENCES sales.invoices(id),
  loan_id uuid REFERENCES sales.loans(id),
  party_id uuid NOT NULL REFERENCES core.parties(id),
  doc_no text NOT NULL DEFAULT '',
  frequency text NOT NULL CHECK (frequency IN ('weekly','monthly','custom')),
  count int NOT NULL CHECK (count > 0),
  total numeric(20,4) NOT NULL,
  late_fee numeric(20,4) NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX installment_plans_invoice_ix ON sales.installment_plans (tenant_id, invoice_id);
SELECT core.enable_rls('sales.installment_plans');

CREATE TABLE sales.installments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  plan_id uuid NOT NULL REFERENCES sales.installment_plans(id),
  installment_no int NOT NULL,
  due_date date NOT NULL,
  amount numeric(20,4) NOT NULL,
  open_item_id uuid NOT NULL REFERENCES acct.open_items(id),
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','due','partly_paid','paid','overdue','written_off')),
  late_fee_open_item_id uuid REFERENCES acct.open_items(id),
  UNIQUE (tenant_id, plan_id, installment_no)
);
CREATE INDEX installments_due_ix ON sales.installments (tenant_id, company_id, due_date) WHERE status <> 'paid';
SELECT core.enable_rls('sales.installments');

CREATE TABLE sales.approval_notes (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  customer_id uuid NOT NULL REFERENCES core.parties(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  status text NOT NULL DEFAULT 'issued' CHECK (status IN ('issued','partly_closed','closed','cancelled')),
  return_by date,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX approval_notes_open_ix ON sales.approval_notes (tenant_id, company_id, customer_id) WHERE status IN ('issued','partly_closed');
SELECT core.enable_rls('sales.approval_notes');

CREATE TABLE sales.approval_note_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  approval_note_id uuid NOT NULL REFERENCES sales.approval_notes(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid,
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  qty_kept numeric(20,6) NOT NULL DEFAULT 0,
  qty_returned numeric(20,6) NOT NULL DEFAULT 0,
  unit_price numeric(20,10) NOT NULL DEFAULT 0,
  CONSTRAINT approval_note_lines_ck CHECK (qty_kept >= 0 AND qty_returned >= 0 AND qty_kept + qty_returned <= qty)
);
CREATE INDEX approval_note_lines_doc_ix ON sales.approval_note_lines (tenant_id, approval_note_id);
SELECT core.enable_rls('sales.approval_note_lines');

CREATE TABLE sales.deliveries (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  sales_order_id uuid REFERENCES sales.sales_orders(id),
  invoice_id uuid REFERENCES sales.invoices(id),
  customer_id uuid NOT NULL REFERENCES core.parties(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  route_id uuid REFERENCES sales.routes(id),
  status text NOT NULL DEFAULT 'delivered' CHECK (status IN ('draft','picked','packed','delivered','cancelled')),
  cost_total numeric(20,4) NOT NULL DEFAULT 0,
  journal_id uuid,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX deliveries_order_ix ON sales.deliveries (tenant_id, sales_order_id);
SELECT core.enable_rls('sales.deliveries');

CREATE TABLE sales.delivery_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  delivery_id uuid NOT NULL REFERENCES sales.deliveries(id),
  line_no int NOT NULL,
  sales_order_line_id uuid REFERENCES sales.sales_order_lines(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  unit_cost numeric(20,10) NOT NULL DEFAULT 0,
  cost_total numeric(20,4) NOT NULL DEFAULT 0
);
CREATE INDEX delivery_lines_doc_ix ON sales.delivery_lines (tenant_id, delivery_id);
SELECT core.enable_rls('sales.delivery_lines');

CREATE TABLE sales.reminders (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  party_id uuid NOT NULL REFERENCES core.parties(id),
  open_item_id uuid REFERENCES acct.open_items(id),
  channel text NOT NULL DEFAULT 'call' CHECK (channel IN ('call','whatsapp','sms','email','visit')),
  note text,
  next_follow_up date,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid
);
CREATE INDEX reminders_party_ix ON sales.reminders (tenant_id, company_id, party_id, created_at);
SELECT core.enable_rls('sales.reminders');

CREATE TABLE sales.profit_adjustments (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  invoice_line_id uuid NOT NULL REFERENCES sales.invoice_lines(id),
  doc_date date NOT NULL,
  amount numeric(20,4) NOT NULL,
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX profit_adjustments_line_ix ON sales.profit_adjustments (tenant_id, invoice_line_id);
SELECT core.enable_rls('sales.profit_adjustments');

CREATE TABLE sales.commission_rules (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  salesperson_id uuid,
  category_id uuid,
  basis text NOT NULL DEFAULT 'revenue' CHECK (basis IN ('revenue','profit')),
  rate numeric(9,6) NOT NULL,
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now()
);
SELECT core.enable_rls('sales.commission_rules');

CREATE TABLE sales.commissions (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  salesperson_id uuid NOT NULL,
  invoice_id uuid NOT NULL REFERENCES sales.invoices(id),
  doc_date date NOT NULL,
  base_amount numeric(20,4) NOT NULL,
  rate numeric(9,6) NOT NULL,
  amount numeric(20,4) NOT NULL,
  status text NOT NULL DEFAULT 'accrued' CHECK (status IN ('accrued','paid','reversed')),
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX commissions_person_ix ON sales.commissions (tenant_id, company_id, salesperson_id, doc_date);
SELECT core.enable_rls('sales.commissions');

CREATE TABLE sales.daily_sales_summary (
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  sale_date date NOT NULL,
  branch_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  item_id uuid NOT NULL,
  customer_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  salesperson_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  sale_hour int NOT NULL DEFAULT 0,
  qty numeric(20,6) NOT NULL DEFAULT 0,
  revenue numeric(20,4) NOT NULL DEFAULT 0,
  cost numeric(20,4) NOT NULL DEFAULT 0,
  profit numeric(20,4) NOT NULL DEFAULT 0,
  PRIMARY KEY (tenant_id, company_id, sale_date, branch_id, item_id, customer_id, salesperson_id, sale_hour)
);
SELECT core.enable_rls('sales.daily_sales_summary');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
DROP TABLE IF EXISTS sales.daily_sales_summary, sales.commissions, sales.commission_rules, sales.profit_adjustments, sales.reminders,
  sales.delivery_lines, sales.deliveries, sales.approval_note_lines, sales.approval_notes, sales.installments, sales.installment_plans,
  sales.loan_schedule, sales.loans, sales.sales_return_lines, sales.sales_returns, sales.invoice_payments, sales.invoice_line_components,
  sales.invoice_lines, sales.invoices, sales.sales_order_lines, sales.sales_orders, sales.quotation_lines, sales.quotations, sales.routes CASCADE;
