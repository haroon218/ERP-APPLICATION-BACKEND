package inventory

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// Electronics (X7, ADR-0052): the history of every serial / IMEI unit, units coming back on a sales return,
// warranty claims (a repair ticket, sent to the vendor on an RMA), and accessories suggested at the till.

// SerialEvent kinds.
const (
	SerialEvPurchased         = "purchased"
	SerialEvPurchaseCancelled = "purchase_cancelled"
	SerialEvSold              = "sold"
	SerialEvSaleCancelled     = "sale_cancelled"
	SerialEvReturned          = "returned"
	SerialEvClaimReceived     = "claim_received"
	SerialEvSentToVendor      = "sent_to_vendor"
	SerialEvBackFromVendor    = "back_from_vendor"
	SerialEvReplaced          = "replaced"
	SerialEvReplacement       = "replacement"
	SerialEvClaimDelivered    = "claim_delivered"
	SerialEvClaimCancelled    = "claim_cancelled"
)

// SerialDoc says which document a serial event came from.
type SerialDoc struct {
	Type    string // vendor_bill, goods_receipt, invoice, sales_return, warranty_claim
	ID      uuid.UUID
	No      string
	PartyID uuid.UUID
	Note    string
}

// serialEvents writes one history row for each unit; at is the business date (now when zero).
func serialEvents(ctx context.Context, tx pgx.Tx, serialIDs []uuid.UUID, kind string, doc SerialDoc, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	var by *uuid.UUID
	if who, ok := tenancy.From(ctx); ok && who.UserID != uuid.Nil {
		u := who.UserID
		by = &u
	}
	for _, sid := range serialIDs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.serial_events (id, tenant_id, company_id, serial_id, item_id, serial_no, at, kind, doc_type, doc_id, doc_no, party_id, warehouse_id, note, created_by)
			SELECT $1, s.tenant_id, s.company_id, s.id, s.item_id, s.serial_no, $3, $4, nullif($5, ''), $6, nullif($7, ''), $8, s.warehouse_id, nullif($9, ''), $10
			FROM inventory.serials s WHERE s.id = $2`,
			ids.New(), sid, at, kind, doc.Type, nullUUID(doc.ID), doc.No, nullUUID(doc.PartyID), doc.Note, by); err != nil {
			return err
		}
	}
	return nil
}

// ReturnSerials puts the units of a returned invoice line back in stock in warehouseID. The units are the
// serials given, or, when none are given, the units of the line still out with the customer when they are
// exactly the quantity returned (a line that sold one unit names it). Items not tracked by serial are skipped.
func ReturnSerials(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, item Item, invoiceID uuid.UUID, lineSerial *uuid.UUID,
	qty dec.Decimal, serials []string, warehouseID uuid.UUID, doc SerialDoc, date time.Time) error {
	if item.Tracking != "serial" {
		if len(serials) > 0 {
			return apperr.Validation("not_serial_item", "%s does not track serial numbers", item.Name)
		}
		return nil
	}
	list, err := cleanSerials(serials)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		SELECT id, serial_no FROM inventory.serials
		WHERE company_id = $1 AND item_id = $2 AND sold_invoice_id = $3 AND status = 'sold' AND ($4::uuid IS NULL OR id = $4)
		ORDER BY serial_no FOR UPDATE`, companyID, item.ID, invoiceID, lineSerial)
	if err != nil {
		return err
	}
	out := map[string]uuid.UUID{}
	var order []string
	for rows.Next() {
		var id uuid.UUID
		var no string
		if err := rows.Scan(&id, &no); err != nil {
			rows.Close()
			return err
		}
		out[no] = id
		order = append(order, no)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(list) == 0 {
		if !qty.Equal(dec.I(int64(len(order)))) {
			return apperr.Validation("serials_required", "%s: name the serial / IMEI of each unit returned (%s of %d units)", item.Name, qty.String(), len(order))
		}
		list = order
	}
	if !qty.Equal(dec.I(int64(len(list)))) {
		return apperr.Validation("serials_count", "%s: give one serial / IMEI for each unit returned (%s units, %d serials)", item.Name, qty.String(), len(list))
	}
	back := make([]uuid.UUID, 0, len(list))
	for _, s := range list {
		id, ok := out[s]
		if !ok {
			return apperr.Validation("serial_not_on_invoice", "serial / IMEI %s of %s was not sold on this invoice", s, item.Name)
		}
		back = append(back, id)
	}
	if _, err := tx.Exec(ctx, `UPDATE inventory.serials SET status = 'in_stock', warehouse_id = $2, sold_invoice_id = NULL, sold_at = NULL, warranty_until = NULL
		WHERE id = ANY($1)`, back, warehouseID); err != nil {
		return err
	}
	return serialEvents(ctx, tx, back, SerialEvReturned, doc, date)
}

