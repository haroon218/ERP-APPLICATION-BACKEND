package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// POS reports of doc 13 §3.6. Receipts are sales.invoices of kind 'pos' (pos.receipts names their
// register); a voided receipt is a cancelled invoice. Dates are business dates (the invoice date,
// which is the shift's business date), so partition pruning on sales.invoices applies. The X and Z
// reports of one shift are the pos module's own (GET /pos/shifts/{id}/x-report, z-report).

// POSFilter is the common filter of the POS reports.
type POSFilter struct {
	CompanyID  uuid.UUID
	Range      Range
	TerminalID uuid.UUID
	UserID     uuid.UUID // cashier or user, where the report has one
}

// posReceipts limits invoices i (joined to pos.receipts r and pos.terminals t) to the filter:
// $1 company, $2 from, $3 to, $4 register or NULL, $5 the caller's warehouses or NULL.
const posReceipts = `
	FROM sales.invoices i
	JOIN pos.receipts r ON r.invoice_id = i.id
	JOIN pos.terminals t ON t.id = r.terminal_id
	WHERE i.company_id = $1 AND i.kind = 'pos' AND i.doc_date >= $2 AND i.doc_date <= $3 AND i.status IN ('posted', 'cancelled')
	  AND ($4::uuid IS NULL OR r.terminal_id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5))`

func (s *Service) posArgs(ctx context.Context, f POSFilter) ([]any, Range, error) {
	co, err := company(ctx, f.CompanyID)
	if err != nil {
		return nil, Range{}, err
	}
	rg, err := defaultRange(f.Range)
	if err != nil {
		return nil, rg, err
	}
	return []any{co, rg.From, rg.To, nullUUID(f.TerminalID), scopeWarehouses(ctx)}, rg, nil
}

// ---------------------------------------------------------------------------------------------
// Daily summary per register

// POSDailyRow is one register's day.
type POSDailyRow struct {
	Date         string      `json:"date"`
	TerminalID   uuid.UUID   `json:"terminal_id"`
	TerminalCode string      `json:"terminal_code"`
	TerminalName string      `json:"terminal_name"`
	Receipts     int64       `json:"receipts"`
	Gross        dec.Decimal `json:"gross"`
	Discounts    dec.Decimal `json:"discounts"`
	Tax          dec.Decimal `json:"tax"`
	Sales        dec.Decimal `json:"sales"`
	Returns      dec.Decimal `json:"returns"`
	Net          dec.Decimal `json:"net"`
	Voids        int64       `json:"voids"`
	VoidTotal    dec.Decimal `json:"void_total"`

	date time.Time
}

// POSDailyTotals sum the range.
type POSDailyTotals struct {
	Receipts  int64       `json:"receipts"`
	Gross     dec.Decimal `json:"gross"`
	Discounts dec.Decimal `json:"discounts"`
	Tax       dec.Decimal `json:"tax"`
	Sales     dec.Decimal `json:"sales"`
	Returns   dec.Decimal `json:"returns"`
	Net       dec.Decimal `json:"net"`
	Voids     int64       `json:"voids"`
}

type posDayCursor struct {
	D  time.Time `json:"d"`
	C  string    `json:"c"`
	ID uuid.UUID `json:"i"`
}

