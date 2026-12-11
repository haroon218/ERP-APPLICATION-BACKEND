package purchase

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// zeroID is the SQL literal of uuid.Nil, for COALESCE on nullable references.
const zeroID = `'00000000-0000-0000-0000-000000000000'::uuid`

// Cursor is a keyset position in a list ordered by (doc_date, id), newest first.
type Cursor struct {
	Date time.Time `json:"d"`
	ID   uuid.UUID `json:"id"`
}

// List is one page of a list. Next is nil on the last page; pass it as ListFilter.After to read the
// page that follows.
type List[T any] struct {
	Items []T
	Next  *Cursor
}

// ListFilter narrows a list of purchase documents. Every field is optional.
type ListFilter struct {
	CompanyID uuid.UUID
	VendorID  uuid.UUID
	Status    string
	From, To  *time.Time // doc_date range, inclusive
	OrderID   uuid.UUID  // goods receipts only: the receipts of one purchase order
	After     *Cursor    // start after this position (the previous page's Next)
	Limit     int        // default 50, at most 200
}

func (f ListFilter) limit() int {
	switch {
	case f.Limit <= 0:
		return 50
	case f.Limit > 200:
		return 200
	}
	return f.Limit
}

// args are the SQL arguments of docWhere: $1 company … $8 limit+1.
func (f ListFilter) args(companyID uuid.UUID) []any {
	var after, afterID any
	if f.After != nil {
		after, afterID = f.After.Date, f.After.ID
	}
	return []any{companyID, nullUUID(f.VendorID), nullStr(f.Status), f.From, f.To, after, afterID, f.limit() + 1}
}

// docWhere is the WHERE … LIMIT tail of a keyset list over a document table aliased a. vendorCond
// filters on $2 (the vendor), for tables that have one.
func docWhere(a, vendorCond, extra string) string {
	return ` WHERE ` + a + `.company_id = $1 AND (` + vendorCond + `) AND ($3::text IS NULL OR ` + a + `.status = $3)
	  AND ($4::date IS NULL OR ` + a + `.doc_date >= $4) AND ($5::date IS NULL OR ` + a + `.doc_date <= $5)
	  AND ($6::date IS NULL OR (` + a + `.doc_date, ` + a + `.id) < ($6::date, $7::uuid))` + extra + `
	ORDER BY ` + a + `.doc_date DESC, ` + a + `.id DESC LIMIT $8`
}

// page cuts rows read with LIMIT n+1 down to n and sets the cursor of the next page.
func page[T any](items []T, limit int, key func(T) Cursor) List[T] {
	if items == nil {
		items = []T{}
	}
	if len(items) <= limit {
		return List[T]{Items: items}
	}
	c := key(items[limit-1])
	return List[T]{Items: items[:limit], Next: &c}
}

// collect reads every row of a query with scan.
func collect[T any](rows pgx.Rows, scan func(pgx.Rows) (T, error)) ([]T, error) {
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- goods receipts ----

const grnCols = `g.id, g.doc_no, g.doc_date, g.purchase_order_id, o.doc_no, g.vendor_id, p.name, g.warehouse_id, coalesce(g.vendor_ref, ''),
	g.total_value, g.status, coalesce(g.journal_id, ` + zeroID + `)`

const grnFrom = ` FROM purchase.grns g JOIN purchase.purchase_orders o ON o.id = g.purchase_order_id JOIN core.parties p ON p.id = g.vendor_id `

func scanGRN(row pgx.Row) (GRN, error) {
	var g GRN
	err := row.Scan(&g.ID, &g.DocNo, &g.Date, &g.OrderID, &g.OrderNo, &g.VendorID, &g.VendorName, &g.WarehouseID, &g.VendorRef,
		&g.TotalValue, &g.Status, &g.JournalID)
	return g, err
}

// ListGRNs returns goods receipts (without lines), newest first.
func (s *Service) ListGRNs(ctx context.Context, f ListFilter) (List[GRN], error) {
	var out List[GRN]
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, f.CompanyID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+grnCols+grnFrom+
			docWhere("g", `$2::uuid IS NULL OR g.vendor_id = $2`, ` AND ($9::uuid IS NULL OR g.purchase_order_id = $9)`),
			append(f.args(companyID), nullUUID(f.OrderID))...)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (GRN, error) { return scanGRN(r) })
		out = page(items, f.limit(), func(g GRN) Cursor { return Cursor{g.Date, g.ID} })
		return err
	})
	return out, err
}

// ---- requisitions and RFQs ----

const requisitionCols = `r.id, r.doc_no, r.doc_date, r.needed_by, r.status, coalesce(r.notes, ''), r.version`

func scanRequisition(row pgx.Row) (Requisition, error) {
	var r Requisition
	err := row.Scan(&r.ID, &r.DocNo, &r.Date, &r.NeededBy, &r.Status, &r.Notes, &r.Version)
	return r, err
}

