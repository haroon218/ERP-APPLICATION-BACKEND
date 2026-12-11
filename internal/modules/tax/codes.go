package tax

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Code is a tax code with its rates.
type Code struct {
	ID              uuid.UUID `json:"id"`
	CompanyID       uuid.UUID `json:"company_id"`
	Code            string    `json:"code"`
	Name            string    `json:"name"`
	Kind            string    `json:"kind"`      // tax, withholding
	Treatment       string    `json:"treatment"` // standard, zero_rated, exempt
	Compound        bool      `json:"compound"`
	Recoverable     bool      `json:"recoverable"`
	WithholdingBase string    `json:"withholding_base"` // gross, net (withholding codes)
	// Account overrides; null uses the role (output tax_payable, input input_tax, withholding wht_payable).
	SalesAccountID    *uuid.UUID `json:"sales_account_id"`
	PurchaseAccountID *uuid.UUID `json:"purchase_account_id"`
	Active            bool       `json:"active"`
	// Rate is the rate on the day asked for (today in lists); null when none applies yet.
	Rate    *dec.Decimal `json:"rate"`
	Version int          `json:"version"`
	Rates   []Rate       `json:"rates,omitempty"` // every rate, oldest first (single code reads)
}

// Rate is the rate of a code from a date on, until the next rate of the code starts.
type Rate struct {
	ID            uuid.UUID   `json:"id"`
	CodeID        uuid.UUID   `json:"tax_code_id"`
	EffectiveFrom time.Time   `json:"effective_from"`
	Rate          dec.Decimal `json:"rate"` // percent
}

// CodeInput creates or changes a tax code.
type CodeInput struct {
	CompanyID         uuid.UUID  `json:"company_id"`
	Code              string     `json:"code"`
	Name              string     `json:"name"`
	Kind              string     `json:"kind"`        // tax (default), withholding
	Treatment         string     `json:"treatment"`   // standard (default), zero_rated, exempt
	Compound          bool       `json:"compound"`    // on the base plus the taxes before it in a group
	Recoverable       *bool      `json:"recoverable"` // input tax can be claimed back (default true)
	WithholdingBase   string     `json:"withholding_base"`
	SalesAccountID    *uuid.UUID `json:"sales_account_id"`
	PurchaseAccountID *uuid.UUID `json:"purchase_account_id"`
	Active            *bool      `json:"active"` // default true
	// Create only: the first rate in percent and the day it starts (zero: it always applied).
	Rate          dec.Decimal `json:"rate"`
	EffectiveFrom time.Time   `json:"-"`
}

func (in *CodeInput) normalise() error {
	in.Code = strings.ToUpper(strings.TrimSpace(in.Code))
	in.Name = strings.TrimSpace(in.Name)
	if in.Kind == "" {
		in.Kind = KindTax
	}
	if in.Treatment == "" {
		in.Treatment = TreatmentStandard
	}
	if in.WithholdingBase == "" {
		in.WithholdingBase = BaseGross
	}
	fields := map[string]string{}
	if in.Code == "" || len(in.Code) > 20 {
		fields["code"] = "1–20 characters"
	}
	if in.Name == "" {
		fields["name"] = "required"
	}
	if in.Kind != KindTax && in.Kind != KindWithholding {
		fields["kind"] = "tax or withholding"
	}
	if in.Treatment != TreatmentStandard && in.Treatment != TreatmentZeroRated && in.Treatment != TreatmentExempt {
		fields["treatment"] = "standard, zero_rated or exempt"
	}
	if in.WithholdingBase != BaseGross && in.WithholdingBase != BaseNet {
		fields["withholding_base"] = "gross or net"
	}
	if in.Kind == KindWithholding && (in.Treatment != TreatmentStandard || in.Compound) {
		fields["kind"] = "a withholding code is standard and not compound"
	}
	if len(fields) > 0 {
		e := apperr.Validation("invalid_input", "Some fields are not valid.")
		e.Fields = fields
		return e
	}
	return nil
}

