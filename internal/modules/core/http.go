package core

import (
	"crypto/subtle"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"context"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// HTTP serves the core endpoints.
type HTTP struct {
	Svc *Service
	// PlatformToken guards POST /platform/tenants. Empty disables the endpoint.
	PlatformToken string
	// SensitiveByUser throttles password resets (nil: no limit).
	SensitiveByUser func(http.Handler) http.Handler
}

// NewHTTP wires the core module for HTTP.
func NewHTTP(d httpx.Deps, authSvc *auth.Service, platformToken string) *HTTP {
	return &HTTP{Svc: &Service{Pool: d.Pool, Auth: authSvc}, PlatformToken: platformToken}
}

// MountPlatform registers platform-level endpoints (no tenant access token). They accept the static
// bootstrap token (X-Platform-Token) or an operator's platform access token (two-factor sign-in).
func (h *HTTP) MountPlatform(r chi.Router) {
	guard := h.staticPlatformGuard
	if h.Svc.Auth != nil {
		guard = h.Svc.Auth.RequirePlatform(h.PlatformToken)
	}
	r.With(guard).Post("/platform/tenants", h.provision)
	r.With(guard).Get("/platform/industry-templates", h.listIndustryTemplates)
	// Operator console (platform_accounts.go): accounts, their companies and modules.
	r.With(guard).Get("/platform/tenants", h.listTenants)
	r.With(guard).Get("/platform/tenants/{id}", h.getTenant)
	r.With(guard).Get("/platform/tenants/{id}/companies", h.listTenantCompanies)
	r.With(guard).Post("/platform/tenants/{id}/companies", h.addTenantCompany)
	r.With(guard).Put("/platform/tenants/{id}/companies/{companyId}/modules", h.setCompanyModules)
	r.With(guard).Post("/platform/tenants/{id}/session", h.startOperatorSession)
	// Plans and account status (S2, ADR-0045).
	r.With(guard).Get("/platform/plans", h.listPlans)
	r.With(guard).Put("/platform/tenants/{id}/plan", h.setTenantPlan)
	r.With(guard).Put("/platform/tenants/{id}/status", h.setTenantStatus)
}

func (h *HTTP) staticPlatformGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("X-Platform-Token")
		if h.PlatformToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(h.PlatformToken)) != 1 {
			httpx.Error(w, r, apperr.Forbidden("forbidden", "Creating accounts needs a valid platform token."))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Mount registers the tenant endpoints. It satisfies httpx.Module.
func (h *HTTP) Mount(r chi.Router, _ httpx.Deps) {
	r.With(auth.Require(PermRoleView)).Get("/permissions", h.listPermissions)

	r.Route("/companies", func(r chi.Router) {
		r.With(auth.Authenticated).Get("/", h.listCompanies) // filtered to the caller's companies (company switcher)
		r.With(auth.Require(PermCompanyCreate)).Post("/", h.createCompany)
		r.With(auth.Require(PermCompanyView)).Get("/{id}", h.getCompany)
		r.With(auth.Require(PermCompanyEdit)).Put("/{id}", h.updateCompany)
	})

	r.Group(func(r chi.Router) {
		r.Use(auth.RequireCompany)
		r.With(auth.Require(PermBranchView)).Get("/branches", h.listBranches)
		r.With(auth.Require(PermBranchCreate)).Post("/branches", h.createBranch)
		r.With(auth.Require(PermBranchEdit)).Put("/branches/{id}", h.updateBranch)
		r.With(auth.Require(PermBranchDelete)).Delete("/branches/{id}", h.deleteBranch)

		r.With(auth.Require(PermWarehouseView)).Get("/warehouses", h.listWarehouses)
		r.With(auth.Require(PermWarehouseCreate)).Post("/warehouses", h.createWarehouse)
		r.With(auth.Require(PermWarehouseEdit)).Put("/warehouses/{id}", h.updateWarehouse)

		r.With(auth.Require(PermFiscalPeriodView)).Get("/fiscal-periods", h.listPeriods)
		r.With(auth.Require(PermFiscalPeriodClose)).Post("/fiscal-periods/{id}/close", h.closePeriod)
		r.With(auth.Require(PermFiscalPeriodReopen)).Post("/fiscal-periods/{id}/reopen", h.reopenPeriod)
	})

	r.Route("/users", func(r chi.Router) {
		r.With(auth.Require(PermUserView)).Get("/", h.listUsers)
		r.With(auth.Require(PermUserCreate)).Post("/", h.createUser)
		r.With(auth.Require(PermUserView)).Get("/{id}", h.getUser)
		r.With(auth.Require(PermUserEdit)).Put("/{id}", h.updateUser)
		r.With(auth.Require(PermUserResetPassword), h.sensitive).Post("/{id}/reset-password", h.resetPassword)
		r.With(auth.Require(PermUserView)).Get("/{id}/roles", h.listUserRoles)
		r.With(auth.Require(PermUserEdit)).Post("/{id}/roles", h.assignRole)
		r.With(auth.Require(PermUserEdit)).Delete("/{id}/roles/{assignmentId}", h.removeRole)
		r.With(auth.Require(PermUserResetPassword)).Delete("/{id}/mfa", h.resetMFA)
		r.With(auth.Require(PermUserResetPassword)).Delete("/{id}/pin", h.resetPIN)
	})

	// The company admin switches the company's modules within the account's plan (S2, ADR-0045).
	r.With(auth.RequireCompany, auth.Require(PermCompanyView)).Get("/company/setup", h.getCompanySetup)
	r.With(auth.RequireCompany, auth.Require(PermSettingsManage)).Get("/company/modules", h.getCompanyModules)
	r.With(auth.RequireCompany, auth.Require(PermSettingsManage)).Put("/company/modules", h.setOwnCompanyModules)

	r.With(auth.RequireAny(PermSettingsManage, PermRoleView)).Get("/security/mfa-policy", h.getMFAPolicy)
	r.With(auth.Require(PermSettingsManage)).Put("/security/mfa-policy", h.setMFAPolicy)

	r.With(auth.RequireCompany, auth.Require(PermJobRunView)).Get("/core/job-runs", h.listJobRuns)

	h.mountAttachments(r)
	h.mountAPIKeys(r)
	h.mountWebhooks(r)
	r.With(auth.Authenticated).Get("/industry-templates", h.listIndustryTemplates) // onboarding wizard and company form

	r.Route("/roles", func(r chi.Router) {
		r.With(auth.Require(PermRoleView)).Get("/", h.listRoles)
		r.With(auth.Require(PermRoleCreate)).Post("/", h.createRole)
		r.With(auth.Require(PermRoleEdit)).Put("/{id}", h.updateRole)
		r.With(auth.Require(PermRoleDelete)).Delete("/{id}", h.deleteRole)
	})

	r.With(auth.Require(PermAuditLogView)).Get("/audit/log", h.listAudit)
}

// respond writes v or the error.
func respond(w http.ResponseWriter, r *http.Request, status int, v any, err error) {
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	httpx.JSON(w, status, v)
}

func (h *HTTP) provision(w http.ResponseWriter, r *http.Request) {
	var in ProvisionInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	res, err := Provision(r.Context(), h.Svc.Pool, in)
	respond(w, r, http.StatusCreated, res, err)
}

func (h *HTTP) listPermissions(w http.ResponseWriter, r *http.Request) {
	httpx.JSON(w, http.StatusOK, map[string]any{"items": GrantablePermissions()})
}

// ---- companies ----

func (h *HTTP) listCompanies(w http.ResponseWriter, r *http.Request) {
	id, _ := tenancy.From(r.Context())
	all, allowed := true, []uuid.UUID(nil)
	if h.Svc.Auth != nil {
		az, err := h.Svc.Auth.Resolve(r.Context(), id.TenantID, id.UserID, uuid.Nil)
		if err != nil {
			httpx.Error(w, r, err)
			return
		}
		all, allowed = az.AllCompany, az.CompanyIDs
	}
	items, err := h.Svc.ListCompanies(r.Context(), all, allowed)
	respond(w, r, http.StatusOK, httpx.Page[Company]{Items: items}, err)
}

// companyVisible hides companies the caller has no role in (404, so ids cannot be probed).
func (h *HTTP) companyVisible(r *http.Request, companyID uuid.UUID) error {
	if h.Svc.Auth == nil {
		return nil
	}
	id, _ := tenancy.From(r.Context())
	az, err := h.Svc.Auth.Resolve(r.Context(), id.TenantID, id.UserID, companyID)
	if err != nil {
		return err
	}
	if !az.HasAccess {
		return apperr.NotFound("The company")
	}
	return nil
}

func (h *HTTP) createCompany(w http.ResponseWriter, r *http.Request) {
	var in CompanyInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	c, err := h.Svc.CreateCompany(r.Context(), in)
	respond(w, r, http.StatusCreated, c, err)
}

func (h *HTTP) getCompany(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err == nil {
		err = h.companyVisible(r, id)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	c, err := h.Svc.GetCompany(r.Context(), id)
	respond(w, r, http.StatusOK, c, err)
}

func (h *HTTP) updateCompany(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err == nil {
		err = h.companyVisible(r, id)
	}
	var in CompanyInput
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	c, err := h.Svc.UpdateCompany(r.Context(), id, in)
	respond(w, r, http.StatusOK, c, err)
}

// ---- branches ----

func (h *HTTP) listBranches(w http.ResponseWriter, r *http.Request) {
	items, err := h.Svc.ListBranches(r.Context())
	respond(w, r, http.StatusOK, httpx.Page[Branch]{Items: items}, err)
}

func (h *HTTP) createBranch(w http.ResponseWriter, r *http.Request) {
	var in BranchInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	b, err := h.Svc.CreateBranch(r.Context(), in)
	respond(w, r, http.StatusCreated, b, err)
}

func (h *HTTP) updateBranch(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	var in BranchInput
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	b, err := h.Svc.UpdateBranch(r.Context(), id, in)
	respond(w, r, http.StatusOK, b, err)
}

func versionParam(r *http.Request) (int, error) {
	q := r.URL.Query().Get("version")
	v := 0
	for _, ch := range q {
		if ch < '0' || ch > '9' || v > 1<<28 {
			return 0, apperr.Validation("invalid_query", "Query parameter \"version\" must be a number.")
		}
		v = v*10 + int(ch-'0')
	}
	if q == "" {
		return 0, apperr.Validation("version_required", "Send the version you read as ?version=.")
	}
	return v, nil
}

func (h *HTTP) deleteBranch(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	var version int
	if err == nil {
		version, err = versionParam(r)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	respond(w, r, http.StatusNoContent, nil, h.Svc.DeleteBranch(r.Context(), id, version))
}

// ---- warehouses ----

func (h *HTTP) listWarehouses(w http.ResponseWriter, r *http.Request) {
	branchID, err := httpx.QueryUUID(r, "branch_id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	items, err := h.Svc.ListWarehouses(r.Context(), branchID)
	respond(w, r, http.StatusOK, httpx.Page[Warehouse]{Items: items}, err)
}

func (h *HTTP) createWarehouse(w http.ResponseWriter, r *http.Request) {
	var in WarehouseInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	wh, err := h.Svc.CreateWarehouse(r.Context(), in)
	respond(w, r, http.StatusCreated, wh, err)
}

func (h *HTTP) updateWarehouse(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	var in WarehouseInput
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	wh, err := h.Svc.UpdateWarehouse(r.Context(), id, in)
	respond(w, r, http.StatusOK, wh, err)
}

// ---- fiscal periods ----

func (h *HTTP) listPeriods(w http.ResponseWriter, r *http.Request) {
	items, err := h.Svc.ListFiscalPeriods(r.Context())
	respond(w, r, http.StatusOK, httpx.Page[FiscalPeriod]{Items: items}, err)
}

type closeRequest struct {
	// Soft keeps the period open to users with acct.period.post_closed.
	Soft bool `json:"soft"`
}

func (h *HTTP) closePeriod(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	var in closeRequest
	if err == nil && r.ContentLength != 0 {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	status := "closed"
	if in.Soft {
		status = "soft_closed"
	}
	p, err := h.Svc.SetPeriodStatus(r.Context(), id, status)
	respond(w, r, http.StatusOK, p, err)
}

func (h *HTTP) reopenPeriod(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	p, err := h.Svc.SetPeriodStatus(r.Context(), id, "open")
	respond(w, r, http.StatusOK, p, err)
}

// ---- users ----

func (h *HTTP) listUsers(w http.ResponseWriter, r *http.Request) {
	limit, err := httpx.Limit(r, 50, 200)
	var cur struct {
		ID uuid.UUID `json:"id"`
	}
	if err == nil {
		_, err = httpx.DecodeCursor(r, &cur)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	items, err := h.Svc.ListUsers(r.Context(), r.URL.Query().Get("q"), cur.ID, limit+1)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.Page[User]{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		cur.ID = page.Items[limit-1].ID
		page.NextCursor = httpx.EncodeCursor(cur)
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *HTTP) createUser(w http.ResponseWriter, r *http.Request) {
	var in UserInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	u, err := h.Svc.CreateUser(r.Context(), in)
	respond(w, r, http.StatusCreated, u, err)
}

func (h *HTTP) getUser(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	u, err := h.Svc.GetUser(r.Context(), id)
	respond(w, r, http.StatusOK, u, err)
}

func (h *HTTP) updateUser(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	var in UserInput
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	u, err := h.Svc.UpdateUser(r.Context(), id, in)
	respond(w, r, http.StatusOK, u, err)
}

func (h *HTTP) resetPassword(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	var in struct {
		Password string `json:"password"`
	}
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	respond(w, r, http.StatusNoContent, nil, h.Svc.ResetPassword(r.Context(), id, in.Password))
}

func (h *HTTP) listUserRoles(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	items, err := h.Svc.ListUserRoles(r.Context(), id)
	respond(w, r, http.StatusOK, httpx.Page[RoleAssignment]{Items: items}, err)
}

func (h *HTTP) assignRole(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	var in struct {
		RoleID      uuid.UUID  `json:"role_id"`
		CompanyID   *uuid.UUID `json:"company_id"`
		BranchID    *uuid.UUID `json:"branch_id"`
		WarehouseID *uuid.UUID `json:"warehouse_id"`
	}
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	ra, err := h.Svc.AssignRole(r.Context(), id, RoleAssignment{RoleID: in.RoleID, CompanyID: in.CompanyID, BranchID: in.BranchID, WarehouseID: in.WarehouseID})
	respond(w, r, http.StatusCreated, ra, err)
}

func (h *HTTP) removeRole(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	var aid uuid.UUID
	if err == nil {
		aid, err = httpx.PathUUID(r, "assignmentId")
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	respond(w, r, http.StatusNoContent, nil, h.Svc.RemoveRole(r.Context(), id, aid))
}

func (h *HTTP) resetMFA(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err == nil {
		err = h.Svc.ResetMFA(r.Context(), id)
	}
	respond(w, r, http.StatusNoContent, nil, err)
}

func (h *HTTP) resetPIN(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err == nil {
		err = h.Svc.ResetPIN(r.Context(), id)
	}
	respond(w, r, http.StatusNoContent, nil, err)
}

func (h *HTTP) getMFAPolicy(w http.ResponseWriter, r *http.Request) {
	p, err := h.Svc.GetMFAPolicy(r.Context())
	respond(w, r, http.StatusOK, p, err)
}

func (h *HTTP) setMFAPolicy(w http.ResponseWriter, r *http.Request) {
	var in MFAPolicy
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	p, err := h.Svc.SetMFAPolicy(r.Context(), in)
	respond(w, r, http.StatusOK, p, err)
}

// ---- roles ----

func (h *HTTP) listRoles(w http.ResponseWriter, r *http.Request) {
	items, err := h.Svc.ListRoles(r.Context())
	respond(w, r, http.StatusOK, httpx.Page[Role]{Items: items}, err)
}

func (h *HTTP) createRole(w http.ResponseWriter, r *http.Request) {
	var in RoleInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	role, err := h.Svc.CreateRole(r.Context(), in)
	respond(w, r, http.StatusCreated, role, err)
}

func (h *HTTP) updateRole(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	var in RoleInput
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	role, err := h.Svc.UpdateRole(r.Context(), id, in)
	respond(w, r, http.StatusOK, role, err)
}

func (h *HTTP) deleteRole(w http.ResponseWriter, r *http.Request) {
	id, err := httpx.PathUUID(r, "id")
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	respond(w, r, http.StatusNoContent, nil, h.Svc.DeleteRole(r.Context(), id))
}

// ---- audit log ----

type auditCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

func (h *HTTP) listAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := httpx.Limit(r, 50, 200)
	f := audit.Filter{Entity: q.Get("entity"), Action: q.Get("action"), Limit: limit + 1}
	if err == nil {
		f.EntityID, err = httpx.QueryUUID(r, "entity_id")
	}
	if err == nil {
		f.UserID, err = httpx.QueryUUID(r, "user_id")
	}
	parseTime := func(name string) (time.Time, error) {
		s := q.Get(name)
		if s == "" {
			return time.Time{}, nil
		}
		if t, e := time.Parse(time.RFC3339, s); e == nil {
			return t, nil
		}
		if t, e := time.Parse("2006-01-02", s); e == nil {
			return t, nil
		}
		return time.Time{}, apperr.Validation("invalid_query", "Query parameter %q must be a date (YYYY-MM-DD) or an RFC 3339 time.", name)
	}
	if err == nil {
		f.From, err = parseTime("from")
	}
	if err == nil {
		f.To, err = parseTime("to")
	}
	var cur auditCursor
	if err == nil {
		var ok bool
		if ok, err = httpx.DecodeCursor(r, &cur); ok {
			f.BeforeAt, f.BeforeID = cur.At, cur.ID
		}
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	var items []audit.Entry
	err = tenancy.WithTx(r.Context(), h.Svc.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		items, err = audit.List(ctx, tx, f)
		return err
	})
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	page := httpx.Page[audit.Entry]{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		page.NextCursor = httpx.EncodeCursor(auditCursor{At: last.OccurredAt, ID: last.ID})
	}
	httpx.JSON(w, http.StatusOK, page)
}

// sensitive applies SensitiveByUser when it is set.
func (h *HTTP) sensitive(next http.Handler) http.Handler {
	if h.SensitiveByUser == nil {
		return next
	}
	return h.SensitiveByUser(next)
}
