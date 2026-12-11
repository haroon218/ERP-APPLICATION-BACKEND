package mfg

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// ConvertInput turns open MRP suggestions into documents: purchases into draft purchase orders,
// one per vendor, and production into planned work orders, one per suggestion (ADR-0022).
type ConvertInput struct {
	CompanyID     uuid.UUID   `json:"-"`
	SuggestionIDs []uuid.UUID `json:"suggestion_ids"`
	Date          time.Time   `json:"date"`         // date of the orders; today when empty
	WarehouseID   uuid.UUID   `json:"warehouse_id"` // where goods are received and made; the company's first warehouse when empty
	VendorID      uuid.UUID   `json:"vendor_id"`    // for purchases of items that have no preferred vendor
}

// ConvertedDoc is a document made from suggestions.
type ConvertedDoc struct {
	ID            uuid.UUID   `json:"id"`
	DocNo         string      `json:"doc_no"`
	VendorID      *uuid.UUID  `json:"vendor_id,omitempty"` // purchase orders
	ItemID        *uuid.UUID  `json:"item_id,omitempty"`   // work orders
	SuggestionIDs []uuid.UUID `json:"suggestion_ids"`
}

// ConvertResult lists the documents made.
type ConvertResult struct {
	PurchaseOrders []ConvertedDoc `json:"purchase_orders"`
	WorkOrders     []ConvertedDoc `json:"work_orders"`
}

type mrpSuggestionRow struct {
	id, item, uom   uuid.UUID
	kind, status    string
	name            string
	qty             dec.Decimal
	need, order     time.Time
	vendor          *uuid.UUID
	vendorPrice     *dec.Decimal
	preferredVendor *uuid.UUID
}

