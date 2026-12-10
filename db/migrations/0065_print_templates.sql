-- +goose Up
-- Print templates (docs/14-templates-and-printing.md). A company may override any built-in
-- template; a branch may override the company's. Templates of doc_type 'partial' are fragments
-- included with {{> name}}.

CREATE TABLE core.print_templates (
    id          uuid PRIMARY KEY,
    tenant_id   uuid NOT NULL,
    company_id  uuid NOT NULL REFERENCES core.companies(id),
    branch_id   uuid REFERENCES core.branches(id),
    doc_type    text NOT NULL,
    name        text NOT NULL,
    paper       text NOT NULL CHECK (paper IN ('thermal58', 'thermal80', 'a4', 'letter', 'label')),
    html        text NOT NULL,
    css         text NOT NULL DEFAULT '',
    is_default  boolean NOT NULL DEFAULT false,
    locale      text NOT NULL DEFAULT 'en',
    rtl         boolean NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    created_by  uuid,
    updated_by  uuid,
    version     int NOT NULL DEFAULT 1,
    deleted_at  timestamptz,
    CHECK (length(html) <= 524288 AND length(css) <= 262144),
    CHECK (doc_type <> 'partial' OR NOT is_default)
);

-- One default per company / branch / document type / paper.
CREATE UNIQUE INDEX print_templates_default_key
    ON core.print_templates (company_id, coalesce(branch_id, '00000000-0000-0000-0000-000000000000'::uuid), doc_type, paper)
    WHERE is_default AND deleted_at IS NULL;

-- Names are unique within a company, branch and document type (partials are looked up by name).
CREATE UNIQUE INDEX print_templates_name_key
    ON core.print_templates (company_id, coalesce(branch_id, '00000000-0000-0000-0000-000000000000'::uuid), doc_type, paper, lower(name))
    WHERE deleted_at IS NULL;

CREATE INDEX print_templates_lookup_idx
    ON core.print_templates (company_id, doc_type, paper)
    WHERE deleted_at IS NULL;

SELECT core.enable_rls('core.print_templates');

-- Every save keeps the previous content, so a template can be rolled back.
CREATE TABLE core.print_template_versions (
    id           uuid PRIMARY KEY,
    tenant_id    uuid NOT NULL,
    company_id   uuid NOT NULL REFERENCES core.companies(id),
    template_id  uuid NOT NULL REFERENCES core.print_templates(id),
    version      int NOT NULL,
    name         text NOT NULL,
    html         text NOT NULL,
    css          text NOT NULL,
    locale       text NOT NULL,
    rtl          boolean NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    created_by   uuid,
    UNIQUE (template_id, version)
);

SELECT core.enable_rls('core.print_template_versions');

SELECT core.grant_app();

-- +goose Down
SELECT 1;
