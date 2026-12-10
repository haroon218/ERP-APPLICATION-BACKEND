package inventory

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Category is a node of the item category tree. Path is "/PARENT/CHILD/" so a subtree is a prefix.
type Category struct {
	ID        uuid.UUID  `json:"id"`
	CompanyID uuid.UUID  `json:"company_id"`
	ParentID  *uuid.UUID `json:"parent_id"`
	Path      string     `json:"path"`
	Code      string     `json:"code"`
	Name      string     `json:"name"`
	Valuation *string    `json:"valuation_method"`
	Version   int        `json:"version"`
}

// CategoryInput creates or changes a category.
type CategoryInput struct {
	CompanyID uuid.UUID  `json:"-"`
	ParentID  *uuid.UUID `json:"parent_id"`
	Code      string     `json:"code"`
	Name      string     `json:"name"`
	Valuation string     `json:"valuation_method"`
	Version   int        `json:"version"`
}

const categoryCols = `id, company_id, parent_id, path, code, name, valuation_method, version`

func scanCategory(row pgx.Row) (Category, error) {
	var c Category
	err := row.Scan(&c.ID, &c.CompanyID, &c.ParentID, &c.Path, &c.Code, &c.Name, &c.Valuation, &c.Version)
	if err == pgx.ErrNoRows {
		return c, apperr.NotFound("category")
	}
	return c, err
}

func getCategory(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Category, error) {
	return scanCategory(tx.QueryRow(ctx, `SELECT `+categoryCols+` FROM inventory.item_categories WHERE id = $1 AND deleted_at IS NULL`, id))
}

// CreateCategoryTx creates a category under an optional parent.
func CreateCategoryTx(ctx context.Context, tx pgx.Tx, in CategoryInput) (Category, error) {
	id, _ := tenancy.From(ctx)
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return Category{}, apperr.Validation("name_required", "category name is required")
	}
	in.Code = categoryCode(in.Code, in.Name)
	if in.Valuation != "" && !validValuation(in.Valuation) {
		return Category{}, apperr.Validation("bad_valuation", "unknown valuation method %q", in.Valuation)
	}
	path := "/"
	if in.ParentID != nil {
		parent, err := getCategory(ctx, tx, *in.ParentID)
		if err != nil {
			return Category{}, err
		}
		path = parent.Path
	}
	c, err := scanCategory(tx.QueryRow(ctx, `
		INSERT INTO inventory.item_categories (id, tenant_id, company_id, parent_id, path, code, name, valuation_method)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+categoryCols,
		ids.New(), id.TenantID, in.CompanyID, in.ParentID, path+in.Code+"/", in.Code, in.Name, nullStr(in.Valuation)))
	if err != nil {
		return c, mapDBError(err, "category "+in.Code)
	}
	return c, trail(ctx, tx, "inventory.category", c.ID, audit.ActionCreate, nil, c, "", nil)
}

// categoryCode makes a code safe to use inside a path.
func categoryCode(code, name string) string {
	if strings.TrimSpace(code) == "" {
		code = name
	}
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(code)) {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r > 127:
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		return "CAT"
	}
	return b.String()
}

// CreateCategory creates a category.
func (s *Service) CreateCategory(ctx context.Context, in CategoryInput) (Category, error) {
	var c Category
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		c, err = CreateCategoryTx(ctx, tx, in)
		return err
	})
	return c, err
}

// UpdateCategory renames a category, changes its valuation method or moves it under another parent.
// Moving rewrites the path of the whole subtree. The code never changes.
func (s *Service) UpdateCategory(ctx context.Context, categoryID uuid.UUID, in CategoryInput) (Category, error) {
	var out Category
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := getCategory(ctx, tx, categoryID)
		if err != nil {
			return err
		}
		if in.Version != cur.Version {
			return apperr.Conflict("version_conflict", "category %s was changed by someone else; reload and try again", cur.Name)
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			name = cur.Name
		}
		if in.Valuation != "" && !validValuation(in.Valuation) {
			return apperr.Validation("bad_valuation", "unknown valuation method %q", in.Valuation)
		}
		newPath := "/" + cur.Code + "/"
		if in.ParentID != nil {
			if *in.ParentID == categoryID {
				return apperr.Validation("bad_parent", "a category cannot be its own parent")
			}
			parent, err := getCategory(ctx, tx, *in.ParentID)
			if err != nil {
				return err
			}
			if strings.HasPrefix(parent.Path, cur.Path) {
				return apperr.Validation("bad_parent", "a category cannot move under one of its own sub-categories")
			}
			newPath = parent.Path + cur.Code + "/"
		}
		if newPath != cur.Path {
			if _, err := tx.Exec(ctx, `
				UPDATE inventory.item_categories SET path = $3 || substr(path, length($2) + 1), updated_at = now()
				WHERE company_id = $1 AND left(path, length($2)) = $2`, cur.CompanyID, cur.Path, newPath); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `
			UPDATE inventory.item_categories SET name = $3, parent_id = $4, valuation_method = $5, version = version + 1, updated_at = now()
			WHERE id = $1 AND version = $2`, categoryID, in.Version, name, in.ParentID, nullStr(in.Valuation))
		if err != nil {
			return mapDBError(err, "category")
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("version_conflict", "category %s was changed by someone else; reload and try again", cur.Name)
		}
		if out, err = getCategory(ctx, tx, categoryID); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.category", categoryID, audit.ActionUpdate, cur, out, "", nil)
	})
	return out, err
}

// DeleteCategory soft-deletes a category that has no sub-categories and no items.
func (s *Service) DeleteCategory(ctx context.Context, categoryID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var children, items int
		if err := tx.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM inventory.item_categories WHERE parent_id = $1 AND deleted_at IS NULL),
			       (SELECT count(*) FROM inventory.items WHERE category_id = $1 AND deleted_at IS NULL)`, categoryID).Scan(&children, &items); err != nil {
			return err
		}
		if children > 0 {
			return apperr.Conflict("in_use", "the category has %d sub-categories", children)
		}
		if items > 0 {
			return apperr.Conflict("in_use", "the category has %d items; move them to another category first", items)
		}
		tag, err := tx.Exec(ctx, `UPDATE inventory.item_categories SET deleted_at = now(), version = version + 1 WHERE id = $1 AND deleted_at IS NULL`, categoryID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("category")
		}
		return trail(ctx, tx, "inventory.category", categoryID, audit.ActionDelete, nil, nil, "", nil)
	})
}

