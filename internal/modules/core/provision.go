package core

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/events"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// CompanySeeder loads a module's default masters into a new company (chart of accounts, units,
// reason codes…). It runs inside the transaction that creates the company, with RLS set to the tenant.
// A seeder must be idempotent per company.
type CompanySeeder func(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID) error

type namedSeeder struct {
	name string
	fn   CompanySeeder
}

var (
	seedersMu sync.RWMutex
	seeders   []namedSeeder
)

// RegisterCompanySeeder adds a seeder. Modules call it from an init function or from main before
// the first company is created. Seeders run in registration order. Registering a name twice
// replaces the earlier seeder.
func RegisterCompanySeeder(name string, fn CompanySeeder) {
	seedersMu.Lock()
	defer seedersMu.Unlock()
	for i := range seeders {
		if seeders[i].name == name {
			seeders[i].fn = fn
			return
		}
	}
	seeders = append(seeders, namedSeeder{name, fn})
}

func runSeeders(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID) error {
	seedersMu.RLock()
	list := append([]namedSeeder(nil), seeders...)
	seedersMu.RUnlock()
	for _, s := range list {
		if err := s.fn(ctx, tx, tenantID, companyID); err != nil {
			return fmt.Errorf("company seeder %q: %w", s.name, err)
		}
	}
	return nil
}

var (
	slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}[a-z0-9]$`)
	codeRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,19}$`)
	currRe = regexp.MustCompile(`^[A-Z]{3}$`)
)

// ProvisionInput describes a new tenant with its first company and owner user.
type ProvisionInput struct {
	TenantName       string `json:"tenant_name"`
	Slug             string `json:"slug"`
	CompanyName      string `json:"company_name"`
	CompanyCode      string `json:"company_code"`
	BaseCurrency     string `json:"base_currency"`
	Country          string `json:"country"`
	Timezone         string `json:"timezone"`
	IndustryTemplate string `json:"industry_template"`
	OwnerName        string `json:"owner_name"`
	OwnerEmail       string `json:"owner_email"`
	OwnerPassword    string `json:"owner_password"`
	// Modules are the areas the first company may use (keys of ModuleKeys; quick_flows is always
	// on). Left out: the industry template's modules, or every module without a template.
	Modules []string `json:"modules"`
	// Plan is the subscription plan by code (S2, ADR-0045): limits and the modules allowed. Empty: no plan, no limits.
	Plan string `json:"plan"`
}

// ProvisionResult identifies what was created.
type ProvisionResult struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	Slug        string    `json:"slug"`
	CompanyID   uuid.UUID `json:"company_id"`
	BranchID    uuid.UUID `json:"branch_id"`
	WarehouseID uuid.UUID `json:"warehouse_id"`
	OwnerUserID uuid.UUID `json:"owner_user_id"`
}

func (in *ProvisionInput) normalise() error {
	in.TenantName = strings.TrimSpace(in.TenantName)
	in.Slug = strings.ToLower(strings.TrimSpace(in.Slug))
	in.CompanyName = strings.TrimSpace(in.CompanyName)
	in.CompanyCode = strings.ToUpper(strings.TrimSpace(in.CompanyCode))
	in.BaseCurrency = strings.ToUpper(strings.TrimSpace(in.BaseCurrency))
	in.OwnerEmail = strings.ToLower(strings.TrimSpace(in.OwnerEmail))
	in.OwnerName = strings.TrimSpace(in.OwnerName)
	if in.CompanyName == "" {
		in.CompanyName = in.TenantName
	}
	if in.CompanyCode == "" {
		in.CompanyCode = "MAIN"
	}
	if in.BaseCurrency == "" {
		in.BaseCurrency = "PKR"
	}
	if in.Timezone == "" {
		in.Timezone = "Asia/Karachi"
	}
	fields := map[string]string{}
	if in.TenantName == "" {
		fields["tenant_name"] = "required"
	}
	if !slugRe.MatchString(in.Slug) {
		fields["slug"] = "3–50 characters: lowercase letters, digits and hyphens"
	}
	if !codeRe.MatchString(in.CompanyCode) {
		fields["company_code"] = "1–20 letters, digits, hyphen or underscore"
	}
	if !currRe.MatchString(in.BaseCurrency) {
		fields["base_currency"] = "three-letter currency code"
	}
	if in.Country != "" && len(in.Country) != 2 {
		fields["country"] = "two-letter country code"
	}
	if _, err := time.LoadLocation(in.Timezone); err != nil {
		fields["timezone"] = "unknown time zone"
	}
	if !validEmail(in.OwnerEmail) {
		fields["owner_email"] = "not a valid email address"
	}
	if in.OwnerName == "" {
		fields["owner_name"] = "required"
	}
	if k, bad := unknownModule(in.Modules); bad {
		fields["modules"] = "unknown module " + k
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_input", "Some fields are not valid.")
		e.Fields = fields
		return e
	}
	return auth.ValidatePassword(in.OwnerPassword)
}

