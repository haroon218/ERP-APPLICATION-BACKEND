package inventory

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Conv is a quantity converted to the item's base unit.
type Conv struct {
	Qty    dec.Decimal // base unit
	Qty2   dec.Decimal // secondary unit, for dual-unit items (0 otherwise)
	Factor dec.Decimal // 1 entered unit = Factor base units
	// ViaSecondary is true when the quantity was entered in the item's secondary unit
	// (e.g. pieces for an item stocked in grams).
	ViaSecondary bool
}

type uomRow struct {
	ID        uuid.UUID
	Code      string
	Category  uuid.UUID
	Factor    dec.Decimal
	Precision int32
}

func loadUom(ctx context.Context, tx pgx.Tx, uomID uuid.UUID) (uomRow, error) {
	var u uomRow
	err := tx.QueryRow(ctx, `SELECT id, code, category_id, factor_to_ref, precision FROM inventory.uoms WHERE id = $1`, uomID).
		Scan(&u.ID, &u.Code, &u.Category, &u.Factor, &u.Precision)
	if err == pgx.ErrNoRows {
		return u, apperr.Validation("uom_not_found", "unit does not exist")
	}
	return u, err
}

// Factor returns how many base units one unit of uomID is for this item:
// an item-specific conversion first (1 bag of rice = 25 kg), then a conversion inside the same
// unit category (1 kg = 1000 g).
func Factor(ctx context.Context, tx pgx.Tx, item Item, uomID uuid.UUID) (dec.Decimal, error) {
	if uomID == uuid.Nil || uomID == item.BaseUomID {
		return dec.I(1), nil
	}
	var f dec.Decimal
	err := tx.QueryRow(ctx, `SELECT factor FROM inventory.item_uoms WHERE item_id = $1 AND uom_id = $2`, item.ID, uomID).Scan(&f)
	if err == nil {
		return f, nil
	}
	if err != pgx.ErrNoRows {
		return dec.Zero, err
	}
	u, err := loadUom(ctx, tx, uomID)
	if err != nil {
		return dec.Zero, err
	}
	base, err := loadUom(ctx, tx, item.BaseUomID)
	if err != nil {
		return dec.Zero, err
	}
	if u.Category != base.Category {
		return dec.Zero, apperr.Validation("uom_not_convertible", "%s cannot be converted to %s for item %s", u.Code, base.Code, item.Name)
	}
	return dec.Div(u.Factor, base.Factor), nil
}

// ToBase converts an entered quantity to the item's base unit.
// For a dual-unit item, a quantity entered in the secondary unit (or a unit of its category) is
// converted with avg, the lot's average secondary quantity per base unit; Qty2 is then the entered amount.
// Otherwise Qty2 is derived as Qty × avg so both measures move together.
func ToBase(ctx context.Context, tx pgx.Tx, item Item, avg dec.Decimal, qty dec.Decimal, uomID uuid.UUID) (Conv, error) {
	if item.Dual() && uomID != uuid.Nil && uomID != item.BaseUomID {
		if sec, ok, err := secondaryFactor(ctx, tx, item, uomID); err != nil {
			return Conv{}, err
		} else if ok {
			if !avg.IsPositive() {
				return Conv{}, apperr.Validation("no_average", "item %s has no average to convert between its two units", item.Name)
			}
			qty2 := dec.Qty(qty.Mul(sec))
			return Conv{Qty: dec.Qty(dec.Div(qty2, avg)), Qty2: qty2, Factor: dec.Div(sec, avg), ViaSecondary: true}, nil
		}
	}
	f, err := Factor(ctx, tx, item, uomID)
	if err != nil {
		return Conv{}, err
	}
	c := Conv{Qty: dec.Qty(qty.Mul(f)), Factor: f}
	if item.Dual() {
		c.Qty2 = dec.Qty(c.Qty.Mul(avg))
	}
	return c, nil
}

// secondaryFactor reports whether uomID is the item's secondary unit or in its category, and how
// many secondary units one of it is.
func secondaryFactor(ctx context.Context, tx pgx.Tx, item Item, uomID uuid.UUID) (dec.Decimal, bool, error) {
	if uomID == item.SecondaryUomID {
		return dec.I(1), true, nil
	}
	// An item-specific unit (a bag of rings) is a base-unit conversion, not a secondary one.
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.item_uoms WHERE item_id = $1 AND uom_id = $2`, item.ID, uomID).Scan(&n); err != nil {
		return dec.Zero, false, err
	}
	if n > 0 {
		return dec.Zero, false, nil
	}
	u, err := loadUom(ctx, tx, uomID)
	if err != nil {
		return dec.Zero, false, err
	}
	base, err := loadUom(ctx, tx, item.BaseUomID)
	if err != nil {
		return dec.Zero, false, err
	}
	if u.Category == base.Category {
		return dec.Zero, false, nil
	}
	sec, err := loadUom(ctx, tx, item.SecondaryUomID)
	if err != nil {
		return dec.Zero, false, err
	}
	if u.Category != sec.Category {
		return dec.Zero, false, nil
	}
	return dec.Div(u.Factor, sec.Factor), true, nil
}

// SecondaryIn converts a secondary-unit quantity of the item into another unit of the same category
// (e.g. 2,530 g into 2.53 kg), for prices set on the secondary measure.
func SecondaryIn(ctx context.Context, tx pgx.Tx, item Item, qty2 dec.Decimal, uomID uuid.UUID) (dec.Decimal, error) {
	if uomID == uuid.Nil || uomID == item.SecondaryUomID {
		return qty2, nil
	}
	f, ok, err := secondaryFactor(ctx, tx, item, uomID)
	if err != nil {
		return dec.Zero, err
	}
	if !ok {
		return dec.Zero, apperr.Validation("uom_not_convertible", "unit cannot be used to price the second measure of item %s", item.Name)
	}
	return dec.Qty(dec.Div(qty2, f)), nil
}

// RoundQty rounds an entered quantity to the precision of its unit.
func RoundQty(ctx context.Context, tx pgx.Tx, qty dec.Decimal, uomID uuid.UUID) (dec.Decimal, error) {
	u, err := loadUom(ctx, tx, uomID)
	if err != nil {
		return dec.Zero, err
	}
	return qty.Round(u.Precision), nil
}

// MixedUnits renders a base quantity in the item's largest alternate unit plus the rest,
// e.g. 240.5 kg with a 25 kg bag → "9 bag + 15.5 kg".
func MixedUnits(ctx context.Context, tx pgx.Tx, item Item, qty dec.Decimal) (string, error) {
	var code string
	var factor dec.Decimal
	err := tx.QueryRow(ctx, `
		SELECT u.code, iu.factor FROM inventory.item_uoms iu JOIN inventory.uoms u ON u.id = iu.uom_id
		WHERE iu.item_id = $1 AND iu.factor > 1 ORDER BY iu.factor DESC LIMIT 1`, item.ID).Scan(&code, &factor)
	if err == pgx.ErrNoRows || (err == nil && qty.LessThan(factor)) {
		return fmt.Sprintf("%s %s", qty.String(), item.BaseUomCode), nil
	}
	if err != nil {
		return "", err
	}
	whole := qty.Div(factor).Floor()
	rest := qty.Sub(whole.Mul(factor))
	if rest.IsZero() {
		return fmt.Sprintf("%s %s", whole.String(), code), nil
	}
	return fmt.Sprintf("%s %s + %s %s", whole.String(), code, rest.String(), item.BaseUomCode), nil
}
