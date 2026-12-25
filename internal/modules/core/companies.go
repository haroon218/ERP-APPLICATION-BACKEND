package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/plans"
	"github.com/erp/erp/internal/platform/storage"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/platform/webhook"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Service holds the core use cases. Every method runs in one tenant transaction.
type Service struct {
	Pool *pgxpool.Pool
	Auth *auth.Service // for permission-cache invalidation and signed links; may be nil in tests
	// Files keeps attachment content. Nil disables attachments (503 storage_unavailable).
	Files storage.Store
	// MaxUploadBytes limits one attachment; 0 means DefaultMaxUploadBytes.
	MaxUploadBytes int64
	// Resolver resolves webhook host names for the SSRF check; nil uses the system resolver.
	Resolver webhook.Resolver
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// errVersion is returned when an update names a stale version (optimistic lock).
func errVersion(what string) error {
	return apperr.Conflict("version_conflict", "%s was changed by someone else. Reload it and try again.", what)
}

// notFoundOrStale decides between 404 and 409 after an UPDATE … WHERE version = $n matched no row.
func notFoundOrStale(ctx context.Context, tx pgx.Tx, table, what string, id uuid.UUID) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1 AND deleted_at IS NULL)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return apperr.NotFound(what)
	}
	return errVersion(what)
}

func invalid(fields map[string]string) error {
	if len(fields) == 0 {
		return nil
	}
	e := apperr.Validation("invalid_input", "Some fields are not valid.")
	e.Fields = fields
	return e
}

// ---------- companies ----------

// Company is a legal entity of a tenant.
type Company struct {
	ID                   uuid.UUID       `json:"id"`
	Code                 string          `json:"code"`
	Name                 string          `json:"name"`
	LegalName            *string         `json:"legal_name,omitempty"`
	BaseCurrency         string          `json:"base_currency"`
	TaxID                *string         `json:"tax_id,omitempty"`
	Country              *string         `json:"country,omitempty"`
	Timezone             string          `json:"timezone"`
	IndustryTemplate     *string         `json:"industry_template,omitempty"`
	FiscalYearStartMonth int             `json:"fiscal_year_start_month"`
	Settings             json.RawMessage `json:"settings"`
	BrandColor           *string         `json:"brand_color,omitempty"`
	Version              int             `json:"version"`
	CreatedAt            time.Time       `json:"created_at"`
	UpdatedAt            time.Time       `json:"updated_at"`

	branchID, warehouseID uuid.UUID
}

// CompanyInput creates or updates a company. Code and BaseCurrency cannot change after creation.
type CompanyInput struct {
	Code                 string          `json:"code"`
	Name                 string          `json:"name"`
	LegalName            string          `json:"legal_name"`
	BaseCurrency         string          `json:"base_currency"`
	TaxID                string          `json:"tax_id"`
	Country              string          `json:"country"`
	Timezone             string          `json:"timezone"`
	IndustryTemplate     string          `json:"industry_template"`
	FiscalYearStartMonth int             `json:"fiscal_year_start_month"`
	Settings             json.RawMessage `json:"settings"`
	BrandColor           string          `json:"brand_color"`
	Version              int             `json:"version"`
}

const companyCols = `id, code, name, legal_name, base_currency::text, tax_id, country::text, timezone, industry_template,
	fiscal_year_start_month, settings, brand_color, version, created_at, updated_at`

func scanCompany(row pgx.Row) (Company, error) {
	var c Company
	var settings []byte
	err := row.Scan(&c.ID, &c.Code, &c.Name, &c.LegalName, &c.BaseCurrency, &c.TaxID, &c.Country, &c.Timezone,
		&c.IndustryTemplate, &c.FiscalYearStartMonth, &settings, &c.BrandColor, &c.Version, &c.CreatedAt, &c.UpdatedAt)
	c.Settings = settings
	return c, err
}

