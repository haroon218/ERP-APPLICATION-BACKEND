package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
)

// Customer credit reports of doc 13 §3.11 that the sales module does not already provide:
// outstanding by customer, installments, credit limit breaches, collections and vendor payables.
// Due and overdue bills, loans and goods on approval are the sales module's (DueList,
// LoanSummary, ItemsOnApproval); catalog3.go lists them for export and scheduling.
//
// Open items are what is owed now, so these reports describe today (AsOf only decides what is
// overdue).

// CreditFilter selects parties and, for collections and installments, a date range.
type CreditFilter struct {
	CompanyID   uuid.UUID
	PartyID     uuid.UUID
	Range       Range
	AsOf        time.Time
	OverdueOnly bool
}

// amountCursor is the keyset (amount descending, party id descending) of reports ordered by size.
type amountCursor struct {
	A  dec.Decimal `json:"a"`
	ID uuid.UUID   `json:"i"`
}

func (f *CreditFilter) prepare(ctx context.Context) (uuid.UUID, error) {
	co, err := company(ctx, f.CompanyID)
	if f.AsOf.IsZero() {
		f.AsOf = today()
	}
	f.AsOf = day(f.AsOf)
	return co, err
}

// ---------------------------------------------------------------------------------------------
// Outstanding by customer

// OutstandingRow is one customer's open balance.
type OutstandingRow struct {
	CustomerID      uuid.UUID    `json:"customer_id"`
	Code            string       `json:"code"`
	Name            string       `json:"name"`
	Phone           *string      `json:"phone"`
	Balance         dec.Decimal  `json:"balance"`
	Overdue         dec.Decimal  `json:"overdue"`
	OldestDue       *string      `json:"oldest_overdue"`
	DaysOverdue     int          `json:"days_overdue"`
	CreditLimit     dec.Decimal  `json:"credit_limit"`
	Available       *dec.Decimal `json:"available_credit"` // null without a limit
	LastPaymentDate *string      `json:"last_payment_date"`
	LastPayment     *dec.Decimal `json:"last_payment_amount"`
}

// OutstandingTotals sum every customer.
type OutstandingTotals struct {
	Customers   int64       `json:"customers"`
	Balance     dec.Decimal `json:"balance"`
	Overdue     dec.Decimal `json:"overdue"`
	OverLimit   int64       `json:"over_limit"`
	WithOverdue int64       `json:"with_overdue"`
}

// outstandingCTE groups AR open items by customer. $1 company, $2 as of, $3 customer, $4 overdue only.
const outstandingCTE = `
	WITH o AS (
		SELECT o.party_id, sum(o.open_amount) AS bal,
		       coalesce(sum(o.open_amount) FILTER (WHERE o.open_amount > 0 AND o.due_date < $2::date), 0) AS overdue,
		       min(o.due_date) FILTER (WHERE o.open_amount > 0 AND o.due_date < $2::date) AS oldest
		FROM acct.open_items o
		WHERE o.company_id = $1 AND o.side = 'ar' AND o.open_amount <> 0 AND ($3::uuid IS NULL OR o.party_id = $3)
		GROUP BY o.party_id
		HAVING sum(o.open_amount) <> 0
		   AND (NOT $4 OR coalesce(sum(o.open_amount) FILTER (WHERE o.open_amount > 0 AND o.due_date < $2::date), 0) > 0))`

const outstandingSQL = outstandingCTE + `
	SELECT p.id, p.code, p.name, p.phone, o.bal, o.overdue, o.oldest, coalesce(cp.credit_limit, 0), lp.doc_date, lp.amount
	FROM o
	JOIN core.parties p ON p.id = o.party_id
	LEFT JOIN core.customer_profiles cp ON cp.party_id = p.id
	LEFT JOIN LATERAL (
		SELECT y.doc_date, y.amount FROM acct.payments y
		WHERE y.company_id = $1 AND y.party_id = p.id AND y.direction = 'in' AND y.status = 'posted'
		ORDER BY y.doc_date DESC, y.id DESC LIMIT 1) lp ON true
	WHERE NOT $5 OR (o.bal, p.id) < ($6, $7)
	ORDER BY o.bal DESC, p.id DESC
	LIMIT $8`

