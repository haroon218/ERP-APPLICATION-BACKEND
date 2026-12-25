package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/plans"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// The operator console (platform super admin): the list of company accounts (tenants), the
// companies of an account with the areas (modules) each may use, adding a company to an account
// and switching a company's modules. The routes have the guard of POST /platform/tenants.
//
// platform.tenants is not a tenant table (no RLS) and is read with the pool. Companies are tenant
// data: they are read and written in tenancy.WithTx under the account's tenant id, as Provision does.
// The acting user of such a transaction is nobody (uuid.Nil): the operator is not a user of the
// account, so the audit entries name the operator in by_operator instead.

// TenantSummary is a company account in the operator's list.
type TenantSummary struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Slug      string    `json:"slug"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// TenantDetail is one company account with the sign-ins that hold its owner role.
type TenantDetail struct {
	TenantSummary
	// OwnerEmails are the users holding the owner role (the first ten, oldest first).
	OwnerEmails []string `json:"owner_emails"`
	AccountPlan
}

// PlatformCompany is a company of an account as the operator sees it.
type PlatformCompany struct {
	ID               uuid.UUID `json:"id"`
	Code             string    `json:"code"`
	Name             string    `json:"name"`
	BaseCurrency     string    `json:"base_currency"`
	Timezone         string    `json:"timezone"`
	IndustryTemplate *string   `json:"industry_template,omitempty"`
	// Modules are the areas the company may use: keys of ModuleKeys, in that order. quick_flows is
	// always on. A company without a modules setting (made before modules were switched) has all on.
	Modules   []string  `json:"modules"`
	Version   int       `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	// AddedRoles names the job roles that switching modules on just added to the account (S3, ADR-0046).
	AddedRoles []string `json:"added_roles,omitempty"`
}

// PlatformCompanyInput adds a company to an existing account.
type PlatformCompanyInput struct {
	Code                 string `json:"code"`
	Name                 string `json:"name"`
	LegalName            string `json:"legal_name"`
	BaseCurrency         string `json:"base_currency"`
	TaxID                string `json:"tax_id"`
	Country              string `json:"country"`
	Timezone             string `json:"timezone"`
	IndustryTemplate     string `json:"industry_template"`
	FiscalYearStartMonth int    `json:"fiscal_year_start_month"`
	// Modules are the areas the company may use (keys of ModuleKeys). Left out: the industry
	// template's modules, or every module without a template.
	Modules []string `json:"modules"`
}

// ModulesInput sets the areas a company may use. Version, when not 0, must be the company's
// current version (optimistic lock).
type ModulesInput struct {
	Modules []string `json:"modules"`
	Version int      `json:"version"`
}

// OperatorSessionInput opens a session in which the operator manages an account.
type OperatorSessionInput struct {
	// Reason is kept in platform.impersonations (support ticket, onboarding …).
	Reason string `json:"reason"`
}

// OperatorSession is a short tenant access token for the account's system user (ADR-0032). The
// operator works in the account's own screens with it: companies, branches, warehouses, users,
// roles and everything else. There is no refresh token; the console asks for a new session.
type OperatorSession struct {
	AccessToken string        `json:"access_token"`
	TokenType   string        `json:"token_type"`
	ExpiresIn   int           `json:"expires_in"`
	Tenant      TenantSummary `json:"tenant"`
}

// systemUserEmail names the operator's system user in every account (not a mailbox).
const systemUserEmail = "super-admin@platform.invalid"

