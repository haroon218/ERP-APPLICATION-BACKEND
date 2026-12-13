package sales

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// OrderDetailLine is one line of a sales order with what is still open to deliver and invoice.
type OrderDetailLine struct {
	ID           uuid.UUID   `json:"id"`
	LineNo       int         `json:"line_no"`
	ItemID       uuid.UUID   `json:"item_id"`
	ItemName     string      `json:"item_name"`
	Uom          string      `json:"uom"` // base unit; Qty and the delivered/invoiced quantities are in it
	Qty          dec.Decimal `json:"qty"`
	QtyDelivered dec.Decimal `json:"qty_delivered"`
	QtyInvoiced  dec.Decimal `json:"qty_invoiced"`
	UnitPrice    dec.Decimal `json:"unit_price"`
	LineTotal    dec.Decimal `json:"line_total"` // without tax
	TaxAmount    dec.Decimal `json:"tax_amount"`
}

// OrderDetail is a sales order with its lines, for the order screen.
type OrderDetail struct {
	OrderRow
	QuotationID uuid.UUID         `json:"quotation_id"`
	Notes       string            `json:"notes"`
	Lines       []OrderDetailLine `json:"lines"`
}

// GetOrder returns one sales order with its lines.
func (s *Service) GetOrder(ctx context.Context, companyID, orderID uuid.UUID) (OrderDetail, error) {
	var o OrderDetail
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT d.id, d.doc_no, d.doc_date, d.expected_date, d.status, d.customer_id, coalesce(p.name, ''), d.warehouse_id, coalesce(w.name, ''),
				d.tax_total, d.total, coalesce(d.quotation_id, `+zeroUUID+`), coalesce(d.notes, '')
			FROM sales.sales_orders d
			LEFT JOIN core.parties p ON p.id = d.customer_id
			LEFT JOIN core.warehouses w ON w.id = d.warehouse_id
			WHERE d.id = $1 AND d.company_id = $2`, orderID, companyID).
			Scan(&o.ID, &o.DocNo, &o.Date, &o.ExpectedDate, &o.Status, &o.CustomerID, &o.CustomerName, &o.WarehouseID, &o.WarehouseName,
				&o.Tax, &o.Total, &o.QuotationID, &o.Notes)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("sales order")
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT l.id, l.line_no, l.item_id, i.name, coalesce(bu.code, ''), l.qty, l.qty_delivered, l.qty_invoiced, l.unit_price, l.line_total,
				coalesce(l.tax_amount, 0)
			FROM sales.sales_order_lines l
			JOIN inventory.items i ON i.id = l.item_id
			LEFT JOIN inventory.uoms bu ON bu.id = i.base_uom_id
			WHERE l.sales_order_id = $1 ORDER BY l.line_no`, orderID)
		if err != nil {
			return err
		}
		o.Lines, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (OrderDetailLine, error) {
			var l OrderDetailLine
			err := r.Scan(&l.ID, &l.LineNo, &l.ItemID, &l.ItemName, &l.Uom, &l.Qty, &l.QtyDelivered, &l.QtyInvoiced, &l.UnitPrice, &l.LineTotal, &l.TaxAmount)
			return l, err
		})
		if err != nil {
			return err
		}
		for _, l := range o.Lines {
			o.Qty, o.QtyDelivered, o.QtyInvoiced = o.Qty.Add(l.Qty), o.QtyDelivered.Add(l.QtyDelivered), o.QtyInvoiced.Add(l.QtyInvoiced)
		}
		return nil
	})
	return o, err
}
