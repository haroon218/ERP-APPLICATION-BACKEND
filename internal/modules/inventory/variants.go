package inventory

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// MaxVariants caps the size of one variant matrix.
const MaxVariants = 500

// VariantAxis is one attribute of the matrix, e.g. size: S, M, L.
type VariantAxis struct {
	Attribute string   `json:"attribute"`
	Values    []string `json:"values"`
}

// VariantOverride sets a variant's own barcode, price or code.
// The key in VariantInput.Overrides is the values joined by "/" in axis order, e.g. "M/Red/Cotton".
type VariantOverride struct {
	Code      string       `json:"code"`
	Barcode   string       `json:"barcode"`
	SalePrice *dec.Decimal `json:"sale_price"`
}

// VariantInput generates the SKUs of a template item from a matrix of attribute values.
type VariantInput struct {
	Axes      []VariantAxis              `json:"axes"`
	Overrides map[string]VariantOverride `json:"overrides"`
}

// Attribute is a variant attribute with its known values.
type Attribute struct {
	ID     uuid.UUID `json:"id"`
	Code   string    `json:"code"`
	Name   string    `json:"name"`
	Values []string  `json:"values"`
}

// GenerateVariants creates one child item per combination of the axes (size × color × material).
// Each child copies the template's unit, category, tracking and prices, has template_id set and its
// own code, barcode and sale price. Running it again only adds the combinations that are missing.
// The template gets the "variants" feature.
func (s *Service) GenerateVariants(ctx context.Context, templateID uuid.UUID, in VariantInput) ([]ItemDetail, error) {
	var out []ItemDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		tpl, err := GetItemDetailTx(ctx, tx, templateID)
		if err != nil {
			return err
		}
		if tpl.DeletedAt != nil {
			return apperr.NotFound("item")
		}
		if tpl.TemplateID != nil {
			return apperr.Validation("is_variant", "%s is itself a variant; generate variants on its template", tpl.Name)
		}
		if len(in.Axes) == 0 {
			return apperr.Validation("axes_required", "give at least one attribute with values")
		}
		total := 1
		seenAttr := map[string]bool{}
		for i := range in.Axes {
			a := &in.Axes[i]
			a.Attribute = strings.ToLower(strings.TrimSpace(a.Attribute))
			if a.Attribute == "" || seenAttr[a.Attribute] {
				return apperr.Validation("bad_attribute", "attribute names must be filled in and different")
			}
			seenAttr[a.Attribute] = true
			seenVal := map[string]bool{}
			vals := a.Values[:0:0]
			for _, v := range a.Values {
				v = strings.TrimSpace(v)
				if v != "" && !seenVal[v] {
					seenVal[v] = true
					vals = append(vals, v)
				}
			}
			if len(vals) == 0 {
				return apperr.Validation("values_required", "attribute %s has no values", a.Attribute)
			}
			a.Values = vals
			total *= len(vals)
			if total > MaxVariants {
				return apperr.Validation("too_many_variants", "the matrix has more than %d combinations", MaxVariants)
			}
			if err := upsertAttribute(ctx, tx, id.TenantID, tpl.CompanyID, a.Attribute, vals); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.items SET features = features || '{"variants": true}'::jsonb, version = version + 1, updated_at = now() WHERE id = $1`, templateID); err != nil {
			return err
		}

		for _, combo := range cartesian(in.Axes) {
			values := map[string]string{}
			for i, a := range in.Axes {
				values[a.Attribute] = combo[i]
			}
			vj, _ := json.Marshal(values)
			var existing uuid.UUID
			err := tx.QueryRow(ctx, `SELECT id FROM inventory.items WHERE template_id = $1 AND variant_values = $2::jsonb AND deleted_at IS NULL`, templateID, vj).Scan(&existing)
			if err == nil {
				continue
			}
			if err != pgx.ErrNoRows {
				return err
			}
			ov := in.Overrides[strings.Join(combo, "/")]
			code := strings.TrimSpace(ov.Code)
			if code == "" {
				code = tpl.Code + "-" + variantSuffix(combo)
			}
			price := tpl.SalePrice
			if ov.SalePrice != nil {
				if ov.SalePrice.IsNegative() {
					return apperr.Validation("bad_price", "prices cannot be negative")
				}
				price = *ov.SalePrice
			}
			childID := ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO inventory.items (id, tenant_id, company_id, code, name, description, item_type, category_id, brand_id, base_uom_id,
					purchase_uom_id, sales_uom_id, template_id, variant_values, tracking, has_expiry, shelf_life_days, track_mode, secondary_uom_id,
					std_qty2_per_qty, count_method, valuation_method, cost_by_lot, standard_cost, last_cost, sale_price, min_price, hs_code,
					reorder_level, min_qty, max_qty, safety_stock, lead_time_days, is_purchased, is_sold, is_manufactured, features, status, season, collection, created_by, updated_by)
				SELECT $2, tenant_id, company_id, $3, $4, description, item_type, category_id, brand_id, base_uom_id,
					purchase_uom_id, sales_uom_id, id, $5::jsonb, tracking, has_expiry, shelf_life_days, track_mode, secondary_uom_id,
					std_qty2_per_qty, count_method, valuation_method, cost_by_lot, standard_cost, last_cost, $6, min_price, hs_code,
					reorder_level, min_qty, max_qty, safety_stock, lead_time_days, is_purchased, is_sold, is_manufactured,
					features - 'variants', status, season, collection, $7, $7
				FROM inventory.items WHERE id = $1`,
				templateID, childID, code, tpl.Name+" - "+strings.Join(combo, " / "), vj, dec.Cost(price), nullUUID(id.UserID)); err != nil {
				return mapDBError(err, "variant "+code)
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO inventory.item_uoms (id, tenant_id, item_id, uom_id, factor, is_purchase_default, is_sales_default, sale_price)
				SELECT gen_random_uuid(), tenant_id, $2, uom_id, factor, is_purchase_default, is_sales_default, sale_price
				FROM inventory.item_uoms WHERE item_id = $1`, templateID, childID); err != nil {
				return err
			}
			if bc := strings.TrimSpace(ov.Barcode); bc != "" {
				if _, err := tx.Exec(ctx, `INSERT INTO inventory.item_barcodes (id, tenant_id, company_id, item_id, barcode) VALUES ($1, $2, $3, $4, $5)`,
					ids.New(), id.TenantID, tpl.CompanyID, childID, bc); err != nil {
					return mapDBError(err, "barcode "+bc)
				}
			}
		}
		if out, err = listVariants(ctx, tx, templateID); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.item", templateID, audit.ActionUpdate, nil, map[string]any{"variants_generated": in.Axes, "variant_count": len(out)},
			EventItemUpdated, map[string]any{"item_id": templateID, "change": "variants", "variant_count": len(out)})
	})
	return out, err
}

func upsertAttribute(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, code string, values []string) error {
	var attrID uuid.UUID
	if err := tx.QueryRow(ctx, `
		INSERT INTO inventory.item_attributes (id, tenant_id, company_id, code, name) VALUES ($1, $2, $3, $4, initcap($4))
		ON CONFLICT (tenant_id, company_id, code) DO UPDATE SET name = inventory.item_attributes.name RETURNING id`,
		ids.New(), tenantID, companyID, code).Scan(&attrID); err != nil {
		return err
	}
	for i, v := range values {
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.item_attribute_values (id, tenant_id, attribute_id, value, sort_order) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (tenant_id, attribute_id, value) DO NOTHING`, ids.New(), tenantID, attrID, v, i); err != nil {
			return err
		}
	}
	return nil
}

