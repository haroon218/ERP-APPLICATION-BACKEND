package core

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// "Attach anything" (S3, ADR-0046): a module switched on in a company, whatever its industry template, brings
// what it needs to work. The chart of accounts, posting rules, tax codes and reason codes are seeded for every
// company whatever its modules, so a module needs no accounts of its own; it brings its job roles
// (platform.job_roles) and whatever a module registers with RegisterModuleHook. Switching a module off removes
// nothing: its screens are hidden and its requests refused, and its data is there again when it is switched on.

// ModuleHook prepares a company for a module that was just switched on. It runs in the transaction that switches
// the module on (or creates the company) and must be idempotent.
type ModuleHook func(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, module string) error

var (
	moduleHooksMu sync.RWMutex
	moduleHooks   []namedModuleHook
)

type namedModuleHook struct {
	name string
	fn   ModuleHook
}

// RegisterModuleHook adds a hook run for every module switched on. Registering a name twice replaces it.
func RegisterModuleHook(name string, fn ModuleHook) {
	moduleHooksMu.Lock()
	defer moduleHooksMu.Unlock()
	for i := range moduleHooks {
		if moduleHooks[i].name == name {
			moduleHooks[i].fn = fn
			return
		}
	}
	moduleHooks = append(moduleHooks, namedModuleHook{name, fn})
}

// newlyOn lists the modules in after that are not in before (quick flows are always on).
func newlyOn(before, after []string) []string {
	had := map[string]bool{}
	for _, k := range before {
		had[k] = true
	}
	var out []string
	for _, k := range after {
		if k != "quick_flows" && !had[k] {
			out = append(out, k)
		}
	}
	return out
}

// switchedOn prepares the company for modules that were just switched on and returns the names of the job
// roles it added to the account.
func switchedOn(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, modules []string) ([]string, error) {
	if len(modules) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT body FROM platform.job_roles WHERE modules && $1::text[] ORDER BY code`, modules)
	if err != nil {
		return nil, err
	}
	roles, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TemplateRole, error) {
		var body []byte
		var role TemplateRole
		if err := r.Scan(&body); err != nil {
			return role, err
		}
		return role, json.Unmarshal(body, &role)
	})
	if err != nil {
		return nil, fmt.Errorf("job roles: %w", err)
	}
	added, err := addRoles(ctx, tx, tenantID, roles)
	if err != nil {
		return nil, err
	}
	moduleHooksMu.RLock()
	hooks := append([]namedModuleHook(nil), moduleHooks...)
	moduleHooksMu.RUnlock()
	for _, m := range modules {
		for _, h := range hooks {
			if err := h.fn(ctx, tx, tenantID, companyID, m); err != nil {
				return nil, fmt.Errorf("module %s, %s: %w", m, h.name, err)
			}
		}
	}
	return added, nil
}

// companyModulesOn prepares a new company for the modules it was created with. A company without a modules
// setting (no template, no choice, no plan) has every module on in name only: nothing is added for it.
// chosen says the modules were picked one by one, not taken from the template.
func companyModulesOn(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, chosen bool) error {
	var has bool
	var settings []byte
	if err := tx.QueryRow(ctx, `SELECT settings ? 'modules', settings FROM core.companies WHERE id = $1`, companyID).
		Scan(&has, &settings); err != nil || !has {
		return err
	}
	on := modulesOn(settings)
	// What the super admin picked is the most the company can use. Picked by the plan alone, the plan stays the limit.
	if _, err := tx.Exec(ctx, `UPDATE core.companies c SET allowed_modules = $2
		WHERE c.id = $1 AND ($3 OR NOT EXISTS (SELECT 1 FROM platform.tenants t WHERE t.id = c.tenant_id AND t.plan_id IS NOT NULL))`,
		companyID, on, chosen); err != nil {
		return err
	}
	_, err := switchedOn(ctx, tx, tenantID, companyID, newlyOn(nil, on))
	return err
}
