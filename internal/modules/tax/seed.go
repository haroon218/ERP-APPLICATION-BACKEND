package tax

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/shared/ids"
)

func init() {
	core.RegisterCompanySeeder("tax", SeedCompany)
}

// seedAccounts are the accounts the tax postings need, with the role each is mapped to. 1450 and
// 2310 are also in the default chart (acct.SeedCompany); either seeder may run first.
var seedAccounts = []struct {
	code, name, typ, subtype, role string
}{
	{"1450", "Input Tax Receivable", "asset", "other", RoleInputTax},
	{"1460", "Withholding Tax Receivable", "asset", "other", RoleWHTReceivable},
	{"2310", "Withholding Tax Payable", "liability", "tax", RoleWHTPayable},
}

// SeedCompany creates the tax accounts and roles of a new company (input tax, withholding payable
// and receivable). It is idempotent. Existing companies got them from migration 0022.
func SeedCompany(ctx context.Context, tx pgx.Tx, tenantID, companyID uuid.UUID) error {
	for _, a := range seedAccounts {
		var accountID uuid.UUID
		if err := tx.QueryRow(ctx, `
			INSERT INTO acct.accounts (id, tenant_id, company_id, code, name, type, subtype)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (tenant_id, company_id, code) DO UPDATE SET name = acct.accounts.name
			RETURNING id`, ids.New(), tenantID, companyID, a.code, a.name, a.typ, a.subtype).Scan(&accountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.account_roles (id, tenant_id, company_id, role, account_id)
			SELECT $1, $2, $3, $4, $5 WHERE EXISTS (SELECT 1 FROM acct.accounts WHERE id = $5 AND type = $6)
			ON CONFLICT DO NOTHING`, ids.New(), tenantID, companyID, a.role, accountID, a.typ); err != nil {
			return err
		}
	}
	return nil
}
