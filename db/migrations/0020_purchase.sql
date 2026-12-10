-- +goose Up
-- Purchase module: requisition → RFQ → quotation → PO → GRN → vendor bill → return, and landed costs.

CREATE TABLE purchase.requisitions (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  needed_by date,
  requested_by uuid,
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','submitted','approved','closed','cancelled')),
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
SELECT core.enable_rls('purchase.requisitions');

CREATE TABLE purchase.requisition_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  requisition_id uuid NOT NULL REFERENCES purchase.requisitions(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  entered_qty numeric(20,6) NOT NULL CHECK (entered_qty > 0),
  entered_uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  uom_factor numeric(20,10) NOT NULL DEFAULT 1,
  qty numeric(20,6) NOT NULL,
  note text
);
CREATE INDEX requisition_lines_doc_ix ON purchase.requisition_lines (tenant_id, requisition_id);
SELECT core.enable_rls('purchase.requisition_lines');

CREATE TABLE purchase.rfqs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  requisition_id uuid REFERENCES purchase.requisitions(id),
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open','awarded','cancelled')),
  awarded_quotation_id uuid,
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
SELECT core.enable_rls('purchase.rfqs');

CREATE TABLE purchase.rfq_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  rfq_id uuid NOT NULL REFERENCES purchase.rfqs(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  entered_qty numeric(20,6) NOT NULL CHECK (entered_qty > 0),
  entered_uom_id uuid NOT NULL REFERENCES inventory.uoms(id)
);
CREATE INDEX rfq_lines_doc_ix ON purchase.rfq_lines (tenant_id, rfq_id);
SELECT core.enable_rls('purchase.rfq_lines');

CREATE TABLE purchase.vendor_quotations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  rfq_id uuid NOT NULL REFERENCES purchase.rfqs(id),
  vendor_id uuid NOT NULL REFERENCES core.parties(id),
  doc_date date NOT NULL,
  valid_until date,
  lead_time_days int,
  total numeric(20,4) NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'received' CHECK (status IN ('received','awarded','rejected')),
  notes text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  UNIQUE (tenant_id, rfq_id, vendor_id)
);
SELECT core.enable_rls('purchase.vendor_quotations');

CREATE TABLE purchase.vendor_quotation_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  quotation_id uuid NOT NULL REFERENCES purchase.vendor_quotations(id),
  rfq_line_id uuid NOT NULL REFERENCES purchase.rfq_lines(id),
  unit_price numeric(20,10) NOT NULL CHECK (unit_price >= 0),
  line_total numeric(20,4) NOT NULL
);
CREATE INDEX vendor_quotation_lines_doc_ix ON purchase.vendor_quotation_lines (tenant_id, quotation_id);
SELECT core.enable_rls('purchase.vendor_quotation_lines');

