-- +goose Up
-- Companies are added by the platform operator only (ADR-0032). No tenant role holds
-- core.company.create any more: the owner wildcard leaves it out, role editing refuses it, and the
-- rows that custom roles were given before are removed here. (Authorization ignores such a row
-- anyway; this keeps the role editor honest.)
DELETE FROM core.role_permissions WHERE permission = 'core.company.create';

-- +goose Down
-- The removed grants are not restored: a tenant role must not create companies.
SELECT 1;
