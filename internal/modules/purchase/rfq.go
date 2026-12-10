package purchase

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/shared/numbering"
)

// RequestLine is an item and quantity wanted (requisitions and RFQs).
type RequestLine struct {
	ItemID uuid.UUID   `json:"item_id"`
	Qty    dec.Decimal `json:"entered_qty"`
	UomID  uuid.UUID   `json:"entered_uom_id"`
	Uom    string      `json:"uom"`
	Note   string      `json:"note"`
}

// RequisitionInput asks for goods to be bought.
type RequisitionInput struct {
	CompanyID uuid.UUID     `json:"company_id"`
	Date      time.Time     `json:"-"`
	NeededBy  *time.Time    `json:"-"`
	Notes     string        `json:"notes"`
	Lines     []RequestLine `json:"lines"`
}

// Requisition is a purchase requisition.
type Requisition struct {
	ID       uuid.UUID       `json:"id"`
	DocNo    string          `json:"doc_no"`
	Date     time.Time       `json:"doc_date"`
	NeededBy *time.Time      `json:"needed_by,omitempty"`
	Status   string          `json:"status"`
	Notes    string          `json:"notes,omitempty"`
	Version  int             `json:"version"`
	Lines    []RequestedLine `json:"lines,omitempty"`
}

// RequestedLine is a stored requisition or RFQ line.
type RequestedLine struct {
	ID       uuid.UUID   `json:"id"`
	ItemID   uuid.UUID   `json:"item_id"`
	ItemName string      `json:"item_name"`
	Qty      dec.Decimal `json:"entered_qty"`
	UomID    uuid.UUID   `json:"entered_uom_id"`
}

// requestLine validates a wanted line and returns its unit and base quantity.
func requestLine(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, l RequestLine) (inventory.Item, uuid.UUID, inventory.Conv, error) {
	item, err := inventory.GetItem(ctx, tx, l.ItemID)
	if err != nil {
		return item, uuid.Nil, inventory.Conv{}, err
	}
	if item.CompanyID != companyID {
		return item, uuid.Nil, inventory.Conv{}, apperr.NotFound("item")
	}
	if !l.Qty.IsPositive() {
		return item, uuid.Nil, inventory.Conv{}, apperr.Validation("bad_qty", "item %s: quantity must be greater than zero", item.Name)
	}
	uomID, err := resolveUom(ctx, tx, item, l.UomID, l.Uom)
	if err != nil {
		return item, uuid.Nil, inventory.Conv{}, err
	}
	conv, err := inventory.ToBase(ctx, tx, item, item.StdQty2PerQty, l.Qty, uomID)
	return item, uomID, conv, err
}

// CreateRequisition saves a purchase requisition as a draft.
func (s *Service) CreateRequisition(ctx context.Context, in RequisitionInput) (Requisition, error) {
	var out Requisition
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, in.CompanyID)
		if err != nil {
			return err
		}
		if len(in.Lines) == 0 {
			return apperr.Validation("lines_required", "add at least one item")
		}
		docNo, err := numbering.Next(ctx, tx, companyID, "purchase.requisition", "PR")
		if err != nil {
			return err
		}
		out = Requisition{ID: ids.New(), DocNo: docNo, Date: orToday(in.Date), NeededBy: in.NeededBy, Status: "draft", Notes: in.Notes, Version: 1}
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.requisitions (id, tenant_id, company_id, doc_no, doc_date, needed_by, requested_by, notes, created_by, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $7, $7)`,
			out.ID, id.TenantID, companyID, docNo, out.Date, in.NeededBy, nullUUID(id.UserID), nullStr(in.Notes)); err != nil {
			return err
		}
		for i, l := range in.Lines {
			item, uomID, conv, err := requestLine(ctx, tx, companyID, l)
			if err != nil {
				return err
			}
			lineID := ids.New()
			if _, err := tx.Exec(ctx, `
				INSERT INTO purchase.requisition_lines (id, tenant_id, requisition_id, line_no, item_id, entered_qty, entered_uom_id, uom_factor, qty, note)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				lineID, id.TenantID, out.ID, i+1, item.ID, dec.Qty(l.Qty), uomID, dec.Cost(conv.Factor), conv.Qty, nullStr(l.Note)); err != nil {
				return err
			}
			out.Lines = append(out.Lines, RequestedLine{ID: lineID, ItemID: item.ID, ItemName: item.Name, Qty: dec.Qty(l.Qty), UomID: uomID})
		}
		return record(ctx, tx, "purchase.requisition", out.ID, audit.ActionCreate, "", nil, out)
	})
	return out, err
}

