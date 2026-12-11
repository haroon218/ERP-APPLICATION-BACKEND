package server

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/shared/apperr"
)

// AdminSeed is the first sign-in of a new deployment (ADR-0031): a tenant with its first company
// (HQ branch, MAIN warehouse, chart of accounts, roles) and an owner user who holds every permission,
// plus a platform operator with the same email and password. The API makes it right after the
// migrations, so a fresh database can be signed in to without any manual step.
type AdminSeed struct {
	// Tenant is the company account typed on the sign-in screen (the tenant slug).
	Tenant   string
	Email    string
	Password string
	Name     string
	Company  string
	// Currency and Timezone are optional; Provision defaults them (PKR, Asia/Karachi).
	Currency string
	Timezone string
}

// SeedResult says what SeedAdmin made on this start.
type SeedResult struct {
	TenantCreated   bool
	OperatorCreated bool
}

// SeedAdmin creates the seed's tenant and operator when they do not exist yet. It runs on every
// start and changes nothing once they exist, so a password changed later in the app is never reset
// by the environment. Two instances starting at once are safe: the loser sees the slug or email
// taken and treats it as done.
func SeedAdmin(ctx context.Context, pool *pgxpool.Pool, svc *auth.Service, s AdminSeed) (SeedResult, error) {
	var out SeedResult
	s.Tenant = strings.ToLower(strings.TrimSpace(s.Tenant))
	s.Email = strings.ToLower(strings.TrimSpace(s.Email))

	var tenantExists, operatorExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM platform.tenants WHERE slug = $1),
		       EXISTS (SELECT 1 FROM platform.admins WHERE email = $2)`, s.Tenant, s.Email).
		Scan(&tenantExists, &operatorExists); err != nil {
		return out, fmt.Errorf("seed admin: look up: %w", err)
	}

	if !tenantExists {
		_, err := core.Provision(ctx, pool, core.ProvisionInput{
			TenantName: s.Company, Slug: s.Tenant, CompanyName: s.Company,
			BaseCurrency: s.Currency, Timezone: s.Timezone,
			OwnerName: s.Name, OwnerEmail: s.Email, OwnerPassword: s.Password,
		})
		switch {
		case err == nil:
			out.TenantCreated = true
		case isConflict(err):
			// Another instance made it a moment ago.
		default:
			return out, fmt.Errorf("seed admin: company account %q: %w", s.Tenant, describe(err))
		}
	}

	if !operatorExists {
		_, err := svc.CreatePlatformAdmin(ctx, auth.PlatformAdminInput{Email: s.Email, FullName: s.Name, Password: s.Password})
		switch {
		case err == nil:
			out.OperatorCreated = true
		case isConflict(err):
		default:
			return out, fmt.Errorf("seed admin: operator %q: %w", s.Email, describe(err))
		}
	}
	return out, nil
}

func isConflict(err error) bool {
	var e *apperr.Error
	return errors.As(err, &e) && e.Status == 409
}

// describe adds the field messages of a validation error, so a bad ERP_ADMIN_* value is named in the
// startup log ("password: too short") instead of only "invalid_input".
func describe(err error) error {
	var e *apperr.Error
	if !errors.As(err, &e) || len(e.Fields) == 0 {
		return err
	}
	parts := make([]string, 0, len(e.Fields))
	for k, v := range e.Fields {
		parts = append(parts, k+": "+v)
	}
	sort.Strings(parts)
	return fmt.Errorf("%w (%s)", err, strings.Join(parts, "; "))
}
