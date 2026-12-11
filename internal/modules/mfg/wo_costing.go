package mfg

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// workOrderCosting decides how a new work order is costed. An explicit choice wins; otherwise a
// product valued at standard (its own valuation method, or the company's when it has none) is
// costed at standard. It also returns the product's standard cost per base unit (zero when unset).
func workOrderCosting(ctx context.Context, tx pgx.Tx, companyID, itemID uuid.UUID, choice string) (string, dec.Decimal, error) {
	var valuation string
	var std dec.Decimal
	if err := tx.QueryRow(ctx, `SELECT coalesce(valuation_method, ''), standard_cost FROM inventory.items WHERE id = $1`, itemID).Scan(&valuation, &std); err != nil {
		if err == pgx.ErrNoRows {
			return "", dec.Zero, apperr.NotFound("item")
		}
		return "", dec.Zero, err
	}
	switch choice {
	case CostingActual, CostingStandard:
		return choice, std, nil
	case "":
	default:
		return "", dec.Zero, apperr.Validation("bad_costing", "costing must be %s or %s", CostingActual, CostingStandard)
	}
	if valuation == "" {
		settings, err := inventory.LoadSettings(ctx, tx, companyID)
		if err != nil {
			return "", dec.Zero, err
		}
		valuation = settings.Valuation
	}
	if valuation == "standard" {
		return CostingStandard, std, nil
	}
	return CostingActual, std, nil
}

// standardFor returns the standard costing of a work order's output for the engine: the standard
// unit cost is the work order's standard for the planned quantity per unit (which CreateWorkOrder
// set from the item's standard cost when it has one). Nil under actual costing, or when the work
// order has no standard cost at all (the output then carries its actual cost and no variance).
func standardFor(w WorkOrder) *StandardCosting {
	if w.Costing != CostingStandard || !w.StandardCost.IsPositive() || !w.QtyPlanned.IsPositive() {
		return nil
	}
	return &StandardCosting{ItemID: w.ItemID, UnitCost: dec.Cost(dec.Div(w.StandardCost, w.QtyPlanned)), Role: roleProductionVariance}
}
