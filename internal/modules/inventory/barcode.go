package inventory

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// ScaleFormat describes the barcodes a weighing scale prints:
// prefix + item digits + value digits (+ one check digit). The value is a weight or a price.
type ScaleFormat struct {
	ID            uuid.UUID `json:"id"`
	CompanyID     uuid.UUID `json:"company_id"`
	Name          string    `json:"name"`
	Prefix        string    `json:"prefix"`
	ItemDigits    int       `json:"item_digits"`
	ValueDigits   int       `json:"value_digits"`
	ValueKind     string    `json:"value_kind"` // weight or price
	Decimals      int       `json:"decimals"`   // digits after the decimal point in the value
	HasCheckDigit bool      `json:"has_check_digit"`
	Active        bool      `json:"is_active"`
}

func (f ScaleFormat) length() int {
	n := len(f.Prefix) + f.ItemDigits + f.ValueDigits
	if f.HasCheckDigit {
		n++
	}
	return n
}

// SaveScaleFormat creates a scale barcode format, or replaces the one with the same prefix.
func (s *Service) SaveScaleFormat(ctx context.Context, f ScaleFormat) (ScaleFormat, error) {
	f.Prefix = strings.TrimSpace(f.Prefix)
	if f.Prefix == "" || !allDigits(f.Prefix) {
		return f, apperr.Validation("bad_prefix", "the prefix must be one or more digits")
	}
	if f.ValueKind != "weight" && f.ValueKind != "price" {
		return f, apperr.Validation("bad_value_kind", "the embedded value must be a weight or a price")
	}
	if f.ItemDigits < 1 || f.ValueDigits < 1 || f.Decimals < 0 || f.Decimals > 6 {
		return f, apperr.Validation("bad_format", "item digits and value digits must be at least 1, decimals 0 to 6")
	}
	if f.Name == "" {
		f.Name = "Scale " + f.Prefix
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		if err := mapDBError(tx.QueryRow(ctx, `
			INSERT INTO inventory.scale_barcode_formats (id, tenant_id, company_id, name, prefix, item_digits, value_digits, value_kind, decimals, has_check_digit)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (tenant_id, company_id, prefix) DO UPDATE SET name = EXCLUDED.name, item_digits = EXCLUDED.item_digits,
				value_digits = EXCLUDED.value_digits, value_kind = EXCLUDED.value_kind, decimals = EXCLUDED.decimals,
				has_check_digit = EXCLUDED.has_check_digit, is_active = true
			RETURNING id`,
			ids.New(), id.TenantID, f.CompanyID, f.Name, f.Prefix, f.ItemDigits, f.ValueDigits, f.ValueKind, f.Decimals, f.HasCheckDigit).Scan(&f.ID), "scale barcode format"); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.scale_barcode_format", f.ID, audit.ActionUpdate, nil, f, "", nil)
	})
	f.Active = true
	return f, err
}

