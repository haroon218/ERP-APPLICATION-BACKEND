package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/ids"
)

// Reference data patch (ADR-0033). A new release can add default units, reason codes, accounts or
// roles; a company made by an older release does not have them. PatchReferenceData runs on every
// start and brings every company up to date. It only adds what is missing: a unit, account, role or
// setting the account changed is never touched, and nothing is deleted.
//
// Per account (tenant): built-in roles that do not exist yet (an existing role keeps its permissions,
// which the super admin may have changed).
// Per company, in its own transaction:
//   - the registered company seeders (default chart, units, reason codes, General category, tax and
//     commission accounts), which are idempotent;
//   - the additive sections of the company's industry template (units, categories, reason codes);
//     the template's modules, item defaults, settings and chart renames are not re-applied;
//   - the fiscal year that contains today, when the company has none.

var additiveSections = map[string]bool{}

// RegisterAdditiveTemplateSection registers a template section whose applier only adds rows and
// leaves existing ones alone. Such a section is applied again to existing companies on every start.
func RegisterAdditiveTemplateSection(section string, fn TemplateApplier) {
	RegisterTemplateSection(section, fn)
	templateMu.Lock()
	additiveSections[section] = true
	templateMu.Unlock()
}

// PatchOptions tune a run. Now picks the fiscal year to make sure of (zero means the current time).
// Tenants limits the run to some accounts (empty means every account that is not purged).
type PatchOptions struct {
	Now     time.Time
	Tenants []uuid.UUID
}

// PatchResult says what PatchReferenceData did.
type PatchResult struct {
	Tenants   int
	Companies int
	Failed    int
}

// PatchReferenceData adds missing reference data to every company of every account that is not
// purged. A company that fails is logged and skipped; the error returned is only for a failure to
// list the accounts.
func PatchReferenceData(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, opts PatchOptions) (PatchResult, error) {
	var res PatchResult
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	rows, err := pool.Query(ctx, `
		SELECT id FROM platform.tenants
		WHERE status <> 'purged' AND (coalesce(cardinality($1::uuid[]), 0) = 0 OR id = ANY($1))
		ORDER BY id`, opts.Tenants)
	if err != nil {
		return res, fmt.Errorf("patch reference data: list accounts: %w", err)
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return res, fmt.Errorf("patch reference data: list accounts: %w", err)
	}
	for _, tenantID := range tenants {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		companies, err := patchTenant(ctx, pool, tenantID)
		if err != nil {
			res.Failed++
			log.Warn("reference data patch failed", "tenant_id", tenantID, "err", err)
			continue
		}
		res.Tenants++
		for _, c := range companies {
			if err := patchCompany(ctx, pool, tenantID, c, now); err != nil {
				res.Failed++
				log.Warn("reference data patch failed", "tenant_id", tenantID, "company_id", c.id, "err", err)
				continue
			}
			res.Companies++
		}
	}
	return res, nil
}

type patchTarget struct {
	id         uuid.UUID
	template   string
	startMonth int
}

// patchTenant adds the missing built-in roles and lists the account's companies.
func patchTenant(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) ([]patchTarget, error) {
	var out []patchTarget
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID})
	err := tenancy.WithTx(tctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('core.patch:' || $1::text, 0))`, tenantID); err != nil {
			return err
		}
		for _, dr := range DefaultRoles() {
			var roleID uuid.UUID
			err := tx.QueryRow(ctx, `
				INSERT INTO core.roles (id, tenant_id, code, name, is_system) VALUES ($1, $2, $3, $4, true)
				ON CONFLICT (tenant_id, code) DO NOTHING RETURNING id`, ids.New(), tenantID, dr.Code, dr.Name).Scan(&roleID)
			if errors.Is(err, pgx.ErrNoRows) {
				continue // the account has it already
			}
			if err != nil {
				return fmt.Errorf("role %s: %w", dr.Code, err)
			}
			if err := insertRolePermissions(ctx, tx, tenantID, roleID, dr.Permissions); err != nil {
				return fmt.Errorf("role %s: %w", dr.Code, err)
			}
		}
		rows, err := tx.Query(ctx, `
			SELECT id, coalesce(industry_template, ''), fiscal_year_start_month
			FROM core.companies WHERE deleted_at IS NULL ORDER BY id`)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (patchTarget, error) {
			var t patchTarget
			err := row.Scan(&t.id, &t.template, &t.startMonth)
			return t, err
		})
		return err
	})
	return out, err
}

// patchCompany runs the seeders, the additive template sections and the fiscal year check for one
// company, in one transaction.
func patchCompany(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, c patchTarget, now time.Time) error {
	tctx := tenancy.WithIdentity(ctx, tenancy.Identity{TenantID: tenantID, CompanyID: c.id})
	return tenancy.WithTx(tctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		// Two instances starting together patch one company at a time.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('core.patch:' || $1::text, 0))`, c.id); err != nil {
			return err
		}
		if err := runSeeders(ctx, tx, tenantID, c.id); err != nil {
			return err
		}
		if err := applyAdditiveSections(ctx, tx, tenantID, c.id, c.template); err != nil {
			return err
		}
		return ensureCurrentFiscalYear(ctx, tx, tenantID, c.id, c.startMonth, now)
	})
}

// applyAdditiveSections re-applies the add-only sections of the company's template. A template that
// no longer exists or is switched off is skipped.
func applyAdditiveSections(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, code string) error {
	if code == "" {
		return nil
	}
	t, err := loadIndustryTemplate(ctx, tx, code)
	if apperr.Code(err) == "unknown_industry_template" {
		return nil
	}
	if err != nil {
		return err
	}
	templateMu.RLock()
	list := append([]namedApplier(nil), templateSections...)
	additive := make(map[string]bool, len(additiveSections))
	for k, v := range additiveSections {
		additive[k] = v
	}
	templateMu.RUnlock()
	for _, a := range list {
		if !additive[a.section] {
			continue
		}
		raw, ok := t.sections[a.section]
		if !ok || string(raw) == "null" {
			continue
		}
		if err := a.fn(ctx, tx, tenantID, companyID, raw); err != nil {
			return fmt.Errorf("industry template %q: section %s: %w", t.code, a.section, err)
		}
	}
	return nil
}

// ensureCurrentFiscalYear creates the fiscal year that contains now when the company has no year
// covering that date and the new year would not overlap one it has (a year with custom dates).
func ensureCurrentFiscalYear(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID, startMonth int, now time.Time) error {
	if startMonth < 1 || startMonth > 12 {
		startMonth = 1
	}
	start, end, name := fiscalYearFor(now, startMonth)
	var blocked bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM core.fiscal_years
		               WHERE company_id = $1 AND (start_date <= $3 AND end_date >= $2 OR name = $4))`,
		companyID, start, end, name).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return nil
	}
	_, err := createFiscalYearTx(ctx, tx, tenantID, companyID, start, end, name)
	return err
}