// StartOperatorSession lets the signed-in operator manage an account: it makes sure the account has
// its system user, records the session in platform.impersonations and issues the access token.
// The static bootstrap token cannot do this: a person must be named.
func (s *Service) StartOperatorSession(ctx context.Context, tenantID uuid.UUID, in OperatorSessionInput) (OperatorSession, error) {
	caller, ok := auth.PlatformCallerFrom(ctx)
	if !ok || caller.AdminID == uuid.Nil {
		return OperatorSession{}, apperr.Forbidden("operator_only", "Sign in as an operator to manage an account.")
	}
	if s.Auth == nil {
		return OperatorSession{}, errors.New("core: operator sessions need the auth service")
	}
	out := OperatorSession{TokenType: "Bearer"}
	var userID uuid.UUID
	err := s.tenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		t := &out.Tenant
		if err := tx.QueryRow(ctx, `SELECT id, name, slug, status, created_at FROM platform.tenants WHERE id = $1`, tenantID).
			Scan(&t.ID, &t.Name, &t.Slug, &t.Status, &t.CreatedAt); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT id FROM core.users WHERE tenant_id = $1 AND is_system`, tenantID).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			// The password hash is not a hash: nothing verifies against it, and sign-in skips
			// system users anyway.
			userID = ids.New()
			_, err = tx.Exec(ctx, `INSERT INTO core.users (id, tenant_id, email, password_hash, full_name, is_system)
				VALUES ($1, $2, $3, '!', 'Platform super admin', true)`, userID, tenantID, systemUserEmail)
		}
		if err != nil {
			return err
		}
		reason := strings.TrimSpace(in.Reason)
		if reason == "" {
			reason = "manage account"
		}
		_, err = tx.Exec(ctx, `INSERT INTO platform.impersonations (id, admin_id, tenant_id, user_id, reason) VALUES ($1, $2, $3, $4, $5)`,
			ids.New(), caller.AdminID, tenantID, userID, reason)
		return err
	})
	if err != nil {
		return OperatorSession{}, err
	}
	out.AccessToken, out.ExpiresIn, err = s.Auth.IssueOperatorAccess(tenantID, userID)
	return out, err
}

// unknownModule returns the first key of on that is not in ModuleKeys.
func unknownModule(on []string) (string, bool) {
	for _, k := range on {
		if !moduleKeySet[strings.TrimSpace(k)] {
			return k, true
		}
	}
	return "", false
}

// moduleSwitches turns the list of modules to switch on into settings.modules: every known key,
// on or off, with quick_flows always on (the shape industry templates write).
func moduleSwitches(on []string) (map[string]bool, error) {
	if k, bad := unknownModule(on); bad {
		e := apperr.Validation("invalid_input", "Unknown module %q. The modules are: %s.", k, strings.Join(ModuleKeys, ", "))
		e.Fields = map[string]string{"modules": "unknown module " + k}
		return nil, e
	}
	mods := make(map[string]bool, len(ModuleKeys))
	for _, k := range ModuleKeys {
		mods[k] = false
	}
	for _, k := range on {
		mods[strings.TrimSpace(k)] = true
	}
	mods["quick_flows"] = true
	for _, n := range moduleNeeds {
		if mods[n.module] && !mods[n.needs] {
			e := apperr.Validation("module_needs", "%s", n.why)
			e.Fields = map[string]string{"modules": n.why}
			return nil, e
		}
	}
	return mods, nil
}

// moduleNeeds lists the modules that do nothing without another one: table orders are taken on the till, and
// salaries are paid to employees.
var moduleNeeds = []struct{ module, needs, why string }{
	{"restaurant", "pos", "Restaurant needs Point of Sale: orders are taken on the till."},
	{"payroll", "hr", "Payroll needs HR: salaries are paid to its employees."},
}

// moduleSettings is the company settings object that carries the chosen modules ({"modules": …}).
// nil means "not chosen": the industry template decides, or every module stays on.
func moduleSettings(on []string) (json.RawMessage, error) {
	if on == nil {
		return nil, nil
	}
	mods, err := moduleSwitches(on)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"modules": mods})
}

// modulesOn reads settings.modules as the list of modules switched on, in ModuleKeys order.
func modulesOn(settings []byte) []string {
	var s struct {
		Modules map[string]bool `json:"modules"`
	}
	_ = json.Unmarshal(settings, &s) // not an object: treated as no modules setting
	out := make([]string, 0, len(ModuleKeys))
	for _, k := range ModuleKeys {
		if s.Modules == nil || s.Modules[k] || k == "quick_flows" {
			out = append(out, k)
		}
	}
	return out
}

// byOperator adds the calling operator to an audit payload (nothing for the static platform token).
func byOperator(ctx context.Context, m map[string]any) map[string]any {
	if c, ok := auth.PlatformCallerFrom(ctx); ok && c.AdminID != uuid.Nil {
		m["by_operator"] = c.AdminID
	}
	return m
}

func escapeLikePattern(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

type tenantCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

// ListTenants returns company accounts, newest first, keyset paged on (created_at, id). q matches
// the short name (slug) or the name. after nil starts at the newest.
func (s *Service) ListTenants(ctx context.Context, q string, after *tenantCursor, limit int) ([]TenantSummary, error) {
	var at *time.Time
	afterID := uuid.Nil
	if after != nil {
		at, afterID = &after.At, after.ID
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT id, name, slug, status, created_at FROM platform.tenants
		WHERE ($1 = '' OR slug ILIKE '%' || $1 || '%' OR name ILIKE '%' || $1 || '%')
		  AND ($2::timestamptz IS NULL OR (created_at, id) < ($2::timestamptz, $3::uuid))
		ORDER BY created_at DESC, id DESC LIMIT $4`,
		escapeLikePattern(strings.TrimSpace(q)), at, afterID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (TenantSummary, error) {
		var t TenantSummary
		err := row.Scan(&t.ID, &t.Name, &t.Slug, &t.Status, &t.CreatedAt)
		return t, err
	})
}