// ConvertSuggestions makes draft purchase orders and planned work orders from open suggestions
// and marks the suggestions accepted, all in one transaction. A purchase goes to the item's
// preferred vendor (or in.VendorID) at the vendor's last price; a purchase order's expected date
// is the earliest need date of its lines. A work order starts on the suggestion's order date and
// is due on its need date.
func (s *Service) ConvertSuggestions(ctx context.Context, in ConvertInput) (ConvertResult, error) {
	out := ConvertResult{PurchaseOrders: []ConvertedDoc{}, WorkOrders: []ConvertedDoc{}}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if len(in.SuggestionIDs) == 0 {
			return apperr.Validation("no_suggestions", "choose at least one suggestion")
		}
		date := dateOrToday(in.Date)
		warehouseID, err := planWarehouse(ctx, tx, in.CompanyID, in.WarehouseID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT s.id, s.item_id, i.base_uom_id, s.kind, s.status, i.name, s.qty, s.need_date, coalesce(s.order_date, s.need_date), s.vendor_id
			FROM mfg.mrp_suggestions s JOIN inventory.items i ON i.id = s.item_id
			WHERE s.company_id = $1 AND s.id = ANY($2)
			ORDER BY s.kind, s.need_date, i.name, s.id
			FOR UPDATE OF s`, in.CompanyID, in.SuggestionIDs)
		if err != nil {
			return err
		}
		sgs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*mrpSuggestionRow, error) {
			x := &mrpSuggestionRow{}
			err := r.Scan(&x.id, &x.item, &x.uom, &x.kind, &x.status, &x.name, &x.qty, &x.need, &x.order, &x.vendor)
			return x, err
		})
		if err != nil {
			return err
		}
		unique := map[uuid.UUID]bool{}
		for _, id := range in.SuggestionIDs {
			unique[id] = true
		}
		if len(sgs) != len(unique) {
			return apperr.NotFound("MRP suggestion")
		}

		// Purchases, grouped by vendor in the order the vendors first appear.
		var vendors []uuid.UUID
		byVendor := map[uuid.UUID][]*mrpSuggestionRow{}
		for _, x := range sgs {
			if x.status != "open" {
				return apperr.Conflict("not_open", "the suggestion for %s is %s: only open suggestions can be converted", x.name, x.status)
			}
			if x.kind != "purchase" {
				continue
			}
			plan, err := inventory.LoadItemPlanning(ctx, tx, x.item)
			if err != nil {
				return err
			}
			x.preferredVendor, x.vendorPrice = plan.VendorID, plan.VendorPrice
			v := in.VendorID
			if x.vendor != nil && *x.vendor != uuid.Nil {
				v = *x.vendor
			} else if v == uuid.Nil && plan.VendorID != nil {
				v = *plan.VendorID
			}
			if v == uuid.Nil {
				return apperr.Validation("no_vendor", "%s has no preferred vendor: choose the vendor to buy it from", x.name)
			}
			if _, seen := byVendor[v]; !seen {
				vendors = append(vendors, v)
			}
			byVendor[v] = append(byVendor[v], x)
		}
		for _, v := range vendors {
			group := byVendor[v]
			po := purchase.OrderInput{CompanyID: in.CompanyID, VendorID: v, WarehouseID: warehouseID, Date: date, Notes: "Planned by MRP"}
			var expected time.Time
			doc := ConvertedDoc{VendorID: &v}
			for _, x := range group {
				price := dec.Zero
				if x.vendorPrice != nil && x.preferredVendor != nil && *x.preferredVendor == v {
					price = *x.vendorPrice
				}
				po.Lines = append(po.Lines, purchase.OrderLineInput{ItemID: x.item, Qty: x.qty, UomID: x.uom, UnitPrice: price})
				if expected.IsZero() || x.need.Before(expected) {
					expected = x.need
				}
				doc.SuggestionIDs = append(doc.SuggestionIDs, x.id)
			}
			po.ExpectedDate = &expected
			order, err := purchase.CreateOrderTx(ctx, tx, po)
			if err != nil {
				return err
			}
			doc.ID, doc.DocNo = order.ID, order.DocNo
			if _, err := tx.Exec(ctx, `
				UPDATE mfg.mrp_suggestions SET status = 'accepted', purchase_order_id = $2, vendor_id = $3, converted_at = now()
				WHERE id = ANY($1)`, doc.SuggestionIDs, order.ID, v); err != nil {
				return err
			}
			out.PurchaseOrders = append(out.PurchaseOrders, doc)
		}

		// Production: a planned work order each, on the item's default recipe.
		for _, x := range sgs {
			if x.kind != "produce" {
				continue
			}
			start, end := x.order, x.need
			wo, err := s.CreateWorkOrder(ctx, WorkOrderInput{CompanyID: in.CompanyID, WarehouseID: warehouseID, Date: date, ItemID: x.item,
				Qty: x.qty, PlannedStart: &start, PlannedEnd: &end, Notes: "Planned by MRP"}) // joins this transaction
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE mfg.mrp_suggestions SET status = 'accepted', work_order_id = $2, converted_at = now() WHERE id = $1`,
				x.id, wo.ID); err != nil {
				return err
			}
			item := x.item
			out.WorkOrders = append(out.WorkOrders, ConvertedDoc{ID: wo.ID, DocNo: wo.DocNo, ItemID: &item, SuggestionIDs: []uuid.UUID{x.id}})
		}
		return record(ctx, tx, "mfg.mrp_conversion", ids.New(), audit.ActionCreate, nil, out, "mfg.mrp.converted")
	})
	return out, err
}

// planWarehouse is the warehouse given, checked to belong to the company, or the company's first
// active warehouse.
func planWarehouse(ctx context.Context, tx pgx.Tx, companyID, warehouseID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id FROM core.warehouses
		WHERE company_id = $1 AND deleted_at IS NULL AND ($2::uuid IS NULL OR id = $2) AND ($2::uuid IS NOT NULL OR is_active)
		ORDER BY code LIMIT 1`, companyID, nullUUID(warehouseID)).Scan(&id)
	if err == pgx.ErrNoRows {
		if warehouseID != uuid.Nil {
			return uuid.Nil, apperr.NotFound("warehouse")
		}
		return uuid.Nil, apperr.Validation("warehouse_required", "the company has no warehouse")
	}
	return id, err
}