func checkRate(rate dec.Decimal) error {
	if rate.IsNegative() || rate.GreaterThan(dec.I(100)) {
		return apperr.Validation("bad_rate", "a rate is a percentage from 0 to 100")
	}
	return nil
}

// checkAccount verifies that an account override is a posting account of the company.
func checkAccount(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, accountID *uuid.UUID, field string) error {
	if accountID == nil || *accountID == uuid.Nil {
		return nil
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM acct.accounts WHERE id = $1 AND company_id = $2 AND NOT is_group AND is_active`, *accountID, companyID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		e := apperr.Validation("account_not_found", "the account is not a posting account of this company")
		e.Fields = map[string]string{field: "not a posting account of this company"}
		return e
	}
	return nil
}

const codeCols = `c.id, c.company_id, c.code, c.name, c.kind, c.treatment, c.is_compound, c.is_recoverable, c.withholding_base,
	c.sales_account_id, c.purchase_account_id, c.is_active, c.version,
	(SELECT r.rate FROM acct.tax_rates r WHERE r.tax_code_id = c.id AND r.effective_from <= $2 ORDER BY r.effective_from DESC LIMIT 1)`

func scanCode(row pgx.Row) (Code, error) {
	var c Code
	err := row.Scan(&c.ID, &c.CompanyID, &c.Code, &c.Name, &c.Kind, &c.Treatment, &c.Compound, &c.Recoverable, &c.WithholdingBase,
		&c.SalesAccountID, &c.PurchaseAccountID, &c.Active, &c.Version, &c.Rate)
	return c, err
}

// GetCodeTx returns a code of the company with its rates; Rate is the rate on asOf (today when zero).
func GetCodeTx(ctx context.Context, tx pgx.Tx, companyID, codeID uuid.UUID, asOf time.Time) (Code, error) {
	if asOf.IsZero() {
		asOf = time.Now().UTC()
	}
	c, err := scanCode(tx.QueryRow(ctx, `SELECT `+codeCols+` FROM acct.tax_codes c WHERE c.id = $1 AND c.company_id = $3`, codeID, dateOnly(asOf), companyID))
	if err == pgx.ErrNoRows {
		return c, apperr.NotFound("tax code")
	}
	if err != nil {
		return c, err
	}
	rows, err := tx.Query(ctx, `SELECT id, tax_code_id, effective_from, rate FROM acct.tax_rates WHERE tax_code_id = $1 ORDER BY effective_from`, codeID)
	if err != nil {
		return c, err
	}
	c.Rates, err = collect(rows, func(r pgx.Rows) (Rate, error) {
		var x Rate
		err := r.Scan(&x.ID, &x.CodeID, &x.EffectiveFrom, &x.Rate)
		return x, err
	})
	return c, err
}

// GetCode returns a tax code with its rates.
func (s *Service) GetCode(ctx context.Context, codeID uuid.UUID) (Code, error) {
	var out Code
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		out, err = GetCodeTx(ctx, tx, companyID, codeID, time.Time{})
		return err
	})
	return out, err
}

// CreateCode creates a tax code with its first rate.
func (s *Service) CreateCode(ctx context.Context, in CodeInput) (Code, error) {
	var out Code
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = CreateCodeTx(ctx, tx, in)
		return err
	})
	return out, err
}

// CreateCodeTx is CreateCode inside the caller's transaction.
func CreateCodeTx(ctx context.Context, tx pgx.Tx, in CodeInput) (Code, error) {
	id, companyID, err := scope(ctx, in.CompanyID)
	if err != nil {
		return Code{}, err
	}
	if err := in.normalise(); err != nil {
		return Code{}, err
	}
	if err := checkRate(in.Rate); err != nil {
		return Code{}, err
	}
	if err := checkAccount(ctx, tx, companyID, in.SalesAccountID, "sales_account_id"); err != nil {
		return Code{}, err
	}
	if err := checkAccount(ctx, tx, companyID, in.PurchaseAccountID, "purchase_account_id"); err != nil {
		return Code{}, err
	}
	recoverable, active := true, true
	if in.Recoverable != nil {
		recoverable = *in.Recoverable
	}
	if in.Active != nil {
		active = *in.Active
	}
	from := always
	if !in.EffectiveFrom.IsZero() {
		from = dateOnly(in.EffectiveFrom)
	}
	codeID := ids.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.tax_codes (id, tenant_id, company_id, code, name, kind, treatment, is_compound, is_recoverable, withholding_base,
			sales_account_id, purchase_account_id, is_active, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)`,
		codeID, id.TenantID, companyID, in.Code, in.Name, in.Kind, in.Treatment, in.Compound, recoverable, in.WithholdingBase,
		nullUUID(deref(in.SalesAccountID)), nullUUID(deref(in.PurchaseAccountID)), active, nullUUID(id.UserID)); err != nil {
		return Code{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO acct.tax_rates (id, tenant_id, company_id, tax_code_id, effective_from, rate, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		ids.New(), id.TenantID, companyID, codeID, from, in.Rate, nullUUID(id.UserID)); err != nil {
		return Code{}, err
	}
	out, err := GetCodeTx(ctx, tx, companyID, codeID, time.Time{})
	if err != nil {
		return out, err
	}
	return out, record(ctx, tx, EntityCode, codeID, audit.ActionCreate, nil, out)
}

// UpdateCode changes a tax code (not its rates: add a rate for a new date instead). version is the
// version last read; 0 skips the check. A code's kind cannot change once it exists.
func (s *Service) UpdateCode(ctx context.Context, codeID uuid.UUID, version int, in CodeInput) (Code, error) {
	var out Code
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, in.CompanyID)
		if err != nil {
			return err
		}
		before, err := GetCodeTx(ctx, tx, companyID, codeID, time.Time{})
		if err != nil {
			return err
		}
		if version != 0 && before.Version != version {
			return apperr.Conflict("version_conflict", "tax code %s was changed by someone else: reload it and try again", before.Code)
		}
		if in.Kind == "" {
			in.Kind = before.Kind
		}
		if in.Kind != before.Kind {
			return apperr.Validation("kind_fixed", "the kind of a tax code cannot change")
		}
		if err := in.normalise(); err != nil {
			return err
		}
		if err := checkAccount(ctx, tx, companyID, in.SalesAccountID, "sales_account_id"); err != nil {
			return err
		}
		if err := checkAccount(ctx, tx, companyID, in.PurchaseAccountID, "purchase_account_id"); err != nil {
			return err
		}
		recoverable, active := before.Recoverable, before.Active
		if in.Recoverable != nil {
			recoverable = *in.Recoverable
		}
		if in.Active != nil {
			active = *in.Active
		}
		if _, err := tx.Exec(ctx, `
			UPDATE acct.tax_codes SET code = $2, name = $3, treatment = $4, is_compound = $5, is_recoverable = $6, withholding_base = $7,
				sales_account_id = $8, purchase_account_id = $9, is_active = $10, updated_at = now(), updated_by = $11, version = version + 1
			WHERE id = $1`,
			codeID, in.Code, in.Name, in.Treatment, in.Compound, recoverable, in.WithholdingBase,
			nullUUID(deref(in.SalesAccountID)), nullUUID(deref(in.PurchaseAccountID)), active, nullUUID(id.UserID)); err != nil {
			return err
		}
		if out, err = GetCodeTx(ctx, tx, companyID, codeID, time.Time{}); err != nil {
			return err
		}
		return record(ctx, tx, EntityCode, codeID, audit.ActionUpdate, before, out)
	})
	return out, err
}