func (in *CompanyInput) normalise(create bool) error {
	in.Code = strings.ToUpper(strings.TrimSpace(in.Code))
	in.Name = strings.TrimSpace(in.Name)
	in.BaseCurrency = strings.ToUpper(strings.TrimSpace(in.BaseCurrency))
	in.Country = strings.ToUpper(strings.TrimSpace(in.Country))
	if in.Timezone == "" {
		in.Timezone = "Asia/Karachi"
	}
	if in.FiscalYearStartMonth == 0 {
		in.FiscalYearStartMonth = 1
	}
	if len(in.Settings) == 0 {
		in.Settings = json.RawMessage(`{}`)
	}
	f := map[string]string{}
	if in.Name == "" {
		f["name"] = "required"
	}
	if create {
		if in.BaseCurrency == "" {
			in.BaseCurrency = "PKR"
		}
		if !codeRe.MatchString(in.Code) {
			f["code"] = "1–20 letters, digits, hyphen or underscore"
		}
		if !currRe.MatchString(in.BaseCurrency) {
			f["base_currency"] = "three-letter currency code"
		}
	}
	if in.Country != "" && len(in.Country) != 2 {
		f["country"] = "two-letter country code"
	}
	if _, err := time.LoadLocation(in.Timezone); err != nil {
		f["timezone"] = "unknown time zone"
	}
	if in.FiscalYearStartMonth < 1 || in.FiscalYearStartMonth > 12 {
		f["fiscal_year_start_month"] = "must be 1–12"
	}
	var obj map[string]any
	if json.Unmarshal(in.Settings, &obj) != nil {
		f["settings"] = "must be a JSON object"
	}
	return invalid(f)
}

func nz(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}