// Outstanding lists customers who owe money, largest balance first.
func (s *Service) Outstanding(ctx context.Context, f CreditFilter, pg PageReq) (Page[OutstandingRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[OutstandingRow]{}, err
	}
	var cur amountCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[OutstandingRow]{}, err
	}
	base := []any{co, f.AsOf, nullUUID(f.PartyID), f.OverdueOnly}
	return listQuery(ctx, s, pg, outstandingSQL, append(append([]any{}, base...), after, cur.A, cur.ID),
		func(r pgx.CollectableRow) (OutstandingRow, error) {
			var x OutstandingRow
			var oldest, last *time.Time
			if err := r.Scan(&x.CustomerID, &x.Code, &x.Name, &x.Phone, &x.Balance, &x.Overdue, &oldest, &x.CreditLimit, &last, &x.LastPayment); err != nil {
				return x, err
			}
			x.OldestDue, x.LastPaymentDate = ymdp(oldest), ymdp(last)
			if oldest != nil {
				x.DaysOverdue = int(f.AsOf.Sub(day(*oldest)).Hours() / 24)
			}
			if x.CreditLimit.IsPositive() {
				v := x.CreditLimit.Sub(x.Balance)
				x.Available = &v
			}
			return x, nil
		},
		func(x OutstandingRow) any { return amountCursor{A: x.Balance, ID: x.CustomerID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t OutstandingTotals
			err := tx.QueryRow(ctx, outstandingCTE+`
				SELECT count(*), coalesce(sum(o.bal), 0), coalesce(sum(o.overdue), 0),
				       count(*) FILTER (WHERE cp.credit_limit > 0 AND o.bal > cp.credit_limit), count(*) FILTER (WHERE o.overdue > 0)
				FROM o LEFT JOIN core.customer_profiles cp ON cp.party_id = o.party_id`, base...).
				Scan(&t.Customers, &t.Balance, &t.Overdue, &t.OverLimit, &t.WithOverdue)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Installments

// InstallmentRow is one installment of a plan with what was paid on it.
type InstallmentRow struct {
	InstallmentID uuid.UUID   `json:"installment_id"`
	DueDate       string      `json:"due_date"`
	CustomerID    uuid.UUID   `json:"customer_id"`
	Customer      string      `json:"customer"`
	Phone         *string     `json:"phone"`
	Plan          string      `json:"plan"` // plan number, else the invoice number
	Frequency     string      `json:"frequency"`
	No            int         `json:"installment_no"`
	Count         int         `json:"count"`
	Amount        dec.Decimal `json:"amount"`
	Paid          dec.Decimal `json:"paid"`
	Open          dec.Decimal `json:"open"`
	Status        string      `json:"status"` // pending, partly_paid, overdue, paid, written_off
	DaysOverdue   int         `json:"days_overdue"`
	LateFee       dec.Decimal `json:"late_fee"`
	LateFeeOpen   dec.Decimal `json:"late_fee_open"`

	date time.Time
}

// InstallmentTotals sum the installments.
type InstallmentTotals struct {
	Installments int64       `json:"installments"`
	Amount       dec.Decimal `json:"amount"`
	Paid         dec.Decimal `json:"paid"`
	Open         dec.Decimal `json:"open"`
	Overdue      dec.Decimal `json:"overdue"`
	LateFees     dec.Decimal `json:"late_fees"`
}

// installmentsFrom: $2/$3 due date range (either may be NULL), $4 customer, $5 status filter
// (open, overdue, paid or ”), $6 as of.
const installmentsFrom = `
	FROM sales.installments s
	JOIN sales.installment_plans pl ON pl.id = s.plan_id
	JOIN core.parties p ON p.id = pl.party_id
	JOIN acct.open_items oi ON oi.id = s.open_item_id
	LEFT JOIN acct.open_items lf ON lf.id = s.late_fee_open_item_id
	LEFT JOIN sales.invoice_keys iv ON iv.id = pl.invoice_id
	WHERE s.company_id = $1 AND ($2::date IS NULL OR s.due_date >= $2) AND ($3::date IS NULL OR s.due_date <= $3)
	  AND ($4::uuid IS NULL OR pl.party_id = $4)
	  AND ($5::text = ''
	       OR ($5 = 'open' AND oi.open_amount > 0 AND s.status <> 'written_off')
	       OR ($5 = 'overdue' AND oi.open_amount > 0 AND s.status <> 'written_off' AND s.due_date < $6::date)
	       OR ($5 = 'paid' AND oi.open_amount <= 0))`

const installmentsSQL = `
	SELECT s.id, s.due_date, p.id, p.name, p.phone, coalesce(nullif(pl.doc_no, ''), iv.doc_no, ''), pl.frequency, s.installment_no, pl.count,
	       s.amount, oi.open_amount, s.status, coalesce(lf.amount, 0), coalesce(lf.open_amount, 0)` + installmentsFrom + `
	  AND (NOT $7 OR (s.due_date, s.id) > ($8, $9))
	ORDER BY s.due_date, s.id
	LIMIT $10`

// Installments lists installments by due date. Status filters open, overdue or paid ones; the
// date range is on the due date and optional.
func (s *Service) Installments(ctx context.Context, f CreditFilter, status string, pg PageReq) (Page[InstallmentRow], error) {
	if status != "" && status != "open" && status != "overdue" && status != "paid" {
		return Page[InstallmentRow]{}, apperr.Validation("invalid_query", "Status must be open, overdue or paid.")
	}
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[InstallmentRow]{}, err
	}
	var from, to *time.Time
	if !f.Range.From.IsZero() {
		v := day(f.Range.From)
		from = &v
	}
	if !f.Range.To.IsZero() {
		v := day(f.Range.To)
		to = &v
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[InstallmentRow]{}, err
	}
	base := []any{co, from, to, nullUUID(f.PartyID), status, f.AsOf}
	return listQuery(ctx, s, pg, installmentsSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (InstallmentRow, error) {
			var x InstallmentRow
			if err := r.Scan(&x.InstallmentID, &x.date, &x.CustomerID, &x.Customer, &x.Phone, &x.Plan, &x.Frequency, &x.No, &x.Count,
				&x.Amount, &x.Open, &x.Status, &x.LateFee, &x.LateFeeOpen); err != nil {
				return x, err
			}
			x.DueDate = ymd(x.date)
			if x.Open.IsNegative() {
				x.Open = dec.Zero
			}
			x.Paid = x.Amount.Sub(x.Open)
			switch {
			case x.Status == "written_off":
			case !x.Open.IsPositive():
				x.Status = "paid"
			case x.date.Before(f.AsOf):
				x.Status, x.DaysOverdue = "overdue", int(f.AsOf.Sub(x.date).Hours()/24)
			case x.Paid.IsPositive():
				x.Status = "partly_paid"
			default:
				x.Status = "pending"
			}
			return x, nil
		},
		func(x InstallmentRow) any { return dateCursor{D: x.date, ID: x.InstallmentID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t InstallmentTotals
			err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(s.amount), 0), coalesce(sum(greatest(oi.open_amount, 0)), 0),
				       coalesce(sum(greatest(oi.open_amount, 0)) FILTER (WHERE s.due_date < $6::date AND s.status <> 'written_off'), 0),
				       coalesce(sum(lf.amount), 0)`+installmentsFrom, base...).Scan(&t.Installments, &t.Amount, &t.Open, &t.Overdue, &t.LateFees)
			t.Paid = t.Amount.Sub(t.Open)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Credit limit breaches

// LimitBreachRow is a customer who owes more than their credit limit, with their last credit sale
// and who posted it. Credit overrides are not stored apart from the sale, so the last credit sale
// is the sale that most likely needed one.
type LimitBreachRow struct {
	CustomerID   uuid.UUID   `json:"customer_id"`
	Code         string      `json:"code"`
	Name         string      `json:"name"`
	Phone        *string     `json:"phone"`
	CreditLimit  dec.Decimal `json:"credit_limit"`
	Balance      dec.Decimal `json:"balance"`
	OverBy       dec.Decimal `json:"over_by"`
	Overdue      dec.Decimal `json:"overdue"`
	Policy       string      `json:"credit_policy"` // warn or block
	LastSaleDate *string     `json:"last_credit_sale_date"`
	LastSaleNo   *string     `json:"last_credit_sale_no"`
	LastSaleUser *string     `json:"last_credit_sale_by"`
}

// LimitBreachTotals sum the breaches.
type LimitBreachTotals struct {
	Customers int64       `json:"customers"`
	OverBy    dec.Decimal `json:"over_by"`
}

const breachCTE = outstandingCTE + `,
	b AS (
		SELECT o.party_id, o.bal, o.overdue, cp.credit_limit, cp.credit_policy, o.bal - cp.credit_limit AS over_by
		FROM o JOIN core.customer_profiles cp ON cp.party_id = o.party_id
		WHERE cp.credit_limit > 0 AND o.bal > cp.credit_limit)`

const breachSQL = breachCTE + `
	SELECT p.id, p.code, p.name, p.phone, b.credit_limit, b.bal, b.over_by, b.overdue, b.credit_policy, ls.doc_date, ls.doc_no, u.full_name
	FROM b
	JOIN core.parties p ON p.id = b.party_id
	LEFT JOIN LATERAL (
		SELECT v.doc_date, v.doc_no, v.created_by FROM sales.invoices v
		WHERE v.company_id = $1 AND v.customer_id = p.id AND v.status = 'posted' AND v.credit_amount > 0
		ORDER BY v.doc_date DESC, v.posted_at DESC LIMIT 1) ls ON true
	LEFT JOIN core.users u ON u.id = ls.created_by
	WHERE NOT $5 OR (b.over_by, p.id) < ($6, $7)
	ORDER BY b.over_by DESC, p.id DESC
	LIMIT $8`

// LimitBreaches lists customers over their credit limit, largest excess first.
func (s *Service) LimitBreaches(ctx context.Context, f CreditFilter, pg PageReq) (Page[LimitBreachRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[LimitBreachRow]{}, err
	}
	var cur amountCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[LimitBreachRow]{}, err
	}
	base := []any{co, f.AsOf, nullUUID(f.PartyID), false}
	return listQuery(ctx, s, pg, breachSQL, append(append([]any{}, base...), after, cur.A, cur.ID),
		func(r pgx.CollectableRow) (LimitBreachRow, error) {
			var x LimitBreachRow
			var last *time.Time
			if err := r.Scan(&x.CustomerID, &x.Code, &x.Name, &x.Phone, &x.CreditLimit, &x.Balance, &x.OverBy, &x.Overdue, &x.Policy,
				&last, &x.LastSaleNo, &x.LastSaleUser); err != nil {
				return x, err
			}
			x.LastSaleDate = ymdp(last)
			return x, nil
		},
		func(x LimitBreachRow) any { return amountCursor{A: x.OverBy, ID: x.CustomerID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t LimitBreachTotals
			err := tx.QueryRow(ctx, breachCTE+` SELECT count(*), coalesce(sum(b.over_by), 0) FROM b`, base...).Scan(&t.Customers, &t.OverBy)
			return t, err
		})
}

// ---------------------------------------------------------------------------------------------
// Collections

// CollectionRow is one posted customer receipt.
type CollectionRow struct {
	Date        string      `json:"date"`
	PaymentID   uuid.UUID   `json:"payment_id"`
	DocNo       string      `json:"doc_no"`
	CustomerID  uuid.UUID   `json:"customer_id"`
	Customer    string      `json:"customer"`
	Method      string      `json:"method"`
	Purpose     string      `json:"purpose"`
	Amount      dec.Decimal `json:"amount"`
	Allocated   dec.Decimal `json:"allocated"`
	Reference   *string     `json:"reference"`
	CollectedBy *string     `json:"collected_by"`

	date time.Time
}

// CollectionTotals sum the receipts, with the amount by method.
type CollectionTotals struct {
	Receipts int64              `json:"receipts"`
	Amount   dec.Decimal        `json:"amount"`
	ByMethod []CollectionMethod `json:"by_method"`
}

// CollectionMethod is the total of one payment method.
type CollectionMethod struct {
	Method   string      `json:"method"`
	Receipts int64       `json:"receipts"`
	Amount   dec.Decimal `json:"amount"`
}

// collectionsFrom: $4 customer, $5 method, $6 collector, $7 branches in scope.
const collectionsFrom = `
	FROM acct.payments y
	JOIN core.parties p ON p.id = y.party_id
	LEFT JOIN core.users u ON u.id = y.collected_by
	WHERE y.company_id = $1 AND y.doc_date >= $2 AND y.doc_date <= $3 AND y.direction = 'in' AND y.status = 'posted'
	  AND ($4::uuid IS NULL OR y.party_id = $4) AND ($5::text = '' OR y.method = $5) AND ($6::uuid IS NULL OR y.collected_by = $6)
	  AND ($7::uuid[] IS NULL OR y.branch_id = ANY($7))`

const collectionsSQL = `
	SELECT y.doc_date, y.id, y.doc_no, p.id, p.name, y.method, y.purpose, y.amount, y.amount - y.unallocated_amount, y.reference, u.full_name` + collectionsFrom + `
	  AND (NOT $8 OR (y.doc_date, y.id) > ($9, $10))
	ORDER BY y.doc_date, y.id
	LIMIT $11`

// Collections lists receipts from customers in the range.
func (s *Service) Collections(ctx context.Context, f CreditFilter, method string, collectorID uuid.UUID, pg PageReq) (Page[CollectionRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[CollectionRow]{}, err
	}
	if f.Range, err = defaultRange(f.Range); err != nil {
		return Page[CollectionRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[CollectionRow]{}, err
	}
	base := []any{co, f.Range.From, f.Range.To, nullUUID(f.PartyID), method, nullUUID(collectorID), scopeBranches(ctx)}
	return listQuery(ctx, s, pg, collectionsSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (CollectionRow, error) {
			var x CollectionRow
			if err := r.Scan(&x.date, &x.PaymentID, &x.DocNo, &x.CustomerID, &x.Customer, &x.Method, &x.Purpose, &x.Amount, &x.Allocated,
				&x.Reference, &x.CollectedBy); err != nil {
				return x, err
			}
			x.Date = ymd(x.date)
			return x, nil
		},
		func(x CollectionRow) any { return dateCursor{D: x.date, ID: x.PaymentID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			t := CollectionTotals{ByMethod: []CollectionMethod{}}
			rows, err := tx.Query(ctx, `SELECT y.method, count(*), sum(y.amount)`+collectionsFrom+` GROUP BY y.method ORDER BY y.method`, base...)
			if err != nil {
				return t, err
			}
			defer rows.Close()
			for rows.Next() {
				var m CollectionMethod
				if err := rows.Scan(&m.Method, &m.Receipts, &m.Amount); err != nil {
					return t, err
				}
				t.Receipts, t.Amount = t.Receipts+m.Receipts, t.Amount.Add(m.Amount)
				t.ByMethod = append(t.ByMethod, m)
			}
			return t, rows.Err()
		})
}

// ---------------------------------------------------------------------------------------------
// Vendor payables

// PayableRow is one open payable (a bill still owed, or an advance as a negative amount).
type PayableRow struct {
	OpenItemID  uuid.UUID   `json:"open_item_id"`
	DueDate     string      `json:"due_date"`
	VendorID    uuid.UUID   `json:"vendor_id"`
	Vendor      string      `json:"vendor"`
	SourceType  string      `json:"source_type"`
	DocNo       string      `json:"doc_no"`
	DocDate     string      `json:"doc_date"`
	Amount      dec.Decimal `json:"amount"`
	Open        dec.Decimal `json:"open_amount"`
	DaysOverdue int         `json:"days_overdue"`

	date time.Time
}

// PayableTotals sum the open payables; with no filter Checks compares them with the payables
// accounts (AP net of vendor advances).
type PayableTotals struct {
	Items   int64       `json:"items"`
	Open    dec.Decimal `json:"open"`
	Overdue dec.Decimal `json:"overdue"`
	Checks  []Check     `json:"checks,omitempty"`
}

const payablesFrom = `
	FROM acct.open_items o
	JOIN core.parties p ON p.id = o.party_id
	WHERE o.company_id = $1 AND o.side = 'ap' AND o.open_amount <> 0
	  AND ($3::uuid IS NULL OR o.party_id = $3) AND (NOT $4 OR (o.open_amount > 0 AND o.due_date < $2::date))`

const payablesSQL = `
	SELECT o.id, o.due_date, p.id, p.name, o.source_type, o.doc_no, o.doc_date, o.amount, o.open_amount` + payablesFrom + `
	  AND (NOT $5 OR (o.due_date, o.id) > ($6, $7))
	ORDER BY o.due_date, o.id
	LIMIT $8`

// VendorPayables lists what is owed to vendors by due date.
func (s *Service) VendorPayables(ctx context.Context, f CreditFilter, pg PageReq) (Page[PayableRow], error) {
	co, err := f.prepare(ctx)
	if err != nil {
		return Page[PayableRow]{}, err
	}
	var cur dateCursor
	after, err := pg.decode(&cur)
	if err != nil {
		return Page[PayableRow]{}, err
	}
	base := []any{co, f.AsOf, nullUUID(f.PartyID), f.OverdueOnly}
	return listQuery(ctx, s, pg, payablesSQL, append(append([]any{}, base...), after, cur.D, cur.ID),
		func(r pgx.CollectableRow) (PayableRow, error) {
			var x PayableRow
			var docDate time.Time
			if err := r.Scan(&x.OpenItemID, &x.date, &x.VendorID, &x.Vendor, &x.SourceType, &x.DocNo, &docDate, &x.Amount, &x.Open); err != nil {
				return x, err
			}
			x.DueDate, x.DocDate = ymd(x.date), ymd(docDate)
			if x.Open.IsPositive() && x.date.Before(f.AsOf) {
				x.DaysOverdue = int(f.AsOf.Sub(x.date).Hours() / 24)
			}
			return x, nil
		},
		func(x PayableRow) any { return dateCursor{D: x.date, ID: x.OpenItemID} },
		func(ctx context.Context, tx pgx.Tx) (any, error) {
			var t PayableTotals
			if err := tx.QueryRow(ctx, `
				SELECT count(*), coalesce(sum(o.open_amount), 0),
				       coalesce(sum(o.open_amount) FILTER (WHERE o.open_amount > 0 AND o.due_date < $2::date), 0)`+payablesFrom, base...).
				Scan(&t.Items, &t.Open, &t.Overdue); err != nil {
				return t, err
			}
			if f.PartyID == uuid.Nil && !f.OverdueOnly {
				ap, err := roleBalance(ctx, tx, co, acct.RoleAP)
				if err != nil {
					return t, err
				}
				adv, err := roleBalance(ctx, tx, co, acct.RoleVendorAdvances)
				if err != nil {
					return t, err
				}
				t.Checks = []Check{newCheck("payables_equal_gl", "Vendor payables", t.Open, ap.Add(adv).Neg())}
			}
			return t, nil
		})
}