// ListRequisitions returns purchase requisitions (without lines), newest first. VendorID does not
// apply: a requisition has no vendor.
func (s *Service) ListRequisitions(ctx context.Context, f ListFilter) (List[Requisition], error) {
	var out List[Requisition]
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, f.CompanyID)
		if err != nil {
			return err
		}
		f.VendorID = uuid.Nil
		rows, err := tx.Query(ctx, `SELECT `+requisitionCols+` FROM purchase.requisitions r`+docWhere("r", `$2::uuid IS NULL`, ""), f.args(companyID)...)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (Requisition, error) { return scanRequisition(r) })
		out = page(items, f.limit(), func(r Requisition) Cursor { return Cursor{r.Date, r.ID} })
		return err
	})
	return out, err
}

// GetRequisition returns a requisition with its lines.
func (s *Service) GetRequisition(ctx context.Context, requisitionID uuid.UUID) (Requisition, error) {
	var out Requisition
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		out, err = scanRequisition(tx.QueryRow(ctx, `SELECT `+requisitionCols+` FROM purchase.requisitions r WHERE r.id = $1 AND r.company_id = $2`, requisitionID, companyID))
		if err == pgx.ErrNoRows {
			return apperr.NotFound("requisition")
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT l.id, l.item_id, i.name, l.entered_qty, l.entered_uom_id FROM purchase.requisition_lines l JOIN inventory.items i ON i.id = l.item_id
			WHERE l.requisition_id = $1 ORDER BY l.line_no`, requisitionID)
		if err != nil {
			return err
		}
		out.Lines, err = collect(rows, scanRequestedLine)
		return err
	})
	return out, err
}

func scanRequestedLine(r pgx.Rows) (RequestedLine, error) {
	var l RequestedLine
	err := r.Scan(&l.ID, &l.ItemID, &l.ItemName, &l.Qty, &l.UomID)
	return l, err
}

const rfqCols = `r.id, r.doc_no, r.doc_date, coalesce(r.requisition_id, ` + zeroID + `), r.status, coalesce(r.notes, ''),
	(SELECT count(*) FROM purchase.vendor_quotations q WHERE q.rfq_id = r.id)`

func scanRFQ(row pgx.Row) (RFQ, error) {
	var r RFQ
	err := row.Scan(&r.ID, &r.DocNo, &r.Date, &r.RequisitionID, &r.Status, &r.Notes, &r.Quotations)
	return r, err
}

// ListRFQs returns requests for quotation (without lines), newest first. VendorID keeps the RFQs that
// vendor quoted on.
func (s *Service) ListRFQs(ctx context.Context, f ListFilter) (List[RFQ], error) {
	var out List[RFQ]
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, f.CompanyID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+rfqCols+` FROM purchase.rfqs r`+
			docWhere("r", `$2::uuid IS NULL OR EXISTS (SELECT 1 FROM purchase.vendor_quotations q WHERE q.rfq_id = r.id AND q.vendor_id = $2)`, ""),
			f.args(companyID)...)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (RFQ, error) { return scanRFQ(r) })
		out = page(items, f.limit(), func(r RFQ) Cursor { return Cursor{r.Date, r.ID} })
		return err
	})
	return out, err
}

// GetRFQ returns a request for quotation with its lines.
func (s *Service) GetRFQ(ctx context.Context, rfqID uuid.UUID) (RFQ, error) {
	var out RFQ
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		out, err = scanRFQ(tx.QueryRow(ctx, `SELECT `+rfqCols+` FROM purchase.rfqs r WHERE r.id = $1 AND r.company_id = $2`, rfqID, companyID))
		if err == pgx.ErrNoRows {
			return apperr.NotFound("RFQ")
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT l.id, l.item_id, i.name, l.entered_qty, l.entered_uom_id FROM purchase.rfq_lines l JOIN inventory.items i ON i.id = l.item_id
			WHERE l.rfq_id = $1 ORDER BY l.line_no`, rfqID)
		if err != nil {
			return err
		}
		out.Lines, err = collect(rows, scanRequestedLine)
		return err
	})
	return out, err
}

// ---- purchase returns ----

// PurchaseReturn is a stored purchase return: goods sent back against a bill (a debit note, Kind
// "bill") or rejected at QC on a goods receipt (Kind "qc_rejection").
type PurchaseReturn struct {
	ID          uuid.UUID            `json:"id"`
	CompanyID   uuid.UUID            `json:"company_id"`
	DocNo       string               `json:"doc_no"`
	Date        time.Time            `json:"doc_date"`
	Kind        string               `json:"kind"`
	VendorID    uuid.UUID            `json:"vendor_id"`
	VendorName  string               `json:"vendor_name"`
	WarehouseID uuid.UUID            `json:"warehouse_id"`
	BillID      uuid.UUID            `json:"vendor_bill_id"`
	BillNo      string               `json:"vendor_bill_no,omitempty"`
	GRNID       uuid.UUID            `json:"grn_id"`
	GRNNo       string               `json:"grn_no,omitempty"`
	Total       dec.Decimal          `json:"total"`      // the debit note: credited by the vendor at the bill price with tax, or GRNI cleared (receipt value)
	TaxTotal    dec.Decimal          `json:"tax_total"`  // tax taken back (included in Total)
	WHTTotal    dec.Decimal          `json:"wht_total"`  // withholding taken back: the vendor owes Total − WHTTotal
	CostTotal   dec.Decimal          `json:"cost_total"` // value that left stock
	Status      string               `json:"status"`
	JournalID   uuid.UUID            `json:"journal_id"`
	Reason      string               `json:"reason,omitempty"`
	Lines       []PurchaseReturnLine `json:"lines,omitempty"`
}

