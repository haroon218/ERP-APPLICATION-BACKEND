package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/core"
)

// templateMissingSQL lists what a company made from template $1 lacks ($2 tenant, $3 company): the
// template code, a module left off, an item default feature, or a unit, category, reason code or
// account the payload names. An empty array means the whole template was applied.
const templateMissingSQL = `
	WITH p AS (SELECT payload FROM platform.industry_templates WHERE code = $1::text),
	c AS (SELECT industry_template, settings FROM core.companies WHERE id = $3)
	SELECT coalesce(array_agg(m ORDER BY m), '{}') FROM (
		SELECT 'industry_template = ' || coalesce(c.industry_template, 'null') AS m FROM c WHERE c.industry_template IS DISTINCT FROM $1::text
		UNION ALL
		SELECT 'module ' || x FROM p CROSS JOIN c CROSS JOIN jsonb_array_elements_text(coalesce(p.payload->'modules', '[]')) x
		WHERE NOT coalesce((c.settings->'modules'->>x)::boolean, false)
		UNION ALL
		SELECT 'item default ' || x FROM p CROSS JOIN c CROSS JOIN jsonb_array_elements_text(coalesce(p.payload->'item_defaults'->'features', '[]')) x
		WHERE NOT coalesce(c.settings->'item_defaults'->'features', '[]') ? x
		UNION ALL
		SELECT 'uom ' || (x->>'code') FROM p CROSS JOIN jsonb_array_elements(coalesce(p.payload->'uoms', '[]')) x
		WHERE NOT EXISTS (SELECT 1 FROM inventory.uoms u WHERE u.tenant_id = $2 AND u.code = x->>'code')
		UNION ALL
		SELECT 'category ' || (x->>'code') FROM p CROSS JOIN jsonb_array_elements(coalesce(p.payload->'categories', '[]')) x
		WHERE NOT EXISTS (SELECT 1 FROM inventory.item_categories g WHERE g.company_id = $3 AND g.code = x->>'code')
		UNION ALL
		SELECT 'reason ' || (x->>'code') FROM p CROSS JOIN jsonb_array_elements(coalesce(p.payload->'reason_codes', '[]')) x
		WHERE NOT EXISTS (SELECT 1 FROM inventory.reason_codes r WHERE r.company_id = $3 AND r.code = x->>'code')
		UNION ALL
		SELECT 'account ' || (x->>'code') FROM p CROSS JOIN jsonb_array_elements(coalesce(p.payload->'chart_of_accounts'->'accounts', '[]')) x
		WHERE NOT EXISTS (SELECT 1 FROM acct.accounts a WHERE a.company_id = $3 AND a.code = x->>'code')
	) q`

// TestEveryIndustryTemplateLoads: each of the twelve industry templates (docs/22 §4, M2 acceptance
// "each industry template loads") provisions a tenant over HTTP, and everything its payload lists is
// there afterwards. The new company has no journal lines yet and its owner can log in.
func TestEveryIndustryTemplateLoads(t *testing.T) {
	a := newAPI(t)
	ctx := context.Background()
	rows, err := a.db.Owner.Query(ctx, `SELECT code FROM platform.industry_templates WHERE active ORDER BY sort_order`)
	if err != nil {
		t.Fatal(err)
	}
	codes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != 12 {
		t.Fatalf("industry templates: %v, want 12", codes)
	}
	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			slug := "tpl-" + strings.ReplaceAll(code, "_", "-") + "-" + uuid.NewString()[:6]
			email := "owner@" + slug + ".test"
			r := a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{
				"tenant_name": "Template " + code, "slug": slug, "owner_name": "Owner", "owner_email": email,
				"owner_password": password, "industry_template": code,
			}, map[string]string{"X-Platform-Token": platformToken})
			want(t, r, http.StatusCreated)
			var res core.ProvisionResult
			r.json(t, &res)

			var missing []string
			if err := a.db.Owner.QueryRow(ctx, templateMissingSQL, code, res.TenantID, res.CompanyID).Scan(&missing); err != nil {
				t.Fatal(err)
			}
			if len(missing) > 0 {
				t.Errorf("template %s not fully applied: %s", code, strings.Join(missing, "; "))
			}
			var lines int
			if err := a.db.Owner.QueryRow(ctx, `
				SELECT count(*) FROM acct.journal_lines WHERE company_id = $1`, res.CompanyID).Scan(&lines); err != nil {
				t.Fatal(err)
			}
			if lines != 0 {
				t.Errorf("a new company has %d journal lines", lines)
			}
			s := a.ownerSession(tenant{ProvisionResult: res, email: email})
			want(t, s.do(http.MethodGet, "/api/v1/auth/me", nil), http.StatusOK)
		})
	}
}
