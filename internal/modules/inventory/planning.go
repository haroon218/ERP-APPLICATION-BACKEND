package inventory

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Lot sizing policies of an item (inventory.items.lot_sizing, migration 0052).
const (
	LotForLot = "lot_for_lot" // order the net shortage
	OrderUpTo = "order_up_to" // order enough to bring stock up to max_qty
)

// ItemPlanning is what material planning (MRP) needs to know about an item.
type ItemPlanning struct {
	ItemID       uuid.UUID    `json:"item_id"`
	ReorderLevel dec.Decimal  `json:"reorder_level"`
	SafetyStock  dec.Decimal  `json:"safety_stock"`
	MaxQty       dec.Decimal  `json:"max_qty"`
	LeadTimeDays int          `json:"lead_time_days"` // making or buying; a preferred vendor's lead time overrides it for purchases
	LotSizing    string       `json:"lot_sizing"`
	MinOrderQty  dec.Decimal  `json:"min_order_qty"`
	Multiple     dec.Decimal  `json:"order_multiple"`
	VendorID     *uuid.UUID   `json:"preferred_vendor_id"`
	VendorLead   *int         `json:"preferred_vendor_lead_time_days"`
	VendorPrice  *dec.Decimal `json:"preferred_vendor_last_price"`
}

// PurchaseLeadTime is how many days a purchase of the item takes: the preferred vendor's lead
// time when it has one, otherwise the item's.
func (p ItemPlanning) PurchaseLeadTime() int {
	if p.VendorLead != nil {
		return *p.VendorLead
	}
	return p.LeadTimeDays
}

// LotSize turns a net shortage into an order quantity: up to max_qty under order_up_to (avail is
// what is on hand and on order less demand), then at least min_order_qty, then rounded up to a
// multiple of order_multiple. A shortage that is not positive orders nothing.
func (p ItemPlanning) LotSize(short, avail dec.Decimal) dec.Decimal {
	if !short.IsPositive() {
		return dec.Zero
	}
	q := short
	if p.LotSizing == OrderUpTo && p.MaxQty.IsPositive() {
		if up := p.MaxQty.Sub(avail); up.GreaterThan(q) {
			q = up
		}
	}
	if p.MinOrderQty.IsPositive() && q.LessThan(p.MinOrderQty) {
		q = p.MinOrderQty
	}
	if p.Multiple.IsPositive() {
		n := q.Div(p.Multiple).Ceil()
		q = n.Mul(p.Multiple)
	}
	return dec.Qty(q)
}

// LoadItemPlanning reads the planning data of an item, with its preferred vendor if it has one.
func LoadItemPlanning(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) (ItemPlanning, error) {
	p := ItemPlanning{ItemID: itemID}
	err := tx.QueryRow(ctx, `
		SELECT coalesce(i.reorder_level, 0), coalesce(i.safety_stock, 0), coalesce(i.max_qty, 0), coalesce(i.lead_time_days, 0),
			i.lot_sizing, coalesce(i.min_order_qty, 0), coalesce(i.order_multiple, 0), v.party_id, v.lead_time_days, v.last_price
		FROM inventory.items i
		LEFT JOIN LATERAL (SELECT party_id, lead_time_days, last_price FROM inventory.item_vendors
			WHERE item_id = i.id AND is_preferred ORDER BY id LIMIT 1) v ON true
		WHERE i.id = $1`, itemID).Scan(&p.ReorderLevel, &p.SafetyStock, &p.MaxQty, &p.LeadTimeDays,
		&p.LotSizing, &p.MinOrderQty, &p.Multiple, &p.VendorID, &p.VendorLead, &p.VendorPrice)
	if err == pgx.ErrNoRows {
		return p, apperr.NotFound("item")
	}
	return p, err
}

// GetItemPlanning returns the planning data of an item that is not deleted.
func (s *Service) GetItemPlanning(ctx context.Context, itemID uuid.UUID) (ItemPlanning, error) {
	var out ItemPlanning
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var live bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.items WHERE id = $1 AND deleted_at IS NULL)`, itemID).Scan(&live); err != nil {
			return err
		}
		if !live {
			return apperr.NotFound("item")
		}
		var err error
		out, err = LoadItemPlanning(ctx, tx, itemID)
		return err
	})
	return out, err
}

// ItemPlanningInput changes the planning data of an item. Nil fields are left alone.
type ItemPlanningInput struct {
	SafetyStock  *dec.Decimal `json:"safety_stock"`
	LeadTimeDays *int         `json:"lead_time_days"`
	LotSizing    *string      `json:"lot_sizing"`
	MinOrderQty  *dec.Decimal `json:"min_order_qty"`
	Multiple     *dec.Decimal `json:"order_multiple"`
	MaxQty       *dec.Decimal `json:"max_qty"`
}

// SetItemPlanning changes the planning data of an item (reorder level stays with UpdateItem).
func (s *Service) SetItemPlanning(ctx context.Context, itemID uuid.UUID, in ItemPlanningInput) (ItemPlanning, error) {
	var out ItemPlanning
	for _, d := range []*dec.Decimal{in.SafetyStock, in.MinOrderQty, in.MaxQty} {
		if d != nil && d.IsNegative() {
			return out, apperr.Validation("bad_qty", "planning quantities cannot be negative")
		}
	}
	if in.Multiple != nil && !in.Multiple.IsPositive() {
		return out, apperr.Validation("bad_qty", "the order multiple must be greater than zero")
	}
	if in.LeadTimeDays != nil && (*in.LeadTimeDays < 0 || *in.LeadTimeDays > 3650) {
		return out, apperr.Validation("bad_lead_time", "the lead time must be between 0 and 3650 days")
	}
	if in.LotSizing != nil && *in.LotSizing != LotForLot && *in.LotSizing != OrderUpTo {
		return out, apperr.Validation("bad_lot_sizing", "lot sizing must be %s or %s", LotForLot, OrderUpTo)
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, _ := tenancy.From(ctx)
		before, err := LoadItemPlanning(ctx, tx, itemID)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE inventory.items SET safety_stock = coalesce($2, safety_stock), lead_time_days = coalesce($3, lead_time_days),
				lot_sizing = coalesce($4, lot_sizing), min_order_qty = coalesce($5, min_order_qty), order_multiple = coalesce($6, order_multiple),
				max_qty = coalesce($7, max_qty), version = version + 1, updated_at = now(), updated_by = $8
			WHERE id = $1 AND deleted_at IS NULL`,
			itemID, in.SafetyStock, in.LeadTimeDays, in.LotSizing, in.MinOrderQty, in.Multiple, in.MaxQty, nullUUID(id.UserID))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.NotFound("item")
		}
		if out, err = LoadItemPlanning(ctx, tx, itemID); err != nil {
			return err
		}
		return trail(ctx, tx, "inventory.item", itemID, audit.ActionUpdate, before, out, EventItemUpdated, map[string]any{"item_id": itemID, "change": "planning"})
	})
	return out, err
}