// createCompanyTx creates the company with an HQ branch, a MAIN warehouse, its currency, the
// current fiscal year with 12 periods, and runs the registered seeders.
func createCompanyTx(ctx context.Context, tx pgx.Tx, in CompanyInput) (Company, error) {
	if err := in.normalise(true); err != nil {
		return Company{}, err
	}
	id, _ := tenancy.From(ctx)
	tpl, err := loadIndustryTemplate(ctx, tx, in.IndustryTemplate)
	if err != nil {
		return Company{}, err
	}
	if tpl != nil {
		in.IndustryTemplate = tpl.code
	}
	// The plan (S2, ADR-0045): a company comes with its HQ branch.
	for _, k := range []string{plans.Companies, plans.Branches} {
		if err := plans.Check(ctx, tx, k); err != nil {
			return Company{}, err
		}
	}
	companyID := ids.New()
	c, err := scanCompany(tx.QueryRow(ctx, `
		INSERT INTO core.companies (id, tenant_id, code, name, legal_name, base_currency, tax_id, country, timezone,
			industry_template, fiscal_year_start_month, settings, brand_color, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)
		RETURNING `+companyCols,
		companyID, id.TenantID, in.Code, in.Name, nz(in.LegalName), in.BaseCurrency, nz(in.TaxID), nz(in.Country), in.Timezone,
		nz(in.IndustryTemplate), in.FiscalYearStartMonth, []byte(in.Settings), nz(in.BrandColor), id.UserID))
	if err != nil {
		if isUnique(err) {
			e := apperr.Conflict("duplicate", "A company with code %q already exists.", in.Code)
			e.Fields = map[string]string{"code": "already used"}
			return Company{}, e
		}
		return Company{}, err
	}
	name, symbol := in.BaseCurrency, in.BaseCurrency
	if n, ok := currencyNames[in.BaseCurrency]; ok {
		name, symbol = n[0], n[1]
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO core.currencies (tenant_id, code, name, symbol, decimals) VALUES ($1, $2, $3, $4, 2)
		ON CONFLICT DO NOTHING`, id.TenantID, in.BaseCurrency, name, symbol); err != nil {
		return Company{}, err
	}
	c.branchID, c.warehouseID = ids.New(), ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO core.branches (id, tenant_id, company_id, code, name, created_by, updated_by) VALUES ($1, $2, $3, 'HQ', 'Head Office', $4, $4)`,
		c.branchID, id.TenantID, companyID, id.UserID); err != nil {
		return Company{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO core.warehouses (id, tenant_id, company_id, branch_id, code, name, created_by, updated_by)
		VALUES ($1, $2, $3, $4, 'MAIN', 'Main Warehouse', $5, $5)`,
		c.warehouseID, id.TenantID, companyID, c.branchID, id.UserID); err != nil {
		return Company{}, err
	}
	start, end, fyName := fiscalYearFor(time.Now().UTC(), in.FiscalYearStartMonth)
	if _, err := createFiscalYearTx(ctx, tx, id.TenantID, companyID, start, end, fyName); err != nil {
		return Company{}, err
	}
	sctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: id.TenantID, CompanyID: companyID, UserID: id.UserID, Permissions: id.Permissions})
	if err := runSeeders(sctx, tx, id.TenantID, companyID); err != nil {
		return Company{}, err
	}
	if err := applyIndustryTemplate(sctx, tx, id.TenantID, companyID, tpl); err != nil {
		return Company{}, err
	}
	if tpl != nil {
		// The template changed settings; return the company as stored.
		branchID, warehouseID := c.branchID, c.warehouseID
		if c, err = scanCompany(tx.QueryRow(ctx, `SELECT `+companyCols+` FROM core.companies WHERE id = $1`, companyID)); err != nil {
			return Company{}, err
		}
		c.branchID, c.warehouseID = branchID, warehouseID
	}
	if changed, err := fitPlanModules(ctx, tx, id.TenantID, companyID); err != nil {
		return Company{}, err
	} else if changed {
		branchID, warehouseID := c.branchID, c.warehouseID
		if c, err = scanCompany(tx.QueryRow(ctx, `SELECT `+companyCols+` FROM core.companies WHERE id = $1`, companyID)); err != nil {
			return Company{}, err
		}
		c.branchID, c.warehouseID = branchID, warehouseID
	}
	if err := companyModulesOn(ctx, tx, id.TenantID, companyID, bytes.Contains(in.Settings, []byte(`"modules"`))); err != nil {
		return Company{}, err
	}
	if err := audit.Write(ctx, tx, "core.company", companyID, audit.ActionCreate, nil, c); err != nil {
		return Company{}, err
	}
	if err := events.Emit(ctx, tx, "core.company.created", "core.company", companyID, map[string]any{"code": c.Code}); err != nil {
		return Company{}, err
	}
	return c, nil
}

// CreateCompany adds another company to the tenant.
func (s *Service) CreateCompany(ctx context.Context, in CompanyInput) (Company, error) {
	var out Company
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = createCompanyTx(ctx, tx, in)
		return err
	})
	return out, err
}

// ListCompanies returns the companies the caller may see. allowed nil means all.
func (s *Service) ListCompanies(ctx context.Context, all bool, allowed []uuid.UUID) ([]Company, error) {
	out := []Company{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+companyCols+` FROM core.companies
			WHERE deleted_at IS NULL AND ($1 OR id = ANY($2)) ORDER BY name, id`, all, allowed)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCompany(rows)
			if err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// GetCompany returns one company.
func (s *Service) GetCompany(ctx context.Context, id uuid.UUID) (Company, error) {
	var out Company
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = scanCompany(tx.QueryRow(ctx, `SELECT `+companyCols+` FROM core.companies WHERE id = $1 AND deleted_at IS NULL`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The company")
		}
		return err
	})
	return out, err
}

// UpdateCompany changes the editable fields. in.Version must be the version the caller read.
// settings.modules is not editable here: the module switches belong to the platform operator
// (ADR-0032), so the stored value is kept whatever the request sends.
func (s *Service) UpdateCompany(ctx context.Context, id uuid.UUID, in CompanyInput) (Company, error) {
	if err := in.normalise(false); err != nil {
		return Company{}, err
	}
	var out Company
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := scanCompany(tx.QueryRow(ctx, `SELECT `+companyCols+` FROM core.companies WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The company")
		}
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return errVersion("The company")
		}
		if err := checkValuationChange(ctx, tx, id, before.Settings, in.Settings); err != nil {
			return err
		}
		out, err = scanCompany(tx.QueryRow(ctx, `
			UPDATE core.companies SET name = $2, legal_name = $3, tax_id = $4, country = $5, timezone = $6,
				fiscal_year_start_month = $7,
				settings = ($8::jsonb - 'modules') || CASE WHEN settings ? 'modules'
				                                          THEN jsonb_build_object('modules', settings->'modules')
				                                          ELSE '{}'::jsonb END,
				brand_color = $9,
				updated_at = now(), updated_by = $10, version = version + 1
			WHERE id = $1 RETURNING `+companyCols,
			id, in.Name, nz(in.LegalName), nz(in.TaxID), nz(in.Country), in.Timezone, in.FiscalYearStartMonth,
			[]byte(in.Settings), nz(in.BrandColor), who.UserID))
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.company", id, audit.ActionUpdate, before, out)
	})
	return out, err
}

// companyValuation is the stock valuation a company's settings name; empty means weighted average.
func companyValuation(settings json.RawMessage) string {
	var m struct {
		Valuation string `json:"valuation_method"`
	}
	_ = json.Unmarshal(settings, &m)
	if m.Valuation == "" {
		return "wavg"
	}
	return m.Valuation
}