// PurchaseReturnLine is a line of a purchase return. Quantities are in the item's base unit.
type PurchaseReturnLine struct {
	ID         uuid.UUID   `json:"id"`
	LineNo     int         `json:"line_no"`
	BillLineID uuid.UUID   `json:"vendor_bill_line_id"`
	GRNLineID  uuid.UUID   `json:"grn_line_id"`
	ItemID     uuid.UUID   `json:"item_id"`
	ItemName   string      `json:"item_name"`
	LotID      uuid.UUID   `json:"lot_id"`
	Qty        dec.Decimal `json:"qty"`
	Qty2       dec.Decimal `json:"qty2"`
	UnitPrice  dec.Decimal `json:"unit_price"`
	LineTotal  dec.Decimal `json:"line_total"` // excluding tax
	TaxAmount  dec.Decimal `json:"tax_amount"`
	WHTAmount  dec.Decimal `json:"wht_amount"`
	CostTotal  dec.Decimal `json:"cost_total"`
}

const returnCols = `r.id, r.company_id, r.doc_no, r.doc_date, r.vendor_id, p.name, r.warehouse_id,
	coalesce(r.vendor_bill_id, ` + zeroID + `), coalesce(b.doc_no, ''), coalesce(r.grn_id, ` + zeroID + `), coalesce(g.doc_no, ''),
	r.total, r.tax_total, r.wht_total, r.cost_total, r.status, coalesce(r.journal_id, ` + zeroID + `), coalesce(r.reason, '')`

const returnFrom = ` FROM purchase.purchase_returns r JOIN core.parties p ON p.id = r.vendor_id
	LEFT JOIN purchase.vendor_bills b ON b.id = r.vendor_bill_id LEFT JOIN purchase.grns g ON g.id = r.grn_id `

func scanReturn(row pgx.Row) (PurchaseReturn, error) {
	var r PurchaseReturn
	err := row.Scan(&r.ID, &r.CompanyID, &r.DocNo, &r.Date, &r.VendorID, &r.VendorName, &r.WarehouseID, &r.BillID, &r.BillNo, &r.GRNID, &r.GRNNo,
		&r.Total, &r.TaxTotal, &r.WHTTotal, &r.CostTotal, &r.Status, &r.JournalID, &r.Reason)
	r.Kind = "bill"
	if r.BillID == uuid.Nil {
		r.Kind = "qc_rejection"
	}
	return r, err
}

// ListReturns returns purchase returns (without lines), newest first.
func (s *Service) ListReturns(ctx context.Context, f ListFilter) (List[PurchaseReturn], error) {
	var out List[PurchaseReturn]
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, f.CompanyID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+returnCols+returnFrom+docWhere("r", `$2::uuid IS NULL OR r.vendor_id = $2`, ""), f.args(companyID)...)
		if err != nil {
			return err
		}
		items, err := collect(rows, func(r pgx.Rows) (PurchaseReturn, error) { return scanReturn(r) })
		out = page(items, f.limit(), func(r PurchaseReturn) Cursor { return Cursor{r.Date, r.ID} })
		return err
	})
	return out, err
}

// GetReturn returns a purchase return with its lines.
func (s *Service) GetReturn(ctx context.Context, returnID uuid.UUID) (PurchaseReturn, error) {
	var out PurchaseReturn
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		_, companyID, err := scope(ctx, uuid.Nil)
		if err != nil {
			return err
		}
		out, err = scanReturn(tx.QueryRow(ctx, `SELECT `+returnCols+returnFrom+` WHERE r.id = $1 AND r.company_id = $2`, returnID, companyID))
		if err == pgx.ErrNoRows {
			return apperr.NotFound("purchase return")
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT l.id, l.line_no, coalesce(l.vendor_bill_line_id, `+zeroID+`), coalesce(l.grn_line_id, `+zeroID+`), l.item_id, i.name, l.lot_id,
				l.qty, l.qty2, l.unit_price, l.line_total, l.tax_amount, l.wht_amount, l.cost_total
			FROM purchase.purchase_return_lines l JOIN inventory.items i ON i.id = l.item_id
			WHERE l.purchase_return_id = $1 ORDER BY l.line_no`, returnID)
		if err != nil {
			return err
		}
		out.Lines, err = collect(rows, func(r pgx.Rows) (PurchaseReturnLine, error) {
			var l PurchaseReturnLine
			err := r.Scan(&l.ID, &l.LineNo, &l.BillLineID, &l.GRNLineID, &l.ItemID, &l.ItemName, &l.LotID, &l.Qty, &l.Qty2, &l.UnitPrice, &l.LineTotal, &l.TaxAmount, &l.WHTAmount, &l.CostTotal)
			return l, err
		})
		return err
	})
	return out, err
}