// SerialEvent is one step in a unit's history.
type SerialEvent struct {
	ID        uuid.UUID  `json:"id"`
	SerialID  uuid.UUID  `json:"serial_id"`
	SerialNo  string     `json:"serial_no"`
	ItemID    uuid.UUID  `json:"item_id"`
	ItemCode  string     `json:"item_code"`
	ItemName  string     `json:"item_name"`
	At        time.Time  `json:"at"`
	Kind      string     `json:"kind"`
	DocType   string     `json:"doc_type"`
	DocID     *uuid.UUID `json:"doc_id"`
	DocNo     string     `json:"doc_no"`
	PartyID   *uuid.UUID `json:"party_id"`
	PartyName string     `json:"party_name"`
	Warehouse string     `json:"warehouse"`
	Note      string     `json:"note"`
}

// SerialHistoryQuery is the SQL of the serial history (also the report inventory.serial_history). $1 company,
// $2 serial id or NULL, $3 serial text (” for any), $4 item or NULL, $5 from, $6 to (NULL for open ends).
const SerialHistoryQuery = `
	SELECT e.id, e.serial_id, e.serial_no, e.item_id, i.code, i.name, e.at, e.kind, coalesce(e.doc_type, ''), e.doc_id,
	       coalesce(e.doc_no, b.doc_no, v.doc_no, ''), coalesce(e.party_id, b.vendor_id, v.customer_id),
	       coalesce(p.name, ''), coalesce(w.name, ''), coalesce(e.note, '')
	FROM inventory.serial_events e
	JOIN inventory.items i ON i.id = e.item_id
	LEFT JOIN purchase.vendor_bills b ON e.doc_type = 'vendor_bill' AND b.id = e.doc_id
	LEFT JOIN sales.invoices v ON e.doc_type = 'invoice' AND v.id = e.doc_id
	LEFT JOIN core.parties p ON p.id = coalesce(e.party_id, b.vendor_id, v.customer_id)
	LEFT JOIN core.warehouses w ON w.id = e.warehouse_id
	WHERE e.company_id = $1 AND ($2::uuid IS NULL OR e.serial_id = $2) AND ($3 = '' OR e.serial_no ILIKE '%' || $3 || '%')
	  AND ($4::uuid IS NULL OR e.item_id = $4) AND ($5::date IS NULL OR e.at >= $5::date) AND ($6::date IS NULL OR e.at < $6::date + 1)
	ORDER BY e.at, e.id`

// ScanSerialEvent reads one row of SerialHistoryQuery.
func ScanSerialEvent(r pgx.Row) (SerialEvent, error) {
	var e SerialEvent
	err := r.Scan(&e.ID, &e.SerialID, &e.SerialNo, &e.ItemID, &e.ItemCode, &e.ItemName, &e.At, &e.Kind, &e.DocType, &e.DocID,
		&e.DocNo, &e.PartyID, &e.PartyName, &e.Warehouse, &e.Note)
	return e, err
}