// ListCategories returns the whole tree in path order (parents before children).
func (s *Service) ListCategories(ctx context.Context, companyID uuid.UUID) ([]Category, error) {
	var out []Category
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+categoryCols+` FROM inventory.item_categories WHERE company_id = $1 AND deleted_at IS NULL ORDER BY path`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCategory(rows)
			if err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// ---- brands ----

// Brand is a product brand.
type Brand struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// CreateBrand adds a brand.
func (s *Service) CreateBrand(ctx context.Context, companyID uuid.UUID, name string) (Brand, error) {
	b := Brand{ID: ids.New(), Name: strings.TrimSpace(name)}
	if b.Name == "" {
		return b, apperr.Validation("name_required", "brand name is required")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if _, err := tx.Exec(ctx, `INSERT INTO inventory.brands (id, tenant_id, company_id, name) VALUES ($1, $2, $3, $4)`, b.ID, id.TenantID, companyID, b.Name); err != nil {
			return mapDBError(err, "brand "+b.Name)
		}
		return trail(ctx, tx, "inventory.brand", b.ID, audit.ActionCreate, nil, b, "", nil)
	})
	return b, err
}

// ListBrands lists the brands of a company.
func (s *Service) ListBrands(ctx context.Context, companyID uuid.UUID) ([]Brand, error) {
	var out []Brand
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, name FROM inventory.brands WHERE company_id = $1 ORDER BY name`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b Brand
			if err := rows.Scan(&b.ID, &b.Name); err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// DeleteBrand removes a brand no item uses.
func (s *Service) DeleteBrand(ctx context.Context, brandID uuid.UUID) error {
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM inventory.brands WHERE id = $1`, brandID)
		if err != nil {
			return mapDBError(err, "brand")
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("brand")
		}
		return trail(ctx, tx, "inventory.brand", brandID, audit.ActionDelete, nil, nil, "", nil)
	})
}

