// Package plans reads an account's subscription plan and enforces it (S2, ADR-0045): how many users, branches,
// registers and companies the account may have, and which modules its companies may switch on. An account
// without a plan has no limits. Core and POS call it inside the transaction that would cross a limit.
package plans

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// Limited things.
const (
	Users     = "users"
	Branches  = "branches"
	Registers = "registers"
	Companies = "companies"
)

// Kinds are the limits a plan can set, in display order.
var Kinds = []string{Users, Branches, Registers, Companies}

// Plan is a subscription plan.
type Plan struct {
	ID          uuid.UUID      `json:"id"`
	Code        string         `json:"code"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Limits      map[string]int `json:"limits"`  // a missing kind has no limit
	Modules     []string       `json:"modules"` // empty: every module
}

// Allows reports whether the plan lets a company switch the module on. quick_flows is always allowed.
func (p *Plan) Allows(module string) bool {
	if p == nil || len(p.Modules) == 0 || module == "quick_flows" {
		return true
	}
	for _, m := range p.Modules {
		if m == module {
			return true
		}
	}
	return false
}

// Cols are the columns Scan reads, for queries of platform.plans p.
const Cols = `p.id, p.code, p.name, p.description, p.limits, p.features`

// Scan reads a plan row selected with Cols.
func Scan(row pgx.Row) (Plan, error) {
	var p Plan
	var limits []byte
	if err := row.Scan(&p.ID, &p.Code, &p.Name, &p.Description, &limits, &p.Modules); err != nil {
		return p, err
	}
	p.Limits = map[string]int{}
	if err := json.Unmarshal(limits, &p.Limits); err != nil {
		return p, fmt.Errorf("plan %s limits: %w", p.Code, err)
	}
	if p.Modules == nil {
		p.Modules = []string{}
	}
	return p, nil
}

// Of returns the account's plan, or nil when it has none.
func Of(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) (*Plan, error) {
	p, err := Scan(tx.QueryRow(ctx, `SELECT `+Cols+` FROM platform.tenants t JOIN platform.plans p ON p.id = t.plan_id WHERE t.id = $1`, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

var usageSQL = map[string]string{
	Users:     `SELECT count(*) FROM core.users WHERE tenant_id = $1 AND deleted_at IS NULL AND NOT is_system AND is_active`,
	Branches:  `SELECT count(*) FROM core.branches WHERE tenant_id = $1 AND deleted_at IS NULL`,
	Registers: `SELECT count(*) FROM pos.terminals WHERE tenant_id = $1 AND is_active`,
	Companies: `SELECT count(*) FROM core.companies WHERE tenant_id = $1 AND deleted_at IS NULL`,
}

// Usage counts what the account has of each limited thing.
func Usage(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID) (map[string]int, error) {
	out := map[string]int{}
	for _, k := range Kinds {
		var n int
		if err := tx.QueryRow(ctx, usageSQL[k], tenantID).Scan(&n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, nil
}

// Check refuses one more of kind (users, branches, registers, companies) when the caller's account is at its
// plan's limit. Call it in the transaction that adds the row, before adding it.
func Check(ctx context.Context, tx pgx.Tx, kind string) error {
	id, _ := tenancy.From(ctx)
	p, err := Of(ctx, tx, id.TenantID)
	if err != nil || p == nil {
		return err
	}
	limit, ok := p.Limits[kind]
	if !ok {
		return nil
	}
	// One account's additions queue here so two requests cannot both take the last place.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('plan:' || $1::text || $2, 0))`, id.TenantID, kind); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow(ctx, usageSQL[kind], id.TenantID).Scan(&n); err != nil {
		return err
	}
	if n >= limit {
		e := apperr.Validation("plan_limit", "The %s plan allows %d %s and the account has %d. Ask the provider to change the plan.",
			p.Name, limit, kind, n)
		e.Fields = map[string]string{kind: fmt.Sprintf("limit %d", limit)}
		return e
	}
	return nil
}

// CheckModules refuses modules the account's plan does not include.
func CheckModules(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, modules []string) error {
	p, err := Of(ctx, tx, tenantID)
	if err != nil || p == nil {
		return err
	}
	var out []string
	for _, m := range modules {
		if !p.Allows(m) {
			out = append(out, m)
		}
	}
	if len(out) > 0 {
		e := apperr.Validation("module_not_in_plan", "The %s plan does not include: %s.", p.Name, strings.Join(out, ", "))
		e.Fields = map[string]string{"modules": strings.Join(out, ",")}
		return e
	}
	return nil
}
