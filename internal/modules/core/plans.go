package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/httpx"
	"github.com/erp/erp/internal/platform/plans"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Plans and account status (S2, ADR-0045). The super admin gives an account a plan (limits and the modules its
// companies may use) and can suspend it; the company admin switches modules on and off within the plan.

// AccountPlan is the plan part of an account as the console shows it.
type AccountPlan struct {
	Plan         *plans.Plan    `json:"plan"` // nil: no plan, no limits
	Usage        map[string]int `json:"usage"`
	StatusReason *string        `json:"status_reason"`
}

// PlanInput sets an account's plan by code; empty removes the plan (no limits).
type PlanInput struct {
	Plan string `json:"plan"`
}

// StatusInput suspends or reactivates an account.
type StatusInput struct {
	Status string `json:"status"` // active, suspended
	Reason string `json:"reason"`
}

// CompanyModules is the company admin's view of the modules: what is on and what the plan allows.
type CompanyModules struct {
	Modules []string `json:"modules"` // switched on, in ModuleKeys order
	Allowed []string `json:"allowed"` // the plan's modules; every module without a plan
	All     []string `json:"all"`     // every module key
	Plan    string   `json:"plan"`    // plan name, empty without a plan
	Version int      `json:"version"`
	// AddedRoles names the job roles the last change added (S3, ADR-0046); only in the answer to a change.
	AddedRoles []string `json:"added_roles,omitempty"`
}

// ListPlans returns the active plans in order.
func (s *Service) ListPlans(ctx context.Context) ([]plans.Plan, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+plans.Cols+` FROM platform.plans p WHERE p.active ORDER BY p.sort_order, p.code`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (plans.Plan, error) { return plans.Scan(r) })
}

func accountPlan(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) (AccountPlan, error) {
	var out AccountPlan
	var err error
	if out.Plan, err = plans.Of(ctx, tx, tenantID); err != nil {
		return out, err
	}
	if out.Usage, err = plans.Usage(ctx, tx, tenantID); err != nil {
		return out, err
	}
	err = tx.QueryRow(ctx, `SELECT status_reason FROM platform.tenants WHERE id = $1`, tenantID).Scan(&out.StatusReason)
	return out, err
}

// SetTenantPlan gives the account a plan. The account may already have more than a new, smaller plan allows
// (nothing is removed; adding more is refused), but its companies' modules must be in the plan: switch the
// others off first.
func (s *Service) SetTenantPlan(ctx context.Context, tenantID uuid.UUID, in PlanInput) (TenantDetail, error) {
	code := strings.TrimSpace(in.Plan)
	err := s.tenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var planID *uuid.UUID
		if code != "" {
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
		var before *string
		if err := tx.QueryRow(ctx, `SELECT p.code FROM platform.tenants t LEFT JOIN platform.plans p ON p.id = t.plan_id WHERE t.id = $1`,
			tenantID).Scan(&before); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE platform.tenants SET plan_id = $2, updated_at = now() WHERE id = $1`, tenantID, planID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT code, settings FROM core.companies WHERE tenant_id = $1 AND deleted_at IS NULL ORDER BY code`, tenantID)
		if err != nil {
			return err
		}
		type co struct {
			code     string
			settings []byte
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (co, error) {
			var c co
			err := r.Scan(&c.code, &c.settings)
			return c, err
		})
		if err != nil {
			return err
		}
		for _, c := range list {
			if err := plans.CheckModules(ctx, tx, tenantID, modulesOn(c.settings)); err != nil {
				if ae, ok := err.(*apperr.Error); ok {
					ae.Detail = "Company " + c.code + ": " + ae.Detail + " Switch those modules off before giving this plan."
				}
				return err
			}
		}
		return audit.Write(ctx, tx, "platform.tenant", tenantID, audit.ActionUpdate,
			map[string]any{"plan": before}, byOperator(ctx, map[string]any{"plan": nz(code)}))
	})
	if err != nil {
		return TenantDetail{}, err
	}
	return s.GetTenant(ctx, tenantID)
}

