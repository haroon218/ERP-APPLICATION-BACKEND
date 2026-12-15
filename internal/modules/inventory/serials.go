package inventory

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Serial numbers / IMEI (ADR-0035, electronics): a register of the units of an item whose tracking is
// "serial". Quantities stay in the stock ledger; the register says which unit came in on which bill and
// left on which invoice, and its warranty end. Buying records one serial per unit; selling needs them.

const (
	SerialInStock = "in_stock"
	SerialSold    = "sold"
)

// cleanSerials trims the serials, drops blanks and refuses a serial given twice.
func cleanSerials(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if seen[s] {
			return nil, apperr.Validation("serial_repeated", "serial %s is given twice", s)
		}
		seen[s] = true
		out = append(out, s)
	}
	return out, nil
}

// serialsFor checks that a serial item has exactly one serial per base unit and a plain item none.
func serialsFor(item Item, qty dec.Decimal, serials []string, verb string) ([]string, error) {
	list, err := cleanSerials(serials)
	if err != nil {
		return nil, err
	}
	if item.Tracking != "serial" {
		if len(list) > 0 {
			return nil, apperr.Validation("not_serial_item", "%s does not track serial numbers", item.Name)
		}
		return nil, nil
	}
	if !qty.Equal(dec.I(int64(len(list)))) {
		return nil, apperr.Validation("serials_count", "%s: give one serial / IMEI for each unit %s (%s units, %d serials)", item.Name, verb, qty.String(), len(list))
	}
	return list, nil
}

// ReceiveSerials records the units bought (qty in the base unit).
func ReceiveSerials(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, item Item, warehouseID uuid.UUID, qty dec.Decimal, serials []string,
	unitCost dec.Decimal, date time.Time, sourceID uuid.UUID) error {
	list, err := serialsFor(item, qty, serials, "bought")
	if err != nil || len(list) == 0 {
		return err
	}
	got := make([]uuid.UUID, 0, len(list))
	for _, s := range list {
		sid := ids.New()
		got = append(got, sid)
		_, err := tx.Exec(ctx, `
			INSERT INTO inventory.serials (id, tenant_id, company_id, item_id, serial_no, status, warehouse_id, cost, purchased_at, source_id)
			SELECT $1, c.tenant_id, c.id, $3, $4, 'in_stock', $5, $6, $7, $8 FROM core.companies c WHERE c.id = $2`,
			sid, companyID, item.ID, s, warehouseID, dec.Money(unitCost), date, sourceID)
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return apperr.Conflict("serial_exists", "serial / IMEI %s of %s is already recorded", s, item.Name)
		}
		if err != nil {
			return err
		}
	}
	return serialEvents(ctx, tx, got, SerialEvPurchased, SerialDoc{Type: "vendor_bill", ID: sourceID}, date)
}

// IssueSerials marks the units sold on an invoice; each must be in stock. The warranty runs from the
// sale date for the company's default_warranty_months (none when unset). It returns the serial id when
// the line sold exactly one unit (printed on the receipt).
func IssueSerials(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, item Item, qty dec.Decimal, serials []string, invoiceID uuid.UUID, date time.Time) (uuid.UUID, error) {
	if item.Tracking == "serial" && len(serials) == 0 {
		return uuid.Nil, apperr.Validation("serials_required", "%s: scan the serial / IMEI of each unit sold", item.Name)
	}
	list, err := serialsFor(item, qty, serials, "sold")
	if err != nil || len(list) == 0 {
		return uuid.Nil, err
	}
	rows, err := tx.Query(ctx, `
		UPDATE inventory.serials s SET status = 'sold', sold_invoice_id = $4, sold_at = $5,
			warranty_until = CASE WHEN w.months > 0 THEN ($5::date + make_interval(months => w.months))::date END
		FROM (SELECT coalesce(nullif(settings->>'default_warranty_months', '')::int, 0) AS months FROM core.companies WHERE id = $1) w
		WHERE s.company_id = $1 AND s.item_id = $2 AND s.serial_no = ANY($3) AND s.status = 'in_stock'
		RETURNING s.id, s.serial_no`, companyID, item.ID, list, invoiceID, date)
	if err != nil {
		return uuid.Nil, err
	}
	defer rows.Close()
	done := map[string]uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		var no string
		if err := rows.Scan(&id, &no); err != nil {
			return uuid.Nil, err
		}
		done[no] = id
	}
	if err := rows.Err(); err != nil {
		return uuid.Nil, err
	}
	for _, s := range list {
		if _, ok := done[s]; !ok {
			return uuid.Nil, apperr.Conflict("serial_not_in_stock", "serial / IMEI %s of %s is not in stock", s, item.Name)
		}
	}
	sold := make([]uuid.UUID, 0, len(done))
	for _, s := range list {
		sold = append(sold, done[s])
	}
	if err := serialEvents(ctx, tx, sold, SerialEvSold, SerialDoc{Type: "invoice", ID: invoiceID}, date); err != nil {
		return uuid.Nil, err
	}
	if len(list) == 1 {
		return done[list[0]], nil
	}
	return uuid.Nil, nil
}

