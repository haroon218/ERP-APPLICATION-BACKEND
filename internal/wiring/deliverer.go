package wiring

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// SalesDeliverer posts the sales delivery of a WMS shipment through sales.DeliverOrderTx, in the
// shipment's transaction. The goods have already left their staging bin, so every stock move is
// posted with BinsHandled.
type SalesDeliverer struct {
	Sales *sales.Service
}

var _ wms.Deliverer = SalesDeliverer{}

// NewSalesDeliverer returns the Deliverer the API gives the WMS module.
func NewSalesDeliverer() wms.Deliverer {
	return SalesDeliverer{Sales: &sales.Service{}}
}

// DeliverShipment posts the delivery of exactly the shipped lots. A shipment with no lines is
// refused: sales reads an empty line list as "deliver everything still open".
func (d SalesDeliverer) DeliverShipment(ctx context.Context, tx pgx.Tx, s wms.ShipmentDelivery) (wms.DeliveryRef, error) {
	if len(s.Lines) == 0 {
		return wms.DeliveryRef{}, apperr.Validation("empty_shipment", "the shipment has nothing to deliver")
	}
	itemIDs := make([]uuid.UUID, 0, len(s.Lines))
	for _, l := range s.Lines {
		itemIDs = append(itemIDs, l.ItemID)
	}
	items, err := inventory.GetItems(ctx, tx, itemIDs)
	if err != nil {
		return wms.DeliveryRef{}, err
	}
	lines := make([]sales.DeliveryLine, 0, len(s.Lines))
	for _, l := range s.Lines {
		qty2 := l.Qty2
		if !items[l.ItemID].Dual() {
			qty2 = dec.Zero // sales refuses a second quantity on a single-unit item
		}
		lines = append(lines, sales.DeliveryLine{OrderLineID: l.OrderLineID, LotID: l.LotID, Qty: l.Qty, Qty2: qty2})
	}
	res, err := d.Sales.DeliverOrderTx(ctx, tx, sales.DeliveryInput{
		CompanyID:   s.CompanyID,
		OrderID:     s.OrderID,
		Date:        s.Date,
		Lines:       lines,
		Notes:       "Shipment " + s.ShipmentNo,
		BinsHandled: true,
	})
	if err != nil {
		return wms.DeliveryRef{}, err
	}
	return wms.DeliveryRef{ID: res.ID, DocNo: res.DocNo}, nil
}