// checkValuationChange allows a new company valuation only while no item valued by it holds stock:
// FIFO and FEFO cost a sale from the layers recorded when stock came in, and stock received under
// weighted average has none (ADR-0034).
func checkValuationChange(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, before, after json.RawMessage) error {
	from, to := companyValuation(before), companyValuation(after)
	if from == to {
		return nil
	}
	switch to {
	case "wavg", "fifo", "fefo":
	default:
		return apperr.Validation("bad_valuation", "stock valuation must be wavg, fifo or fefo, not %q", to)
	}
	var held bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM inventory.stock_balances b JOIN inventory.items i ON i.id = b.item_id
		               WHERE b.company_id = $1 AND coalesce(i.valuation_method, '') = '' AND (b.qty <> 0 OR b.qty2 <> 0))`, companyID).Scan(&held); err != nil {
		return err
	}
	if held {
		return apperr.Conflict("has_stock", "the stock valuation cannot change while items valued by it have stock; it is set before the first purchase")
	}
	return nil
}

// ---------- branches ----------

// Branch is a store, outlet or office of a company.
type Branch struct {
	ID        uuid.UUID       `json:"id"`
	CompanyID uuid.UUID       `json:"company_id"`
	Code      string          `json:"code"`
	Name      string          `json:"name"`
	Address   json.RawMessage `json:"address"`
	Phone     *string         `json:"phone,omitempty"`
	Settings  json.RawMessage `json:"settings"`
	IsActive  bool            `json:"is_active"`
	Version   int             `json:"version"`
}

// BranchInput creates or updates a branch.
type BranchInput struct {
	Code     string          `json:"code"`
	Name     string          `json:"name"`
	Address  json.RawMessage `json:"address"`
	Phone    string          `json:"phone"`
	Settings json.RawMessage `json:"settings"`
	IsActive *bool           `json:"is_active"`
	Version  int             `json:"version"`
}

const branchCols = `id, company_id, code, name, address, phone, settings, is_active, version`

func scanBranch(row pgx.Row) (Branch, error) {
	var b Branch
	var addr, settings []byte
	err := row.Scan(&b.ID, &b.CompanyID, &b.Code, &b.Name, &addr, &b.Phone, &settings, &b.IsActive, &b.Version)
	b.Address, b.Settings = addr, settings
	return b, err
}

func jsonObject(raw json.RawMessage, field string, f map[string]string) []byte {
	if len(raw) == 0 {
		return []byte(`{}`)
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		f[field] = "must be a JSON object"
	}
	return raw
}

func (in *BranchInput) normalise() error {
	in.Code = strings.ToUpper(strings.TrimSpace(in.Code))
	in.Name = strings.TrimSpace(in.Name)
	f := map[string]string{}
	if !codeRe.MatchString(in.Code) {
		f["code"] = "1–20 letters, digits, hyphen or underscore"
	}
	if in.Name == "" {
		f["name"] = "required"
	}
	in.Address = jsonObject(in.Address, "address", f)
	in.Settings = jsonObject(in.Settings, "settings", f)
	return invalid(f)
}

// ListBranches lists the branches of the active company, limited to the caller's scope.
func (s *Service) ListBranches(ctx context.Context) ([]Branch, error) {
	out := []Branch{}
	scope := auth.ScopeFrom(ctx)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		rows, err := tx.Query(ctx, `SELECT `+branchCols+` FROM core.branches
			WHERE company_id = $1 AND deleted_at IS NULL AND ($2 OR id = ANY($3)) ORDER BY code, id`,
			who.CompanyID, scope.AllBranches, scope.BranchIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			b, err := scanBranch(rows)
			if err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// CreateBranch adds a branch to the active company.
func (s *Service) CreateBranch(ctx context.Context, in BranchInput) (Branch, error) {
	if err := in.normalise(); err != nil {
		return Branch{}, err
	}
	if !auth.ScopeFrom(ctx).AllBranches {
		return Branch{}, apperr.Forbidden("out_of_scope", "Creating branches needs access to all branches of the company.")
	}
	var out Branch
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if err := plans.Check(ctx, tx, plans.Branches); err != nil {
			return err
		}
		var err error
		out, err = scanBranch(tx.QueryRow(ctx, `
			INSERT INTO core.branches (id, tenant_id, company_id, code, name, address, phone, settings, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9) RETURNING `+branchCols,
			ids.New(), who.TenantID, who.CompanyID, in.Code, in.Name, []byte(in.Address), nz(in.Phone), []byte(in.Settings), who.UserID))
		if err != nil {
			if isUnique(err) {
				e := apperr.Conflict("duplicate", "A branch with code %q already exists.", in.Code)
				e.Fields = map[string]string{"code": "already used"}
				return e
			}
			return err
		}
		return audit.Write(ctx, tx, "core.branch", out.ID, audit.ActionCreate, nil, out)
	})
	return out, err
}

// UpdateBranch changes a branch of the active company.
func (s *Service) UpdateBranch(ctx context.Context, id uuid.UUID, in BranchInput) (Branch, error) {
	if err := in.normalise(); err != nil {
		return Branch{}, err
	}
	if !auth.ScopeFrom(ctx).InBranch(id) {
		return Branch{}, apperr.NotFound("The branch")
	}
	var out Branch
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := scanBranch(tx.QueryRow(ctx, `SELECT `+branchCols+` FROM core.branches
			WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL FOR UPDATE`, id, who.CompanyID))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The branch")
		}
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return errVersion("The branch")
		}
		active := before.IsActive
		if in.IsActive != nil {
			active = *in.IsActive
		}
		out, err = scanBranch(tx.QueryRow(ctx, `
			UPDATE core.branches SET code = $2, name = $3, address = $4, phone = $5, settings = $6, is_active = $7,
				updated_at = now(), updated_by = $8, version = version + 1
			WHERE id = $1 RETURNING `+branchCols,
			id, in.Code, in.Name, []byte(in.Address), nz(in.Phone), []byte(in.Settings), active, who.UserID))
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.branch", id, audit.ActionUpdate, before, out)
	})
	return out, err
}

// DeleteBranch soft-deletes a branch that has no active warehouses.
func (s *Service) DeleteBranch(ctx context.Context, id uuid.UUID, version int) error {
	if !auth.ScopeFrom(ctx).AllBranches {
		return apperr.Forbidden("out_of_scope", "Deleting branches needs access to all branches of the company.")
	}
	return tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.warehouses WHERE branch_id = $1 AND deleted_at IS NULL`, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return apperr.Conflict("in_use", "The branch still has %d warehouse(s). Delete or move them first.", n)
		}
		tag, err := tx.Exec(ctx, `UPDATE core.branches SET deleted_at = now(), updated_by = $3, version = version + 1
			WHERE id = $1 AND version = $2 AND company_id = $4 AND deleted_at IS NULL`, id, version, who.UserID, who.CompanyID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return notFoundOrStale(ctx, tx, "core.branches", "The branch", id)
		}
		return audit.Write(ctx, tx, "core.branch", id, audit.ActionDelete, nil, nil)
	})
}