func validEmail(s string) bool {
	at := strings.IndexByte(s, '@')
	return at > 0 && at < len(s)-3 && strings.Contains(s[at:], ".") && !strings.ContainsAny(s, " \t\r\n") && len(s) <= 254
}

var currencyNames = map[string][2]string{
	"PKR": {"Pakistani Rupee", "Rs"}, "USD": {"US Dollar", "$"}, "EUR": {"Euro", "€"}, "GBP": {"Pound Sterling", "£"},
	"AED": {"UAE Dirham", "AED"}, "SAR": {"Saudi Riyal", "SAR"}, "INR": {"Indian Rupee", "₹"},
}

// Provision creates a tenant, its first company (with HQ branch, MAIN warehouse, currency, fiscal
// year and periods), the default roles and the owner user, then runs the registered company seeders.
// Everything commits together or not at all.
func Provision(ctx context.Context, pool *pgxpool.Pool, in ProvisionInput) (ProvisionResult, error) {
	if err := in.normalise(); err != nil {
		return ProvisionResult{}, err
	}
	hash, err := auth.HashPassword(in.OwnerPassword)
	if err != nil {
		return ProvisionResult{}, err
	}
	// Chosen modules go in as company settings, which win over the industry template's.
	settings, err := moduleSettings(in.Modules)
	if err != nil {
		return ProvisionResult{}, err
	}
	res := ProvisionResult{TenantID: ids.New(), Slug: in.Slug, OwnerUserID: ids.New()}

	// The tenant row lives outside RLS, so it is written in the same transaction right after the
	// tenant setting is applied: WithTx sets app.tenant_id to the new id before fn runs.
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: res.TenantID, UserID: res.OwnerUserID})
	err = tenancy.WithTx(tctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var planID *uuid.UUID
		if code := strings.TrimSpace(in.Plan); code != "" {
			var id uuid.UUID
			err := tx.QueryRow(ctx, `SELECT id FROM platform.plans WHERE code = $1 AND active`, code).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				e := apperr.Validation("unknown_plan", "There is no plan %q.", code)
				e.Fields = map[string]string{"plan": "unknown"}
				return e
			}
			if err != nil {
				return err
			}
			planID = &id
		}
		if _, err := tx.Exec(ctx, `INSERT INTO platform.tenants (id, name, slug, status, plan_id) VALUES ($1, $2, $3, 'active', $4)`,
			res.TenantID, in.TenantName, in.Slug, planID); err != nil {
			if isUnique(err) {
				e := apperr.Conflict("slug_taken", "The address %q is already used by another account.", in.Slug)
				e.Fields = map[string]string{"slug": "already taken"}
				return e
			}
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO core.users (id, tenant_id, email, password_hash, full_name, created_by)
			VALUES ($1, $2, $3, $4, $5, $1)`, res.OwnerUserID, res.TenantID, in.OwnerEmail, hash, in.OwnerName); err != nil {
			return err
		}
		var ownerRoleID uuid.UUID
		for _, dr := range DefaultRoles() {
			roleID := ids.New()
			if dr.Code == "owner" {
				ownerRoleID = roleID
			}
			if _, err := tx.Exec(ctx, `INSERT INTO core.roles (id, tenant_id, code, name, is_system) VALUES ($1, $2, $3, $4, true)`,
				roleID, res.TenantID, dr.Code, dr.Name); err != nil {
				return err
			}
			if err := insertRolePermissions(ctx, tx, res.TenantID, roleID, dr.Permissions); err != nil {
				return err
			}
		}
		// Tenant-wide owner: company_id NULL means every company, present and future.
		if _, err := tx.Exec(ctx, `INSERT INTO core.user_roles (id, tenant_id, user_id, role_id) VALUES ($1, $2, $3, $4)`,
			ids.New(), res.TenantID, res.OwnerUserID, ownerRoleID); err != nil {
			return err
		}
		c, err := createCompanyTx(ctx, tx, CompanyInput{
			Code: in.CompanyCode, Name: in.CompanyName, BaseCurrency: in.BaseCurrency, Country: in.Country,
			Timezone: in.Timezone, IndustryTemplate: in.IndustryTemplate, FiscalYearStartMonth: 1, Settings: settings,
		})
		if err != nil {
			return err
		}
		res.CompanyID, res.BranchID, res.WarehouseID = c.ID, c.branchID, c.warehouseID
		after := map[string]any{"name": in.TenantName, "slug": in.Slug, "owner_email": in.OwnerEmail}
		if c, ok := auth.PlatformCallerFrom(ctx); ok && c.AdminID != uuid.Nil {
			after["created_by_operator"] = c.AdminID
		}
		if err := audit.Write(ctx, tx, "platform.tenant", res.TenantID, audit.ActionCreate, nil, after); err != nil {
			return err
		}
		return events.Emit(ctx, tx, "platform.tenant.provisioned", "platform.tenant", res.TenantID, res)
	})
	if err != nil {
		return ProvisionResult{}, err
	}
	return res, nil
}

func insertRolePermissions(ctx context.Context, tx pgx.Tx, tenantID, roleID uuid.UUID, perms []string) error {
	if len(perms) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO core.role_permissions (tenant_id, role_id, permission)
		SELECT $1, $2, p FROM unnest($3::text[]) AS p
		ON CONFLICT DO NOTHING`, tenantID, roleID, perms)
	return err
}