// ListScaleFormats lists the active scale barcode formats of a company.
func ListScaleFormats(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) ([]ScaleFormat, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, company_id, name, prefix, item_digits, value_digits, value_kind, decimals, has_check_digit, is_active
		FROM inventory.scale_barcode_formats WHERE company_id = $1 AND is_active ORDER BY length(prefix) DESC, prefix`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScaleFormat
	for rows.Next() {
		var f ScaleFormat
		if err := rows.Scan(&f.ID, &f.CompanyID, &f.Name, &f.Prefix, &f.ItemDigits, &f.ValueDigits, &f.ValueKind, &f.Decimals, &f.HasCheckDigit, &f.Active); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func allDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// GS1CheckDigit returns the GS1 (EAN/UPC) check digit of a string of digits.
func GS1CheckDigit(payload string) int {
	sum := 0
	for i := len(payload) - 1; i >= 0; i-- {
		d := int(payload[i] - '0')
		if (len(payload)-1-i)%2 == 0 {
			sum += 3 * d
		} else {
			sum += d
		}
	}
	return (10 - sum%10) % 10
}

// ScaleParse is what a scale barcode says.
type ScaleParse struct {
	Format   ScaleFormat
	ItemCode string      // the item digits, as printed
	Value    dec.Decimal // weight or price, decimal point applied
}

// ParseScaleBarcode matches a scanned code against the formats. ok is false when none fits.
// A code that fits a format but has a wrong check digit is an error (a misread, not another product).
func ParseScaleBarcode(formats []ScaleFormat, code string) (ScaleParse, bool, error) {
	if !allDigits(code) {
		return ScaleParse{}, false, nil
	}
	for _, f := range formats {
		if !strings.HasPrefix(code, f.Prefix) || len(code) != f.length() {
			continue
		}
		body := code
		if f.HasCheckDigit {
			body = code[:len(code)-1]
			if GS1CheckDigit(body) != int(code[len(code)-1]-'0') {
				return ScaleParse{}, false, apperr.Validation("bad_check_digit", "barcode %s was misread: the check digit is wrong", code)
			}
		}
		itemPart := body[len(f.Prefix) : len(f.Prefix)+f.ItemDigits]
		valuePart := body[len(f.Prefix)+f.ItemDigits:]
		raw, err := decimal.NewFromString(valuePart)
		if err != nil {
			return ScaleParse{}, false, nil
		}
		return ScaleParse{Format: f, ItemCode: itemPart, Value: raw.Shift(int32(-f.Decimals))}, true, nil
	}
	return ScaleParse{}, false, nil
}

// BarcodeHit is the result of a scan: the item, the unit the barcode stands for and the quantity.
type BarcodeHit struct {
	Item   ItemDetail   `json:"item"`
	UomID  uuid.UUID    `json:"uom_id"`
	Uom    string       `json:"uom"`
	Qty    dec.Decimal  `json:"qty"`    // 1 for a plain barcode, the weight for a scale barcode
	Amount *dec.Decimal `json:"amount"` // the price printed in a price-embedded scale barcode
	Source string       `json:"source"` // barcode, code or scale
}

// LookupBarcode finds what a scanned code means:
//  1. a barcode of an item (optionally of one of its units: the carton barcode sells a carton);
//  2. an item code;
//  3. a weighing-scale barcode: prefix + item digits + embedded weight or price.
func LookupBarcode(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, code string) (BarcodeHit, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return BarcodeHit{}, apperr.Validation("barcode_required", "scan or type a barcode")
	}
	var itemID uuid.UUID
	var uomID *uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT b.item_id, b.uom_id FROM inventory.item_barcodes b JOIN inventory.items i ON i.id = b.item_id
		WHERE b.company_id = $1 AND b.barcode = $2 AND i.deleted_at IS NULL`, companyID, code).Scan(&itemID, &uomID)
	source := "barcode"
	if err == pgx.ErrNoRows {
		source = "code"
		err = tx.QueryRow(ctx, `SELECT id FROM inventory.items WHERE company_id = $1 AND code = $2 AND deleted_at IS NULL`, companyID, code).Scan(&itemID)
	}
	if err == nil {
		return barcodeHit(ctx, tx, itemID, uomID, dec.I(1), nil, source)
	}
	if err != pgx.ErrNoRows {
		return BarcodeHit{}, err
	}
	formats, err := ListScaleFormats(ctx, tx, companyID)
	if err != nil {
		return BarcodeHit{}, err
	}
	p, ok, err := ParseScaleBarcode(formats, code)
	if err != nil {
		return BarcodeHit{}, err
	}
	if !ok {
		return BarcodeHit{}, apperr.NotFound("an item with barcode " + code)
	}
	// The item digits are a scale barcode of the item (kind "scale"), or its code, with or without leading zeros.
	trimmed := strings.TrimLeft(p.ItemCode, "0")
	err = tx.QueryRow(ctx, `
		SELECT i.id FROM inventory.items i
		WHERE i.company_id = $1 AND i.deleted_at IS NULL
		  AND (i.code IN ($2, $3) OR EXISTS (SELECT 1 FROM inventory.item_barcodes b WHERE b.item_id = i.id AND b.barcode IN ($2, $3)))
		ORDER BY i.created_at LIMIT 1`, companyID, p.ItemCode, trimmed).Scan(&itemID)
	if err == pgx.ErrNoRows {
		return BarcodeHit{}, apperr.NotFound("an item with scale code " + p.ItemCode)
	}
	if err != nil {
		return BarcodeHit{}, err
	}
	if p.Format.ValueKind == "weight" {
		return barcodeHit(ctx, tx, itemID, nil, p.Value, nil, "scale")
	}
	// Price embedded: the quantity is the printed price divided by the unit price.
	hit, err := barcodeHit(ctx, tx, itemID, nil, dec.I(1), &p.Value, "scale")
	if err != nil {
		return hit, err
	}
	if hit.Item.SalePrice.IsPositive() {
		hit.Qty = dec.Qty(dec.Div(p.Value, hit.Item.SalePrice))
	}
	return hit, nil
}

func barcodeHit(ctx context.Context, tx pgx.Tx, itemID uuid.UUID, uomID *uuid.UUID, qty dec.Decimal, amount *dec.Decimal, source string) (BarcodeHit, error) {
	d, err := GetItemDetailTx(ctx, tx, itemID)
	if err != nil {
		return BarcodeHit{}, err
	}
	hit := BarcodeHit{Item: d, UomID: d.BaseUomID, Uom: d.BaseUom, Qty: qty, Amount: amount, Source: source}
	if uomID != nil && *uomID != d.BaseUomID {
		hit.UomID = *uomID
		if err := tx.QueryRow(ctx, `SELECT code FROM inventory.uoms WHERE id = $1`, *uomID).Scan(&hit.Uom); err != nil {
			return BarcodeHit{}, err
		}
	}
	return hit, nil
}

// Lookup runs LookupBarcode in its own transaction.
func (s *Service) Lookup(ctx context.Context, companyID uuid.UUID, code string) (BarcodeHit, error) {
	var hit BarcodeHit
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		hit, err = LookupBarcode(ctx, tx, companyID, code)
		return err
	})
	return hit, err
}
