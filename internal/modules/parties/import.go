package parties

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

func init() { inventory.RegisterImporter("parties", importer{}) }

// importer imports customers and vendors through the import wizard (POST /core/imports?entity=parties).
// Columns: name (required), code, type (customer, vendor or both; default customer), phone, whatsapp,
// email, tax_id, credit_limit, credit_days.
type importer struct{}

func (importer) Columns() ([]string, []string) {
	return []string{"name"}, []string{"code", "type", "phone", "whatsapp", "email", "tax_id", "credit_limit", "credit_days"}
}

func roles(t string) (customer, vendor, ok bool) {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "", "customer":
		return true, false, true
	case "vendor", "supplier":
		return false, true, true
	case "both":
		return true, true, true
	}
	return false, false, false
}

func (importer) Validate(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, row inventory.ImportRow, seen map[string]bool) map[string]string {
	errs := map[string]string{}
	if row["name"] == "" {
		errs["name"] = "is required"
	}
	if _, _, ok := roles(row["type"]); !ok {
		errs["type"] = "must be customer, vendor or both"
	}
	if e := row["email"]; e != "" && !validEmail(e) {
		errs["email"] = "is not an email address"
	}
	if s := strings.ReplaceAll(row["credit_limit"], ",", ""); s != "" {
		if d, err := decimal.NewFromString(s); err != nil || d.IsNegative() {
			errs["credit_limit"] = "must be a number, zero or more"
		}
	}
	if s := row["credit_days"]; s != "" {
		if n, err := strconv.Atoi(s); err != nil || n < 0 {
			errs["credit_days"] = "must be a whole number of days, zero or more"
		}
	}
	if code := row["code"]; code != "" {
		if seen["code:"+code] {
			errs["code"] = code + " appears more than once in the file"
		}
		seen["code:"+code] = true
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.parties WHERE company_id = $1 AND code = $2 AND deleted_at IS NULL`, companyID, code).Scan(&n); err != nil {
			errs["code"] = "could not be checked"
		} else if n > 0 {
			errs["code"] = code + " is already used by another party"
		}
	}
	return errs
}

func (importer) Commit(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, rows []inventory.ImportRow, rowNos []int) ([]inventory.ImportError, error) {
	var out []inventory.ImportError
	for i, row := range rows {
		customer, vendor, _ := roles(row["type"])
		in := Input{CompanyID: companyID, Code: row["code"], Name: row["name"], IsCustomer: customer, IsVendor: vendor,
			Phone: row["phone"], Whatsapp: row["whatsapp"], Email: row["email"], TaxID: row["tax_id"]}
		days, _ := strconv.Atoi(row["credit_days"])
		limit := dec.Zero
		if s := strings.ReplaceAll(row["credit_limit"], ",", ""); s != "" {
			limit, _ = decimal.NewFromString(s)
		}
		if customer {
			in.Customer = &CustomerProfile{CreditLimit: limit, CreditDays: days}
		}
		if vendor {
			in.Vendor = &VendorProfile{CreditDays: days}
		}
		sp, err := tx.Begin(ctx)
		if err == nil {
			if _, err = CreateTx(ctx, sp, in); err != nil {
				_ = sp.Rollback(ctx)
			} else {
				err = sp.Commit(ctx)
			}
		}
		if err != nil {
			msg := "could not be saved"
			var ae *apperr.Error
			if errors.As(err, &ae) {
				msg = ae.Detail
			}
			out = append(out, inventory.ImportError{Row: rowNos[i], Message: msg})
		}
	}
	return out, nil
}
