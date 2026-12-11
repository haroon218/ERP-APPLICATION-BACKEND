-- +goose Up
-- The twelve industry templates of docs/22 §4. A template is configuration, not code: the payload is
-- applied by internal/modules/core/industry.go when a company is created (provisioning or
-- POST /companies with industry_template). Sections:
--   modules, item_defaults, settings        -> core.companies.settings (core)
--   chart_of_accounts                        -> acct.accounts, acct.account_roles (acct)
--   uoms, categories, reason_codes           -> inventory masters (inventory)
-- They add to the defaults every company gets from the seeders (retail chart, common units,
-- damage/expiry/theft/waste reasons, a General category).
-- Valuation: weighted average unless the industry needs otherwise (pharmacy FEFO). Specific
-- identification for electronics waits for the costing engine to support it (company default stays wavg).

ALTER TABLE platform.industry_templates
  ADD COLUMN description text NOT NULL DEFAULT '',
  ADD COLUMN sort_order int NOT NULL DEFAULT 100,
  ADD COLUMN active boolean NOT NULL DEFAULT true,
  ADD COLUMN version int NOT NULL DEFAULT 1,
  ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();

-- Tenants read templates; only the platform changes them.
REVOKE INSERT, UPDATE, DELETE ON platform.industry_templates FROM erp_app;
GRANT SELECT ON platform.industry_templates TO erp_app;