// SetRequisitionStatus moves a requisition: submit (draft → submitted), approve (draft or
// submitted → approved), close (approved → closed), cancel (any open state → cancelled).
// version 0 skips the optimistic lock.
func (s *Service) SetRequisitionStatus(ctx context.Context, requisitionID uuid.UUID, action string, version int) (string, error) {
	var next string
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		var status string
		var ver int
		err = tx.QueryRow(ctx, `SELECT status, version FROM purchase.requisitions WHERE id = $1 AND company_id = $2 FOR UPDATE`, requisitionID, companyID).Scan(&status, &ver)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("requisition")
		}
		if err != nil {
			return err
		}
		if version != 0 && ver != version {
			return apperr.Conflict("version_conflict", "the requisition was changed by someone else: reload it and try again")
		}
		switch {
		case action == ActionSubmit && status == "draft":
			next = "submitted"
		case action == ActionApprove && (status == "draft" || status == "submitted"):
			next = "approved"
		case action == ActionClose && status == "approved":
			next = "closed"
		case action == ActionCancel && (status == "draft" || status == "submitted" || status == "approved"):
			next = "cancelled"
		default:
			return apperr.Conflict("wrong_status", "a %s requisition cannot be %s", status, pastTense(action))
		}
		if _, err = tx.Exec(ctx, `UPDATE purchase.requisitions SET status = $2, version = version + 1, updated_at = now(), updated_by = $3 WHERE id = $1`,
			requisitionID, next, nullUUID(id.UserID)); err != nil {
			return err
		}
		return record(ctx, tx, "purchase.requisition", requisitionID, audit.ActionUpdate, "",
			map[string]any{"status": status}, map[string]any{"status": next, "action": action})
	})
	return next, err
}

// RFQInput asks vendors for prices. With a requisition and no lines, the requisition's lines are used.
type RFQInput struct {
	CompanyID     uuid.UUID     `json:"company_id"`
	Date          time.Time     `json:"-"`
	RequisitionID uuid.UUID     `json:"requisition_id"`
	Notes         string        `json:"notes"`
	Lines         []RequestLine `json:"lines"`
}

// RFQ is a request for quotation.
type RFQ struct {
	ID            uuid.UUID       `json:"id"`
	DocNo         string          `json:"doc_no"`
	Date          time.Time       `json:"doc_date"`
	RequisitionID uuid.UUID       `json:"requisition_id"`
	Status        string          `json:"status"`
	Notes         string          `json:"notes,omitempty"`
	Quotations    int             `json:"quotations"` // vendor quotations received
	Lines         []RequestedLine `json:"lines,omitempty"`
}

// CreateRFQ opens a request for quotation.
func (s *Service) CreateRFQ(ctx context.Context, in RFQInput) (RFQ, error) {
	var out RFQ
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, in.CompanyID)
		if err != nil {
			return err
		}
		lines := in.Lines
		if in.RequisitionID != uuid.Nil {
			var status string
			err := tx.QueryRow(ctx, `SELECT status FROM purchase.requisitions WHERE id = $1 AND company_id = $2`, in.RequisitionID, companyID).Scan(&status)
			if err == pgx.ErrNoRows {
				return apperr.NotFound("requisition")
			}
			if err != nil {
				return err
			}
			if status == "cancelled" || status == "closed" {
				return apperr.Conflict("wrong_status", "the requisition is %s", status)
			}
			if len(lines) == 0 {
				rows, err := tx.Query(ctx, `SELECT item_id, entered_qty, entered_uom_id FROM purchase.requisition_lines WHERE requisition_id = $1 ORDER BY line_no`, in.RequisitionID)
				if err != nil {
					return err
				}
				for rows.Next() {
					var l RequestLine
					if err := rows.Scan(&l.ItemID, &l.Qty, &l.UomID); err != nil {
						rows.Close()
						return err
					}
					lines = append(lines, l)
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
			}
		}
		if len(lines) == 0 {
			return apperr.Validation("lines_required", "add at least one item")
		}
		docNo, err := numbering.Next(ctx, tx, companyID, "purchase.rfq", "RFQ")
		if err != nil {
			return err
		}
		out = RFQ{ID: ids.New(), DocNo: docNo, Date: orToday(in.Date), RequisitionID: in.RequisitionID, Status: "open", Notes: in.Notes}
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.rfqs (id, tenant_id, company_id, doc_no, doc_date, requisition_id, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			out.ID, id.TenantID, companyID, docNo, out.Date, nullUUID(in.RequisitionID), nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
			return err
		}
		for i, l := range lines {
			item, uomID, _, err := requestLine(ctx, tx, companyID, l)
			if err != nil {
				return err
			}
			lineID := ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO purchase.rfq_lines (id, tenant_id, rfq_id, line_no, item_id, entered_qty, entered_uom_id) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				lineID, id.TenantID, out.ID, i+1, item.ID, dec.Qty(l.Qty), uomID); err != nil {
				return err
			}
			out.Lines = append(out.Lines, RequestedLine{ID: lineID, ItemID: item.ID, ItemName: item.Name, Qty: dec.Qty(l.Qty), UomID: uomID})
		}
		if in.RequisitionID != uuid.Nil {
			if err := link(ctx, tx, companyID, "purchase.requisition", in.RequisitionID, "purchase.rfq", out.ID, "quoted"); err != nil {
				return err
			}
		}
		return record(ctx, tx, "purchase.rfq", out.ID, audit.ActionCreate, "", nil, out)
	})
	return out, err
}