// Sales are the posted receipts' totals; returns are refunds taken at the register on the day
// (pos.shift_returns by the return's date); net is sales less returns.
const posDailySQL = `
	WITH s AS (
		SELECT i.doc_date AS d, r.terminal_id AS tid,
		       count(*) FILTER (WHERE i.status = 'posted') AS receipts,
		       coalesce(sum(i.subtotal) FILTER (WHERE i.status = 'posted'), 0) AS gross,
		       coalesce(sum(i.discount_total) FILTER (WHERE i.status = 'posted'), 0) AS discounts,
		       coalesce(sum(i.tax_total) FILTER (WHERE i.status = 'posted'), 0) AS tax,
		       coalesce(sum(i.total) FILTER (WHERE i.status = 'posted'), 0) AS sales,
		       count(*) FILTER (WHERE i.status = 'cancelled') AS voids,
		       coalesce(sum(i.total) FILTER (WHERE i.status = 'cancelled'), 0) AS void_total
		` + posReceipts + `
		GROUP BY i.doc_date, r.terminal_id),
	rt AS (
		SELECT sr.doc_date AS d, sh.terminal_id AS tid, sum(x.total) AS returns
		FROM pos.shift_returns x
		JOIN pos.shifts sh ON sh.id = x.shift_id
		JOIN pos.terminals t ON t.id = sh.terminal_id
		JOIN sales.sales_returns sr ON sr.id = x.return_id
		WHERE x.company_id = $1 AND sr.doc_date >= $2 AND sr.doc_date <= $3
		  AND ($4::uuid IS NULL OR sh.terminal_id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5))
		GROUP BY sr.doc_date, sh.terminal_id),
	x AS (
		SELECT coalesce(s.d, rt.d) AS d, coalesce(s.tid, rt.tid) AS tid, coalesce(s.receipts, 0) AS receipts,
		       coalesce(s.gross, 0) AS gross, coalesce(s.discounts, 0) AS discounts, coalesce(s.tax, 0) AS tax,
		       coalesce(s.sales, 0) AS sales, coalesce(rt.returns, 0) AS returns, coalesce(s.voids, 0) AS voids,
		       coalesce(s.void_total, 0) AS void_total
		FROM s FULL JOIN rt ON rt.d = s.d AND rt.tid = s.tid)
	SELECT x.d, t.id, t.code, t.name, x.receipts, x.gross, x.discounts, x.tax, x.sales, x.returns, x.voids, x.void_total,
	       sum(x.receipts) OVER (), sum(x.gross) OVER (), sum(x.discounts) OVER (), sum(x.tax) OVER (), sum(x.sales) OVER (),
	       sum(x.returns) OVER (), sum(x.voids) OVER ()
	FROM x JOIN pos.terminals t ON t.id = x.tid
	WHERE NOT $6 OR (x.d, t.code, t.id) > ($7, $8, $9)
	ORDER BY x.d, t.code, t.id
	LIMIT $10`

// POSDailySummary lists each register's sales, discounts, returns and voids per day.
func (s *Service) POSDailySummary(ctx context.Context, f POSFilter, pg PageReq) (Page[POSDailyRow], error) {
	var out Page[POSDailyRow]
	args, _, err := s.posArgs(ctx, f)
	if err != nil {
		return out, err
	}
	var cur posDayCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	var t POSDailyTotals
	var receipts, voids dec.Decimal
	out, err = listQuery(ctx, s, pg, posDailySQL, append(args, after, cur.D, cur.C, cur.ID),
		func(r pgx.CollectableRow) (POSDailyRow, error) {
			var x POSDailyRow
			if err := r.Scan(&x.date, &x.TerminalID, &x.TerminalCode, &x.TerminalName, &x.Receipts, &x.Gross, &x.Discounts, &x.Tax, &x.Sales,
				&x.Returns, &x.Voids, &x.VoidTotal, &receipts, &t.Gross, &t.Discounts, &t.Tax, &t.Sales, &t.Returns, &voids); err != nil {
				return x, err
			}
			x.Date, x.Net = ymd(x.date), x.Sales.Sub(x.Returns)
			return x, nil
		},
		func(x POSDailyRow) any { return posDayCursor{x.date, x.TerminalCode, x.TerminalID} }, nil)
	if err != nil || after {
		return out, err
	}
	t.Receipts, t.Voids, t.Net = receipts.IntPart(), voids.IntPart(), t.Sales.Sub(t.Returns)
	out.Totals = t
	return out, nil
}

// ---------------------------------------------------------------------------------------------
// Shift variance

// ShiftVarianceRow is one closed shift's cash count.
type ShiftVarianceRow struct {
	ShiftID      uuid.UUID    `json:"shift_id"`
	TerminalCode string       `json:"terminal_code"`
	ShiftNo      int          `json:"shift_no"`
	BusinessDate string       `json:"business_date"`
	OpenedBy     *string      `json:"opened_by"`
	ClosedBy     *string      `json:"closed_by"`
	OpenedAt     time.Time    `json:"opened_at"`
	ClosedAt     time.Time    `json:"closed_at"`
	OpeningFloat dec.Decimal  `json:"opening_float"`
	Expected     *dec.Decimal `json:"expected_cash"`
	Counted      *dec.Decimal `json:"counted_cash"`
	Variance     *dec.Decimal `json:"variance"`
	ApprovedBy   *string      `json:"approved_by"`
}

// ShiftVarianceTotals sum the variances.
type ShiftVarianceTotals struct {
	Shifts   int64       `json:"shifts"`
	Short    dec.Decimal `json:"short"`
	Over     dec.Decimal `json:"over"`
	Variance dec.Decimal `json:"variance"`
}

