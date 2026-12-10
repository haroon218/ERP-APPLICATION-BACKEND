package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Purchase reports (doc 13 §6): posted vendor bills of the period, with posted purchase returns of
// the period in their own columns. Amounts are bill amounts, so they need no cost permission.

// PurchaseFilter selects the purchases to summarise.
type PurchaseFilter struct {
	CompanyID  uuid.UUID
	Range      Range
	VendorID   uuid.UUID
	ItemID     uuid.UUID
	CategoryID uuid.UUID
}

// VendorPurchaseRow is the purchases from one vendor in the period.
type VendorPurchaseRow struct {
	VendorID   uuid.UUID   `json:"vendor_id"`
	Code       string      `json:"code"`
	Name       string      `json:"name"`
	Bills      int64       `json:"bills"`
	Purchased  dec.Decimal `json:"purchased"` // bill totals incl. tax and freight
	Returned   dec.Decimal `json:"returned"`
	Net        dec.Decimal `json:"net"`
	PaidOnBill dec.Decimal `json:"paid_on_bill"` // paid at the time of purchase
	SharePct   dec.Decimal `json:"share_pct"`
}

// PurchaseTotals are the grand totals of a purchase report.
type PurchaseTotals struct {
	Rows      int64       `json:"rows"`
	Purchased dec.Decimal `json:"purchased"`
	Returned  dec.Decimal `json:"returned"`
	Net       dec.Decimal `json:"net"`
}

type netCursor struct {
	Net dec.Decimal `json:"n"`
	ID  uuid.UUID   `json:"i"`
}

const purchasesByVendorSQL = `
	WITH b AS (
		SELECT vb.vendor_id, count(*) bills, sum(vb.total) purchased, sum(vb.paid_amount) paid
		FROM purchase.vendor_bills vb
		WHERE vb.company_id = $1 AND vb.doc_date >= $2 AND vb.doc_date <= $3 AND vb.status = 'posted'
		  AND ($4::uuid IS NULL OR vb.vendor_id = $4)
		GROUP BY vb.vendor_id),
	r AS (
		SELECT pr.vendor_id, sum(pr.total) returned
		FROM purchase.purchase_returns pr
		WHERE pr.company_id = $1 AND pr.doc_date >= $2 AND pr.doc_date <= $3 AND pr.status = 'posted'
		  AND ($4::uuid IS NULL OR pr.vendor_id = $4)
		GROUP BY pr.vendor_id),
	s AS (
		SELECT coalesce(b.vendor_id, r.vendor_id) AS id, coalesce(b.bills, 0) bills, coalesce(b.purchased, 0) purchased,
		       coalesce(r.returned, 0) returned, coalesce(b.purchased, 0) - coalesce(r.returned, 0) AS net, coalesce(b.paid, 0) paid
		FROM b FULL JOIN r ON r.vendor_id = b.vendor_id),
	tot AS (SELECT count(*) n, coalesce(sum(purchased), 0) purchased, coalesce(sum(returned), 0) returned, coalesce(sum(net), 0) net FROM s)
	SELECT s.id, p.code, p.name, s.bills, s.purchased, s.returned, s.net, s.paid, tot.n, tot.purchased, tot.returned, tot.net
	FROM s JOIN core.parties p ON p.id = s.id CROSS JOIN tot
	WHERE NOT $5 OR (s.net < $6 OR (s.net = $6 AND s.id > $7))
	ORDER BY s.net DESC, s.id
	LIMIT $8`

// PurchasesByVendor summarises the period's purchases per vendor, largest first.
func (s *Service) PurchasesByVendor(ctx context.Context, f PurchaseFilter, pg PageReq) (Page[VendorPurchaseRow], error) {
	var out Page[VendorPurchaseRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return out, err
	}
	var cur netCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	var tot PurchaseTotals
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, purchasesByVendorSQL, co, rg.From, rg.To, nullUUID(f.VendorID), after, cur.Net, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (VendorPurchaseRow, error) {
			var x VendorPurchaseRow
			err := r.Scan(&x.VendorID, &x.Code, &x.Name, &x.Bills, &x.Purchased, &x.Returned, &x.Net, &x.PaidOnBill,
				&tot.Rows, &tot.Purchased, &tot.Returned, &tot.Net)
			x.SharePct = pct(x.Net, tot.Net)
			return x, err
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x VendorPurchaseRow) any { return netCursor{x.Net, x.VendorID} })
	if !after {
		out.Totals = tot
	}
	return out, nil
}