// QuotedLine is a vendor's price for one RFQ line: name the line by RFQLineID or by ItemID.
type QuotedLine struct {
	RFQLineID uuid.UUID   `json:"rfq_line_id"`
	ItemID    uuid.UUID   `json:"item_id"`
	UnitPrice dec.Decimal `json:"unit_price"` // per the RFQ line's unit
}

// QuotationInput records a vendor's answer to an RFQ. A vendor has one quotation per RFQ;
// recording it again replaces the earlier one.
type QuotationInput struct {
	CompanyID    uuid.UUID    `json:"company_id"`
	RFQID        uuid.UUID    `json:"rfq_id"`
	VendorID     uuid.UUID    `json:"vendor_id"`
	Date         time.Time    `json:"-"`
	ValidUntil   *time.Time   `json:"-"`
	LeadTimeDays int          `json:"lead_time_days"`
	Notes        string       `json:"notes"`
	Lines        []QuotedLine `json:"lines"`
}

// Quotation is a stored vendor quotation.
type Quotation struct {
	ID           uuid.UUID   `json:"id"`
	RFQID        uuid.UUID   `json:"rfq_id"`
	VendorID     uuid.UUID   `json:"vendor_id"`
	VendorName   string      `json:"vendor_name"`
	Total        dec.Decimal `json:"total"`
	LeadTimeDays int         `json:"lead_time_days"`
	Status       string      `json:"status"`
}

type rfqLine struct {
	ID     uuid.UUID
	ItemID uuid.UUID
	Name   string
	Qty    dec.Decimal
	UomID  uuid.UUID
}

func loadRFQ(ctx context.Context, tx pgx.Tx, companyID, rfqID uuid.UUID, lock bool) (string, []rfqLine, error) {
	var status string
	q := `SELECT status FROM purchase.rfqs WHERE id = $1 AND company_id = $2`
	if lock {
		q += ` FOR UPDATE`
	}
	err := tx.QueryRow(ctx, q, rfqID, companyID).Scan(&status)
	if err == pgx.ErrNoRows {
		return "", nil, apperr.NotFound("RFQ")
	}
	if err != nil {
		return "", nil, err
	}
	rows, err := tx.Query(ctx, `SELECT l.id, l.item_id, i.name, l.entered_qty, l.entered_uom_id FROM purchase.rfq_lines l JOIN inventory.items i ON i.id = l.item_id WHERE l.rfq_id = $1 ORDER BY l.line_no`, rfqID)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var lines []rfqLine
	for rows.Next() {
		var l rfqLine
		if err := rows.Scan(&l.ID, &l.ItemID, &l.Name, &l.Qty, &l.UomID); err != nil {
			return "", nil, err
		}
		lines = append(lines, l)
	}
	return status, lines, rows.Err()
}