// ReleaseSerials puts the units of a cancelled invoice back in stock.
func ReleaseSerials(ctx context.Context, tx pgx.Tx, invoiceID uuid.UUID) error {
	rows, err := tx.Query(ctx, `UPDATE inventory.serials SET status = 'in_stock', sold_invoice_id = NULL, sold_at = NULL, warranty_until = NULL
		WHERE sold_invoice_id = $1 AND status = 'sold' RETURNING id`, invoiceID)
	if err != nil {
		return err
	}
	back, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	return serialEvents(ctx, tx, back, SerialEvSaleCancelled, SerialDoc{Type: "invoice", ID: invoiceID}, time.Time{})
}

// DropSerials removes the units recorded by a cancelled purchase (none of them may have been sold:
// the stock reversal refuses that first).
func DropSerials(ctx context.Context, tx pgx.Tx, sourceID uuid.UUID) error {
	rows, err := tx.Query(ctx, `SELECT id FROM inventory.serials WHERE source_id = $1 AND status = 'in_stock'`, sourceID)
	if err != nil {
		return err
	}
	gone, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	if err := serialEvents(ctx, tx, gone, SerialEvPurchaseCancelled, SerialDoc{Type: "vendor_bill", ID: sourceID}, time.Time{}); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM inventory.serials WHERE source_id = $1 AND status = 'in_stock'`, sourceID)
	return err
}

// SerialRow is one unit for the serial number lookup (Stock → Serial numbers).
type SerialRow struct {
	ID            uuid.UUID   `json:"id"`
	SerialNo      string      `json:"serial_no"`
	ItemID        uuid.UUID   `json:"item_id"`
	ItemCode      string      `json:"item_code"`
	ItemName      string      `json:"item_name"`
	Status        string      `json:"status"`
	Cost          dec.Decimal `json:"cost"`
	PurchasedAt   *time.Time  `json:"purchased_at"`
	BillNo        string      `json:"bill_no"`
	SoldAt        *time.Time  `json:"sold_at"`
	InvoiceID     *uuid.UUID  `json:"invoice_id"`
	InvoiceNo     string      `json:"invoice_no"`
	CustomerName  string      `json:"customer_name"`
	WarrantyUntil *time.Time  `json:"warranty_until"`
}

// FindSerials returns the units whose serial contains q (newest first), or of one item.
func FindSerials(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, q string, itemID uuid.UUID, limit int) ([]SerialRow, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := tx.Query(ctx, `
		SELECT s.id, s.serial_no, s.item_id, i.code, i.name, s.status, s.cost, s.purchased_at, coalesce(b.doc_no, ''),
		       s.sold_at, s.sold_invoice_id, coalesce(v.doc_no, ''), coalesce(p.name, ''), s.warranty_until
		FROM inventory.serials s
		JOIN inventory.items i ON i.id = s.item_id
		LEFT JOIN purchase.vendor_bills b ON b.id = s.source_id
		LEFT JOIN sales.invoices v ON v.id = s.sold_invoice_id
		LEFT JOIN core.parties p ON p.id = v.customer_id
		WHERE s.company_id = $1 AND ($2 = '' OR s.serial_no ILIKE '%' || $2 || '%') AND ($3::uuid IS NULL OR s.item_id = $3)
		ORDER BY s.created_at DESC, s.id DESC LIMIT $4`, companyID, strings.TrimSpace(q), nullUUID(itemID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SerialRow{}
	for rows.Next() {
		var r SerialRow
		if err := rows.Scan(&r.ID, &r.SerialNo, &r.ItemID, &r.ItemCode, &r.ItemName, &r.Status, &r.Cost, &r.PurchasedAt, &r.BillNo,
			&r.SoldAt, &r.InvoiceID, &r.InvoiceNo, &r.CustomerName, &r.WarrantyUntil); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