// SerialHistory returns the history of one unit, oldest first.
func (s *Service) SerialHistory(ctx context.Context, serialID uuid.UUID) ([]SerialEvent, error) {
	var out []SerialEvent
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		companyID, err := companyOf(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, SerialHistoryQuery+` LIMIT 500`, companyID, serialID, "", nil, nil, nil)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (SerialEvent, error) { return ScanSerialEvent(r) })
		if err != nil {
			return err
		}
		if len(out) == 0 {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.serials WHERE id = $1 AND company_id = $2`, serialID, companyID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return apperr.NotFound("serial")
			}
			out = []SerialEvent{}
		}
		return nil
	})
	return out, err
}

// ---- warranty claims ----

// Warranty claim statuses.
const (
	ClaimReceived  = "received"
	ClaimAtVendor  = "at_vendor"
	ClaimReady     = "ready"
	ClaimDelivered = "delivered"
	ClaimCancelled = "cancelled"
)

// SrcWarrantyClaim is the numbering and audit source of a warranty claim.
const SrcWarrantyClaim = "inventory.warranty_claim"

// ClaimInput opens a warranty claim (a repair ticket) for a unit that was sold.
type ClaimInput struct {
	SerialNo string    `json:"serial_no"`
	ItemID   uuid.UUID `json:"item_id"` // only when the same serial is recorded on two items
	Problem  string    `json:"problem"`
	Date     string    `json:"date"` // YYYY-MM-DD, default today
}

// ClaimSendInput sends a claim's unit to the vendor (RMA).
type ClaimSendInput struct {
	VendorID uuid.UUID `json:"vendor_id"` // default: the vendor the unit was bought from
	Date     string    `json:"date"`
	Note     string    `json:"note"`
}

// ClaimBackInput records what came back: "repaired", "replaced" (with the new unit's serial) or "rejected".
type ClaimBackInput struct {
	Outcome     string `json:"outcome"`
	NewSerialNo string `json:"new_serial_no"`
	Resolution  string `json:"resolution"`
	Date        string `json:"date"`
}

// ClaimStepInput is a plain step (deliver, cancel) with a date and a note.
type ClaimStepInput struct {
	Date string `json:"date"`
	Note string `json:"note"`
}

// WarrantyClaim is a repair ticket.
type WarrantyClaim struct {
	ID                  uuid.UUID  `json:"id"`
	DocNo               string     `json:"doc_no"`
	SerialID            uuid.UUID  `json:"serial_id"`
	SerialNo            string     `json:"serial_no"`
	ItemID              uuid.UUID  `json:"item_id"`
	ItemCode            string     `json:"item_code"`
	ItemName            string     `json:"item_name"`
	CustomerID          *uuid.UUID `json:"customer_id"`
	CustomerName        string     `json:"customer_name"`
	InvoiceID           *uuid.UUID `json:"invoice_id"`
	InvoiceNo           string     `json:"invoice_no"`
	ReceivedOn          string     `json:"received_on"`
	Problem             string     `json:"problem"`
	InWarranty          bool       `json:"in_warranty"`
	WarrantyUntil       *string    `json:"warranty_until"`
	Status              string     `json:"status"`
	VendorID            *uuid.UUID `json:"vendor_id"`
	VendorName          string     `json:"vendor_name"`
	RMANo               string     `json:"rma_no"`
	SentOn              *string    `json:"sent_on"`
	BackOn              *string    `json:"back_on"`
	Outcome             string     `json:"outcome"`
	ReplacementSerialNo string     `json:"replacement_serial_no"`
	Resolution          string     `json:"resolution"`
	DeliveredOn         *string    `json:"delivered_on"`
	Version             int        `json:"version"`
}

const claimCols = `
	c.id, c.doc_no, c.serial_id, s.serial_no, c.item_id, i.code, i.name, c.customer_id, coalesce(cu.name, ''), c.invoice_id,
	coalesce(v.doc_no, ''), to_char(c.received_on, 'YYYY-MM-DD'), c.problem, c.in_warranty, to_char(c.warranty_until, 'YYYY-MM-DD'),
	c.status, c.vendor_id, coalesce(ve.name, ''), coalesce(c.rma_no, ''), to_char(c.sent_on, 'YYYY-MM-DD'), to_char(c.back_on, 'YYYY-MM-DD'),
	coalesce(c.outcome, ''), coalesce(rs.serial_no, ''), coalesce(c.resolution, ''), to_char(c.delivered_on, 'YYYY-MM-DD'), c.version
	FROM inventory.warranty_claims c
	JOIN inventory.serials s ON s.id = c.serial_id
	JOIN inventory.items i ON i.id = c.item_id
	LEFT JOIN core.parties cu ON cu.id = c.customer_id
	LEFT JOIN sales.invoices v ON v.id = c.invoice_id
	LEFT JOIN core.parties ve ON ve.id = c.vendor_id
	LEFT JOIN inventory.serials rs ON rs.id = c.replacement_serial_id`

func scanClaim(r pgx.Row) (WarrantyClaim, error) {
	var c WarrantyClaim
	err := r.Scan(&c.ID, &c.DocNo, &c.SerialID, &c.SerialNo, &c.ItemID, &c.ItemCode, &c.ItemName, &c.CustomerID, &c.CustomerName,
		&c.InvoiceID, &c.InvoiceNo, &c.ReceivedOn, &c.Problem, &c.InWarranty, &c.WarrantyUntil, &c.Status, &c.VendorID, &c.VendorName,
		&c.RMANo, &c.SentOn, &c.BackOn, &c.Outcome, &c.ReplacementSerialNo, &c.Resolution, &c.DeliveredOn, &c.Version)
	return c, err
}

func getClaimTx(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID) (WarrantyClaim, error) {
	c, err := scanClaim(tx.QueryRow(ctx, `SELECT `+claimCols+` WHERE c.id = $1 AND c.company_id = $2`, id, companyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return c, apperr.NotFound("warranty claim")
	}
	return c, err
}

// claimDate parses a YYYY-MM-DD date (today when blank).
func claimDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Now().UTC().Truncate(24 * time.Hour), nil
	}
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		return d, apperr.Validation("bad_date", "date must be YYYY-MM-DD")
	}
	return d, nil
}

// OpenClaim takes a unit in for a warranty claim. The unit must have been sold and not be on another open
// claim; whether it is in warranty is decided on the day it is received (an out-of-warranty unit can still be
// taken in for a paid repair).
func (s *Service) OpenClaim(ctx context.Context, in ClaimInput) (WarrantyClaim, error) {
	var out WarrantyClaim
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		companyID, err := companyOf(ctx)
		if err != nil {
			return err
		}
		in.SerialNo, in.Problem = strings.TrimSpace(in.SerialNo), strings.TrimSpace(in.Problem)
		if in.SerialNo == "" {
			return apperr.Validation("serial_required", "scan or type the serial / IMEI")
		}
		if in.Problem == "" {
			return apperr.Validation("problem_required", "say what is wrong with the unit")
		}
		date, err := claimDate(in.Date)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT s.id, s.item_id, s.status, s.sold_invoice_id, s.warranty_until, v.customer_id
			FROM inventory.serials s LEFT JOIN sales.invoices v ON v.id = s.sold_invoice_id
			WHERE s.company_id = $1 AND s.serial_no = $2 AND ($3::uuid IS NULL OR s.item_id = $3) FOR UPDATE OF s`,
			companyID, in.SerialNo, nullUUID(in.ItemID))
		if err != nil {
			return err
		}
		type unit struct {
			id, itemID uuid.UUID
			status     string
			invoiceID  *uuid.UUID
			until      *time.Time
			customerID *uuid.UUID
		}
		var units []unit
		for rows.Next() {
			var u unit
			if err := rows.Scan(&u.id, &u.itemID, &u.status, &u.invoiceID, &u.until, &u.customerID); err != nil {
				rows.Close()
				return err
			}
			units = append(units, u)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		switch {
		case len(units) == 0:
			return apperr.NotFound("serial / IMEI " + in.SerialNo)
		case len(units) > 1:
			return apperr.Validation("serial_ambiguous", "serial / IMEI %s is recorded on more than one item; choose the item", in.SerialNo)
		}
		u := units[0]
		if u.status != SerialSold {
			return apperr.Conflict("serial_not_sold", "serial / IMEI %s has not been sold (it is %s)", in.SerialNo, strings.ReplaceAll(u.status, "_", " "))
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM inventory.warranty_claims WHERE serial_id = $1 AND status IN ('received', 'at_vendor', 'ready')`, u.id).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return apperr.Conflict("claim_open", "serial / IMEI %s already has an open warranty claim", in.SerialNo)
		}
		inWarranty := u.until != nil && !date.After(*u.until)
		id := ids.New()
		docNo, err := numbering.Next(ctx, tx, companyID, SrcWarrantyClaim, "WC")
		if err != nil {
			return err
		}
		who, _ := tenancy.From(ctx)
		if _, err := tx.Exec(ctx, `
			INSERT INTO inventory.warranty_claims (id, tenant_id, company_id, doc_no, serial_id, item_id, customer_id, invoice_id, received_on, problem,
				in_warranty, warranty_until, created_by)
			SELECT $1, c.tenant_id, c.id, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12 FROM core.companies c WHERE c.id = $2`,
			id, companyID, docNo, u.id, u.itemID, u.customerID, u.invoiceID, date, in.Problem, inWarranty, u.until, nullUUID(who.UserID)); err != nil {
			return err
		}
		party := uuid.Nil
		if u.customerID != nil {
			party = *u.customerID
		}
		if err := serialEvents(ctx, tx, []uuid.UUID{u.id}, SerialEvClaimReceived, SerialDoc{Type: "warranty_claim", ID: id, No: docNo, PartyID: party, Note: in.Problem}, date); err != nil {
			return err
		}
		out, err = getClaimTx(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

// lockClaim loads a claim for a step and checks its status is one of from.
func lockClaim(ctx context.Context, tx pgx.Tx, companyID, id uuid.UUID, from ...string) (WarrantyClaim, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM inventory.warranty_claims WHERE id = $1 AND company_id = $2 FOR UPDATE`, id, companyID); err != nil {
		return WarrantyClaim{}, err
	}
	c, err := getClaimTx(ctx, tx, companyID, id)
	if err != nil {
		return c, err
	}
	for _, f := range from {
		if c.Status == f {
			return c, nil
		}
	}
	return c, apperr.Conflict("claim_status", "warranty claim %s is %s", c.DocNo, strings.ReplaceAll(c.Status, "_", " "))
}