const shiftVarianceWhere = `
	WHERE sh.company_id = $1 AND sh.status = 'closed' AND sh.business_date >= $2 AND sh.business_date <= $3
	  AND ($4::uuid IS NULL OR sh.terminal_id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5))
	  AND ($6::uuid IS NULL OR sh.opened_by = $6 OR sh.closed_by = $6)`

const shiftVarianceSQL = `
	SELECT sh.id, t.code, sh.shift_no, sh.business_date, uo.full_name, uc.full_name, sh.opened_at, sh.closed_at, sh.opening_float,
	       sh.expected_cash, sh.counted_cash, sh.variance, ua.full_name
	FROM pos.shifts sh
	JOIN pos.terminals t ON t.id = sh.terminal_id
	LEFT JOIN core.users uo ON uo.id = sh.opened_by
	LEFT JOIN core.users uc ON uc.id = sh.closed_by
	LEFT JOIN core.users ua ON ua.id = sh.variance_approved_by` + shiftVarianceWhere + `
	  AND (NOT $7 OR (sh.closed_at, sh.id) > ($8, $9))
	ORDER BY sh.closed_at, sh.id
	LIMIT $10`

// ShiftVariance lists closed shifts with expected and counted cash.
func (s *Service) ShiftVariance(ctx context.Context, f POSFilter, pg PageReq) (Page[ShiftVarianceRow], error) {
	args, _, err := s.posArgs(ctx, f)
	if err != nil {
		return Page[ShiftVarianceRow]{}, err
	}
	var cur eventCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[ShiftVarianceRow]{}, err
	}
	base := append(args, nullUUID(f.UserID))
	return listQuery(ctx, s, pg, shiftVarianceSQL, append(append([]any{}, base...), after, cur.T, cur.ID),
		func(r pgx.CollectableRow) (ShiftVarianceRow, error) {
			var x ShiftVarianceRow
			var bd time.Time
			err := r.Scan(&x.ShiftID, &x.TerminalCode, &x.ShiftNo, &bd, &x.OpenedBy, &x.ClosedBy, &x.OpenedAt, &x.ClosedAt, &x.OpeningFloat,
				&x.Expected, &x.Counted, &x.Variance, &x.ApprovedBy)
			x.BusinessDate = ymd(bd)
			return x, err
		},
		func(x ShiftVarianceRow) any { return eventCursor{T: x.ClosedAt, ID: x.ShiftID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t ShiftVarianceTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(-sum(sh.variance) FILTER (WHERE sh.variance < 0), 0),
				       coalesce(sum(sh.variance) FILTER (WHERE sh.variance > 0), 0), coalesce(sum(sh.variance), 0)
				FROM pos.shifts sh JOIN pos.terminals t ON t.id = sh.terminal_id`+shiftVarianceWhere, base...).
				Scan(&t.Shifts, &t.Short, &t.Over, &t.Variance)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Payment methods

// PaymentMethodRow is one tender method.
type PaymentMethodRow struct {
	Method   string       `json:"method"`
	Receipts int64        `json:"receipts"`
	Payments int64        `json:"payments"`
	Amount   dec.Decimal  `json:"amount"`
	SharePct *dec.Decimal `json:"share_pct"`
}

// PaymentMethodTotals sum the tenders.
type PaymentMethodTotals struct {
	Amount dec.Decimal `json:"amount"`
}

// Amounts are what each tender paid towards the receipts (cash net of change), on posted receipts.
const paymentMethodsSQL = `
	SELECT p.method, count(DISTINCT i.id), count(*), sum(p.amount), sum(sum(p.amount)) OVER ()
	` + posReceipts + ` AND i.status = 'posted'
	GROUP BY p.method
	HAVING NOT $6 OR p.method > $7
	ORDER BY p.method
	LIMIT $8`

// POSPaymentMethods breaks the takings down by tender.
func (s *Service) POSPaymentMethods(ctx context.Context, f POSFilter, pg PageReq) (Page[PaymentMethodRow], error) {
	var out Page[PaymentMethodRow]
	args, _, err := s.posArgs(ctx, f)
	if err != nil {
		return out, err
	}
	var cur groupCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	var total dec.Decimal
	out, err = listQuery(ctx, s, pg, paymentMethodsJoin, append(args, after, cur.N),
		func(r pgx.CollectableRow) (PaymentMethodRow, error) {
			var x PaymentMethodRow
			if err := r.Scan(&x.Method, &x.Receipts, &x.Payments, &x.Amount, &total); err != nil {
				return x, err
			}
			x.SharePct = pctOf(x.Amount, total)
			return x, nil
		},
		func(x PaymentMethodRow) any { return groupCursor{N: x.Method} }, nil)
	if err != nil || after {
		return out, err
	}
	out.Totals = PaymentMethodTotals{Amount: total}
	return out, nil
}

// paymentMethodsJoin is paymentMethodsSQL with the payments joined in.
var paymentMethodsJoin = replaceOnce(paymentMethodsSQL, "JOIN pos.terminals t ON t.id = r.terminal_id",
	"JOIN pos.terminals t ON t.id = r.terminal_id\n\tJOIN sales.invoice_payments p ON p.invoice_id = i.id")

// ---------------------------------------------------------------------------------------------
// Cashier performance

// CashierRow is one cashier's receipts in the range.
type CashierRow struct {
	CashierID uuid.UUID    `json:"cashier_id"`
	Name      string       `json:"name"`
	Receipts  int64        `json:"receipts"`
	Items     dec.Decimal  `json:"items"`
	Revenue   dec.Decimal  `json:"revenue"`
	AvgBasket *dec.Decimal `json:"avg_basket"`
	Discounts dec.Decimal  `json:"discounts"`
	Voids     int64        `json:"voids"`
	VoidTotal dec.Decimal  `json:"void_total"`
}

// The cashier is the user who rang the receipt up (invoices.created_by). Items is the quantity sold.
const cashierSQL = `
	WITH c AS (
		SELECT i.created_by AS uid,
		       count(*) FILTER (WHERE i.status = 'posted') AS receipts,
		       coalesce(sum(i.total) FILTER (WHERE i.status = 'posted'), 0) AS revenue,
		       coalesce(sum(i.discount_total) FILTER (WHERE i.status = 'posted'), 0) AS discounts,
		       count(*) FILTER (WHERE i.status = 'cancelled') AS voids,
		       coalesce(sum(i.total) FILTER (WHERE i.status = 'cancelled'), 0) AS void_total,
		       coalesce(sum((SELECT sum(l.qty) FROM sales.invoice_lines l WHERE l.invoice_id = i.id AND l.doc_date = i.doc_date))
		                FILTER (WHERE i.status = 'posted'), 0) AS items
		` + posReceipts + ` AND i.created_by IS NOT NULL AND ($6::uuid IS NULL OR i.created_by = $6)
		GROUP BY i.created_by)
	SELECT c.uid, coalesce(u.full_name, ''), c.receipts, c.items, c.revenue, c.discounts, c.voids, c.void_total
	FROM c LEFT JOIN core.users u ON u.id = c.uid
	WHERE NOT $7 OR (coalesce(u.full_name, ''), c.uid) > ($8, $9)
	ORDER BY 2, 1
	LIMIT $10`

// CashierPerformance compares cashiers: receipts, items, revenue, basket, discounts and voids.
func (s *Service) CashierPerformance(ctx context.Context, f POSFilter, pg PageReq) (Page[CashierRow], error) {
	args, _, err := s.posArgs(ctx, f)
	if err != nil {
		return Page[CashierRow]{}, err
	}
	var cur groupCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[CashierRow]{}, err
	}
	return listQuery(ctx, s, pg, cashierSQL, append(args, nullUUID(f.UserID), after, cur.N, cur.ID),
		func(r pgx.CollectableRow) (CashierRow, error) {
			var x CashierRow
			if err := r.Scan(&x.CashierID, &x.Name, &x.Receipts, &x.Items, &x.Revenue, &x.Discounts, &x.Voids, &x.VoidTotal); err != nil {
				return x, err
			}
			if x.Receipts > 0 {
				b := dec.Money(dec.Div(x.Revenue, dec.I(x.Receipts)))
				x.AvgBasket = &b
			}
			return x, nil
		},
		func(x CashierRow) any { return groupCursor{N: x.Name, ID: x.CashierID} }, nil)
}

// ---------------------------------------------------------------------------------------------
// Voids, discounts and overrides

// VoidAuditRow is one void, discounted line or supervisor override.
type VoidAuditRow struct {
	At         time.Time    `json:"at"`
	Action     string       `json:"action"` // void, discount, discount_override, variance_override, return_no_receipt
	Receipt    string       `json:"receipt"`
	DocID      uuid.UUID    `json:"doc_id"`
	LineNo     *int         `json:"line_no"`
	Amount     *dec.Decimal `json:"amount"`
	By         *string      `json:"by"`
	ApprovedBy *string      `json:"approved_by"`
	Reason     *string      `json:"reason"`

	key string
}

// Discounts above the register's limit are recorded as overrides on the invoice (audit_log action
// 'override'): per line when the seller could approve them, or once for the receipt when a
// supervisor's override token was used (approver = the supervisor). An approved cash variance is an
// override on the shift. A return taken at the register without a receipt (pos.return.no_receipt)
// is listed as return_no_receipt.
const voidAuditSQL = `
	WITH e AS (
		SELECT v.voided_at AS at, 'void' AS action, i.doc_no AS receipt, i.id AS doc_id, NULL::int AS line_no, i.total AS amount,
		       v.voided_by AS by_id, NULL::uuid AS approved_id, v.reason, 'v' || i.id::text AS k
		FROM pos.voids v
		JOIN sales.invoices i ON i.id = v.invoice_id
		JOIN pos.terminals t ON t.id = (SELECT r.terminal_id FROM pos.receipts r WHERE r.invoice_id = i.id)
		WHERE v.company_id = $1 AND i.company_id = $1 AND i.doc_date >= $2 AND i.doc_date <= $3
		  AND ($4::uuid IS NULL OR t.id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5))
		UNION ALL
		SELECT i.posted_at, CASE WHEN o.user_id IS NULL THEN 'discount' ELSE 'discount_override' END, i.doc_no, i.id, l.line_no, l.discount,
		       i.created_by, o.user_id, NULL, 'd' || l.id::text
		FROM sales.invoices i
		JOIN pos.receipts r ON r.invoice_id = i.id
		JOIN pos.terminals t ON t.id = r.terminal_id
		JOIN sales.invoice_lines l ON l.invoice_id = i.id AND l.doc_date = i.doc_date AND l.discount <> 0
		LEFT JOIN LATERAL (
			SELECT coalesce(a.after ->> 'supervisor_id', a.after ->> 'approved_by', a.user_id::text)::uuid AS user_id
			FROM audit.audit_log a
			WHERE a.entity = 'sales.invoice' AND a.entity_id = i.id AND a.action = 'override'
			  AND (a.after ->> 'line' = l.line_no::text OR a.after ->> 'action' = 'pos.discount.override')
			ORDER BY a.occurred_at
			LIMIT 1) o ON true
		WHERE i.company_id = $1 AND i.kind = 'pos' AND i.doc_date >= $2 AND i.doc_date <= $3
		  AND ($4::uuid IS NULL OR t.id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5))
		UNION ALL
		SELECT a.occurred_at, 'variance_override', t.code || ' #' || sh.shift_no, sh.id, NULL, sh.variance,
		       sh.closed_by, coalesce(a.after ->> 'supervisor_id', a.after ->> 'approved_by', a.user_id::text)::uuid, NULL, 'o' || a.id::text
		FROM pos.shifts sh
		JOIN pos.terminals t ON t.id = sh.terminal_id
		JOIN audit.audit_log a ON a.entity = 'pos.shift' AND a.entity_id = sh.id AND a.action = 'override'
		WHERE sh.company_id = $1 AND sh.business_date >= $2 AND sh.business_date <= $3
		  AND ($4::uuid IS NULL OR t.id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5))
		UNION ALL
		SELECT x.created_at, 'return_no_receipt', sr.doc_no, sr.id, NULL, x.total, sr.created_by, x.approved_by, sr.reason, 'n' || sr.id::text
		FROM pos.shift_returns x
		JOIN sales.sales_returns sr ON sr.id = x.return_id
		JOIN pos.shifts sh ON sh.id = x.shift_id
		JOIN pos.terminals t ON t.id = sh.terminal_id
		WHERE x.company_id = $1 AND x.no_receipt AND sr.doc_date >= $2 AND sr.doc_date <= $3
		  AND ($4::uuid IS NULL OR t.id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5)))
	SELECT e.at, e.action, e.receipt, e.doc_id, e.line_no, e.amount, ub.full_name, ua.full_name, e.reason, e.k
	FROM e
	LEFT JOIN core.users ub ON ub.id = e.by_id
	LEFT JOIN core.users ua ON ua.id = e.approved_id
	WHERE ($6::uuid IS NULL OR e.by_id = $6 OR e.approved_id = $6) AND ($7 = '' OR e.action = $7)
	  AND (NOT $8 OR (e.at, e.k) > ($9, $10))
	ORDER BY e.at, e.k
	LIMIT $11`

// VoidDiscountAudit lists voided receipts, discounted lines and supervisor overrides.
func (s *Service) VoidDiscountAudit(ctx context.Context, f POSFilter, action string, pg PageReq) (Page[VoidAuditRow], error) {
	args, _, err := s.posArgs(ctx, f)
	if err != nil {
		return Page[VoidAuditRow]{}, err
	}
	var cur eventCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[VoidAuditRow]{}, err
	}
	return listQuery(ctx, s, pg, voidAuditSQL, append(args, nullUUID(f.UserID), action, after, cur.T, cur.K),
		func(r pgx.CollectableRow) (VoidAuditRow, error) {
			var x VoidAuditRow
			err := r.Scan(&x.At, &x.Action, &x.Receipt, &x.DocID, &x.LineNo, &x.Amount, &x.By, &x.ApprovedBy, &x.Reason, &x.key)
			return x, err
		},
		func(x VoidAuditRow) any { return eventCursor{T: x.At, K: x.key} }, nil)
}

// ---------------------------------------------------------------------------------------------
// Hourly heat map

// POSHeatRow is one weekday × hour cell (ISO weekday: 1 Monday … 7 Sunday, company time zone).
type POSHeatRow struct {
	Weekday  int         `json:"weekday"`
	Hour     int         `json:"hour"`
	Receipts int64       `json:"receipts"`
	Revenue  dec.Decimal `json:"revenue"`
}

// POSHeatTotals carry the busiest cell.
type POSHeatTotals struct {
	Receipts int64       `json:"receipts"`
	Revenue  dec.Decimal `json:"revenue"`
	Peak     *POSHeatRow `json:"peak"`
}

type heatCursor struct {
	W int `json:"w"`
	H int `json:"h"`
}

const posHeatSQL = `
	WITH c AS (
		SELECT extract(isodow FROM i.posted_at AT TIME ZONE co.timezone)::int AS wd,
		       extract(hour FROM i.posted_at AT TIME ZONE co.timezone)::int AS hr,
		       count(*) AS receipts, sum(i.total) AS revenue
		` + posReceipts + ` AND i.status = 'posted'
		  AND co.id = $1
		GROUP BY 1, 2)
	SELECT wd, hr, receipts, revenue, sum(receipts) OVER (), sum(revenue) OVER ()
	FROM c
	WHERE NOT $6 OR (wd, hr) > ($7, $8)
	ORDER BY wd, hr
	LIMIT $9`

var posHeatJoin = replaceOnce(posHeatSQL, "JOIN pos.terminals t ON t.id = r.terminal_id",
	"JOIN pos.terminals t ON t.id = r.terminal_id\n\tJOIN core.companies co ON co.id = i.company_id")

// POSHourlyHeatmap counts receipts and revenue by weekday and hour.
func (s *Service) POSHourlyHeatmap(ctx context.Context, f POSFilter, pg PageReq) (Page[POSHeatRow], error) {
	var out Page[POSHeatRow]
	args, _, err := s.posArgs(ctx, f)
	if err != nil {
		return out, err
	}
	var cur heatCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return out, err
	}
	var receipts, revenue dec.Decimal
	out, err = listQuery(ctx, s, pg, posHeatJoin, append(args, after, cur.W, cur.H),
		func(r pgx.CollectableRow) (POSHeatRow, error) {
			var x POSHeatRow
			err := r.Scan(&x.Weekday, &x.Hour, &x.Receipts, &x.Revenue, &receipts, &revenue)
			return x, err
		},
		func(x POSHeatRow) any { return heatCursor{x.Weekday, x.Hour} }, nil)
	if err != nil || after {
		return out, err
	}
	t := POSHeatTotals{Receipts: receipts.IntPart(), Revenue: revenue}
	for i := range out.Items {
		if t.Peak == nil || out.Items[i].Revenue.GreaterThan(t.Peak.Revenue) {
			p := out.Items[i]
			t.Peak = &p
		}
	}
	out.Totals = t
	return out, nil
}
