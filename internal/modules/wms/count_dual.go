package wms

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/dec"
)

// weightCount is how a dual-unit count line counted in both measures was booked (ADR-0023).
type weightCount struct {
	value       dec.Decimal // count gain or loss of the piece variance, signed
	qty2        dec.Decimal // change of the second measure: counted less system
	expected    dec.Decimal // weight the system expected once the piece variance is booked
	actual      dec.Decimal // weight counted
	diff        dec.Decimal // actual less expected: the weight variance
	signedValue dec.Decimal // posted to Weight Variance, positive for a gain (zero when the weight is the second measure)
	posted      bool        // there was a weight variance
}

// countWeightVariance books a dual-unit count line counted in pieces and weight. The piece variance
// is a count gain or loss (adjust) carrying the weight the line's own pieces weigh on average
// (system weight over system pieces); what the weight differs beyond that is a weight variance:
// valued and posted to Weight Variance when the item is stocked by weight, a change of qty2 alone
// when the weight is the second measure. Stock found where the system had none is explained by
// its pieces entirely.
func countWeightVariance(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, item inventory.Item, lotID uuid.UUID, sys, cnt, sys2, cnt2 dec.Decimal,
	adjust func(qty, qty2 dec.Decimal) (dec.Decimal, error), base inventory.Move, journal *[]acct.Line) (weightCount, error) {
	var w weightCount
	var baseCat string
	if err := tx.QueryRow(ctx, `SELECT c.code FROM inventory.uoms u JOIN inventory.uom_categories c ON c.id = u.category_id WHERE u.id = $1`, item.BaseUomID).Scan(&baseCat); err != nil {
		return w, err
	}
	variance := cnt.Sub(sys)
	w.qty2 = cnt2.Sub(sys2)
	move := base
	move.MoveType = "weight_variance"
	zero := dec.Zero
	var err error
	if baseCat != "weight" {
		// Stocked in pieces; the weight is the second measure and carries no value.
		explained := w.qty2
		if sys.IsPositive() {
			explained = dec.Qty(dec.Div(variance.Mul(sys2), sys))
		}
		if w.value, err = adjust(variance, explained); err != nil {
			return w, err
		}
		w.expected, w.actual = sys2.Add(explained), cnt2
		move.Qty2, move.Value = w.qty2.Sub(explained), &zero
	} else {
		// Stocked by weight; the pieces are the second measure.
		explained, pieces := variance, w.qty2
		if sys.IsPositive() {
			explained = dec.Zero
			if sys2.IsPositive() {
				explained = dec.Qty(dec.Div(w.qty2.Mul(sys), sys2))
			}
		}
		if explained.IsZero() {
			pieces = dec.Zero // the pieces move with the weight variance
		}
		if w.value, err = adjust(explained, pieces); err != nil {
			return w, err
		}
		w.expected, w.actual = sys.Add(explained), cnt
		move.Qty, move.Qty2 = variance.Sub(explained), w.qty2.Sub(pieces)
		switch {
		case move.Qty.IsZero():
			move.Value = &zero
		case move.Qty.IsPositive():
			cost, err := inventory.AvgCost(ctx, tx, companyID, item, lotID)
			if err != nil {
				return w, err
			}
			v := dec.Money(move.Qty.Mul(cost))
			move.Value = &v
		}
	}
	w.diff = w.actual.Sub(w.expected)
	if move.Qty.IsZero() && move.Qty2.IsZero() {
		return w, nil
	}
	w.posted = true
	posted, err := inventory.Post(ctx, tx, companyID, []inventory.Move{move})
	if err != nil {
		return w, err
	}
	v := posted[0].Cost()
	switch {
	case move.Qty.IsNegative():
		w.signedValue = v.Neg()
		if v.IsPositive() {
			*journal = append(*journal, acct.Dr(acct.RoleWeightVariance, v).WithItem(item.ID, item.CategoryID), acct.Cr(acct.RoleInventory, v).WithItem(item.ID, item.CategoryID))
		}
	case move.Qty.IsPositive():
		w.signedValue = v
		if v.IsPositive() {
			*journal = append(*journal, acct.Dr(acct.RoleInventory, v).WithItem(item.ID, item.CategoryID), acct.Cr(acct.RoleWeightVariance, v).WithItem(item.ID, item.CategoryID))
		}
	}
	return w, nil
}
