package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Industry templates (docs/03 §5.1, docs/22 §4): a row of platform.industry_templates whose payload
// preloads a new company. Applying it is one idempotent function per section, run inside the
// company-creation transaction after the module seeders, so a template adds to and adjusts the
// defaults instead of replacing them.
//
// Core applies the company-level sections itself:
//
//	"modules":       ["pos", "credit"]                      -> settings.modules (every known key, on or off)
//	"item_defaults": {"features": [...], "mandatory": [...]} -> settings.item_defaults
//	"settings":      {"valuation_method": "fefo", ...}       -> merged into settings
//
// Modules register the sections they own with RegisterTemplateSection ("chart_of_accounts" in acct;
// "uoms", "categories", "reason_codes" in inventory). A section nobody registered is skipped and
// listed in the audit entry, so a template can carry data for modules that come later.

// TemplateApplier applies one section of an industry template to a new company. It runs with RLS
// set to the tenant and the company as the active company. It must be idempotent.
type TemplateApplier func(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, section json.RawMessage) error

type namedApplier struct {
	section string
	fn      TemplateApplier
}

var (
	templateMu       sync.RWMutex
	templateSections []namedApplier
)

// Core-owned sections; they cannot be registered by a module.
var coreSections = map[string]bool{"modules": true, "item_defaults": true, "settings": true}

// RegisterTemplateSection sets the applier of a template section. Sections are applied in
// registration order. Registering a section twice replaces the earlier applier.
func RegisterTemplateSection(section string, fn TemplateApplier) {
	if coreSections[section] {
		panic("core: template section " + section + " is applied by core")
	}
	templateMu.Lock()
	defer templateMu.Unlock()
	for i := range templateSections {
		if templateSections[i].section == section {
			templateSections[i].fn = fn
			return
		}
	}
	templateSections = append(templateSections, namedApplier{section, fn})
}

// ModuleKeys are the switches in core.companies.settings.modules (docs/22 §4). quick_flows is always on.
var ModuleKeys = []string{"quick_flows", "purchase_advanced", "sales_advanced", "pos", "restaurant", "wms", "assembly",
	"manufacturing", "credit", "hr", "payroll", "projects", "fixed_assets", "multi_currency"}

// ItemFeatureKeys are the per-item feature switches a template can preset (docs/22 §4).
var ItemFeatureKeys = []string{"multi_uom", "lot", "expiry", "serial", "variants", "dual_unit", "recipe", "bins",
	"scale_barcode", "warranty", "landed_cost"}

func keySet(keys []string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

var (
	moduleKeySet      = keySet(ModuleKeys)
	itemFeatureKeySet = keySet(ItemFeatureKeys)
)

// IndustryTemplate describes a template for pickers.
type IndustryTemplate struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Group is the heading the operator finds the type under: shops, food, trade, making or services.
	Group string `json:"group"`
	// Family is the template whose trade-specific screens and reports this one shares.
	Family       string   `json:"family"`
	Modules      []string `json:"modules"`
	ItemFeatures []string `json:"item_features"`
}

// industryTemplate is a loaded template.
type industryTemplate struct {
	code     string
	sections map[string]json.RawMessage
}

func unknownTemplate(code string) error {
	e := apperr.Validation("unknown_industry_template", "There is no industry template %q.", code)
	e.Fields = map[string]string{"industry_template": "unknown template"}
	return e
}

