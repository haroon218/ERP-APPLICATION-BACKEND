package acct

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
)

// AssetRegister is the asset register as at the end of a day, by category, next to the balances of the
// ledger accounts it was posted to.
type AssetRegister struct {
	AsOf        Date               `json:"as_of"`
	Cost        dec.Decimal        `json:"cost"`
	Accumulated dec.Decimal        `json:"accumulated"`
	BookValue   dec.Decimal        `json:"book_value"`
	Categories  []RegisterCategory `json:"categories"`
	Accounts    []RegisterAccount  `json:"accounts"`
	Agrees      bool               `json:"agrees"` // no account differs from the register
}

// RegisterCategory is one category with its assets.
type RegisterCategory struct {
	ID          uuid.UUID       `json:"id"`
	Name        string          `json:"name"`
	Cost        dec.Decimal     `json:"cost"`
	Accumulated dec.Decimal     `json:"accumulated"`
	BookValue   dec.Decimal     `json:"book_value"`
	Assets      []RegisterAsset `json:"assets"`
}

// RegisterAsset is one asset as at the day.
type RegisterAsset struct {
	ID            uuid.UUID   `json:"id"`
	Code          string      `json:"code"`
	Name          string      `json:"name"`
	InServiceDate Date        `json:"in_service_date"`
	Cost          dec.Decimal `json:"cost"`
	Accumulated   dec.Decimal `json:"accumulated"`
	BookValue     dec.Decimal `json:"book_value"`
}

// RegisterAccount compares one ledger account with the register (debit less credit). A difference is
// something posted to the account by hand.
type RegisterAccount struct {
	ID         uuid.UUID   `json:"id"`
	Code       string      `json:"code"`
	Name       string      `json:"name"`
	Register   dec.Decimal `json:"register"`
	Ledger     dec.Decimal `json:"ledger"`
	Difference dec.Decimal `json:"difference"`
}

// AssetRegister reports cost, depreciation so far and book value as at a day: assets posted on or before
// it and not disposed of on or before it, with the depreciation posted on or before it.
func (s *Service) AssetRegister(ctx context.Context, companyID uuid.UUID, asOf time.Time) (AssetRegister, error) {
	out := AssetRegister{AsOf: DateOf(asOf), Categories: []RegisterCategory{}, Accounts: []RegisterAccount{}, Agrees: true}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT c.id, c.name, a.id, a.code, a.name, a.in_service_date, a.cost, a.opening_accumulated + coalesce(e.amount, 0), a.asset_account_id, a.accumulated_account_id
			FROM acct.fixed_assets a
			JOIN acct.asset_categories c ON c.id = a.category_id
			LEFT JOIN LATERAL (SELECT sum(amount) AS amount FROM acct.depreciation_entries e WHERE e.asset_id = a.id AND NOT e.undone AND e.posted_on <= $2) e ON true
			WHERE a.company_id = $1 AND a.status IN ('active', 'disposed') AND a.posted_on <= $2 AND (a.disposed_on IS NULL OR a.disposed_on > $2)
			ORDER BY lower(c.name), c.id, a.code, a.id`, companyID, asOf)
		if err != nil {
			return err
		}
		perAccount := map[uuid.UUID]dec.Decimal{}
		defer rows.Close()
		for rows.Next() {
			var (
				catID, assetAcc, accumAcc uuid.UUID
				catName                   string
				a                         RegisterAsset
				service                   time.Time
			)
			if err := rows.Scan(&catID, &catName, &a.ID, &a.Code, &a.Name, &service, &a.Cost, &a.Accumulated, &assetAcc, &accumAcc); err != nil {
				return err
			}
			a.InServiceDate, a.BookValue = DateOf(service), a.Cost.Sub(a.Accumulated)
			if n := len(out.Categories); n == 0 || out.Categories[n-1].ID != catID {
				out.Categories = append(out.Categories, RegisterCategory{ID: catID, Name: catName})
			}
			c := &out.Categories[len(out.Categories)-1]
			c.Assets = append(c.Assets, a)
			c.Cost, c.Accumulated, c.BookValue = c.Cost.Add(a.Cost), c.Accumulated.Add(a.Accumulated), c.BookValue.Add(a.BookValue)
			out.Cost, out.Accumulated, out.BookValue = out.Cost.Add(a.Cost), out.Accumulated.Add(a.Accumulated), out.BookValue.Add(a.BookValue)
			perAccount[assetAcc] = perAccount[assetAcc].Add(a.Cost)
			perAccount[accumAcc] = perAccount[accumAcc].Sub(a.Accumulated)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Every account an asset was ever posted to, those of the categories and the two of the company.
		rows, err = tx.Query(ctx, `
			SELECT a.id, a.code, a.name, coalesce((SELECT sum(l.debit - l.credit) FROM acct.journal_lines l
			         WHERE l.tenant_id = a.tenant_id AND l.company_id = a.company_id AND l.account_id = a.id AND l.doc_date <= $2), 0)
			FROM acct.accounts a
			WHERE a.company_id = $1 AND a.id IN (
			  SELECT asset_account_id FROM acct.fixed_assets WHERE company_id = $1
			  UNION SELECT accumulated_account_id FROM acct.fixed_assets WHERE company_id = $1
			  UNION SELECT asset_account_id FROM acct.asset_categories WHERE company_id = $1
			  UNION SELECT accumulated_account_id FROM acct.asset_categories WHERE company_id = $1
			  UNION SELECT account_id FROM acct.account_roles WHERE company_id = $1 AND role IN ('fixed_assets', 'accum_depreciation'))
			ORDER BY a.code`, companyID, asOf)
		if err != nil {
			return err
		}
		out.Accounts, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (RegisterAccount, error) {
			var a RegisterAccount
			err := r.Scan(&a.ID, &a.Code, &a.Name, &a.Ledger)
			a.Register = perAccount[a.ID]
			a.Difference = a.Ledger.Sub(a.Register)
			if !a.Difference.IsZero() {
				out.Agrees = false
			}
			return a, err
		})
		return err
	})
	return out, err
}
