package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/ids"
)

// Industry template sections owned by inventory (docs/03 §5.1). They run after SeedCompany and are
// registered with core.RegisterTemplateSection at start-up. Each is idempotent: existing units,
// categories and reason codes are left as they are.

func decodeSection(section json.RawMessage, name string, dst any) error {
	d := json.NewDecoder(bytes.NewReader(section))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// uomTemplate is one entry of the "uoms" section:
//
//	[{"code": "strip", "name": "Strip", "category": "pack", "factor": "1", "precision": 0}]
//
// Units are tenant-wide (inventory.uoms has no company), like the defaults.
type uomTemplate struct {
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Category  string      `json:"category"`
	Factor    json.Number `json:"factor"`
	Precision int         `json:"precision"`
}

// ApplyUomTemplate adds the template's units of measure.
func ApplyUomTemplate(ctx context.Context, tx pgx.Tx, tenantID, _ uuid.UUID, section json.RawMessage) error {
	var list []uomTemplate
	if err := decodeSection(section, "uoms", &list); err != nil {
		return err
	}
	cats := map[string]uuid.UUID{}
	for _, u := range list {
		code, cat := strings.ToLower(strings.TrimSpace(u.Code)), strings.ToLower(strings.TrimSpace(u.Category))
		name := strings.TrimSpace(u.Name)
		if code == "" || name == "" || cat == "" {
			return fmt.Errorf("uoms: every unit needs a code, a name and a category")
		}
		factor := "1"
		if u.Factor != "" {
			factor = u.Factor.String()
		}
		f, err := decimal.NewFromString(factor)
		if err != nil || !f.IsPositive() {
			return fmt.Errorf("uoms: unit %s: factor must be a positive number", code)
		}
		if u.Precision < 0 || u.Precision > 6 {
			return fmt.Errorf("uoms: unit %s: precision must be 0–6", code)
		}
		catID, ok := cats[cat]
		if !ok {
			if err := tx.QueryRow(ctx, `
				INSERT INTO inventory.uom_categories (id, tenant_id, code, name) VALUES ($1, $2, $3, initcap($3))
				ON CONFLICT (tenant_id, code) DO UPDATE SET name = inventory.uom_categories.name RETURNING id`,
				ids.New(), tenantID, cat).Scan(&catID); err != nil {
				return err
			}
			cats[cat] = catID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.uoms (id, tenant_id, category_id, code, name, factor_to_ref, precision)
			VALUES ($1, $2, $3, $4, $5, $6::numeric, $7) ON CONFLICT (tenant_id, code) DO NOTHING`,
			ids.New(), tenantID, catID, code, name, f.String(), u.Precision); err != nil {
			return err
		}
	}
	return nil
}

// categoryTemplate is one entry of the "categories" section:
//
//	[{"code": "MEDICINES", "name": "Medicines", "parent": "", "valuation_method": "fefo", "attributes": []}]
//
// A parent must come earlier in the list or already exist.
type categoryTemplate struct {
	Code       string          `json:"code"`
	Name       string          `json:"name"`
	Parent     string          `json:"parent"`
	Valuation  string          `json:"valuation_method"`
	Attributes json.RawMessage `json:"attributes"`
}

// ApplyCategoryTemplate adds the template's item categories to the company.
func ApplyCategoryTemplate(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, section json.RawMessage) error {
	var list []categoryTemplate
	if err := decodeSection(section, "categories", &list); err != nil {
		return err
	}
	for _, c := range list {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			return fmt.Errorf("categories: every category needs a name")
		}
		code := categoryCode(c.Code, name)
		if c.Valuation != "" && !validValuation(c.Valuation) {
			return fmt.Errorf("categories: %s: unknown valuation method %q", code, c.Valuation)
		}
		attrs := []byte(c.Attributes)
		if len(attrs) == 0 || string(attrs) == "null" {
			attrs = []byte("[]")
		}
		var probe []json.RawMessage
		if json.Unmarshal(attrs, &probe) != nil {
			return fmt.Errorf("categories: %s: attributes must be a list", code)
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.item_categories
			WHERE company_id = $1 AND code = $2 AND deleted_at IS NULL)`, companyID, code).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		var parentID *uuid.UUID
		path := "/"
		if c.Parent != "" {
			pcode := categoryCode(c.Parent, c.Parent)
			var pid uuid.UUID
			var ppath string
			err := tx.QueryRow(ctx, `SELECT id, path FROM inventory.item_categories
				WHERE company_id = $1 AND code = $2 AND deleted_at IS NULL`, companyID, pcode).Scan(&pid, &ppath)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("categories: %s: parent %s must come first", code, pcode)
			}
			if err != nil {
				return err
			}
			parentID, path = &pid, ppath
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.item_categories (id, tenant_id, company_id, parent_id, path, code, name, valuation_method, attributes)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			ids.New(), tenantID, companyID, parentID, path+code+"/", code, name, nullStr(c.Valuation), attrs); err != nil {
			return err
		}
	}
	return nil
}

// reasonTemplate is one entry of the "reason_codes" section:
//
//	[{"code": "NEAR-EXPIRY", "name": "Near-expiry return", "kind": "expiry", "account_role": "loss_expiry"}]
type reasonTemplate struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	AccountRole string `json:"account_role"`
}

var reasonKinds = map[string]bool{"damage": true, "theft": true, "expiry": true, "found": true, "correction": true, "waste": true, "sample": true}

// ApplyReasonCodeTemplate adds the template's stock adjustment reasons to the company. The account
// role must be one the chart maps (see acct roles); posting fails otherwise.
func ApplyReasonCodeTemplate(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, section json.RawMessage) error {
	var list []reasonTemplate
	if err := decodeSection(section, "reason_codes", &list); err != nil {
		return err
	}
	for _, r := range list {
		code, name := strings.ToUpper(strings.TrimSpace(r.Code)), strings.TrimSpace(r.Name)
		if code == "" || name == "" || r.AccountRole == "" {
			return fmt.Errorf("reason_codes: every reason needs a code, a name and an account role")
		}
		if !reasonKinds[r.Kind] {
			return fmt.Errorf("reason_codes: %s: unknown kind %q", code, r.Kind)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.reason_codes (id, tenant_id, company_id, code, name, kind, account_role)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (tenant_id, company_id, code) DO NOTHING`,
			ids.New(), tenantID, companyID, code, name, r.Kind, r.AccountRole); err != nil {
			return err
		}
	}
	return nil
}