// ---------- warehouses ----------

// Warehouse is a stock location of a branch.
type Warehouse struct {
	ID        uuid.UUID `json:"id"`
	CompanyID uuid.UUID `json:"company_id"`
	BranchID  uuid.UUID `json:"branch_id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	BinDepth  int       `json:"bin_depth"`
	IsActive  bool      `json:"is_active"`
	Version   int       `json:"version"`
}

// WarehouseInput creates or updates a warehouse.
type WarehouseInput struct {
	BranchID uuid.UUID `json:"branch_id"`
	Code     string    `json:"code"`
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	BinDepth int       `json:"bin_depth"`
	IsActive *bool     `json:"is_active"`
	Version  int       `json:"version"`
}

const warehouseCols = `id, company_id, branch_id, code, name, kind, bin_depth, is_active, version`

func scanWarehouse(row pgx.Row) (Warehouse, error) {
	var w Warehouse
	err := row.Scan(&w.ID, &w.CompanyID, &w.BranchID, &w.Code, &w.Name, &w.Kind, &w.BinDepth, &w.IsActive, &w.Version)
	return w, err
}

func (in *WarehouseInput) normalise() error {
	in.Code = strings.ToUpper(strings.TrimSpace(in.Code))
	in.Name = strings.TrimSpace(in.Name)
	if in.Kind == "" {
		in.Kind = "normal"
	}
	f := map[string]string{}
	if !codeRe.MatchString(in.Code) {
		f["code"] = "1–20 letters, digits, hyphen or underscore"
	}
	if in.Name == "" {
		f["name"] = "required"
	}
	if in.BranchID == uuid.Nil {
		f["branch_id"] = "required"
	}
	if in.Kind != "normal" && in.Kind != "transit" && in.Kind != "virtual" {
		f["kind"] = "must be normal, transit or virtual"
	}
	if in.BinDepth < 0 || in.BinDepth > 5 {
		f["bin_depth"] = "must be 0–5"
	}
	return invalid(f)
}

// ListWarehouses lists the warehouses of the active company, limited to the caller's scope.
func (s *Service) ListWarehouses(ctx context.Context, branchID uuid.UUID) ([]Warehouse, error) {
	out := []Warehouse{}
	scope := auth.ScopeFrom(ctx)
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		var branch *uuid.UUID
		if branchID != uuid.Nil {
			branch = &branchID
		}
		rows, err := tx.Query(ctx, `SELECT `+warehouseCols+` FROM core.warehouses
			WHERE company_id = $1 AND deleted_at IS NULL AND ($2::uuid IS NULL OR branch_id = $2)
			  AND ($3 OR id = ANY($4)) ORDER BY code, id`,
			who.CompanyID, branch, scope.AllWarehouses, scope.WarehouseIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			w, err := scanWarehouse(rows)
			if err != nil {
				return err
			}
			out = append(out, w)
		}
		return rows.Err()
	})
	return out, err
}

func branchInCompany(ctx context.Context, tx pgx.Tx, branchID, companyID uuid.UUID) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.branches WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`,
		branchID, companyID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		e := apperr.Validation("invalid_input", "The branch does not belong to this company.")
		e.Fields = map[string]string{"branch_id": "unknown branch"}
		return e
	}
	return nil
}