func (s *Service) claimStep(ctx context.Context, id uuid.UUID, step func(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) error) (WarrantyClaim, error) {
	var out WarrantyClaim
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		companyID, err := companyOf(ctx)
		if err != nil {
			return err
		}
		if err := step(ctx, tx, companyID); err != nil {
			return err
		}
		out, err = getClaimTx(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

// SendClaimToVendor sends the unit to the vendor on an RMA (number RMA-…). The vendor defaults to the one
// the unit was bought from.
func (s *Service) SendClaimToVendor(ctx context.Context, id uuid.UUID, in ClaimSendInput) (WarrantyClaim, error) {
	return s.claimStep(ctx, id, func(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) error {
		c, err := lockClaim(ctx, tx, companyID, id, ClaimReceived)
		if err != nil {
			return err
		}
		date, err := claimDate(in.Date)
		if err != nil {
			return err
		}
		vendor := in.VendorID
		if vendor == uuid.Nil {
			err := tx.QueryRow(ctx, `
				SELECT coalesce(b.vendor_id, g.vendor_id) FROM inventory.serials s LEFT JOIN purchase.vendor_bills b ON b.id = s.source_id
				LEFT JOIN purchase.grns g ON g.id = s.source_id WHERE s.id = $1 AND coalesce(b.vendor_id, g.vendor_id) IS NOT NULL`, c.SerialID).Scan(&vendor)
			if errors.Is(err, pgx.ErrNoRows) {
				return apperr.Validation("vendor_required", "choose the vendor to send the unit to")
			}
			if err != nil {
				return err
			}
		} else {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.parties WHERE id = $1 AND is_vendor)`, vendor).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return apperr.Validation("vendor_not_found", "vendor not found")
			}
		}
		rma, err := numbering.Next(ctx, tx, companyID, SrcWarrantyClaim+".rma", "RMA")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.warranty_claims SET status = 'at_vendor', vendor_id = $2, rma_no = $3, sent_on = $4,
			version = version + 1, updated_at = now() WHERE id = $1`, id, vendor, rma, date); err != nil {
			return err
		}
		return serialEvents(ctx, tx, []uuid.UUID{c.SerialID}, SerialEvSentToVendor, SerialDoc{Type: "warranty_claim", ID: id, No: rma, PartyID: vendor, Note: in.Note}, date)
	})
}

// ClaimBack records what the vendor did (or, for a claim not sent, what the shop did): repaired, replaced by
// a new unit (the customer's unit leaves the register as returned to the vendor; the new one takes its sale and
// warranty), or rejected. The claim is then ready to hand back.
func (s *Service) ClaimBack(ctx context.Context, id uuid.UUID, in ClaimBackInput) (WarrantyClaim, error) {
	return s.claimStep(ctx, id, func(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) error {
		c, err := lockClaim(ctx, tx, companyID, id, ClaimReceived, ClaimAtVendor)
		if err != nil {
			return err
		}
		date, err := claimDate(in.Date)
		if err != nil {
			return err
		}
		party := uuid.Nil
		if c.VendorID != nil {
			party = *c.VendorID
		}
		doc := SerialDoc{Type: "warranty_claim", ID: id, No: c.DocNo, PartyID: party, Note: strings.TrimSpace(in.Resolution)}
		var replacement *uuid.UUID
		switch in.Outcome {
		case "repaired", "rejected":
			if strings.TrimSpace(in.NewSerialNo) != "" {
				return apperr.Validation("no_new_serial", "a new serial is given only when the unit is replaced")
			}
		case "replaced":
			no := strings.TrimSpace(in.NewSerialNo)
			if no == "" {
				return apperr.Validation("new_serial_required", "scan or type the serial / IMEI of the new unit")
			}
			newID := ids.New()
			_, err := tx.Exec(ctx, `
				INSERT INTO inventory.serials (id, tenant_id, company_id, item_id, serial_no, status, warehouse_id, cost, warranty_until,
					purchased_at, source_id, sold_at, sold_invoice_id)
				SELECT $1, s.tenant_id, s.company_id, s.item_id, $3, 'sold', s.warehouse_id, s.cost, s.warranty_until,
					s.purchased_at, s.source_id, s.sold_at, s.sold_invoice_id
				FROM inventory.serials s WHERE s.id = $2`, newID, c.SerialID, no)
			var pe *pgconn.PgError
			if errors.As(err, &pe) && pe.Code == "23505" {
				return apperr.Conflict("serial_exists", "serial / IMEI %s of %s is already recorded", no, c.ItemName)
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE inventory.serials SET status = 'returned' WHERE id = $1`, c.SerialID); err != nil {
				return err
			}
			replacement = &newID
			rdoc := doc
			rdoc.Note = "replaced by " + no
			if err := serialEvents(ctx, tx, []uuid.UUID{c.SerialID}, SerialEvReplaced, rdoc, date); err != nil {
				return err
			}
			rdoc.Note = "replaces " + c.SerialNo
			if err := serialEvents(ctx, tx, []uuid.UUID{newID}, SerialEvReplacement, rdoc, date); err != nil {
				return err
			}
		default:
			return apperr.Validation("bad_outcome", "outcome is repaired, replaced or rejected")
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.warranty_claims SET status = 'ready', outcome = $2, replacement_serial_id = $3, resolution = nullif($4, ''),
			back_on = $5, version = version + 1, updated_at = now() WHERE id = $1`, id, in.Outcome, replacement, strings.TrimSpace(in.Resolution), date); err != nil {
			return err
		}
		if in.Outcome != "replaced" {
			doc.Note = strings.TrimSpace(in.Outcome + " " + doc.Note)
			return serialEvents(ctx, tx, []uuid.UUID{c.SerialID}, SerialEvBackFromVendor, doc, date)
		}
		return nil
	})
}

// DeliverClaim hands the unit (or its replacement) back to the customer.
func (s *Service) DeliverClaim(ctx context.Context, id uuid.UUID, in ClaimStepInput) (WarrantyClaim, error) {
	return s.claimStep(ctx, id, func(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) error {
		c, err := lockClaim(ctx, tx, companyID, id, ClaimReady)
		if err != nil {
			return err
		}
		date, err := claimDate(in.Date)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.warranty_claims SET status = 'delivered', delivered_on = $2, version = version + 1, updated_at = now() WHERE id = $1`,
			id, date); err != nil {
			return err
		}
		unit := c.SerialID
		if c.ReplacementSerialNo != "" {
			if err := tx.QueryRow(ctx, `SELECT replacement_serial_id FROM inventory.warranty_claims WHERE id = $1`, id).Scan(&unit); err != nil {
				return err
			}
		}
		party := uuid.Nil
		if c.CustomerID != nil {
			party = *c.CustomerID
		}
		return serialEvents(ctx, tx, []uuid.UUID{unit}, SerialEvClaimDelivered, SerialDoc{Type: "warranty_claim", ID: id, No: c.DocNo, PartyID: party, Note: in.Note}, date)
	})
}

// CancelClaim closes a claim that was not sent to the vendor (the customer took the unit back as it was).
func (s *Service) CancelClaim(ctx context.Context, id uuid.UUID, in ClaimStepInput) (WarrantyClaim, error) {
	return s.claimStep(ctx, id, func(ctx context.Context, tx pgx.Tx, companyID uuid.UUID) error {
		c, err := lockClaim(ctx, tx, companyID, id, ClaimReceived)
		if err != nil {
			return err
		}
		date, err := claimDate(in.Date)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.warranty_claims SET status = 'cancelled', resolution = coalesce(nullif($2, ''), resolution),
			version = version + 1, updated_at = now() WHERE id = $1`, id, strings.TrimSpace(in.Note)); err != nil {
			return err
		}
		return serialEvents(ctx, tx, []uuid.UUID{c.SerialID}, SerialEvClaimCancelled, SerialDoc{Type: "warranty_claim", ID: id, No: c.DocNo, Note: in.Note}, date)
	})
}

// GetClaim returns one warranty claim.
func (s *Service) GetClaim(ctx context.Context, id uuid.UUID) (WarrantyClaim, error) {
	var out WarrantyClaim
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		companyID, err := companyOf(ctx)
		if err != nil {
			return err
		}
		out, err = getClaimTx(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

// ListClaims lists warranty claims, newest first: status "open" means received, at the vendor or ready.
func (s *Service) ListClaims(ctx context.Context, status, q string, limit int) ([]WarrantyClaim, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var out []WarrantyClaim
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		companyID, err := companyOf(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+claimCols+`
			WHERE c.company_id = $1
			  AND ($2 = '' OR ($2 = 'open' AND c.status IN ('received', 'at_vendor', 'ready')) OR c.status = $2)
			  AND ($3 = '' OR s.serial_no ILIKE '%' || $3 || '%' OR c.doc_no ILIKE '%' || $3 || '%' OR coalesce(cu.name, '') ILIKE '%' || $3 || '%')
			ORDER BY c.created_at DESC, c.id DESC LIMIT $4`, companyID, strings.TrimSpace(status), strings.TrimSpace(q), limit)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (WarrantyClaim, error) { return scanClaim(r) })
		return err
	})
	return out, err
}

