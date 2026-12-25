-- +goose Up
-- More business types (ADR-0057). A type is still only data: it starts from an existing template (its job roles and
-- whatever it does not set itself) and says which modules, units, categories and item features fit.
--   family      the type whose trade-specific screens and reports this one shares (hardware behaves like a shop)
--   group_code  the heading the operator finds it under: shops, food, trade, making, services
ALTER TABLE platform.industry_templates
  ADD COLUMN family text NOT NULL DEFAULT '',
  ADD COLUMN group_code text NOT NULL DEFAULT 'services';

UPDATE platform.industry_templates SET family = code, group_code = CASE
  WHEN code IN ('retail', 'pharmacy', 'apparel', 'electronics') THEN 'shops'
  WHEN code IN ('restaurant', 'bakery') THEN 'food'
  WHEN code IN ('wholesale', 'fmcg') THEN 'trade'
  WHEN code IN ('manufacturing', 'process_manufacturing') THEN 'making'
  ELSE 'services' END;

-- What the super admin lets a company use. Its own admin switches modules on and off inside this list only. NULL: the
-- account's plan decides (or, without a plan, nothing was ever chosen and every module is open). Companies without a
-- plan keep exactly what they have on today.
ALTER TABLE core.companies ADD COLUMN allowed_modules text[];
UPDATE core.companies c SET allowed_modules = ARRAY(SELECT m.key FROM jsonb_each(c.settings->'modules') m WHERE m.value = 'true'::jsonb)
FROM platform.tenants t
WHERE t.id = c.tenant_id AND t.plan_id IS NULL AND jsonb_typeof(c.settings->'modules') = 'object';