// RateInput adds the rate of a code from a date on.
type RateInput struct {
	CodeID        uuid.UUID   `json:"tax_code_id"`
	EffectiveFrom time.Time   `json:"-"`
	Rate          dec.Decimal `json:"rate"`
}

// AddRate gives a code a new rate from a date on. Documents dated before it keep the old rate;
// posted documents keep the rate they were posted with. A second rate on the same date is refused
// (duplicate).
func (s *Service) AddRate(ctx context.Context, in RateInput) (Code, error) {
	var out Code
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		before, err := GetCodeTx(ctx, tx, companyID, in.CodeID, time.Time{})
		if err != nil {
			return err
		}
		if err := checkRate(in.Rate); err != nil {
			return err
		}
		if in.EffectiveFrom.IsZero() {
			return apperr.Validation("date_required", "give the date the rate starts")
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO acct.tax_rates (id, tenant_id, company_id, tax_code_id, effective_from, rate, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ids.New(), id.TenantID, companyID, in.CodeID, dateOnly(in.EffectiveFrom), in.Rate, nullUUID(id.UserID)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE acct.tax_codes SET version = version + 1, updated_at = now(), updated_by = $2 WHERE id = $1`, in.CodeID, nullUUID(id.UserID)); err != nil {
			return err
		}
		if out, err = GetCodeTx(ctx, tx, companyID, in.CodeID, time.Time{}); err != nil {
			return err
		}
		return record(ctx, tx, EntityCode, in.CodeID, audit.ActionUpdate, before.Rates, map[string]any{"added_rate": in, "rates": out.Rates})
	})
	return out, err
}

// DeleteRate removes a rate that is not the code's only one. Posted documents are not affected:
// the register keeps the rate each was posted with.
func (s *Service) DeleteRate(ctx context.Context, codeID, rateID uuid.UUID) (Code, error) {
	var out Code
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		before, err := GetCodeTx(ctx, tx, companyID, codeID, time.Time{})
		if err != nil {
			return err
		}
		found := false
		for _, r := range before.Rates {
			found = found || r.ID == rateID
		}
		if !found {
			return apperr.NotFound("tax rate")
		}
		if len(before.Rates) == 1 {
			return apperr.Conflict("last_rate", "tax code %s needs at least one rate", before.Code)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM acct.tax_rates WHERE id = $1`, rateID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE acct.tax_codes SET version = version + 1, updated_at = now(), updated_by = $2 WHERE id = $1`, codeID, nullUUID(id.UserID)); err != nil {
			return err
		}
		if out, err = GetCodeTx(ctx, tx, companyID, codeID, time.Time{}); err != nil {
			return err
		}
		return record(ctx, tx, EntityCode, codeID, audit.ActionDelete, before.Rates, out.Rates)
	})
	return out, err
}

// CodeFilter selects a page of codes, ordered by code.
type CodeFilter struct {
	Kind   string    // tax or withholding; empty for both
	Active *bool     // nil for both
	AsOf   time.Time // the day Rate is given for (today when zero)
	After  *Cursor
	Limit  int // default 50, at most 200
}

// ListCodes returns a page of the company's tax codes, ordered by code (without the rate history).
func (s *Service) ListCodes(ctx context.Context, f CodeFilter) (List[Code], error) {
	var out List[Code]
	err := s.tx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		asOf := f.AsOf
		if asOf.IsZero() {
			asOf = time.Now().UTC()
		}
		var afterKey *string
		var afterID *uuid.UUID
		if f.After != nil {
			afterKey, afterID = &f.After.Key, &f.After.ID
		}
		limit := limitOf(f.Limit)
		rows, err := tx.Query(ctx, `SELECT `+codeCols+` FROM acct.tax_codes c
			WHERE c.company_id = $1 AND ($3 = '' OR c.kind = $3) AND ($4::boolean IS NULL OR c.is_active = $4)
			  AND ($5::text IS NULL OR (c.code, c.id) > ($5::text, $6::uuid))
			ORDER BY c.code, c.id LIMIT $7`, companyID, dateOnly(asOf), f.Kind, f.Active, afterKey, afterID, limit+1)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (Code, error) { return scanCode(r) })
		out = page(items, limit, func(c Code) Cursor { return Cursor{Key: c.Code, ID: c.ID} })
		return err
	})
	return out, err
}