// tenantTx runs fn in a transaction of the account, after checking that the account exists and is
// not closed. The transaction has no acting user.
func (s *Service) tenantTx(ctx context.Context, tenantID uuid.UUID, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if tenantID == uuid.Nil {
		return apperr.NotFound("The company account")
	}
	ident := tenancy.Identity{TenantID: tenantID}
	if cur, ok := tenancy.From(ctx); ok && cur.TenantID == tenantID {
		ident.UserID = cur.UserID // a company admin acting on their own account (S2): the audit names them
	}
	tctx := tenancy.WithIdentity(ctx, ident)
	return tenancy.WithTx(tctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM platform.tenants WHERE id = $1`, tenantID).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) || status == "purged" {
			return apperr.NotFound("The company account")
		}
		if err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// GetTenant returns one company account with its owners' emails.
func (s *Service) GetTenant(ctx context.Context, tenantID uuid.UUID) (TenantDetail, error) {
	var out TenantDetail
	err := s.tenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		t := &out.TenantSummary
		if err := tx.QueryRow(ctx, `SELECT id, name, slug, status, created_at FROM platform.tenants WHERE id = $1`, tenantID).
			Scan(&t.ID, &t.Name, &t.Slug, &t.Status, &t.CreatedAt); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT u.email::text FROM core.users u
			WHERE u.tenant_id = $1 AND u.deleted_at IS NULL AND EXISTS (
				SELECT 1 FROM core.user_roles ur JOIN core.roles r ON r.id = ur.role_id
				WHERE ur.user_id = u.id AND r.code = 'owner')
			ORDER BY u.created_at, u.id LIMIT 10`, tenantID)
		if err != nil {
			return err
		}
		if out.OwnerEmails, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		out.AccountPlan, err = accountPlan(ctx, tx, tenantID)
		return err
	})
	return out, err
}

const platformCompanyCols = `id, code, name, base_currency::text, timezone, industry_template, settings, version, created_at`

func scanPlatformCompany(row pgx.Row) (PlatformCompany, error) {
	var c PlatformCompany
	var settings []byte
	err := row.Scan(&c.ID, &c.Code, &c.Name, &c.BaseCurrency, &c.Timezone, &c.IndustryTemplate, &settings, &c.Version, &c.CreatedAt)
	c.Modules = modulesOn(settings)
	return c, err
}