// ---- units and reason codes ----

// Uom is a unit of measure.
type Uom struct {
	ID        uuid.UUID   `json:"id"`
	Category  string      `json:"category"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Factor    dec.Decimal `json:"factor_to_ref"`
	Precision int         `json:"precision"`
}

// ListUoms lists all units of the tenant.
func (s *Service) ListUoms(ctx context.Context) ([]Uom, error) {
	var out []Uom
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT u.id, c.code, u.code, u.name, u.factor_to_ref, u.precision
			FROM inventory.uoms u JOIN inventory.uom_categories c ON c.id = u.category_id ORDER BY c.code, u.factor_to_ref, u.code`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var u Uom
			if err := rows.Scan(&u.ID, &u.Category, &u.Code, &u.Name, &u.Factor, &u.Precision); err != nil {
				return err
			}
			out = append(out, u)
		}
		return rows.Err()
	})
	return out, err
}

// CreateUom adds a unit to a unit category (created when it does not exist).
// Factor is how many reference units of the category one of this unit is (1 g = 0.001 kg).
func (s *Service) CreateUom(ctx context.Context, u Uom) (Uom, error) {
	u.Code = strings.ToLower(strings.TrimSpace(u.Code))
	u.Category = strings.ToLower(strings.TrimSpace(u.Category))
	if u.Code == "" || u.Category == "" {
		return u, apperr.Validation("code_required", "unit code and category are required")
	}
	if u.Name == "" {
		u.Name = u.Code
	}
	if !u.Factor.IsPositive() {
		u.Factor = dec.I(1)
	}
	if u.Precision < 0 || u.Precision > 6 {
		return u, apperr.Validation("bad_precision", "precision must be between 0 and 6")
	}
	u.ID = ids.New()
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var catID uuid.UUID
		if err := tx.QueryRow(ctx, `
			INSERT INTO inventory.uom_categories (id, tenant_id, code, name) VALUES ($1, $2, $3, initcap($3))
			ON CONFLICT (tenant_id, code) DO UPDATE SET name = inventory.uom_categories.name RETURNING id`, ids.New(), id.TenantID, u.Category).Scan(&catID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO inventory.uoms (id, tenant_id, category_id, code, name, factor_to_ref, precision) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			u.ID, id.TenantID, catID, u.Code, u.Name, u.Factor, u.Precision); err != nil {
			return mapDBError(err, "unit "+u.Code)
		}
		return trail(ctx, tx, "inventory.uom", u.ID, audit.ActionCreate, nil, u, "", nil)
	})
	return u, err
}

// ReasonCode says why stock was adjusted and which account takes the loss or gain.
type ReasonCode struct {
	ID          uuid.UUID `json:"id"`
	Code        string    `json:"code"`
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`
	AccountRole string    `json:"account_role"`
}

// ListReasonCodes lists the reason codes of a company.
func (s *Service) ListReasonCodes(ctx context.Context, companyID uuid.UUID) ([]ReasonCode, error) {
	var out []ReasonCode
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, code, name, kind, account_role FROM inventory.reason_codes WHERE company_id = $1 ORDER BY code`, companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ReasonCode
			if err := rows.Scan(&r.ID, &r.Code, &r.Name, &r.Kind, &r.AccountRole); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

func reasonByCode(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, code string) (ReasonCode, error) {
	var r ReasonCode
	err := tx.QueryRow(ctx, `SELECT id, code, name, kind, account_role FROM inventory.reason_codes WHERE company_id = $1 AND code = $2`,
		companyID, strings.ToUpper(strings.TrimSpace(code))).Scan(&r.ID, &r.Code, &r.Name, &r.Kind, &r.AccountRole)
	if err == pgx.ErrNoRows {
		return r, apperr.Validation("reason_not_found", "reason code %q does not exist", code)
	}
	return r, err
}