// ItemPurchaseRow is the purchases of one item in the period, in its base unit.
type ItemPurchaseRow struct {
	ItemID      uuid.UUID   `json:"item_id"`
	Code        string      `json:"code"`
	Name        string      `json:"name"`
	BaseUomCode string      `json:"base_uom_code"`
	Bills       int64       `json:"bills"`
	Vendors     int64       `json:"vendors"`
	Qty         dec.Decimal `json:"qty"`
	Amount      dec.Decimal `json:"amount"` // line totals before bill-level tax and freight
	ReturnedQty dec.Decimal `json:"returned_qty"`
	Returned    dec.Decimal `json:"returned"`
	NetQty      dec.Decimal `json:"net_qty"`
	Net         dec.Decimal `json:"net"`
	AvgPrice    dec.Decimal `json:"avg_price"` // amount ÷ qty, per base unit
	MinPrice    dec.Decimal `json:"min_price"`
	MaxPrice    dec.Decimal `json:"max_price"`
	LastPrice   dec.Decimal `json:"last_price"`
}

const purchasesByItemSQL = `
	WITH b AS (
		SELECT bl.item_id, count(DISTINCT vb.id) bills, count(DISTINCT vb.vendor_id) vendors, sum(bl.qty) qty, sum(bl.line_total) amount,
		       min(bl.unit_price / nullif(bl.uom_factor, 0)) min_price, max(bl.unit_price / nullif(bl.uom_factor, 0)) max_price,
		       (array_agg(bl.unit_price / nullif(bl.uom_factor, 0) ORDER BY vb.doc_date DESC, bl.id DESC))[1] last_price
		FROM purchase.vendor_bills vb JOIN purchase.vendor_bill_lines bl ON bl.vendor_bill_id = vb.id
		WHERE vb.company_id = $1 AND vb.doc_date >= $2 AND vb.doc_date <= $3 AND vb.status = 'posted'
		  AND ($4::uuid IS NULL OR vb.vendor_id = $4) AND ($5::uuid IS NULL OR bl.item_id = $5)
		GROUP BY bl.item_id),
	r AS (
		SELECT rl.item_id, sum(rl.qty) qty, sum(rl.line_total) amount
		FROM purchase.purchase_returns pr JOIN purchase.purchase_return_lines rl ON rl.purchase_return_id = pr.id
		WHERE pr.company_id = $1 AND pr.doc_date >= $2 AND pr.doc_date <= $3 AND pr.status = 'posted'
		  AND ($4::uuid IS NULL OR pr.vendor_id = $4) AND ($5::uuid IS NULL OR rl.item_id = $5)
		GROUP BY rl.item_id),
	s AS (
		SELECT coalesce(b.item_id, r.item_id) AS id, coalesce(b.bills, 0) bills, coalesce(b.vendors, 0) vendors,
		       coalesce(b.qty, 0) qty, coalesce(b.amount, 0) amount, coalesce(r.qty, 0) rqty, coalesce(r.amount, 0) ramount,
		       coalesce(b.amount, 0) - coalesce(r.amount, 0) AS net, b.min_price, b.max_price, b.last_price
		FROM b FULL JOIN r ON r.item_id = b.item_id),
	t AS (
		SELECT s.*, i.code, i.name, u.code AS uom FROM s
		JOIN inventory.items i ON i.id = s.id JOIN inventory.uoms u ON u.id = i.base_uom_id
		WHERE $6::uuid IS NULL OR i.category_id = $6),
	tot AS (SELECT count(*) n, coalesce(sum(amount), 0) amount, coalesce(sum(ramount), 0) ramount, coalesce(sum(net), 0) net FROM t)
	SELECT t.id, t.code, t.name, t.uom, t.bills, t.vendors, t.qty, t.amount, t.rqty, t.ramount, t.net,
	       coalesce(t.min_price, 0), coalesce(t.max_price, 0), coalesce(t.last_price, 0),
	       tot.n, tot.amount, tot.ramount, tot.net
	FROM t CROSS JOIN tot
	WHERE NOT $7 OR (t.net < $8 OR (t.net = $8 AND t.id > $9))
	ORDER BY t.net DESC, t.id
	LIMIT $10`

// PurchasesByItem summarises the period's purchases per item, largest first.
func (s *Service) PurchasesByItem(ctx context.Context, f PurchaseFilter, pg PageReq) (Page[ItemPurchaseRow], error) {
	var out Page[ItemPurchaseRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return out, err
	}
	var cur netCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	var tot PurchaseTotals
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, purchasesByItemSQL, co, rg.From, rg.To, nullUUID(f.VendorID), nullUUID(f.ItemID), nullUUID(f.CategoryID),
			after, cur.Net, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ItemPurchaseRow, error) {
			var x ItemPurchaseRow
			err := r.Scan(&x.ItemID, &x.Code, &x.Name, &x.BaseUomCode, &x.Bills, &x.Vendors, &x.Qty, &x.Amount, &x.ReturnedQty, &x.Returned,
				&x.Net, &x.MinPrice, &x.MaxPrice, &x.LastPrice, &tot.Rows, &tot.Purchased, &tot.Returned, &tot.Net)
			x.NetQty = x.Qty.Sub(x.ReturnedQty)
			if x.Qty.IsPositive() {
				x.AvgPrice = dec.Cost(dec.Div(x.Amount, x.Qty))
			}
			x.MinPrice, x.MaxPrice, x.LastPrice = dec.Cost(x.MinPrice), dec.Cost(x.MaxPrice), dec.Cost(x.LastPrice)
			return x, err
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x ItemPurchaseRow) any { return netCursor{x.Net, x.ItemID} })
	if !after {
		out.Totals = tot
	}
	return out, nil
}