// CreateWarehouse adds a warehouse to a branch of the active company.
func (s *Service) CreateWarehouse(ctx context.Context, in WarehouseInput) (Warehouse, error) {
	if err := in.normalise(); err != nil {
		return Warehouse{}, err
	}
	if !auth.ScopeFrom(ctx).InBranch(in.BranchID) {
		return Warehouse{}, apperr.Forbidden("out_of_scope", "You do not have access to that branch.")
	}
	var out Warehouse
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		if err := branchInCompany(ctx, tx, in.BranchID, who.CompanyID); err != nil {
			return err
		}
		var err error
		out, err = scanWarehouse(tx.QueryRow(ctx, `
			INSERT INTO core.warehouses (id, tenant_id, company_id, branch_id, code, name, kind, bin_depth, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9) RETURNING `+warehouseCols,
			ids.New(), who.TenantID, who.CompanyID, in.BranchID, in.Code, in.Name, in.Kind, in.BinDepth, who.UserID))
		if err != nil {
			if isUnique(err) {
				e := apperr.Conflict("duplicate", "A warehouse with code %q already exists.", in.Code)
				e.Fields = map[string]string{"code": "already used"}
				return e
			}
			return err
		}
		return audit.Write(ctx, tx, "core.warehouse", out.ID, audit.ActionCreate, nil, out)
	})
	return out, err
}

// UpdateWarehouse changes a warehouse of the active company.
func (s *Service) UpdateWarehouse(ctx context.Context, id uuid.UUID, in WarehouseInput) (Warehouse, error) {
	if err := in.normalise(); err != nil {
		return Warehouse{}, err
	}
	scope := auth.ScopeFrom(ctx)
	if !scope.InWarehouse(id) {
		return Warehouse{}, apperr.NotFound("The warehouse")
	}
	if !scope.InBranch(in.BranchID) {
		return Warehouse{}, apperr.Forbidden("out_of_scope", "You do not have access to that branch.")
	}
	var out Warehouse
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		who, _ := tenancy.From(ctx)
		before, err := scanWarehouse(tx.QueryRow(ctx, `SELECT `+warehouseCols+` FROM core.warehouses
			WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL FOR UPDATE`, id, who.CompanyID))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The warehouse")
		}
		if err != nil {
			return err
		}
		if before.Version != in.Version {
			return errVersion("The warehouse")
		}
		if err := branchInCompany(ctx, tx, in.BranchID, who.CompanyID); err != nil {
			return err
		}
		active := before.IsActive
		if in.IsActive != nil {
			active = *in.IsActive
		}
		out, err = scanWarehouse(tx.QueryRow(ctx, `
			UPDATE core.warehouses SET branch_id = $2, code = $3, name = $4, kind = $5, bin_depth = $6, is_active = $7,
				updated_at = now(), updated_by = $8, version = version + 1
			WHERE id = $1 RETURNING `+warehouseCols,
			id, in.BranchID, in.Code, in.Name, in.Kind, in.BinDepth, active, who.UserID))
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, "core.warehouse", id, audit.ActionUpdate, before, out)
	})
	return out, err
}