// ListTenantCompanies returns the companies of an account with their modules, by code. An account
// has a handful of companies, so the list comes whole.
func (s *Service) ListTenantCompanies(ctx context.Context, tenantID uuid.UUID) ([]PlatformCompany, error) {
	out := []PlatformCompany{}
	err := s.tenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+platformCompanyCols+` FROM core.companies
			WHERE tenant_id = $1 AND deleted_at IS NULL ORDER BY code, id`, tenantID)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (PlatformCompany, error) { return scanPlatformCompany(row) })
		if err != nil {
			return err
		}
		out = append(out, list...)
		return nil
	})
	return out, err
}

// AddTenantCompany adds a company to an account: the same company creation as the tenant's own
// (HQ branch, MAIN warehouse, currency, fiscal periods, seeders, industry template), with the chosen
// modules. Everything commits together.
func (s *Service) AddTenantCompany(ctx context.Context, tenantID uuid.UUID, in PlatformCompanyInput) (PlatformCompany, error) {
	settings, err := moduleSettings(in.Modules)
	if err != nil {
		return PlatformCompany{}, err
	}
	var out PlatformCompany
	err = s.tenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		c, err := createCompanyTx(ctx, tx, CompanyInput{
			Code: in.Code, Name: in.Name, LegalName: in.LegalName, BaseCurrency: in.BaseCurrency, TaxID: in.TaxID,
			Country: in.Country, Timezone: in.Timezone, IndustryTemplate: in.IndustryTemplate,
			FiscalYearStartMonth: in.FiscalYearStartMonth, Settings: settings,
		})
		if err != nil {
			return err
		}
		out = PlatformCompany{ID: c.ID, Code: c.Code, Name: c.Name, BaseCurrency: c.BaseCurrency, Timezone: c.Timezone,
			IndustryTemplate: c.IndustryTemplate, Modules: modulesOn(c.Settings), Version: c.Version, CreatedAt: c.CreatedAt}
		return audit.Write(ctx, tx, "platform.tenant", tenantID, audit.ActionUpdate, nil, byOperator(ctx, map[string]any{
			"company_added": c.ID, "company_code": c.Code, "modules": out.Modules,
		}))
	})
	if err != nil {
		return PlatformCompany{}, err
	}
	if s.Auth != nil {
		s.Auth.InvalidateTenant(tenantID) // company lists of owners with tenant-wide roles
	}
	return out, nil
}

// SetCompanyModules sets the areas a company of an account may use (super admin). The company's own admin can switch
// them off and on again afterwards, but never add another.
func (s *Service) SetCompanyModules(ctx context.Context, tenantID, companyID uuid.UUID, in ModulesInput) (PlatformCompany, error) {
	return s.setCompanyModules(ctx, tenantID, companyID, in, true)
}