CREATE TABLE purchase.purchase_orders (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  vendor_id uuid NOT NULL REFERENCES core.parties(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  expected_date date,
  quotation_id uuid REFERENCES purchase.vendor_quotations(id),
  currency_code char(3) NOT NULL DEFAULT 'PKR',
  exchange_rate numeric(20,10) NOT NULL DEFAULT 1,
  total numeric(20,4) NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','submitted','approved','partially_received','received','closed','cancelled')),
  notes text,
  custom jsonb NOT NULL DEFAULT '{}',
  approved_at timestamptz,
  approved_by uuid,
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
CREATE INDEX purchase_orders_date_ix ON purchase.purchase_orders (tenant_id, company_id, doc_date, id);
CREATE INDEX purchase_orders_open_ix ON purchase.purchase_orders (tenant_id, company_id, vendor_id)
  WHERE status IN ('approved','partially_received');
SELECT core.enable_rls('purchase.purchase_orders');

CREATE TABLE purchase.purchase_order_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  purchase_order_id uuid NOT NULL REFERENCES purchase.purchase_orders(id),
  line_no int NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  entered_qty numeric(20,6) NOT NULL CHECK (entered_qty > 0),
  entered_uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  uom_factor numeric(20,10) NOT NULL DEFAULT 1,
  qty numeric(20,6) NOT NULL,
  unit_price numeric(20,10) NOT NULL CHECK (unit_price >= 0),
  line_total numeric(20,4) NOT NULL,
  qty_received numeric(20,6) NOT NULL DEFAULT 0,
  qty_billed numeric(20,6) NOT NULL DEFAULT 0,
  expected_date date
);
CREATE INDEX purchase_order_lines_doc_ix ON purchase.purchase_order_lines (tenant_id, purchase_order_id);
SELECT core.enable_rls('purchase.purchase_order_lines');

CREATE TABLE purchase.grns (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  purchase_order_id uuid NOT NULL REFERENCES purchase.purchase_orders(id),
  vendor_id uuid NOT NULL REFERENCES core.parties(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  vendor_ref text,
  total_value numeric(20,4) NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','qc_pending','posted','billed','cancelled')),
  journal_id uuid,
  notes text,
  posted_at timestamptz,
  posted_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX grns_date_ix ON purchase.grns (tenant_id, company_id, doc_date, id);
CREATE INDEX grns_po_ix ON purchase.grns (tenant_id, purchase_order_id);
CREATE INDEX grns_unbilled_ix ON purchase.grns (tenant_id, company_id, vendor_id) WHERE status = 'posted';
SELECT core.enable_rls('purchase.grns');

CREATE TABLE purchase.grn_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  grn_id uuid NOT NULL REFERENCES purchase.grns(id),
  line_no int NOT NULL,
  po_line_id uuid NOT NULL REFERENCES purchase.purchase_order_lines(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  bin_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  entered_qty numeric(20,6) NOT NULL CHECK (entered_qty > 0),
  entered_uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  uom_factor numeric(20,10) NOT NULL DEFAULT 1,
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  unit_cost numeric(20,10) NOT NULL DEFAULT 0,
  value numeric(20,4) NOT NULL DEFAULT 0,
  qty_billed numeric(20,6) NOT NULL DEFAULT 0,
  qc_status text NOT NULL DEFAULT 'accepted' CHECK (qc_status IN ('pending','accepted','rejected','quarantine')),
  count_method text,
  sample_qty numeric(20,6),
  sample_weight numeric(20,6)
);
CREATE INDEX grn_lines_doc_ix ON purchase.grn_lines (tenant_id, grn_id);
CREATE INDEX grn_lines_po_line_ix ON purchase.grn_lines (tenant_id, po_line_id);
SELECT core.enable_rls('purchase.grn_lines');

CREATE TABLE purchase.vendor_bills (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  branch_id uuid,
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  kind text NOT NULL DEFAULT 'quick' CHECK (kind IN ('standard','quick')),
  vendor_id uuid NOT NULL REFERENCES core.parties(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  grn_id uuid REFERENCES purchase.grns(id),
  vendor_ref text,
  due_date date NOT NULL,
  currency_code char(3) NOT NULL DEFAULT 'PKR',
  exchange_rate numeric(20,10) NOT NULL DEFAULT 1,
  subtotal numeric(20,4) NOT NULL DEFAULT 0,
  tax_total numeric(20,4) NOT NULL DEFAULT 0,
  freight_total numeric(20,4) NOT NULL DEFAULT 0,
  total numeric(20,4) NOT NULL DEFAULT 0,
  paid_amount numeric(20,4) NOT NULL DEFAULT 0,
  payment_method text,
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','submitted','approved','posted','cancelled')),
  journal_id uuid,
  open_item_id uuid,
  notes text,
  custom jsonb NOT NULL DEFAULT '{}',
  posted_at timestamptz,
  posted_by uuid,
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
CREATE INDEX vendor_bills_date_ix ON purchase.vendor_bills (tenant_id, company_id, doc_date, id);
CREATE INDEX vendor_bills_vendor_ix ON purchase.vendor_bills (tenant_id, company_id, vendor_id, doc_date);
SELECT core.enable_rls('purchase.vendor_bills');

CREATE TABLE purchase.vendor_bill_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL,
  vendor_bill_id uuid NOT NULL REFERENCES purchase.vendor_bills(id),
  line_no int NOT NULL,
  grn_line_id uuid REFERENCES purchase.grn_lines(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  entered_qty numeric(20,6) NOT NULL CHECK (entered_qty > 0),
  entered_uom_id uuid NOT NULL REFERENCES inventory.uoms(id),
  uom_factor numeric(20,10) NOT NULL DEFAULT 1,
  qty numeric(20,6) NOT NULL,
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  unit_price numeric(20,10) NOT NULL CHECK (unit_price >= 0),
  line_total numeric(20,4) NOT NULL,
  landed_cost numeric(20,4) NOT NULL DEFAULT 0,
  grn_value numeric(20,4) NOT NULL DEFAULT 0,
  returned_qty numeric(20,6) NOT NULL DEFAULT 0,
  count_method text,
  sample_qty numeric(20,6),
  sample_weight numeric(20,6)
);
CREATE INDEX vendor_bill_lines_doc_ix ON purchase.vendor_bill_lines (tenant_id, vendor_bill_id);
CREATE INDEX vendor_bill_lines_item_ix ON purchase.vendor_bill_lines (tenant_id, company_id, item_id);
SELECT core.enable_rls('purchase.vendor_bill_lines');

CREATE TABLE purchase.purchase_returns (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  vendor_bill_id uuid NOT NULL REFERENCES purchase.vendor_bills(id),
  vendor_id uuid NOT NULL REFERENCES core.parties(id),
  warehouse_id uuid NOT NULL REFERENCES core.warehouses(id),
  total numeric(20,4) NOT NULL DEFAULT 0,
  cost_total numeric(20,4) NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','posted','cancelled')),
  journal_id uuid,
  reason text,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX purchase_returns_bill_ix ON purchase.purchase_returns (tenant_id, vendor_bill_id);
SELECT core.enable_rls('purchase.purchase_returns');

CREATE TABLE purchase.purchase_return_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  purchase_return_id uuid NOT NULL REFERENCES purchase.purchase_returns(id),
  line_no int NOT NULL,
  vendor_bill_line_id uuid NOT NULL REFERENCES purchase.vendor_bill_lines(id),
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  qty numeric(20,6) NOT NULL CHECK (qty > 0),
  qty2 numeric(20,6) NOT NULL DEFAULT 0,
  unit_price numeric(20,10) NOT NULL,
  line_total numeric(20,4) NOT NULL,
  cost_total numeric(20,4) NOT NULL DEFAULT 0
);
CREATE INDEX purchase_return_lines_doc_ix ON purchase.purchase_return_lines (tenant_id, purchase_return_id);
SELECT core.enable_rls('purchase.purchase_return_lines');

-- Landed costs: charges spread over the lines of a bill.
CREATE TABLE inventory.landed_costs (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  doc_no text NOT NULL,
  doc_date date NOT NULL,
  source_type text NOT NULL,
  source_id uuid NOT NULL,
  method text NOT NULL CHECK (method IN ('qty','value','weight','volume')),
  vendor_id uuid REFERENCES core.parties(id),
  pay_method text,
  total numeric(20,4) NOT NULL,
  stock_amount numeric(20,4) NOT NULL DEFAULT 0,
  cogs_amount numeric(20,4) NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'posted' CHECK (status IN ('draft','posted','cancelled')),
  journal_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  version int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, company_id, doc_no)
);
CREATE INDEX landed_costs_source_ix ON inventory.landed_costs (tenant_id, source_type, source_id);
SELECT core.enable_rls('inventory.landed_costs');

CREATE TABLE inventory.landed_cost_lines (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  landed_cost_id uuid NOT NULL REFERENCES inventory.landed_costs(id),
  line_no int NOT NULL,
  charge_type text NOT NULL,
  amount numeric(20,4) NOT NULL CHECK (amount > 0),
  account_id uuid
);
SELECT core.enable_rls('inventory.landed_cost_lines');

CREATE TABLE inventory.landed_cost_allocations (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  landed_cost_id uuid NOT NULL REFERENCES inventory.landed_costs(id),
  target_line_id uuid NOT NULL,
  item_id uuid NOT NULL REFERENCES inventory.items(id),
  lot_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
  basis numeric(20,6) NOT NULL DEFAULT 0,
  amount numeric(20,4) NOT NULL,
  stock_amount numeric(20,4) NOT NULL DEFAULT 0,
  cogs_amount numeric(20,4) NOT NULL DEFAULT 0
);
CREATE INDEX landed_cost_allocations_doc_ix ON inventory.landed_cost_allocations (tenant_id, landed_cost_id);
SELECT core.enable_rls('inventory.landed_cost_allocations');

SELECT core.grant_app();
REVOKE UPDATE, DELETE ON inventory.stock_moves, audit.audit_log, acct.journals, acct.journal_lines, acct.party_ledger FROM erp_app;

-- +goose Down
SELECT 1;
