-- +goose Up
-- Saved views of reports (docs/13-reports-catalog.md §1.5, docs/04 core.saved_views): a user saves
-- a report's filters, visible columns, grouping and sort under a name. A view is private to its
-- owner or shared with everyone in the company who may run the report. screen is 'report:' || id,
-- so list screens can use the same table later.
CREATE TABLE core.saved_views (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  owner_id uuid NOT NULL REFERENCES core.users(id),
  screen text NOT NULL,
  name text NOT NULL,
  config jsonb NOT NULL DEFAULT '{}',
  is_shared boolean NOT NULL DEFAULT false,
  is_default boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1
);
-- One name per owner and screen; one default per owner and screen.
CREATE UNIQUE INDEX saved_views_name_ux ON core.saved_views (tenant_id, company_id, owner_id, screen, lower(name));
CREATE UNIQUE INDEX saved_views_default_ux ON core.saved_views (tenant_id, company_id, owner_id, screen) WHERE is_default;
-- Keyset lists by name: the caller's own views and the shared views of a screen.
CREATE INDEX saved_views_list_ix ON core.saved_views (tenant_id, company_id, screen, name, id);
CREATE INDEX saved_views_owner_ix ON core.saved_views (tenant_id, company_id, owner_id, name, id);
SELECT core.enable_rls('core.saved_views');

-- A schedule may run a saved view (the column was reserved in 0060).
ALTER TABLE core.report_schedules ADD CONSTRAINT report_schedules_saved_view_fk FOREIGN KEY (saved_view_id) REFERENCES core.saved_views(id) ON DELETE SET NULL;

SELECT core.grant_app();

-- +goose Down
ALTER TABLE core.report_schedules DROP CONSTRAINT IF EXISTS report_schedules_saved_view_fk;
DROP TABLE IF EXISTS core.saved_views;