// ---- accessories ----

// Accessory is an item suggested with another at the till.
type Accessory struct {
	ID        uuid.UUID   `json:"id"`
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	SalePrice dec.Decimal `json:"sale_price"`
}

// ListAccessories returns the accessories of an item in their order.
func (s *Service) ListAccessories(ctx context.Context, itemID uuid.UUID) ([]Accessory, error) {
	var out []Accessory
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		companyID, err := companyOf(ctx)
		if err != nil {
			return err
		}
		out, err = accessoriesTx(ctx, tx, companyID, itemID)
		return err
	})
	return out, err
}

func accessoriesTx(ctx context.Context, tx pgx.Tx, companyID, itemID uuid.UUID) ([]Accessory, error) {
	rows, err := tx.Query(ctx, `
		SELECT i.id, i.code, i.name, i.sale_price FROM inventory.item_accessories a JOIN inventory.items i ON i.id = a.accessory_id
		JOIN inventory.items m ON m.id = a.item_id
		WHERE a.item_id = $1 AND m.company_id = $2 AND i.deleted_at IS NULL ORDER BY a.sort, i.code`, itemID, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Accessory, error) {
		var a Accessory
		err := r.Scan(&a.ID, &a.Code, &a.Name, &a.SalePrice)
		a.SalePrice = dec.Cost(a.SalePrice)
		return a, err
	})
}

