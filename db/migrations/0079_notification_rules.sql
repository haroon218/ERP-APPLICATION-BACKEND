-- +goose Up
-- Notification rules (docs/04 core.notification_rules, docs/05 §4): when an outbox event of a type
-- arrives and its payload matches the condition, the rule notifies its recipients (users, the users
-- of roles, extra e-mail addresses) in the app and/or by e-mail. Rules belong to a company.
CREATE TABLE core.notification_rules (
  id uuid PRIMARY KEY,
  tenant_id uuid NOT NULL,
  company_id uuid NOT NULL REFERENCES core.companies(id),
  name text NOT NULL,
  event_type text NOT NULL,
  condition jsonb NOT NULL DEFAULT '[]',   -- [{"field": "warning.after", "op": "lt", "value": "-10"}], all must match
  recipients jsonb NOT NULL DEFAULT '{}',  -- {"user_ids": [], "role_codes": [], "emails": []}
  channels text[] NOT NULL DEFAULT '{in_app}' CHECK (channels <@ ARRAY['in_app','email']::text[] AND cardinality(channels) > 0),
  title text NOT NULL DEFAULT '',          -- template; empty uses the event type's default
  body text NOT NULL DEFAULT '',
  is_active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  created_by uuid,
  updated_at timestamptz NOT NULL DEFAULT now(),
  updated_by uuid,
  version int NOT NULL DEFAULT 1
);
CREATE UNIQUE INDEX notification_rules_name_ux ON core.notification_rules (tenant_id, company_id, lower(name));
CREATE INDEX notification_rules_event_ix ON core.notification_rules (tenant_id, event_type, company_id) WHERE is_active;
CREATE INDEX notification_rules_list_ix ON core.notification_rules (tenant_id, company_id, name, id);
SELECT core.enable_rls('core.notification_rules');

-- Events are delivered at least once: a rule records each event it handled here, in the same
-- transaction as the notifications it wrote, so a redelivered event notifies nobody twice.
CREATE TABLE core.notification_events (
  tenant_id uuid NOT NULL,
  event_id uuid NOT NULL,
  rule_id uuid NOT NULL,
  matched boolean NOT NULL,
  recipients int NOT NULL DEFAULT 0,
  processed_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, event_id, rule_id)
);
SELECT core.enable_rls('core.notification_events');

-- In-app inbox. Rows with a user_id are personal; rows without one (written by jobs such as the
-- reorder suggestions) are for everyone in the company, and each user's read mark is kept in
-- core.notification_reads.
ALTER TABLE core.notifications ADD COLUMN rule_id uuid, ADD COLUMN event_id uuid;
CREATE INDEX notifications_user_ix ON core.notifications (tenant_id, user_id, created_at DESC, id DESC) WHERE user_id IS NOT NULL;
CREATE INDEX notifications_company_ix ON core.notifications (tenant_id, company_id, created_at DESC, id DESC) WHERE user_id IS NULL;

CREATE TABLE core.notification_reads (
  tenant_id uuid NOT NULL,
  notification_id uuid NOT NULL REFERENCES core.notifications(id) ON DELETE CASCADE,
  user_id uuid NOT NULL REFERENCES core.users(id),
  read_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, notification_id, user_id)
);
SELECT core.enable_rls('core.notification_reads');

SELECT core.grant_app();

-- +goose Down
DROP TABLE IF EXISTS core.notification_reads;
DROP INDEX IF EXISTS core.notifications_company_ix;
DROP INDEX IF EXISTS core.notifications_user_ix;
ALTER TABLE core.notifications DROP COLUMN IF EXISTS event_id, DROP COLUMN IF EXISTS rule_id;
DROP TABLE IF EXISTS core.notification_events;
DROP TABLE IF EXISTS core.notification_rules;
