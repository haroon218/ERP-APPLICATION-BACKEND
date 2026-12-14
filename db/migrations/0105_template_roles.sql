-- +goose Up
-- S1 (ADR-0044): each industry template seeds its job roles, on top of the standard roles (owner, manager,
-- accountant, cashier, storekeeper, hr, picker). A role is {code, name, permissions, except}: permission patterns
-- of the catalog (* = one segment, .** = everything under), expanded when the role is made. The "roles" section
-- is additive (core.applyRoleTemplate): a role the account already has is never changed, so an owner's edits stay.
-- One code means one role in the whole account, so a role shared by templates is defined once here.

CREATE TEMP TABLE template_role (code text PRIMARY KEY, body jsonb NOT NULL) ON COMMIT DROP;
INSERT INTO template_role (code, body) VALUES
('supervisor', $j${"code": "supervisor", "name": "Floor supervisor",
  "permissions": ["pos.**", "sales.quick_sale.*", "sales.invoice.view", "sales.invoice.print", "sales.return.*",
    "sales.discount.*", "sales.price.override", "sales.credit.sell_on_credit", "sales.return.without_invoice",
    "core.party.view", "core.customer.*", "inventory.item.view", "inventory.category.view", "inventory.price_list.view",
    "acct.receipt.*", "reports.pos.view", "reports.sales.view"],
  "except": ["pos.register.create", "pos.register.edit", "pos.register.delete", "pos.register.manage", "pos.fiscal.manage",
    "pos.menu.manage", "pos.table.manage", "pos.delivery.setup", "pos.kitchen.setup", "pos.coupon.manage",
    "pos.stored_value.manage", "pos.catalog.sync", "core.customer.delete", "core.customer.set_credit_limit"]}$j$),
('sales_associate', $j${"code": "sales_associate", "name": "Sales associate",
  "permissions": ["pos.sale.view", "pos.sale.create", "pos.sale.post", "pos.sale.print", "pos.held_cart.*",
    "core.party.view", "core.customer.view", "core.customer.create", "inventory.item.view", "inventory.category.view",
    "inventory.price_list.view", "sales.quick_sale.view", "sales.discount.apply"], "except": []}$j$),
('stock_clerk', $j${"code": "stock_clerk", "name": "Stock clerk",
  "permissions": ["inventory.item.view", "inventory.category.view", "inventory.uom.view", "inventory.lot.*",
    "inventory.adjustment.view", "inventory.adjustment.create", "inventory.transfer.view", "inventory.transfer.create",
    "inventory.transfer.receive", "inventory.reason_code.view", "purchase.grn.*", "purchase.quick_purchase.view",
    "wms.count.view", "wms.count.create", "wms.count.edit", "core.vendor.view", "core.party.view", "reports.inventory.view"],
  "except": ["inventory.lot.delete", "purchase.grn.delete", "purchase.grn.cancel"]}$j$),
('waiter', $j${"code": "waiter", "name": "Waiter",
  "permissions": ["pos.sale.view", "pos.sale.create", "pos.sale.print", "pos.held_cart.*", "pos.kitchen.view",
    "pos.kitchen.send", "pos.delivery.view", "core.party.view", "core.customer.view", "core.customer.create",
    "inventory.item.view", "inventory.category.view"], "except": []}$j$),
('kitchen', $j${"code": "kitchen", "name": "Kitchen staff",
  "permissions": ["pos.kitchen.view", "pos.kitchen.prepare", "inventory.item.view"], "except": []}$j$),
('pharmacist', $j${"code": "pharmacist", "name": "Pharmacist",
  "permissions": ["pos.sale.*", "pos.held_cart.*", "pos.shift.view", "pos.shift.open", "pos.shift.close", "pos.drawer.open",
    "pos.report.x", "pos.return.create", "pos.cash_movement.view", "sales.quick_sale.*", "sales.invoice.view",
    "sales.invoice.print", "sales.return.view", "sales.return.create", "sales.discount.apply", "core.party.view",
    "core.customer.*", "inventory.item.view", "inventory.category.view", "inventory.price_list.view", "inventory.lot.*",
    "inventory.adjustment.view", "inventory.adjustment.create", "reports.inventory.view", "reports.pos.view"],
  "except": ["pos.sale.void", "pos.sale.refund", "pos.sale.delete", "pos.sale.cancel", "core.customer.delete",
    "core.customer.set_credit_limit", "inventory.lot.delete"]}$j$),
('purchaser', $j${"code": "purchaser", "name": "Buyer",
  "permissions": ["purchase.**", "core.vendor.*", "core.party.view", "core.party.create", "inventory.item.view",
    "inventory.category.view", "inventory.uom.view", "inventory.cost.view", "reports.purchase.view", "reports.inventory.view"],
  "except": ["purchase.bill.override_match", "core.vendor.delete", "purchase.*.delete"]}$j$),
