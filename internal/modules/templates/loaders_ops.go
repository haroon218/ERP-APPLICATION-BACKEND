package templates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/shared/apperr"
)

// Loaders of the operational papers: X and Z reports from a POS shift, and the packing slip of a
// sales delivery or of a sales order packed in the warehouse. A kitchen order ticket has no loader
// yet: restaurant mode (pos.kot_tickets) is not built, so a KOT is printed from data the till sends
// (preview and the template editor use the sample).

func init() {
	RegisterLoader(DocXReport, loadXReport)
	RegisterLoader(DocZReport, loadZReport)
	RegisterLoader(DocPackingSlip, loadPackingSlip)
}

// posReport mirrors the JSON of the POS module's Report (pos/shifts.go), which is what the Z report
// stored on pos.shifts.z_report holds. The templates module reads it without importing pos so that
// pos may print through templates later without an import cycle.
type posReport struct {
	Kind         string           `json:"kind"`
	ShiftNo      int              `json:"shift_no"`
	TerminalCode string           `json:"terminal_code"`
	Status       string           `json:"status"`
	BusinessDate time.Time        `json:"business_date"`
	OpenedAt     time.Time        `json:"opened_at"`
	ClosedAt     *time.Time       `json:"closed_at"`
	GeneratedAt  time.Time        `json:"generated_at"`
	Receipts     int              `json:"receipts"`
	FirstReceipt string           `json:"first_receipt"`
	LastReceipt  string           `json:"last_receipt"`
	GrossSales   decimal.Decimal  `json:"gross_sales"`
	Discounts    decimal.Decimal  `json:"discounts"`
	Rounding     decimal.Decimal  `json:"rounding"`
	Tax          decimal.Decimal  `json:"tax"`
	NetSales     decimal.Decimal  `json:"net_sales"`
	CreditSales  decimal.Decimal  `json:"credit_sales"`
	Voids        int              `json:"voids"`
	VoidTotal    decimal.Decimal  `json:"void_total"`
	Returns      int              `json:"returns"`
	ReturnsTotal decimal.Decimal  `json:"returns_total"`
	CashRefunds  decimal.Decimal  `json:"cash_refunds"`
	OtherRefunds decimal.Decimal  `json:"other_refunds"`
	Tenders      []TenderRow      `json:"tenders"`
	Categories   []CategoryRow    `json:"categories"`
	OpeningFloat decimal.Decimal  `json:"opening_float"`
	CashSales    decimal.Decimal  `json:"cash_sales"`
	CashIn       decimal.Decimal  `json:"cash_in"`
	CashOut      decimal.Decimal  `json:"cash_out"`
	Drops        decimal.Decimal  `json:"drops"`
	ExpectedCash decimal.Decimal  `json:"expected_cash"`
	CountedCash  *decimal.Decimal `json:"counted_cash"`
	Variance     *decimal.Decimal `json:"variance"`
	HeldCarts    int              `json:"held_carts"`
	DrawerOpens  int              `json:"drawer_opens"`
	Revision     int              `json:"revision"`
	LateReceipts int              `json:"late_receipts"`
}

// shiftInfo is what a shift report prints about the shift besides its figures.
type shiftInfo struct {
	companyID, branchID, terminalID uuid.UUID
	terminalCode, terminalName      string
	shiftNo                         int
	status                          string
	businessDate, openedAt          time.Time
	closedAt                        *time.Time
	openingFloat                    decimal.Decimal
	countedCash, variance           *decimal.Decimal
	cashier, closedBy, notes        string
	zReport                         []byte
}