// SetAccessories replaces an item's accessories (in the order given). The item's version moves on so tills
// pick the change up with the catalog.
func (s *Service) SetAccessories(ctx context.Context, itemID uuid.UUID, accessoryIDs []uuid.UUID) ([]Accessory, error) {
	var out []Accessory
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		companyID, err := companyOf(ctx)
		if err != nil {
			return err
		}
		var tenantID uuid.UUID
		err = tx.QueryRow(ctx, `SELECT tenant_id FROM inventory.items WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL FOR UPDATE`, itemID, companyID).Scan(&tenantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound("item")
		}
		if err != nil {
			return err
		}
		if len(accessoryIDs) > 20 {
			return apperr.Validation("too_many_accessories", "an item takes at most 20 accessories")
		}
		seen := map[uuid.UUID]bool{}
		for i, a := range accessoryIDs {
			if a == itemID {
				return apperr.Validation("accessory_self", "an item is not its own accessory")
			}
			if seen[a] {
				return apperr.Validation("accessory_repeated", "accessory %d is listed twice", i+1)
			}
			seen[a] = true
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory.items WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL AND is_sold)`,
				a, companyID).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return apperr.Validation("accessory_not_found", "accessory %d is not an item that is sold", i+1)
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM inventory.item_accessories WHERE item_id = $1`, itemID); err != nil {
			return err
		}
		for i, a := range accessoryIDs {
			if _, err := tx.Exec(ctx, `INSERT INTO inventory.item_accessories (item_id, accessory_id, tenant_id, sort) VALUES ($1, $2, $3, $4)`,
				itemID, a, tenantID, i); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE inventory.items SET version = version + 1, updated_at = now() WHERE id = $1`, itemID); err != nil {
			return err
		}
		out, err = accessoriesTx(ctx, tx, companyID, itemID)
		return err
	})
	return out, err
}

// AccessoriesOf returns an item's accessories inside a transaction (the till's lookup).
func AccessoriesOf(ctx context.Context, tx pgx.Tx, companyID, itemID uuid.UUID) ([]Accessory, error) {
	return accessoriesTx(ctx, tx, companyID, itemID)
}