// PriceFilter selects the purchase price history of one item.
type PriceFilter struct {
	CompanyID uuid.UUID
	ItemID    uuid.UUID // required
	VendorID  uuid.UUID
	From, To  time.Time // optional
}

// PriceRow is one purchase of the item: the price paid and the change from the vendor's previous price.
type PriceRow struct {
	Date          string       `json:"date"`
	BillID        uuid.UUID    `json:"bill_id"`
	DocNo         string       `json:"doc_no"`
	LineID        uuid.UUID    `json:"line_id"`
	VendorID      uuid.UUID    `json:"vendor_id"`
	VendorName    string       `json:"vendor_name"`
	Qty           dec.Decimal  `json:"qty"` // as entered
	Uom           string       `json:"uom"`
	UnitPrice     dec.Decimal  `json:"unit_price"`      // per entered unit
	BasePrice     dec.Decimal  `json:"base_unit_price"` // per base unit
	PrevBasePrice *dec.Decimal `json:"prev_base_unit_price"`
	ChangePct     *dec.Decimal `json:"change_pct"`
	LineTotal     dec.Decimal  `json:"line_total"`
}

type priceCursor struct {
	Date time.Time `json:"d"`
	ID   uuid.UUID `json:"i"`
}

// The previous price is taken over the vendor's whole history (before the date filter), so the
// first row of a period still shows its change.
const priceHistorySQL = `
	WITH h AS (
		SELECT vb.doc_date, vb.id AS bill_id, vb.doc_no, bl.id AS line_id, vb.vendor_id, p.name AS vendor,
		       bl.entered_qty, u.code AS uom, bl.unit_price, bl.unit_price / nullif(bl.uom_factor, 0) AS base_price, bl.line_total,
		       lag(bl.unit_price / nullif(bl.uom_factor, 0)) OVER (PARTITION BY vb.vendor_id ORDER BY vb.doc_date, bl.id) AS prev
		FROM purchase.vendor_bill_lines bl
		JOIN purchase.vendor_bills vb ON vb.id = bl.vendor_bill_id AND vb.status = 'posted'
		JOIN core.parties p ON p.id = vb.vendor_id
		JOIN inventory.uoms u ON u.id = bl.entered_uom_id
		WHERE bl.company_id = $1 AND bl.item_id = $2 AND ($3::uuid IS NULL OR vb.vendor_id = $3) AND vb.doc_date <= $5)
	SELECT doc_date, bill_id, doc_no, line_id, vendor_id, vendor, entered_qty, uom, unit_price, base_price, prev, line_total
	FROM h
	WHERE doc_date >= $4 AND (NOT $6 OR (doc_date, line_id) < ($7, $8))
	ORDER BY doc_date DESC, line_id DESC
	LIMIT $9`

// PriceHistory lists what was paid for an item, newest first, with the change from the same
// vendor's previous price.
func (s *Service) PriceHistory(ctx context.Context, f PriceFilter, pg PageReq) (Page[PriceRow], error) {
	var out Page[PriceRow]
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return out, err
	}
	if f.ItemID == uuid.Nil {
		return out, apperr.Validation("item_required", "Choose the item.")
	}
	from, to := f.From, f.To
	if from.IsZero() {
		from = minDate
	}
	if to.IsZero() {
		to = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	}
	var cur priceCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	limit := pg.limit()
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, priceHistorySQL, co, f.ItemID, nullUUID(f.VendorID), day(from), day(to), after, cur.Date, cur.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (PriceRow, error) {
			var x PriceRow
			var d time.Time
			var base dec.Decimal
			var prev *dec.Decimal
			if err := r.Scan(&d, &x.BillID, &x.DocNo, &x.LineID, &x.VendorID, &x.VendorName, &x.Qty, &x.Uom, &x.UnitPrice, &base, &prev,
				&x.LineTotal); err != nil {
				return x, err
			}
			x.Date = d.Format(time.DateOnly)
			x.BasePrice = dec.Cost(base)
			if prev != nil {
				p := dec.Cost(*prev)
				x.PrevBasePrice = &p
				if p.IsPositive() {
					c := pct(base.Sub(p), p)
					x.ChangePct = &c
				}
			}
			return x, nil
		})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Items, out.NextCursor = paginate(out.Items, limit, func(x PriceRow) any {
		d, _ := time.Parse(time.DateOnly, x.Date)
		return priceCursor{d, x.LineID}
	})
	return out, nil
}