// loadIndustryTemplate reads a template by code. An empty code means no template (nil, nil).
func loadIndustryTemplate(ctx context.Context, tx pgx.Tx, code string) (*industryTemplate, error) {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return nil, nil
	}
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT payload FROM platform.industry_templates WHERE code = $1 AND active`, code).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, unknownTemplate(code)
	}
	if err != nil {
		return nil, err
	}
	t := &industryTemplate{code: code}
	if err := json.Unmarshal(raw, &t.sections); err != nil {
		return nil, fmt.Errorf("industry template %q: payload is not a JSON object: %w", code, err)
	}
	return t, nil
}

// companySettingsPatch builds the settings the template contributes: modules, item defaults and
// plain settings. Unknown module or feature keys are errors (a typo would silently switch nothing).
func (t *industryTemplate) companySettingsPatch() (map[string]any, error) {
	patch := map[string]any{}
	if raw, ok := t.sections["settings"]; ok {
		if err := json.Unmarshal(raw, &patch); err != nil {
			return nil, fmt.Errorf("industry template %q: settings: %w", t.code, err)
		}
		delete(patch, "modules")
		delete(patch, "item_defaults")
	}
	if raw, ok := t.sections["modules"]; ok {
		var on []string
		if err := json.Unmarshal(raw, &on); err != nil {
			return nil, fmt.Errorf("industry template %q: modules must be a list of module keys: %w", t.code, err)
		}
		mods := make(map[string]bool, len(ModuleKeys))
		for _, k := range ModuleKeys {
			mods[k] = false
		}
		for _, k := range on {
			if !moduleKeySet[k] {
				return nil, fmt.Errorf("industry template %q: unknown module %q", t.code, k)
			}
			mods[k] = true
		}
		mods["quick_flows"] = true
		patch["modules"] = mods
	}
	if raw, ok := t.sections["item_defaults"]; ok {
		var d struct {
			Features  []string `json:"features"`
			Mandatory []string `json:"mandatory"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			return nil, fmt.Errorf("industry template %q: item_defaults: %w", t.code, err)
		}
		for _, list := range [][]string{d.Features, d.Mandatory} {
			for _, k := range list {
				if !itemFeatureKeySet[k] {
					return nil, fmt.Errorf("industry template %q: unknown item feature %q", t.code, k)
				}
			}
		}
		if d.Features == nil {
			d.Features = []string{}
		}
		if d.Mandatory == nil {
			d.Mandatory = []string{}
		}
		patch["item_defaults"] = map[string]any{"features": d.Features, "mandatory": d.Mandatory}
	}
	return patch, nil
}

// applyIndustryTemplate applies a loaded template to a new company. Company settings given in the
// request win over the template's.
func applyIndustryTemplate(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, t *industryTemplate) error {
	if t == nil {
		return nil
	}
	applied, skipped := []string{}, []string{}
	patch, err := t.companySettingsPatch()
	if err != nil {
		return err
	}
	if len(patch) > 0 {
		b, err := json.Marshal(patch)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.companies SET settings = $2::jsonb || settings WHERE id = $1`, companyID, b); err != nil {
			return err
		}
		for _, s := range []string{"modules", "item_defaults", "settings"} {
			if _, ok := t.sections[s]; ok {
				applied = append(applied, s)
			}
		}
	}

	templateMu.RLock()
	list := append([]namedApplier(nil), templateSections...)
	templateMu.RUnlock()
	known := map[string]bool{}
	for _, a := range list {
		known[a.section] = true
		raw, ok := t.sections[a.section]
		if !ok || string(raw) == "null" {
			continue
		}
		if err := a.fn(ctx, tx, tenantID, companyID, raw); err != nil {
			return fmt.Errorf("industry template %q: section %s: %w", t.code, a.section, err)
		}
		applied = append(applied, a.section)
	}
	for s := range t.sections {
		if !known[s] && !coreSections[s] {
			skipped = append(skipped, s)
		}
	}
	sort.Strings(skipped)
	return audit.Write(ctx, tx, "core.company", companyID, audit.ActionUpdate, nil, map[string]any{
		"industry_template": t.code, "sections_applied": applied, "sections_skipped": skipped,
	})
}

const industryTemplateList = `
	SELECT code, name, description, group_code, family,
	       coalesce(payload->'modules', '[]'::jsonb), coalesce(payload->'item_defaults'->'features', '[]'::jsonb)
	FROM platform.industry_templates WHERE active ORDER BY sort_order, code`

func scanIndustryTemplates(rows pgx.Rows) ([]IndustryTemplate, error) {
	defer rows.Close()
	out := []IndustryTemplate{}
	for rows.Next() {
		var t IndustryTemplate
		var mods, feats []byte
		if err := rows.Scan(&t.Code, &t.Name, &t.Description, &t.Group, &t.Family, &mods, &feats); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(mods, &t.Modules)
		_ = json.Unmarshal(feats, &t.ItemFeatures)
		if t.Modules == nil {
			t.Modules = []string{}
		}
		if t.ItemFeatures == nil {
			t.ItemFeatures = []string{}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListIndustryTemplates returns the active templates, in display order.
func (s *Service) ListIndustryTemplates(ctx context.Context) ([]IndustryTemplate, error) {
	var out []IndustryTemplate
	if _, ok := tenancy.From(ctx); ok {
		err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, industryTemplateList)
			if err != nil {
				return err
			}
			out, err = scanIndustryTemplates(rows)
			return err
		})
		return out, err
	}
	// Platform callers have no tenant. platform.industry_templates is not a tenant table.
	rows, err := s.Pool.Query(ctx, industryTemplateList)
	if err != nil {
		return nil, err
	}
	return scanIndustryTemplates(rows)
}

func (h *HTTP) listIndustryTemplates(w http.ResponseWriter, r *http.Request) {
	items, err := h.Svc.ListIndustryTemplates(r.Context())
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items})
}