// SetTenantStatus suspends an account (its users are refused at sign-in and on every request; the super admin
// can still manage it) or makes it active again.
func (s *Service) SetTenantStatus(ctx context.Context, tenantID uuid.UUID, in StatusInput) (TenantDetail, error) {
	in.Status, in.Reason = strings.TrimSpace(in.Status), strings.TrimSpace(in.Reason)
	if in.Status != "active" && in.Status != "suspended" {
		e := apperr.Validation("invalid_input", "Status is active or suspended.")
		e.Fields = map[string]string{"status": "active or suspended"}
		return TenantDetail{}, e
	}
	if in.Status == "suspended" && in.Reason == "" {
		e := apperr.Validation("reason_required", "Say why the account is suspended (unpaid, at the owner's request…).")
		e.Fields = map[string]string{"reason": "required"}
		return TenantDetail{}, e
	}
	err := s.tenantTx(ctx, tenantID, func(ctx context.Context, tx pgx.Tx) error {
		var before string
		if err := tx.QueryRow(ctx, `SELECT status FROM platform.tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&before); err != nil {
			return err
		}
		if before == "cancelled" {
			return apperr.Conflict("account_cancelled", "A cancelled account cannot be changed here.")
		}
		if _, err := tx.Exec(ctx, `UPDATE platform.tenants SET status = $2, status_reason = $3, updated_at = now() WHERE id = $1`,
			tenantID, in.Status, nz(in.Reason)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "platform.tenant", tenantID, audit.ActionUpdate,
			map[string]any{"status": before}, byOperator(ctx, map[string]any{"status": in.Status, "reason": in.Reason}))
	})
	if err != nil {
		return TenantDetail{}, err
	}
	if s.Auth != nil {
		s.Auth.InvalidateTenant(tenantID)
	}
	return s.GetTenant(ctx, tenantID)
}

// fitPlanModules makes a new company's modules fit the account's plan: a company with no modules setting (every
// module) gets the plan's modules; modules chosen or set by the template must be in the plan. It reports whether
// it changed the company.
func fitPlanModules(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID) (bool, error) {
	p, err := plans.Of(ctx, tx, tenantID)
	if err != nil || p == nil || len(p.Modules) == 0 {
		return false, err
	}
	var has bool
	var settings []byte
	if err := tx.QueryRow(ctx, `SELECT settings ? 'modules', settings FROM core.companies WHERE id = $1`, companyID).Scan(&has, &settings); err != nil {
		return false, err
	}
	if has {
		return false, plans.CheckModules(ctx, tx, tenantID, modulesOn(settings))
	}
	var on []string
	for _, k := range ModuleKeys {
		if p.Allows(k) {
			on = append(on, k)
		}
	}
	mods, err := moduleSwitches(on)
	if err != nil {
		return false, err
	}
	b, err := json.Marshal(mods)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE core.companies SET settings = jsonb_set(settings, '{modules}', $2::jsonb) WHERE id = $1`, companyID, b)
	return err == nil, err
}

// GetCompanyModules returns the current company's modules and what its plan allows.
func (s *Service) GetCompanyModules(ctx context.Context) (CompanyModules, error) {
	var out CompanyModules
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		var settings []byte
		err := tx.QueryRow(ctx, `SELECT settings, version FROM core.companies WHERE id = $1 AND deleted_at IS NULL`, id.CompanyID).
			Scan(&settings, &out.Version)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("The company")
		}
		if err != nil {
			return err
		}
		p, err := plans.Of(ctx, tx, id.TenantID)
		if err != nil {
			return err
		}
		out.Modules, out.All = modulesOn(settings), append([]string(nil), ModuleKeys...)
		if out.Allowed, err = allowedModules(ctx, tx, id.CompanyID, p); err != nil {
			return err
		}
		if p != nil {
			out.Plan = p.Name
		}
		return nil
	})
	return out, err
}

// allowedModules lists what a company's own admin may switch: what the super admin gave the company, within the
// account's plan (ADR-0057).
func allowedModules(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, p *plans.Plan) ([]string, error) {
	var given []string
	if err := tx.QueryRow(ctx, `SELECT allowed_modules FROM core.companies WHERE id = $1`, companyID).Scan(&given); err != nil {
		return nil, err
	}
	var out []string
	for _, k := range ModuleKeys {
		if p.Allows(k) && (given == nil || k == "quick_flows" || slices.Contains(given, k)) {
			out = append(out, k)
		}
	}
	return out, nil
}

// checkAllowed refuses modules the super admin has not given the company.
func checkAllowed(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, modules []string) error {
	p, err := plans.Of(ctx, tx, tenantID)
	if err != nil {
		return err
	}
	allowed, err := allowedModules(ctx, tx, companyID, p)
	if err != nil {
		return err
	}
	for _, k := range modules {
		if !slices.Contains(allowed, strings.TrimSpace(k)) {
			e := apperr.Validation("module_not_allowed", "Your provider has not opened the module %q for this company. Ask them to switch it on.", k)
			e.Fields = map[string]string{"modules": "not open for this company"}
			return e
		}
	}
	return nil
}

// SetOwnCompanyModules switches the current company's modules within what the super admin and the plan allow.
func (s *Service) SetOwnCompanyModules(ctx context.Context, in ModulesInput) (CompanyModules, error) {
	id, _ := tenancy.From(ctx)
	c, err := s.setCompanyModules(ctx, id.TenantID, id.CompanyID, in, false)
	if err != nil {
		return CompanyModules{}, err
	}
	out, err := s.GetCompanyModules(ctx)
	out.AddedRoles = c.AddedRoles
	return out, err
}

// ---- HTTP ----

func (h *HTTP) listPlans(w http.ResponseWriter, r *http.Request) {
	list, err := h.Svc.ListPlans(r.Context())
	respond(w, r, http.StatusOK, map[string]any{"items": list}, err)
}

func (h *HTTP) setTenantPlan(w http.ResponseWriter, r *http.Request) {
	tenantID, err := httpx.PathUUID(r, "id")
	var in PlanInput
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	t, err := h.Svc.SetTenantPlan(r.Context(), tenantID, in)
	respond(w, r, http.StatusOK, t, err)
}

func (h *HTTP) setTenantStatus(w http.ResponseWriter, r *http.Request) {
	tenantID, err := httpx.PathUUID(r, "id")
	var in StatusInput
	if err == nil {
		err = httpx.Decode(w, r, &in)
	}
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	t, err := h.Svc.SetTenantStatus(r.Context(), tenantID, in)
	respond(w, r, http.StatusOK, t, err)
}

func (h *HTTP) getCompanyModules(w http.ResponseWriter, r *http.Request) {
	m, err := h.Svc.GetCompanyModules(r.Context())
	respond(w, r, http.StatusOK, m, err)
}

func (h *HTTP) setOwnCompanyModules(w http.ResponseWriter, r *http.Request) {
	var in ModulesInput
	if err := httpx.Decode(w, r, &in); err != nil {
		httpx.Error(w, r, err)
		return
	}
	m, err := h.Svc.SetOwnCompanyModules(r.Context(), in)
	respond(w, r, http.StatusOK, m, err)
}