func readShift(ctx context.Context, tx pgx.Tx, id uuid.UUID) (shiftInfo, error) {
	var s shiftInfo
	var branchID *uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT sh.company_id, coalesce(t.branch_id, w.branch_id), sh.terminal_id, t.code, t.name, sh.shift_no, sh.status, sh.business_date,
		       sh.opened_at, sh.closed_at, sh.opening_float, sh.counted_cash, sh.variance,
		       `+userSQL("sh.opened_by")+`, `+userSQL("sh.closed_by")+`, coalesce(sh.notes, ''), sh.z_report
		FROM pos.shifts sh
		JOIN pos.terminals t ON t.id = sh.terminal_id
		JOIN core.warehouses w ON w.id = t.warehouse_id
		WHERE sh.id = $1 AND `+inScope("sh"), id, printScope(ctx)).
		Scan(&s.companyID, &branchID, &s.terminalID, &s.terminalCode, &s.terminalName, &s.shiftNo, &s.status, &s.businessDate,
			&s.openedAt, &s.closedAt, &s.openingFloat, &s.countedCash, &s.variance, &s.cashier, &s.closedBy, &s.notes, &s.zReport)
	if err != nil {
		return s, found(err, "The shift")
	}
	s.branchID = uuidOf(branchID)
	return s, nil
}

// shiftFigures computes the figures of a shift from the sales ledger the same way the POS module's
// report does (pos/shifts.go, report): receipts are sales.invoices rows with the shift's id, and
// cancelled ones count as voids. Keep the two in step.
func shiftFigures(ctx context.Context, tx pgx.Tx, s shiftInfo, shiftID uuid.UUID) (posReport, error) {
	r := posReport{Kind: "x", ShiftNo: s.shiftNo, TerminalCode: s.terminalCode, Status: s.status, BusinessDate: s.businessDate,
		OpenedAt: s.openedAt, ClosedAt: s.closedAt, GeneratedAt: time.Now().UTC(), OpeningFloat: s.openingFloat,
		CountedCash: s.countedCash, Variance: s.variance}
	var first, last *string
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE status = 'posted'),
			coalesce(sum(subtotal) FILTER (WHERE status = 'posted'), 0),
			coalesce(sum(discount_total) FILTER (WHERE status = 'posted'), 0),
			coalesce(sum(rounding) FILTER (WHERE status = 'posted'), 0),
			coalesce(sum(tax_total) FILTER (WHERE status = 'posted'), 0),
			coalesce(sum(total) FILTER (WHERE status = 'posted'), 0),
			count(*) FILTER (WHERE status = 'cancelled'),
			coalesce(sum(total) FILTER (WHERE status = 'cancelled'), 0),
			(array_agg(doc_no ORDER BY posted_at, id))[1],
			(array_agg(doc_no ORDER BY posted_at DESC, id DESC))[1]
		FROM sales.invoices WHERE company_id = $1 AND shift_id = $2`, s.companyID, shiftID).
		Scan(&r.Receipts, &r.GrossSales, &r.Discounts, &r.Rounding, &r.Tax, &r.NetSales, &r.Voids, &r.VoidTotal, &first, &last); err != nil {
		return r, err
	}
	if first != nil {
		r.FirstReceipt = *first
	}
	if last != nil {
		r.LastReceipt = *last
	}

	rows, err := tx.Query(ctx, `
		SELECT p.method, count(*), sum(p.amount)
		FROM sales.invoices i JOIN sales.invoice_payments p ON p.invoice_id = i.id
		WHERE i.company_id = $1 AND i.shift_id = $2 AND i.status = 'posted'
		GROUP BY p.method ORDER BY p.method`, s.companyID, shiftID)
	if err != nil {
		return r, err
	}
	paid := decimal.Zero
	for rows.Next() {
		var t TenderRow
		if err := rows.Scan(&t.Method, &t.Count, &t.Amount); err != nil {
			rows.Close()
			return r, err
		}
		paid = paid.Add(t.Amount)
		if t.Method == "cash" {
			r.CashSales = t.Amount
		}
		r.Tenders = append(r.Tenders, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}
	r.CreditSales = r.NetSales.Sub(paid)

	rows, err = tx.Query(ctx, `
		SELECT coalesce(c.name, 'Uncategorised'), count(DISTINCT l.invoice_id), sum(l.qty), sum(l.line_total)
		FROM sales.invoices i
		JOIN sales.invoice_lines l ON l.invoice_id = i.id
		JOIN inventory.items it ON it.id = l.item_id
		LEFT JOIN inventory.item_categories c ON c.id = it.category_id
		WHERE i.company_id = $1 AND i.shift_id = $2 AND i.status = 'posted'
		GROUP BY c.id, c.name ORDER BY 1, c.id`, s.companyID, shiftID)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var c CategoryRow
		if err := rows.Scan(&c.Name, &c.Receipts, &c.Qty, &c.Sales); err != nil {
			rows.Close()
			return r, err
		}
		r.Categories = append(r.Categories, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}

	if err := tx.QueryRow(ctx, `
		SELECT count(*), coalesce(sum(total), 0),
			coalesce(sum(refunded) FILTER (WHERE refund_method = 'cash'), 0),
			coalesce(sum(refunded) FILTER (WHERE refund_method <> 'cash'), 0)
		FROM pos.shift_returns WHERE shift_id = $1`, shiftID).Scan(&r.Returns, &r.ReturnsTotal, &r.CashRefunds, &r.OtherRefunds); err != nil {
		return r, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(amount) FILTER (WHERE kind = 'in'), 0), coalesce(sum(amount) FILTER (WHERE kind = 'out'), 0),
			coalesce(sum(amount) FILTER (WHERE kind = 'drop'), 0)
		FROM pos.cash_movements WHERE shift_id = $1`, shiftID).Scan(&r.CashIn, &r.CashOut, &r.Drops); err != nil {
		return r, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pos.held_carts WHERE terminal_id = $1 AND status = 'held'`, s.terminalID).Scan(&r.HeldCarts); err != nil {
		return r, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pos.drawer_opens WHERE shift_id = $1`, shiftID).Scan(&r.DrawerOpens); err != nil {
		return r, err
	}
	r.ExpectedCash = r.OpeningFloat.Add(r.CashSales).Sub(r.CashRefunds).Add(r.CashIn).Sub(r.CashOut).Sub(r.Drops)
	return r, nil
}

// shiftReportOf maps the POS figures to the print contract.
func shiftReportOf(ctx context.Context, tx pgx.Tx, docType string, s shiftInfo, r posReport) (ShiftReport, error) {
	kind, title, prefix := "x", "X Report", "X"
	if docType == DocZReport {
		kind, title, prefix = "z", "Z Report", "Z"
	}
	out := ShiftReport{
		DocType: docType, Title: title, Kind: kind, DocNo: fmt.Sprintf("%s-%s-%04d", prefix, s.terminalCode, s.shiftNo),
		Register: s.terminalName, RegisterCode: s.terminalCode, ShiftNo: fmt.Sprint(s.shiftNo), Status: firstNonEmpty(r.Status, s.status),
		Cashier: s.cashier, ClosedBy: s.closedBy, BusinessDate: r.BusinessDate, OpenedAt: r.OpenedAt, ClosedAt: dateOf(r.ClosedAt),
		GeneratedAt: r.GeneratedAt, Receipts: r.Receipts, FirstReceipt: r.FirstReceipt, LastReceipt: r.LastReceipt,
		GrossSales: r.GrossSales, Discounts: r.Discounts, Rounding: r.Rounding, Tax: r.Tax, NetSales: r.NetSales, CreditSales: r.CreditSales,
		Voids: r.Voids, VoidTotal: r.VoidTotal, Returns: r.Returns, ReturnsTotal: r.ReturnsTotal, CashRefunds: r.CashRefunds, OtherRefunds: r.OtherRefunds,
		OpeningFloat: r.OpeningFloat, CashSales: r.CashSales, CashIn: r.CashIn, CashOut: r.CashOut, Drops: r.Drops, ExpectedCash: r.ExpectedCash,
		HeldCarts: r.HeldCarts, DrawerOpens: r.DrawerOpens, Revision: r.Revision, LateReceipts: r.LateReceipts, Notes: s.notes,
	}
	if out.BusinessDate.IsZero() {
		out.BusinessDate = s.businessDate
	}
	if r.CountedCash != nil {
		out.Counted, out.CountedCash = true, *r.CountedCash
		if r.Variance != nil {
			out.Variance = *r.Variance
		} else {
			out.Variance = out.CountedCash.Sub(out.ExpectedCash)
		}
	}
	for _, t := range r.Tenders {
		t.Method = methodLabel(t.Method)
		out.Tenders = append(out.Tenders, t)
	}
	out.Categories = append(out.Categories, r.Categories...)
	var err error
	out.Header, err = CompanyHeader(ctx, tx, s.companyID, s.branchID)
	return out, err
}

// loadXReport prints a snapshot of a shift, open or closed, computed now. The id is the shift's.
func loadXReport(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	s, err := readShift(ctx, tx, id)
	if err != nil {
		return ShiftReport{}, err
	}
	r, err := shiftFigures(ctx, tx, s, id)
	if err != nil {
		return ShiftReport{}, err
	}
	return shiftReportOf(ctx, tx, DocXReport, s, r)
}

// loadZReport prints the report stored when the shift was closed (with its revisions after late
// offline receipts). An open shift has no Z report yet. The id is the shift's.
func loadZReport(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	s, err := readShift(ctx, tx, id)
	if err != nil {
		return ShiftReport{}, err
	}
	if s.zReport == nil {
		return ShiftReport{}, apperr.Conflict("shift_open", "the Z report is made when the shift is closed; print an X report instead")
	}
	var r posReport
	if err := json.Unmarshal(s.zReport, &r); err != nil {
		return ShiftReport{}, fmt.Errorf("templates: stored Z report of shift %s: %w", id, err)
	}
	return shiftReportOf(ctx, tx, DocZReport, s, r)
}

// loadPackingSlip prints what goes with the goods. The id is a sales delivery's or a sales
// order's. For a delivery the cartons are those of the warehouse shipments that posted it; for an
// order, every carton packed for it that is not cancelled. A delivery that went out without
// warehouse packing prints its lines as one carton.
func loadPackingSlip(ctx context.Context, tx pgx.Tx, id uuid.UUID) (any, error) {
	p := PackingSlip{DocType: DocPackingSlip, Title: "Packing Slip"}
	var companyID, branchID uuid.UUID
	var status string
	var orderID *uuid.UUID
	isDelivery := true
	err := tx.QueryRow(ctx, `
		SELECT d.company_id, coalesce(d.branch_id, w.branch_id), d.doc_no, d.doc_date, d.status, coalesce(d.notes, ''), w.name,
		       d.sales_order_id, coalesce(so.doc_no, ''), `+partySQL+`
		FROM sales.deliveries d
		JOIN core.warehouses w ON w.id = d.warehouse_id
		LEFT JOIN sales.sales_orders so ON so.id = d.sales_order_id
		LEFT JOIN core.parties p ON p.id = d.customer_id
		WHERE d.id = $1 AND `+inScope("d"), id, printScope(ctx)).
		Scan(append([]any{&companyID, &branchID, &p.DeliveryNo, &p.Date, &status, &p.Notes, &p.Warehouse, &orderID, &p.OrderNo}, partyDest(&p.Customer)...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		isDelivery = false
		err = tx.QueryRow(ctx, `
			SELECT so.company_id, coalesce(so.branch_id, w.branch_id), so.doc_no, so.doc_date, so.status, coalesce(so.notes, ''), w.name,
			       `+partySQL+`
			FROM sales.sales_orders so
			JOIN core.warehouses w ON w.id = so.warehouse_id
			LEFT JOIN core.parties p ON p.id = so.customer_id
			WHERE so.id = $1 AND `+inScope("so"), id, printScope(ctx)).
			Scan(append([]any{&companyID, &branchID, &p.OrderNo, &p.Date, &status, &p.Notes, &p.Warehouse}, partyDest(&p.Customer)...)...)
	}
	if err != nil {
		return p, found(err, "The delivery or sales order")
	}
	p.DocNo = firstNonEmpty(p.DeliveryNo, p.OrderNo)
	p.ShipTo = p.Customer.Address
	if p.Header, err = docHeader(ctx, tx, companyID, branchID, status); err != nil {
		return p, err
	}

	// Cartons: of the shipments that posted the delivery, or packed for the order.
	filter := `p.source_id = $1`
	shipFilter := `s.source_id = $1`
	if isDelivery {
		filter = `p.shipment_id IN (SELECT s2.id FROM wms.shipments s2 WHERE s2.delivery_id = $1)`
		shipFilter = `s.delivery_id = $1`
	}
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(string_agg(DISTINCT s.carrier, ', '), ''), coalesce(string_agg(DISTINCT s.tracking_no, ', '), ''),
		       coalesce(string_agg(DISTINCT s.vehicle_no, ', '), '')
		FROM wms.shipments s WHERE `+shipFilter+` AND s.status <> 'cancelled'`, id).Scan(&p.Carrier, &p.TrackingNo, &p.Vehicle); err != nil {
		return p, err
	}
	rows, err := tx.Query(ctx, `
		SELECT p.id, p.doc_no, coalesce(p.carton_type, ''), coalesce(p.weight, 0), p.length, p.width, p.height,
		       coalesce(p.tracking_no, ''), p.status, i.code, i.name, coalesce(l.lot_no, ''), pl.qty, coalesce(u.code, '')
		FROM wms.packages p
		JOIN wms.package_lines pl ON pl.package_id = p.id
		JOIN inventory.items i ON i.id = pl.item_id
		LEFT JOIN inventory.uoms u ON u.id = i.base_uom_id
		LEFT JOIN inventory.lots l ON l.id = pl.lot_id
		WHERE `+filter+` AND p.status <> 'cancelled'
		ORDER BY p.doc_no, p.id, pl.line_no`, id)
	if err != nil {
		return p, err
	}
	var lastID uuid.UUID
	for rows.Next() {
		var pkgID uuid.UUID
		var c PackCarton
		var l PackLine
		var length, width, height *decimal.Decimal
		if err := rows.Scan(&pkgID, &c.DocNo, &c.CartonType, &c.Weight, &length, &width, &height, &c.TrackingNo, &c.Status,
			&l.Code, &l.Item, &l.LotNo, &l.Qty, &l.UOM); err != nil {
			rows.Close()
			return p, err
		}
		if len(p.Cartons) == 0 || pkgID != lastID {
			lastID = pkgID
			c.No = len(p.Cartons) + 1
			if length != nil && width != nil && height != nil {
				c.Dimensions = length.String() + " × " + width.String() + " × " + height.String()
			}
			p.Cartons = append(p.Cartons, c)
			p.TotalWeight = p.TotalWeight.Add(c.Weight)
		}
		ct := &p.Cartons[len(p.Cartons)-1]
		l.No = len(ct.Lines) + 1
		ct.Lines = append(ct.Lines, l)
		ct.TotalQty = ct.TotalQty.Add(l.Qty)
		p.TotalQty = p.TotalQty.Add(l.Qty)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return p, err
	}

	if len(p.Cartons) == 0 && isDelivery {
		c := PackCarton{No: 1}
		rows, err := tx.Query(ctx, `
			SELECT i.code, i.name, l.qty, bu.code
			FROM sales.delivery_lines l
			JOIN inventory.items i ON i.id = l.item_id
			JOIN inventory.uoms bu ON bu.id = i.base_uom_id
			WHERE l.delivery_id = $1
			ORDER BY l.line_no`, id)
		if err != nil {
			return p, err
		}
		for rows.Next() {
			l := PackLine{No: len(c.Lines) + 1}
			if err := rows.Scan(&l.Code, &l.Item, &l.Qty, &l.UOM); err != nil {
				rows.Close()
				return p, err
			}
			c.Lines = append(c.Lines, l)
			c.TotalQty = c.TotalQty.Add(l.Qty)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return p, err
		}
		p.Cartons = []PackCarton{c}
		p.TotalQty = c.TotalQty
	}
	if len(p.Cartons) == 0 {
		return p, apperr.Conflict("nothing_packed", "nothing has been packed for sales order %s yet", p.OrderNo)
	}
	p.CartonCount = len(p.Cartons)
	return p, nil
}