-- +goose StatementBegin
INSERT INTO platform.industry_templates (code, name, description, sort_order, family, group_code, payload)
SELECT v.code, v.name, v.description, v.sort_order, v.family, v.group_code, b.payload || v.payload
FROM (VALUES
('hardware', 'Hardware & building materials', 'Counter sales and orders on credit; sold by piece, length, area and weight.', 71, 'electronics', 'retail', 'shops', $json${
  "modules": ["quick_flows", "pos", "purchase_advanced", "sales_advanced", "credit"],
  "item_defaults": {"features": ["multi_uom"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block"},
  "chart_of_accounts": null,
  "uoms": [
    {"code": "sqft", "name": "Square foot", "category": "area", "factor": "0.09290304", "precision": 2},
    {"code": "ton", "name": "Metric ton", "category": "weight", "factor": "1000", "precision": 3}
  ],
  "categories": [
    {"code": "PAINT", "name": "Paint"}, {"code": "PLUMBING", "name": "Plumbing"}, {"code": "ELECTRICAL", "name": "Electrical"},
    {"code": "TOOLS", "name": "Tools"}, {"code": "CEMENT-STEEL", "name": "Cement and steel"}, {"code": "SANITARY", "name": "Sanitary ware"}
  ],
  "reason_codes": [{"code": "BREAKAGE", "name": "Breakage", "kind": "damage", "account_role": "loss_damage"}]
}$json$::jsonb),
('auto_workshop', 'Auto parts & workshop', 'Parts and labour on one bill, estimates, warranty and customer credit.', 72, 'electronics', 'electronics', 'shops', $json${
  "modules": ["quick_flows", "pos", "purchase_advanced", "sales_advanced", "credit", "hr", "payroll"],
  "item_defaults": {"features": ["multi_uom", "warranty"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block", "default_warranty_months": 6},
  "uoms": [{"code": "job", "name": "Job", "category": "count", "factor": "1", "precision": 0}],
  "categories": [
    {"code": "ENGINE", "name": "Engine parts"}, {"code": "BRAKES", "name": "Brakes and suspension"}, {"code": "OILS", "name": "Oils and filters"},
    {"code": "TYRES", "name": "Tyres and batteries"}, {"code": "BODY", "name": "Body and accessories"}, {"code": "LABOUR", "name": "Labour"}
  ]
}$json$::jsonb),
('furniture', 'Furniture & home', 'Showroom sales, made-to-order pieces, deliveries and instalments.', 73, 'electronics', 'retail', 'shops', $json${
  "modules": ["quick_flows", "pos", "purchase_advanced", "sales_advanced", "credit", "assembly"],
  "item_defaults": {"features": ["variants", "warranty"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block", "default_warranty_months": 12},
  "categories": [
    {"code": "LIVING", "name": "Living room"}, {"code": "BEDROOM", "name": "Bedroom"}, {"code": "DINING", "name": "Dining"},
    {"code": "OFFICE", "name": "Office"}, {"code": "DECOR", "name": "Decor"}, {"code": "MATERIAL", "name": "Wood and material"}
  ],
  "reason_codes": [{"code": "SCRATCHED", "name": "Scratched or broken", "kind": "damage", "account_role": "loss_damage"}]
}$json$::jsonb),
('beauty', 'Cosmetics & beauty shop', 'Shades and sizes, expiry dates and point of sale.', 74, 'apparel', 'retail', 'shops', $json${
  "modules": ["quick_flows", "pos", "credit"],
  "item_defaults": {"features": ["variants", "expiry"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block", "expiry_alert_days": [60, 90]},
  "categories": [
    {"code": "MAKEUP", "name": "Make-up"}, {"code": "SKINCARE", "name": "Skin care"}, {"code": "HAIRCARE", "name": "Hair care"},
    {"code": "FRAGRANCE", "name": "Fragrance"}, {"code": "TOOLS", "name": "Tools and accessories"}
  ],
  "reason_codes": [{"code": "TESTER", "name": "Used as tester", "kind": "sample", "account_role": "loss_shrinkage"}]
}$json$::jsonb),
('books', 'Books, stationery & toys', 'Barcode counter sales, school orders and credit.', 75, 'electronics', 'retail', 'shops', $json${
  "modules": ["quick_flows", "pos", "purchase_advanced", "credit"],
  "item_defaults": {"features": ["multi_uom"], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block"},
  "chart_of_accounts": null,
  "categories": [
    {"code": "BOOKS", "name": "Books"}, {"code": "SCHOOL", "name": "School supplies"}, {"code": "OFFICE", "name": "Office supplies"},
    {"code": "TOYS", "name": "Toys and games"}, {"code": "GIFTS", "name": "Gifts"}
  ],
  "reason_codes": [{"code": "SHOP-SOILED", "name": "Shop-soiled", "kind": "damage", "account_role": "loss_damage"}]
}$json$::jsonb),
('agri', 'Fertiliser, seed & farm supplies', 'Batches and expiry, sales on credit until harvest.', 76, 'electronics', 'retail', 'shops', $json${
  "modules": ["quick_flows", "pos", "purchase_advanced", "sales_advanced", "credit"],
  "item_defaults": {"features": ["multi_uom", "lot", "expiry"], "mandatory": []},
  "settings": {"valuation_method": "fefo", "negative_stock": "block", "expiry_alert_days": [60, 90]},
  "chart_of_accounts": null,
  "categories": [
    {"code": "FERTILISER", "name": "Fertiliser"}, {"code": "SEED", "name": "Seed"}, {"code": "PESTICIDE", "name": "Pesticide"},
    {"code": "FEED", "name": "Animal feed"}, {"code": "EQUIPMENT", "name": "Equipment"}
  ],
  "reason_codes": [{"code": "BAG-TORN", "name": "Torn or wet bag", "kind": "damage", "account_role": "loss_damage"}]
}$json$::jsonb),
('salon', 'Salon, spa & beauty services', 'Services and products on one bill, staff, attendance and pay.', 111, 'apparel', 'retail', 'services', $json${
  "modules": ["quick_flows", "pos", "credit", "hr", "payroll"],
  "item_defaults": {"features": [], "mandatory": []},
  "settings": {"valuation_method": "wavg", "negative_stock": "block", "default_item_type": "service"},
  "chart_of_accounts": {"accounts": [{"code": "4100", "name": "Service and Product Revenue"}]},
  "uoms": [{"code": "visit", "name": "Visit", "category": "count", "factor": "1", "precision": 0}],
  "categories": [
    {"code": "HAIR", "name": "Hair"}, {"code": "SKIN", "name": "Skin and facial"}, {"code": "NAILS", "name": "Nails"},
    {"code": "MASSAGE", "name": "Massage"}, {"code": "RETAIL", "name": "Products for sale"}, {"code": "SUPPLIES", "name": "Supplies used"}
  ],
  "reason_codes": [{"code": "USED", "name": "Used in service", "kind": "sample", "account_role": "loss_shrinkage"}]
}$json$::jsonb),
('fresh_food', 'Meat, dairy, fruit & vegetables', 'Sold by weight with scale barcodes, short shelf life and daily waste.', 41, 'retail', 'retail', 'food', $json${
  "modules": ["quick_flows", "pos", "credit"],
  "item_defaults": {"features": ["scale_barcode", "multi_uom", "expiry"], "mandatory": []},
  "settings": {"valuation_method": "fefo", "negative_stock": "warn", "expiry_alert_days": [1, 2, 3]},
  "categories": [
    {"code": "MEAT", "name": "Meat"}, {"code": "POULTRY", "name": "Poultry"}, {"code": "FISH", "name": "Fish"},
    {"code": "DAIRY", "name": "Dairy"}, {"code": "FRUIT", "name": "Fruit"}, {"code": "VEGETABLES", "name": "Vegetables"}
  ],
  "reason_codes": [
    {"code": "SPOILED", "name": "Spoiled", "kind": "waste", "account_role": "loss_waste"},
    {"code": "TRIMMING", "name": "Trimming and drying loss", "kind": "waste", "account_role": "loss_waste"}
  ]
}$json$::jsonb),
('pharma_distribution', 'Medicine distribution', 'Batch and expiry on everything, routes, credit and a bin warehouse.', 101, 'fmcg', 'fmcg', 'trade', $json${
  "modules": ["quick_flows", "purchase_advanced", "sales_advanced", "credit", "wms"],
  "item_defaults": {"features": ["multi_uom", "lot", "expiry"], "mandatory": ["lot", "expiry"]},
  "settings": {"valuation_method": "fefo", "negative_stock": "block", "expiry_alert_days": [90, 180]},
  "chart_of_accounts": {"accounts": [
    {"code": "4130", "name": "Trade Discounts Allowed", "type": "income", "subtype": "revenue_contra"},
    {"code": "6370", "name": "Drug Licence and Regulatory Fees", "type": "expense", "subtype": "operating"}
  ]},
  "categories": [
    {"code": "TABLETS", "name": "Tablets and capsules"}, {"code": "SYRUPS", "name": "Syrups and suspensions"},
    {"code": "INJECTIONS", "name": "Injections"}, {"code": "SURGICAL", "name": "Surgical supplies"}
  ],
  "reason_codes": [
    {"code": "NEAR-EXPIRY", "name": "Near-expiry return", "kind": "expiry", "account_role": "loss_expiry"},
    {"code": "RECALL", "name": "Product recall", "kind": "damage", "account_role": "loss_damage"}
  ]
}$json$::jsonb),
('import_trading', 'Import & trading', 'Freight and duty added to the cost of goods, orders and credit.', 102, 'wholesale', 'wholesale', 'trade', $json${
  "modules": ["quick_flows", "purchase_advanced", "sales_advanced", "credit"],
  "item_defaults": {"features": ["multi_uom", "landed_cost"], "mandatory": []},
  "chart_of_accounts": {"accounts": [{"code": "6440", "name": "Clearing and Port Charges", "type": "expense", "subtype": "operating"}]}
}$json$::jsonb),
('garments', 'Garment & textile factory', 'Sizes and colours, recipes, work orders, piece work and payroll.', 91, 'manufacturing', 'manufacturing', 'making', $json${
  "modules": ["quick_flows", "purchase_advanced", "sales_advanced", "wms", "assembly", "manufacturing", "hr", "payroll"],
  "item_defaults": {"features": ["variants", "multi_uom"], "mandatory": []},
  "categories": [
    {"code": "FABRIC", "name": "Fabric"}, {"code": "TRIMS", "name": "Threads and trims"}, {"code": "WIP", "name": "Cut and stitched pieces"},
    {"code": "FINISHED", "name": "Finished garments"}, {"code": "PACKING", "name": "Packing material"}
  ],
  "reason_codes": [
    {"code": "CUT-WASTE", "name": "Cutting waste", "kind": "waste", "account_role": "loss_waste"},
    {"code": "QC-REJECT", "name": "Quality rejection", "kind": "damage", "account_role": "loss_damage"}
  ]
}$json$::jsonb),
('printing', 'Printing & packaging', 'Quotations, job orders with paper and ink, deliveries and credit.', 92, 'manufacturing', 'manufacturing', 'making', $json${
  "modules": ["quick_flows", "purchase_advanced", "sales_advanced", "credit", "assembly", "manufacturing"],
  "item_defaults": {"features": ["multi_uom"], "mandatory": []},
  "uoms": [
    {"code": "sheet", "name": "Sheet", "category": "count", "factor": "1", "precision": 0},
    {"code": "ream", "name": "Ream (500 sheets)", "category": "count", "factor": "500", "precision": 0}
  ],
  "categories": [
    {"code": "PAPER", "name": "Paper and board"}, {"code": "INK", "name": "Ink and plates"}, {"code": "PRINTED", "name": "Printed products"},
    {"code": "PACKAGING", "name": "Boxes and packaging"}
  ],
  "reason_codes": [{"code": "MISPRINT", "name": "Misprint", "kind": "waste", "account_role": "loss_waste"}]
}$json$::jsonb),
('office', 'Office, trust or association', 'Accounts, expenses, people and payroll, without stock or orders.', 121, 'services', 'office', 'services', $json${
  "modules": ["quick_flows", "hr", "payroll"],
  "item_defaults": {"features": [], "mandatory": []},
  "chart_of_accounts": null,
  "categories": [{"code": "SERVICES", "name": "Services"}],
  "roles": []
}$json$::jsonb)
) AS v(code, name, description, sort_order, base, family, group_code, payload)
JOIN platform.industry_templates b ON b.code = v.base
ON CONFLICT (code) DO NOTHING;
-- +goose StatementEnd

-- +goose Down
UPDATE platform.industry_templates SET active = false WHERE code IN ('hardware', 'auto_workshop', 'furniture', 'beauty', 'books',
  'agri', 'salon', 'fresh_food', 'pharma_distribution', 'import_trading', 'garments', 'printing', 'office');
DELETE FROM platform.industry_templates t WHERE NOT active AND code IN ('hardware', 'auto_workshop', 'furniture', 'beauty', 'books',
  'agri', 'salon', 'fresh_food', 'pharma_distribution', 'import_trading', 'garments', 'printing', 'office')
  AND NOT EXISTS (SELECT 1 FROM core.companies c WHERE c.industry_template = t.code);
ALTER TABLE core.companies DROP COLUMN allowed_modules;
ALTER TABLE platform.industry_templates DROP COLUMN group_code, DROP COLUMN family;