// fiscalYearFor returns the fiscal year that contains now for a year starting in startMonth.
func fiscalYearFor(now time.Time, startMonth int) (start, end time.Time, name string) {
	y := now.Year()
	if int(now.Month()) < startMonth {
		y--
	}
	start = time.Date(y, time.Month(startMonth), 1, 0, 0, 0, 0, time.UTC)
	end = start.AddDate(1, 0, -1)
	if startMonth == 1 {
		name = fmt.Sprintf("FY%d", y)
	} else {
		name = fmt.Sprintf("FY%d-%02d", y, (y+1)%100)
	}
	return start, end, name
}

// createFiscalYearTx creates a fiscal year with 12 monthly periods.
func createFiscalYearTx(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, start, end time.Time, name string) (uuid.UUID, error) {
	fyID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO core.fiscal_years (id, tenant_id, company_id, name, start_date, end_date) VALUES ($1, $2, $3, $4, $5, $6)`,
		fyID, tenantID, companyID, name, start, end); err != nil {
		return uuid.Nil, err
	}
	for i := 0; i < 12; i++ {
		ps := start.AddDate(0, i, 0)
		pe := ps.AddDate(0, 1, -1)
		if _, err := tx.Exec(ctx, `
			INSERT INTO core.fiscal_periods (id, tenant_id, company_id, fiscal_year_id, period_no, start_date, end_date)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, ids.New(), tenantID, companyID, fyID, i+1, ps, pe); err != nil {
			return uuid.Nil, err
		}
	}
	return fyID, nil
}