// AddQuotation records a vendor's prices for an open RFQ. Every RFQ line must be priced.
func (s *Service) AddQuotation(ctx context.Context, in QuotationInput) (Quotation, error) {
	var out Quotation
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, companyID, err := scope(ctx, in.CompanyID)
		if err != nil {
			return err
		}
		status, lines, err := loadRFQ(ctx, tx, companyID, in.RFQID, true)
		if err != nil {
			return err
		}
		if status != "open" {
			return apperr.Conflict("wrong_status", "the RFQ is %s: quotations can only be added while it is open", status)
		}
		v, err := loadVendor(ctx, tx, companyID, in.VendorID)
		if err != nil {
			return err
		}
		prices := map[uuid.UUID]dec.Decimal{}
		for _, ql := range in.Lines {
			if ql.UnitPrice.IsNegative() {
				return apperr.Validation("bad_price", "price cannot be negative")
			}
			matched := false
			for _, l := range lines {
				if l.ID == ql.RFQLineID || (ql.RFQLineID == uuid.Nil && l.ItemID == ql.ItemID) {
					prices[l.ID] = ql.UnitPrice
					matched = true
				}
			}
			if !matched {
				return apperr.Validation("bad_line", "a quoted line is not on the RFQ")
			}
		}
		// Replace an earlier quotation of the same vendor.
		var old uuid.UUID
		err = tx.QueryRow(ctx, `SELECT id FROM purchase.vendor_quotations WHERE rfq_id = $1 AND vendor_id = $2`, in.RFQID, v.ID).Scan(&old)
		if err != nil && err != pgx.ErrNoRows {
			return err
		}
		if err == nil {
			if _, err := tx.Exec(ctx, `DELETE FROM purchase.vendor_quotation_lines WHERE quotation_id = $1`, old); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM purchase.vendor_quotations WHERE id = $1`, old); err != nil {
				return err
			}
		}
		out = Quotation{ID: ids.New(), RFQID: in.RFQID, VendorID: v.ID, VendorName: v.Name, LeadTimeDays: in.LeadTimeDays, Status: "received"}
		if _, err := tx.Exec(ctx, `
			INSERT INTO purchase.vendor_quotations (id, tenant_id, company_id, rfq_id, vendor_id, doc_date, valid_until, lead_time_days, notes, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			out.ID, id.TenantID, companyID, in.RFQID, v.ID, orToday(in.Date), in.ValidUntil, in.LeadTimeDays, nullStr(in.Notes), nullUUID(id.UserID)); err != nil {
			return err
		}
		for _, l := range lines {
			p, ok := prices[l.ID]
			if !ok {
				return apperr.Validation("line_not_priced", "%s is on the RFQ but has no price in the quotation", l.Name)
			}
			lineTotal := dec.Money(l.Qty.Mul(p))
			if _, err := tx.Exec(ctx, `INSERT INTO purchase.vendor_quotation_lines (id, tenant_id, quotation_id, rfq_line_id, unit_price, line_total) VALUES ($1, $2, $3, $4, $5, $6)`,
				ids.New(), id.TenantID, out.ID, l.ID, dec.Cost(p), lineTotal); err != nil {
				return err
			}
			out.Total = out.Total.Add(lineTotal)
		}
		if _, err = tx.Exec(ctx, `UPDATE purchase.vendor_quotations SET total = $2 WHERE id = $1`, out.ID, out.Total); err != nil {
			return err
		}
		return record(ctx, tx, "purchase.vendor_quotation", out.ID, audit.ActionCreate, "", nil, out)
	})
	return out, err
}

// ComparedQuote is one vendor's price for an RFQ line.
type ComparedQuote struct {
	QuotationID uuid.UUID   `json:"quotation_id"`
	VendorID    uuid.UUID   `json:"vendor_id"`
	VendorName  string      `json:"vendor_name"`
	UnitPrice   dec.Decimal `json:"unit_price"`
	LineTotal   dec.Decimal `json:"line_total"`
	Lowest      bool        `json:"lowest"`
}

// ComparedLine is an RFQ line with every vendor's price side by side.
type ComparedLine struct {
	RFQLineID uuid.UUID       `json:"rfq_line_id"`
	ItemID    uuid.UUID       `json:"item_id"`
	ItemName  string          `json:"item_name"`
	Qty       dec.Decimal     `json:"entered_qty"`
	Quotes    []ComparedQuote `json:"quotes"`
}

// Comparison is the quotation comparison of an RFQ: prices per line and totals per vendor, with the
// lowest marked.
type Comparison struct {
	RFQID      uuid.UUID      `json:"rfq_id"`
	Status     string         `json:"status"`
	Lines      []ComparedLine `json:"lines"`
	Quotations []Quotation    `json:"quotations"` // cheapest total first
	LowestID   uuid.UUID      `json:"lowest_quotation_id"`
}