-- +goose StatementBegin
INSERT INTO platform.industry_templates (code, name, description, sort_order, payload) VALUES
('retail', 'Retail / Supermarket', 'Point of sale, scale barcodes, sale on credit.', 10, $json${
  "modules": ["quick_flows", "pos", "credit"],
  "item_defaults": {"features": ["multi_uom", "scale_barcode"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block"},
  "categories": [
    {"code": "GROCERY", "name": "Grocery"},
    {"code": "DRINKS", "name": "Drinks"},
    {"code": "PERSONAL-CARE", "name": "Personal care"},
    {"code": "HOUSEHOLD", "name": "Household"}
  ]
}$json$),
('wholesale', 'Wholesale / Distribution', 'Orders, deliveries, credit and bins; carton/box/piece units; landed cost.', 20, $json${
  "modules": ["quick_flows", "purchase_advanced", "sales_advanced", "credit", "wms"],
  "item_defaults": {"features": ["multi_uom", "landed_cost", "bins"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block"},
  "chart_of_accounts": {"accounts": [
    {"code": "4130", "name": "Trade Discounts Allowed", "type": "income", "subtype": "revenue_contra"},
    {"code": "6240", "name": "Route and Distribution Expenses", "type": "expense", "subtype": "operating"}
  ]},
  "categories": [{"code": "TRADING-GOODS", "name": "Trading goods"}],
  "reason_codes": [
    {"code": "TRANSIT-DAMAGE", "name": "Damaged in transit", "kind": "damage", "account_role": "loss_damage"}
  ]
}$json$),
('restaurant', 'Restaurant / Café', 'Point of sale with restaurant mode, recipes and kitchen wastage.', 30, $json${
  "modules": ["quick_flows", "pos", "restaurant", "assembly"],
  "item_defaults": {"features": ["recipe", "multi_uom"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "warn"},
  "chart_of_accounts": {"accounts": [
    {"code": "5100", "name": "Food and Beverage Cost"},
    {"code": "6360", "name": "Kitchen Gas and Fuel", "type": "expense", "subtype": "operating"}
  ]},
  "uoms": [{"code": "portion", "name": "Portion", "category": "count", "factor": "1", "precision": 0}],
  "categories": [
    {"code": "FOOD", "name": "Food"},
    {"code": "BEVERAGES", "name": "Beverages"},
    {"code": "DESSERTS", "name": "Desserts"},
    {"code": "INGREDIENTS", "name": "Ingredients"}
  ],
  "reason_codes": [
    {"code": "SPOILED", "name": "Spoiled food", "kind": "waste", "account_role": "loss_waste"},
    {"code": "PREP-WASTE", "name": "Preparation waste", "kind": "waste", "account_role": "loss_waste"},
    {"code": "STAFF-MEAL", "name": "Staff meal", "kind": "sample", "account_role": "loss_shrinkage"}
  ]
}$json$),
('bakery', 'Bakery', 'Point of sale, recipes, shelf life and wastage.', 40, $json${
  "modules": ["quick_flows", "pos", "assembly"],
  "item_defaults": {"features": ["recipe", "expiry", "multi_uom"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block", "default_shelf_life_days": 3},
  "categories": [
    {"code": "BREAD", "name": "Bread"},
    {"code": "CAKES", "name": "Cakes"},
    {"code": "PASTRIES", "name": "Pastries"},
    {"code": "INGREDIENTS", "name": "Ingredients"}
  ],
  "reason_codes": [
    {"code": "STALE", "name": "Past shelf life", "kind": "expiry", "account_role": "loss_expiry"},
    {"code": "BAKE-WASTE", "name": "Baking waste", "kind": "waste", "account_role": "loss_waste"}
  ]
}$json$),
('pharmacy', 'Pharmacy', 'Batch and expiry on every medicine, FEFO, box/strip/tablet units.', 50, $json${
  "modules": ["quick_flows", "pos", "purchase_advanced", "credit"],
  "item_defaults": {"features": ["lot", "expiry", "multi_uom"], "mandatory": ["lot", "expiry"]},
  "settings": {"valuation_method": "fefo", "negative_stock": "block", "expiry_alert_days": [30, 60, 90]},
  "chart_of_accounts": {"accounts": [
    {"code": "6370", "name": "Drug Licence and Regulatory Fees", "type": "expense", "subtype": "operating"}
  ]},
  "uoms": [
    {"code": "strip", "name": "Strip", "category": "pack", "factor": "1", "precision": 0},
    {"code": "tablet", "name": "Tablet", "category": "count", "factor": "1", "precision": 0},
    {"code": "capsule", "name": "Capsule", "category": "count", "factor": "1", "precision": 0},
    {"code": "vial", "name": "Vial", "category": "count", "factor": "1", "precision": 0},
    {"code": "bottle", "name": "Bottle", "category": "pack", "factor": "1", "precision": 0},
    {"code": "tube", "name": "Tube", "category": "pack", "factor": "1", "precision": 0}
  ],
  "categories": [
    {"code": "TABLETS", "name": "Tablets and capsules"},
    {"code": "SYRUPS", "name": "Syrups and suspensions"},
    {"code": "INJECTIONS", "name": "Injections"},
    {"code": "TOPICALS", "name": "Creams and ointments"},
    {"code": "SURGICAL", "name": "Surgical supplies"},
    {"code": "OTC", "name": "Over the counter"}
  ],
  "reason_codes": [
    {"code": "NEAR-EXPIRY", "name": "Near-expiry return", "kind": "expiry", "account_role": "loss_expiry"},
    {"code": "RECALL", "name": "Product recall", "kind": "damage", "account_role": "loss_damage"}
  ]
}$json$),
('apparel', 'Apparel / Footwear', 'Size and colour variants, point of sale, credit.', 60, $json${
  "modules": ["quick_flows", "pos", "credit"],
  "item_defaults": {"features": ["variants"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block"},
  "categories": [
    {"code": "MEN", "name": "Men"},
    {"code": "WOMEN", "name": "Women"},
    {"code": "KIDS", "name": "Kids"},
    {"code": "FOOTWEAR", "name": "Footwear"},
    {"code": "ACCESSORIES", "name": "Accessories"}
  ],
  "reason_codes": [
    {"code": "SHOP-SOILED", "name": "Shop-soiled", "kind": "damage", "account_role": "loss_damage"}
  ]
}$json$),
('electronics', 'Electronics', 'Serial/IMEI capture and warranty terms.', 70, $json${
  "modules": ["quick_flows", "pos", "purchase_advanced", "credit"],
  "item_defaults": {"features": ["serial", "warranty"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block", "default_warranty_months": 12},
  "chart_of_accounts": {"accounts": [
    {"code": "2410", "name": "Warranty Provision", "type": "liability", "subtype": "other"},
    {"code": "6380", "name": "Warranty Repairs", "type": "expense", "subtype": "operating"}
  ]},
  "categories": [
    {"code": "MOBILES", "name": "Mobile phones"},
    {"code": "COMPUTERS", "name": "Computers and laptops"},
    {"code": "APPLIANCES", "name": "Home appliances"},
    {"code": "ACCESSORIES", "name": "Accessories"}
  ],
  "reason_codes": [
    {"code": "DOA", "name": "Dead on arrival", "kind": "damage", "account_role": "loss_damage"}
  ]
}$json$),
('manufacturing', 'Manufacturing (discrete)', 'Bills of materials, work orders, bins, HR and payroll.', 80, $json${
  "modules": ["quick_flows", "purchase_advanced", "sales_advanced", "wms", "assembly", "manufacturing", "hr", "payroll"],
  "item_defaults": {"features": ["lot", "bins", "multi_uom"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block"},
  "chart_of_accounts": {"accounts": [
    {"code": "6400", "name": "Factory Overheads", "type": "expense", "subtype": "operating"},
    {"code": "6410", "name": "Machine Maintenance", "type": "expense", "subtype": "operating"}
  ]},
  "categories": [
    {"code": "RAW", "name": "Raw materials"},
    {"code": "SEMI-FINISHED", "name": "Semi-finished goods"},
    {"code": "FINISHED", "name": "Finished goods"},
    {"code": "PACKING", "name": "Packing material"},
    {"code": "SPARES", "name": "Spare parts"}
  ],
  "reason_codes": [
    {"code": "SCRAP", "name": "Production scrap", "kind": "waste", "account_role": "loss_waste"},
    {"code": "QC-REJECT", "name": "Quality rejection", "kind": "damage", "account_role": "loss_damage"}
  ]
}$json$),
('process_manufacturing', 'Process manufacturing', 'Formulas with by-products, batches, dual units.', 90, $json${
  "modules": ["quick_flows", "purchase_advanced", "sales_advanced", "wms", "assembly", "manufacturing"],
  "item_defaults": {"features": ["lot", "expiry", "dual_unit", "recipe"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block", "joint_cost_allocation": "sales_value"},
  "chart_of_accounts": {"accounts": [
    {"code": "6400", "name": "Factory Overheads", "type": "expense", "subtype": "operating"}
  ]},
  "uoms": [
    {"code": "batch", "name": "Batch", "category": "count", "factor": "1", "precision": 0},
    {"code": "ton", "name": "Metric ton", "category": "weight", "factor": "1000", "precision": 3}
  ],
  "categories": [
    {"code": "RAW", "name": "Raw materials"},
    {"code": "INTERMEDIATES", "name": "Intermediates"},
    {"code": "FINISHED", "name": "Finished goods"},
    {"code": "BY-PRODUCTS", "name": "By-products"},
    {"code": "PACKING", "name": "Packing material"}
  ],
  "reason_codes": [
    {"code": "YIELD-LOSS", "name": "Yield loss", "kind": "waste", "account_role": "loss_waste"},
    {"code": "SPILLAGE", "name": "Spillage", "kind": "waste", "account_role": "loss_waste"}
  ]
}$json$),
('fmcg', 'FMCG', 'Distribution with cartons and packs, lots, expiry and trade promotions.', 100, $json${
  "modules": ["quick_flows", "purchase_advanced", "sales_advanced", "credit", "wms"],
  "item_defaults": {"features": ["multi_uom", "lot", "expiry"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block", "expiry_alert_days": [30, 60]},
  "chart_of_accounts": {"accounts": [
    {"code": "4130", "name": "Trade Discounts Allowed", "type": "income", "subtype": "revenue_contra"},
    {"code": "6250", "name": "Trade Promotions", "type": "expense", "subtype": "operating"}
  ]},
  "uoms": [
    {"code": "pack", "name": "Pack", "category": "pack", "factor": "1", "precision": 0},
    {"code": "case", "name": "Case", "category": "pack", "factor": "1", "precision": 0}
  ],
  "categories": [
    {"code": "BEVERAGES", "name": "Beverages"},
    {"code": "SNACKS", "name": "Snacks"},
    {"code": "PERSONAL-CARE", "name": "Personal care"},
    {"code": "HOME-CARE", "name": "Home care"}
  ],
  "reason_codes": [
    {"code": "TRANSIT-DAMAGE", "name": "Damaged in transit", "kind": "damage", "account_role": "loss_damage"}
  ]
}$json$),
('construction', 'Construction / Projects', 'Projects, site warehouses, daily-wage payroll, fixed assets.', 110, $json${
  "modules": ["quick_flows", "purchase_advanced", "projects", "hr", "payroll", "fixed_assets"],
  "item_defaults": {"features": ["multi_uom"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block"},
  "chart_of_accounts": {"accounts": [
    {"code": "6420", "name": "Site Expenses", "type": "expense", "subtype": "operating"},
    {"code": "6430", "name": "Equipment Hire", "type": "expense", "subtype": "operating"}
  ]},
  "uoms": [
    {"code": "m2", "name": "Square meter", "category": "area", "factor": "1", "precision": 2},
    {"code": "sqft", "name": "Square foot", "category": "area", "factor": "0.09290304", "precision": 2},
    {"code": "m3", "name": "Cubic meter", "category": "volume", "factor": "1000", "precision": 3},
    {"code": "ton", "name": "Metric ton", "category": "weight", "factor": "1000", "precision": 3}
  ],
  "categories": [
    {"code": "CEMENT", "name": "Cement and binders"},
    {"code": "STEEL", "name": "Steel"},
    {"code": "AGGREGATES", "name": "Sand and aggregates"},
    {"code": "BRICKS", "name": "Bricks and blocks"},
    {"code": "ELECTRICAL", "name": "Electrical"},
    {"code": "PLUMBING", "name": "Plumbing"}
  ],
  "reason_codes": [
    {"code": "SITE-WASTE", "name": "Site wastage", "kind": "waste", "account_role": "loss_waste"}
  ]
}$json$),
('services', 'Services company', 'Service items, projects, recurring invoices, HR and payroll.', 120, $json${
  "modules": ["quick_flows", "sales_advanced", "credit", "projects", "hr", "payroll"],
  "item_defaults": {"features": [], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block", "default_item_type": "service"},
  "chart_of_accounts": {"accounts": [
    {"code": "4100", "name": "Service Revenue"}
  ]},
  "uoms": [{"code": "visit", "name": "Visit", "category": "count", "factor": "1", "precision": 0}],
  "categories": [
    {"code": "SERVICES", "name": "Services"},
    {"code": "CONSUMABLES", "name": "Consumables"}
  ]
}$json$)
ON CONFLICT (code) DO UPDATE SET
  name = EXCLUDED.name, description = EXCLUDED.description, sort_order = EXCLUDED.sort_order,
  payload = EXCLUDED.payload, version = platform.industry_templates.version + 1, updated_at = now();
-- +goose StatementEnd

-- +goose Down
DELETE FROM platform.industry_templates WHERE code IN ('retail', 'wholesale', 'restaurant', 'bakery', 'pharmacy',
  'apparel', 'electronics', 'manufacturing', 'process_manufacturing', 'fmcg', 'construction', 'services');
GRANT INSERT, UPDATE, DELETE ON platform.industry_templates TO erp_app;
ALTER TABLE platform.industry_templates
  DROP COLUMN updated_at, DROP COLUMN version, DROP COLUMN active, DROP COLUMN sort_order, DROP COLUMN description;