// cartesian returns every combination of the axes' values, the last axis changing fastest.
func cartesian(axes []VariantAxis) [][]string {
	out := [][]string{{}}
	for _, a := range axes {
		next := make([][]string, 0, len(out)*len(a.Values))
		for _, prefix := range out {
			for _, v := range a.Values {
				row := append(append(make([]string, 0, len(prefix)+1), prefix...), v)
				next = append(next, row)
			}
		}
		out = next
	}
	return out
}

func variantSuffix(combo []string) string {
	parts := make([]string, len(combo))
	for i, v := range combo {
		var b strings.Builder
		for _, r := range strings.ToUpper(v) {
			if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r > 127 {
				b.WriteRune(r)
			}
		}
		parts[i] = b.String()
	}
	return strings.Join(parts, "-")
}

func listVariants(ctx context.Context, tx pgx.Tx, templateID uuid.UUID) ([]ItemDetail, error) {
	rows, err := tx.Query(ctx, `SELECT `+detailCols+` FROM inventory.items i JOIN inventory.uoms u ON u.id = i.base_uom_id
		WHERE i.template_id = $1 AND i.deleted_at IS NULL ORDER BY i.created_at, i.id`, templateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ItemDetail
	for rows.Next() {
		d, err := scanDetail(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListVariants returns the variants of a template item.
func (s *Service) ListVariants(ctx context.Context, templateID uuid.UUID) ([]ItemDetail, error) {
	var out []ItemDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = listVariants(ctx, tx, templateID)
		return err
	})
	return out, err
}

// ListAttributes returns the variant attributes of a company with their values.
func (s *Service) ListAttributes(ctx context.Context, companyID uuid.UUID) ([]Attribute, error) {
	var out []Attribute
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT a.id, a.code, a.name, coalesce(array_agg(v.value ORDER BY v.sort_order, v.value) FILTER (WHERE v.id IS NOT NULL), '{}')
			FROM inventory.item_attributes a LEFT JOIN inventory.item_attribute_values v ON v.attribute_id = a.id
			WHERE a.company_id = $1 GROUP BY a.id ORDER BY a.code`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a Attribute
			if err := rows.Scan(&a.ID, &a.Code, &a.Name, &a.Values); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}