// CompareQuotations returns the quotation comparison of an RFQ.
func (s *Service) CompareQuotations(ctx context.Context, rfqID uuid.UUID) (Comparison, error) {
	out := Comparison{RFQID: rfqID}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		status, lines, err := loadRFQ(ctx, tx, companyID, rfqID, false)
		if err != nil {
			return err
		}
		out.Status = status
		qrows, err := tx.Query(ctx, `
			SELECT q.id, q.vendor_id, p.name, q.total, coalesce(q.lead_time_days, 0), q.status
			FROM purchase.vendor_quotations q JOIN core.parties p ON p.id = q.vendor_id WHERE q.rfq_id = $1 ORDER BY q.total, q.created_at, q.id`, rfqID)
		if err != nil {
			return err
		}
		for qrows.Next() {
			q := Quotation{RFQID: rfqID}
			if err := qrows.Scan(&q.ID, &q.VendorID, &q.VendorName, &q.Total, &q.LeadTimeDays, &q.Status); err != nil {
				qrows.Close()
				return err
			}
			out.Quotations = append(out.Quotations, q)
		}
		qrows.Close()
		if err := qrows.Err(); err != nil {
			return err
		}
		if len(out.Quotations) > 0 {
			out.LowestID = out.Quotations[0].ID
		}
		for _, l := range lines {
			cl := ComparedLine{RFQLineID: l.ID, ItemID: l.ItemID, ItemName: l.Name, Qty: l.Qty}
			rows, err := tx.Query(ctx, `
				SELECT q.id, q.vendor_id, p.name, ql.unit_price, ql.line_total
				FROM purchase.vendor_quotation_lines ql JOIN purchase.vendor_quotations q ON q.id = ql.quotation_id JOIN core.parties p ON p.id = q.vendor_id
				WHERE ql.rfq_line_id = $1 ORDER BY ql.unit_price, q.created_at, q.id`, l.ID)
			if err != nil {
				return err
			}
			for rows.Next() {
				var c ComparedQuote
				if err := rows.Scan(&c.QuotationID, &c.VendorID, &c.VendorName, &c.UnitPrice, &c.LineTotal); err != nil {
					rows.Close()
					return err
				}
				c.Lowest = len(cl.Quotes) == 0 || c.UnitPrice.Equal(cl.Quotes[0].UnitPrice)
				cl.Quotes = append(cl.Quotes, c)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			out.Lines = append(out.Lines, cl)
		}
		return nil
	})
	return out, err
}

// AwardQuotation picks a vendor's quotation: the RFQ is closed as awarded, the other quotations are
// marked rejected, and a draft purchase order is created from the winning prices.
func (s *Service) AwardQuotation(ctx context.Context, quotationID, warehouseID uuid.UUID, orderDate time.Time) (Order, error) {
	var out Order
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		var rfqID, vendorID uuid.UUID
		err = tx.QueryRow(ctx, `SELECT rfq_id, vendor_id FROM purchase.vendor_quotations WHERE id = $1 AND company_id = $2`, quotationID, companyID).Scan(&rfqID, &vendorID)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("quotation")
		}
		if err != nil {
			return err
		}
		status, _, err := loadRFQ(ctx, tx, companyID, rfqID, true)
		if err != nil {
			return err
		}
		if status != "open" {
			return apperr.Conflict("wrong_status", "the RFQ is already %s", status)
		}
		rows, err := tx.Query(ctx, `
			SELECT l.item_id, l.entered_qty, l.entered_uom_id, ql.unit_price
			FROM purchase.vendor_quotation_lines ql JOIN purchase.rfq_lines l ON l.id = ql.rfq_line_id
			WHERE ql.quotation_id = $1 ORDER BY l.line_no`, quotationID)
		if err != nil {
			return err
		}
		in := OrderInput{CompanyID: companyID, VendorID: vendorID, WarehouseID: warehouseID, Date: orderDate, QuotationID: quotationID}
		for rows.Next() {
			var l OrderLineInput
			if err := rows.Scan(&l.ItemID, &l.Qty, &l.UomID, &l.UnitPrice); err != nil {
				rows.Close()
				return err
			}
			in.Lines = append(in.Lines, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase.vendor_quotations SET status = CASE WHEN id = $2 THEN 'awarded' ELSE 'rejected' END WHERE rfq_id = $1`, rfqID, quotationID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase.rfqs SET status = 'awarded', awarded_quotation_id = $2, version = version + 1, updated_at = now() WHERE id = $1`, rfqID, quotationID); err != nil {
			return err
		}
		if out, err = CreateOrderTx(ctx, tx, in); err != nil {
			return err
		}
		if err := link(ctx, tx, companyID, "purchase.rfq", rfqID, SrcPurchaseOrder, out.ID, "ordered"); err != nil {
			return err
		}
		return record(ctx, tx, "purchase.vendor_quotation", quotationID, audit.ActionApprove, "",
			nil, map[string]any{"rfq_id": rfqID, "purchase_order_id": out.ID, "status": "awarded"})
	})
	return out, err
}