('sales_rep', $j${"code": "sales_rep", "name": "Sales rep",
  "permissions": ["core.party.view", "core.customer.view", "core.customer.create", "core.customer.edit", "sales.lead.*",
    "sales.quotation.*", "sales.order.view", "sales.order.create", "sales.order.edit", "sales.invoice.view",
    "sales.invoice.print", "sales.reminder.*", "sales.discount.apply", "inventory.item.view", "inventory.price_list.view",
    "acct.receipt.view", "acct.receipt.create", "reports.sales.view", "reports.credit.view"],
  "except": ["sales.lead.delete", "sales.quotation.delete"]}$j$),
('dispatcher', $j${"code": "dispatcher", "name": "Dispatcher",
  "permissions": ["sales.order.view", "sales.delivery.*", "wms.task.*", "wms.shipment.*", "wms.package.*", "wms.wave.*",
    "inventory.item.view", "core.party.view", "core.customer.view", "reports.wms.view"],
  "except": ["sales.delivery.delete", "wms.shipment.delete"]}$j$),
('production', $j${"code": "production", "name": "Production",
  "permissions": ["mfg.assembly.*", "mfg.bom.view", "mfg.work_order.view", "mfg.work_order.create", "mfg.work_order.edit",
    "mfg.work_order.post", "mfg.work_order.release", "mfg.work_order.close", "mfg.work_center.view", "mfg.routing.view",
    "inventory.item.view", "inventory.category.view", "inventory.lot.*", "inventory.adjustment.view",
    "inventory.adjustment.create", "reports.mfg.view"],
  "except": ["mfg.assembly.delete", "inventory.lot.delete", "mfg.assembly.edit_recipe_on_run"]}$j$),
('qc', $j${"code": "qc", "name": "Quality control",
  "permissions": ["wms.qc.*", "wms.qc.decide", "inventory.lot.view", "inventory.lot.edit", "inventory.item.view",
    "mfg.work_order.view", "mfg.bom.view", "reports.mfg.view", "reports.inventory.view"], "except": []}$j$),
('planner', $j${"code": "planner", "name": "Production planner",
  "permissions": ["mfg.mrp.*", "mfg.mrp.run", "mfg.mrp.convert", "mfg.bom.*", "mfg.routing.*", "mfg.work_center.view",
    "mfg.work_order.view", "mfg.work_order.create", "purchase.requisition.*", "inventory.item.view", "reports.mfg.view",
    "reports.inventory.view"], "except": ["mfg.bom.delete", "mfg.routing.delete"]}$j$),
('site_engineer', $j${"code": "site_engineer", "name": "Site engineer",
  "permissions": ["purchase.requisition.view", "purchase.requisition.create", "purchase.grn.view", "purchase.grn.create",
    "inventory.item.view", "inventory.transfer.view", "inventory.transfer.create", "inventory.transfer.receive",
    "inventory.adjustment.view", "inventory.adjustment.create", "reports.inventory.view"], "except": []}$j$),
('project_manager', $j${"code": "project_manager", "name": "Project manager",
  "permissions": ["core.party.view", "core.customer.*", "sales.quotation.*", "sales.order.*", "sales.invoice.view",
    "sales.invoice.print", "inventory.item.view", "acct.expense.view", "reports.sales.view", "reports.profit.view"],
  "except": ["core.customer.delete", "core.customer.set_credit_limit", "sales.order.delete"]}$j$);

UPDATE platform.industry_templates t
SET payload = t.payload || jsonb_build_object('roles', (
      SELECT jsonb_agg(r.body ORDER BY x.ord)
      FROM unnest(m.codes) WITH ORDINALITY AS x(code, ord)
      JOIN template_role r ON r.code = x.code)),
    version = t.version + 1, updated_at = now()
FROM (VALUES
  ('retail', ARRAY['supervisor', 'sales_associate', 'stock_clerk']),
  ('wholesale', ARRAY['sales_rep', 'dispatcher', 'purchaser']),
  ('restaurant', ARRAY['waiter', 'kitchen', 'supervisor']),
  ('bakery', ARRAY['production', 'supervisor', 'sales_associate']),
  ('pharmacy', ARRAY['pharmacist', 'supervisor', 'purchaser']),
  ('apparel', ARRAY['sales_associate', 'supervisor', 'stock_clerk']),
  ('electronics', ARRAY['sales_associate', 'supervisor', 'purchaser']),
  ('manufacturing', ARRAY['production', 'qc', 'planner', 'purchaser']),
  ('process_manufacturing', ARRAY['production', 'qc', 'planner']),
  ('fmcg', ARRAY['sales_rep', 'dispatcher', 'purchaser']),
  ('construction', ARRAY['site_engineer', 'purchaser']),
  ('services', ARRAY['sales_rep', 'project_manager'])
) AS m(code, codes)
WHERE t.code = m.code;

-- +goose Down
UPDATE platform.industry_templates SET payload = payload - 'roles';