func (s *Service) setCompanyModules(ctx context.Context, tenantID, companyID uuid.UUID, in ModulesInput, operator bool) (PlatformCompany, error) {
	if in.Modules == nil {
		e := apperr.Validation("invalid_input", "Send the modules to switch on (an empty list leaves only the quick flows).")
		e.Fields = map[string]string{"modules": "required"}
		return PlatformCompany{}, e
	}
	mods, err := moduleSwitches(in.Modules)
	if err != nil {
		return PlatformCompany{}, err
	}
	b, err := json.Marshal(mods)
	if err != nil {
		return PlatformCompany{}, err
	}
	var out PlatformCompany
	err = s.tenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var settings []byte
		var version int
		err := tx.QueryRow(ctx, `SELECT settings, version FROM core.companies
			WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE`, companyID, tenantID).Scan(&settings, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The company")
		}
		if err != nil {
			return err
		}
		if in.Version != 0 && in.Version != version {
			return errVersion("The company")
		}
		if err := plans.CheckModules(ctx, tx, tenantID, in.Modules); err != nil {
			return err
		}
		if operator {
			if _, err := tx.Exec(ctx, `UPDATE core.companies SET allowed_modules = $2 WHERE id = $1`, companyID, append([]string{"quick_flows"}, in.Modules...)); err != nil {
				return err
			}
		} else if err := checkAllowed(ctx, tx, tenantID, companyID, in.Modules); err != nil {
			return err
		}
		before := modulesOn(settings)
		out, err = scanPlatformCompany(tx.QueryRow(ctx, `
			UPDATE core.companies SET settings = jsonb_set(settings, '{modules}', $2::jsonb), updated_at = now(), version = version + 1
			WHERE id = $1 RETURNING `+platformCompanyCols, companyID, b))
		if err != nil {
			return err
		}
		if out.AddedRoles, err = switchedOn(ctx, tx, tenantID, companyID, newlyOn(before, out.Modules)); err != nil {
			return err
		}
		after := map[string]any{"modules": out.Modules}
		if len(out.AddedRoles) > 0 {
			after["roles_added"] = out.AddedRoles
		}
		return audit.Write(ctx, tx, "core.company", companyID, audit.ActionUpdate,
			map[string]any{"modules": before}, byOperator(ctx, after))
	})
	if err != nil {
		return PlatformCompany{}, err
	}
	if s.Auth != nil {
		s.Auth.InvalidateTenant(tenantID) // permissions follow the company's modules
	}
	return out, nil
}

// ---- HTTP ----

func (h *HTTP) listTenants(w http.ResponseWriter, r *http.Request) {
	limit, err := httpx.Limit(r, 50, 200)
	var cur tenantCursor
	has := false
	if err == nil {
		has, err = httpx.DecodeCursor(r, &cur)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var after *tenantCursor
	if has {
		after = &cur
	}
	items, err := h.Svc.ListTenants(r.Context(), r.URL.Query().Get("q"), after, limit+1)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.Page[TenantSummary]{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = httpx.EncodeCursor(tenantCursor{At: last.CreatedAt, ID: last.ID})
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *HTTP) getTenant(w http.ResponseWriter, r *http.Request) {
	tenantID, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	t, err := h.Svc.GetTenant(r.Context(), tenantID)
	respond(w, r, http.StatusOK, t, err)
}

func (h *HTTP) listTenantCompanies(w http.ResponseWriter, r *http.Request) {
	tenantID, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	items, err := h.Svc.ListTenantCompanies(r.Context(), tenantID)
	respond(w, r, http.StatusOK, httpx.Page[PlatformCompany]{Items: items}, err)
}

func (h *HTTP) addTenantCompany(w http.ResponseWriter, r *http.Request) {
	tenantID, err := httpx.PathUUID(r, "id")
	var in PlatformCompanyInput
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	c, err := h.Svc.AddTenantCompany(r.Context(), tenantID, in)
	respond(w, r, http.StatusCreated, c, err)
}

func (h *HTTP) startOperatorSession(w http.ResponseWriter, r *http.Request) {
	tenantID, err := httpx.PathUUID(r, "id")
	var in OperatorSessionInput
	if err == nil && r.ContentLength != 0 {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	sess, err := h.Svc.StartOperatorSession(r.Context(), tenantID, in)
	respond(w, r, http.StatusCreated, sess, err)
}

func (h *HTTP) setCompanyModules(w http.ResponseWriter, r *http.Request) {
	tenantID, err := httpx.PathUUID(r, "id")
	var companyID uuid.UUID
	if err == nil {
		companyID, err = httpx.PathUUID(r, "companyId")
	}
	var in ModulesInput
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	c, err := h.Svc.SetCompanyModules(r.Context(), tenantID, companyID, in)
	respond(w, r, http.StatusOK, c, err)
}
