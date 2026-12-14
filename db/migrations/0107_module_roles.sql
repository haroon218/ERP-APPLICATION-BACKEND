-- +goose Up
-- S3 (ADR-0046): "attach anything". A module switched on in any company, whatever its template, brings its job
-- roles: restaurant a waiter and kitchen staff, manufacturing production, quality control and a planner... The
-- role definitions (S1, migration 0105) lived only inside the template payloads; this table keeps one definition
-- per code with the modules that bring it. Templates keep their "roles" section (the template's own choice, also
-- roles that belong to no module, such as the pharmacist).
CREATE TABLE platform.job_roles (
  code       text PRIMARY KEY,
  body       jsonb NOT NULL,                -- {code, name, permissions, except}, as in a template's roles section
  modules    text[] NOT NULL DEFAULT '{}',  -- switching one of these on adds the role
  updated_at timestamptz NOT NULL DEFAULT now()
);
GRANT SELECT ON platform.job_roles TO erp_app;

INSERT INTO platform.job_roles (code, body)
SELECT DISTINCT ON (r->>'code') r->>'code', r
FROM platform.industry_templates t, jsonb_array_elements(t.payload->'roles') r
WHERE jsonb_typeof(t.payload->'roles') = 'array'
ORDER BY r->>'code', t.code
ON CONFLICT (code) DO NOTHING;

UPDATE platform.job_roles j SET modules = m.modules
FROM (VALUES
  ('supervisor', ARRAY['pos', 'restaurant']),
  ('waiter', ARRAY['restaurant']),
  ('kitchen', ARRAY['restaurant']),
  ('stock_clerk', ARRAY['wms']),
  ('purchaser', ARRAY['purchase_advanced']),
  ('sales_rep', ARRAY['sales_advanced']),
  ('dispatcher', ARRAY['wms']),
  ('production', ARRAY['manufacturing']),
  ('qc', ARRAY['manufacturing']),
  ('planner', ARRAY['manufacturing']),
  ('project_manager', ARRAY['projects'])
) AS m(code, modules)
WHERE j.code = m.code;

SELECT core.grant_app();

-- +goose Down
DROP TABLE platform.job_roles;
