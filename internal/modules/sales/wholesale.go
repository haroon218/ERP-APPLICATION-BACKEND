package sales

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Wholesale and distribution (X2, ADR-0049): credit hold release, routes and van sales, salesperson
// targets and trade schemes on sales.

// SalespersonNameSQL is the name of the salesperson whose id is in col: a user or an employee.
func SalespersonNameSQL(col string) string {
	return `coalesce((SELECT u.full_name FROM core.users u WHERE u.id = ` + col + `),
		(SELECT p.name FROM hr.employees e JOIN core.parties p ON p.id = e.party_id WHERE e.id = ` + col + `), '')`
}

// ---- credit hold ----

// ReleaseOrder lets an order on credit hold go on to delivery.
func (s *Service) ReleaseOrder(ctx context.Context, companyID, orderID uuid.UUID) (map[string]any, error) {
	companyID = s.company(ctx, companyID)
	var out map[string]any
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var orderNo, status string
		err := tx.QueryRow(ctx, `SELECT doc_no, status FROM sales.sales_orders WHERE id = $1 AND company_id = $2 FOR UPDATE`, orderID, companyID).Scan(&orderNo, &status)
		if err == pgx.ErrNoRows {
			return apperr.NotFound("sales order")
		}
		if err != nil {
			return err
		}
		if status != "on_hold" {
			return apperr.Conflict("order_not_on_hold", "sales order %s is %s, not on hold", orderNo, status)
		}
		if _, err := tx.Exec(ctx, `UPDATE sales.sales_orders SET status = 'confirmed', released_by = $2, released_at = now(), updated_at = now(), version = version + 1 WHERE id = $1`,
			orderID, userID(ctx)); err != nil {
			return err
		}
		out = map[string]any{"id": orderID, "doc_no": orderNo, "status": "confirmed"}
		return s.emit(ctx, tx, "sales.order.released", map[string]any{"sales_order_id": orderID, "company_id": companyID})
	})
	return out, err
}

// ---- routes ----

// Route is a sales route: who visits which customers on which days, selling from which van.
type Route struct {
	ID              uuid.UUID  `json:"id"`
	Code            string     `json:"code"`
	Name            string     `json:"name"`
	SalespersonID   *uuid.UUID `json:"salesperson_id"`
	SalespersonName string     `json:"salesperson_name"`
	WarehouseID     *uuid.UUID `json:"warehouse_id"`
	WarehouseName   string     `json:"warehouse_name"`
	// Days are the visit days as bits, Monday = 1 … Sunday = 64 (127: every day).
	Days      int  `json:"days"`
	Active    bool `json:"is_active"`
	Customers int  `json:"customers"`
}

// RouteInput creates or changes a route.
type RouteInput struct {
	CompanyID     uuid.UUID `json:"-"`
	Code          string    `json:"code"`
	Name          string    `json:"name"`
	SalespersonID uuid.UUID `json:"salesperson_id"`
	WarehouseID   uuid.UUID `json:"warehouse_id"`
	Days          *int      `json:"days"`
	Active        *bool     `json:"is_active"`
}

// RouteCustomer is a customer on a route, in visit order.
type RouteCustomer struct {
	PartyID uuid.UUID `json:"party_id"`
	Name    string    `json:"name"`
	Seq     int       `json:"seq"`
}

const routeCols = `r.id, r.code, r.name, r.salesperson_id, r.warehouse_id, coalesce(w.name, ''), r.days, r.is_active,
	(SELECT count(*) FROM sales.route_customers rc WHERE rc.route_id = r.id)`

func scanRoute(row pgx.Row) (Route, error) {
	var r Route
	err := row.Scan(&r.ID, &r.Code, &r.Name, &r.SalespersonID, &r.WarehouseID, &r.WarehouseName, &r.Days, &r.Active, &r.Customers, &r.SalespersonName)
	return r, err
}

func routeQuery(where string) string {
	return `SELECT ` + routeCols + `, ` + SalespersonNameSQL("r.salesperson_id") + `
		FROM sales.routes r LEFT JOIN core.warehouses w ON w.id = r.warehouse_id ` + where
}

// ListRoutes lists the company's routes by code.
func (s *Service) ListRoutes(ctx context.Context, companyID uuid.UUID) ([]Route, error) {
	companyID = s.company(ctx, companyID)
	out := []Route{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, routeQuery(`WHERE r.company_id = $1 ORDER BY r.code LIMIT 500`), companyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanRoute(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// SaveRoute creates a route (id uuid.Nil) or changes one.
func (s *Service) SaveRoute(ctx context.Context, id uuid.UUID, in RouteInput) (Route, error) {
	in.CompanyID = s.company(ctx, in.CompanyID)
	in.Code, in.Name = strings.TrimSpace(in.Code), strings.TrimSpace(in.Name)
	if in.Code == "" || in.Name == "" {
		return Route{}, apperr.Validation("name_required", "a route needs a code and a name")
	}
	days := 127
	if in.Days != nil {
		days = *in.Days
	}
	if days < 0 || days > 127 {
		return Route{}, apperr.Validation("bad_days", "visit days are bits from Monday = 1 to Sunday = 64")
	}
	active := in.Active == nil || *in.Active
	var out Route
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, err := tenantID(ctx)
		if err != nil {
			return err
		}
		if in.WarehouseID != uuid.Nil {
			if _, err := checkWarehouse(ctx, tx, in.CompanyID, in.WarehouseID); err != nil {
				return err
			}
		}
		if id == uuid.Nil {
			id = ids.New()
			_, err = tx.Exec(ctx, `
				INSERT INTO sales.routes (id, tenant_id, company_id, code, name, salesperson_id, warehouse_id, days, is_active)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				id, tid, in.CompanyID, in.Code, in.Name, nullUUID(in.SalespersonID), nullUUID(in.WarehouseID), days, active)
		} else {
			var tag interface{ RowsAffected() int64 }
			tag, err = tx.Exec(ctx, `
				UPDATE sales.routes SET code = $3, name = $4, salesperson_id = $5, warehouse_id = $6, days = $7, is_active = $8, updated_at = now()
				WHERE id = $1 AND company_id = $2`,
				id, in.CompanyID, in.Code, in.Name, nullUUID(in.SalespersonID), nullUUID(in.WarehouseID), days, active)
			if err == nil && tag.RowsAffected() == 0 {
				return apperr.NotFound("route")
			}
		}
		if err != nil {
			if strings.Contains(err.Error(), "routes_tenant_id_company_id_code_key") {
				return apperr.Conflict("duplicate_code", "route %s already exists", in.Code)
			}
			return err
		}
		out, err = scanRoute(tx.QueryRow(ctx, routeQuery(`WHERE r.id = $1`), id))
		return err
	})
	return out, err
}

// RouteCustomers lists a route's customers in visit order.
func (s *Service) RouteCustomers(ctx context.Context, companyID, routeID uuid.UUID) ([]RouteCustomer, error) {
	companyID = s.company(ctx, companyID)
	out := []RouteCustomer{}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := routeExists(ctx, tx, companyID, routeID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT rc.party_id, p.name, rc.seq FROM sales.route_customers rc JOIN core.parties p ON p.id = rc.party_id
			WHERE rc.route_id = $1 ORDER BY rc.seq, p.name`, routeID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c RouteCustomer
			if err := rows.Scan(&c.PartyID, &c.Name, &c.Seq); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// SetRouteCustomers replaces a route's customers; the order given is the visit order. A customer is
// on one route at a time: it leaves any other route.
func (s *Service) SetRouteCustomers(ctx context.Context, companyID, routeID uuid.UUID, customerIDs []uuid.UUID) ([]RouteCustomer, error) {
	companyID = s.company(ctx, companyID)
	if len(customerIDs) > 2000 {
		return nil, apperr.Validation("too_many_customers", "a route has at most 2,000 customers")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, err := tenantID(ctx)
		if err != nil {
			return err
		}
		if err := routeExists(ctx, tx, companyID, routeID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM sales.route_customers WHERE route_id = $1 OR party_id = ANY($2)`, routeID, customerIDs); err != nil {
			return err
		}
		for i, c := range customerIDs {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT is_customer FROM core.parties WHERE id = $1`, c).Scan(&ok); err != nil || !ok {
				if err != nil && err != pgx.ErrNoRows {
					return err
				}
				return apperr.Validation("not_a_customer", "line %d is not a customer", i+1)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO sales.route_customers (route_id, party_id, tenant_id, seq) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
				routeID, c, tid, i+1); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.RouteCustomers(ctx, companyID, routeID)
}

func routeExists(ctx context.Context, tx pgx.Tx, companyID, routeID uuid.UUID) error {
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM sales.routes WHERE id = $1 AND company_id = $2`, routeID, companyID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return apperr.NotFound("route")
	}
	return nil
}

// routeDefaults checks a van sale's route and takes its van and salesperson where the sale names none.
func routeDefaults(ctx context.Context, tx pgx.Tx, in *SaleInput) error {
	var active bool
	var wh, sp *uuid.UUID
	err := tx.QueryRow(ctx, `SELECT is_active, warehouse_id, salesperson_id FROM sales.routes WHERE id = $1 AND company_id = $2`, in.RouteID, in.CompanyID).
		Scan(&active, &wh, &sp)
	if err == pgx.ErrNoRows {
		return apperr.Validation("route_not_found", "the route does not exist")
	}
	if err != nil {
		return err
	}
	if !active {
		return apperr.Validation("route_inactive", "the route is not active")
	}
	if in.WarehouseID == uuid.Nil && wh != nil {
		in.WarehouseID = *wh
	}
	if in.SalespersonID == uuid.Nil && sp != nil {
		in.SalespersonID = *sp
	}
	return nil
}

// ---- trade schemes ----

// schemeUse is what a scheme gave one line of the sale (line: 0-based index in the final lines).
type schemeUse struct {
	line, src           int // src: the 0-based index of the bought line
	promotionID, itemID uuid.UUID
	qty, discount, free dec.Decimal
}

// applySchemes works out the customer's schemes on the sale's lines. A line gets a scheme only when
// it is sold by quantity with no discount of its own. Free goods are new free lines at the end (so
// the line numbers that menu choices point to stay); a discount goes on the line.
func applySchemes(ctx context.Context, tx pgx.Tx, in SaleInput, items map[uuid.UUID]inventory.Item, env saleEnv, at time.Time) ([]SaleLine, []schemeUse, error) {
	pls := make([]inventory.PromoLine, len(in.Lines))
	some := false
	for i, l := range in.Lines {
		it, ok := items[l.ItemID]
		if !ok || l.IsFree || l.Discount.IsPositive() || l.Amount.IsPositive() || (l.PriceBasis != "" && l.PriceBasis != "qty") ||
			!l.Qty.IsPositive() || l.parentIdx > 0 || l.dealPart || it.Dual() {
			continue
		}
		uomID, err := resolveUom(ctx, tx, it, l.UomID, l.Uom)
		if err != nil {
			return nil, nil, err
		}
		one, err := inventory.ToBase(ctx, tx, it, dec.Zero, dec.I(1), uomID)
		if err != nil {
			return nil, nil, err
		}
		var price dec.Decimal
		if l.UnitPrice != nil {
			price = *l.UnitPrice
		} else if price, err = defaultPrice(ctx, tx, it, uomID, one.Factor, l.Qty, env.priceListID, env.date); err != nil {
			return nil, nil, err
		}
		pls[i] = inventory.PromoLine{ItemID: it.ID, Qty: l.Qty.Mul(one.Factor), Gross: dec.Money(l.Qty.Mul(price))}
		some = true
	}
	if !some {
		return in.Lines, nil, nil
	}
	quote, err := inventory.QuoteSchemes(ctx, tx, env.companyID, in.CustomerID, at, pls)
	if err != nil {
		return nil, nil, err
	}
	out := append([]SaleLine(nil), in.Lines...)
	var uses []schemeUse
	for i, q := range quote {
		switch {
		case q.Discount.IsPositive():
			out[i].Discount, out[i].scheme = q.Discount, true
			uses = append(uses, schemeUse{line: i, src: i, promotionID: q.PromotionID, itemID: pls[i].ItemID, qty: pls[i].Qty, discount: q.Discount, free: dec.Zero})
		case q.FreeQty.IsPositive():
			it := items[pls[i].ItemID]
			out = append(out, SaleLine{ItemID: it.ID, Qty: q.FreeQty, UomID: it.BaseUomID, IsFree: true, scheme: true, Note: q.Name})
			uses = append(uses, schemeUse{line: len(out) - 1, src: i, promotionID: q.PromotionID, itemID: it.ID, qty: pls[i].Qty, discount: dec.Zero, free: q.FreeQty})
		}
	}
	return out, uses, nil
}

// SchemeQuoteLine is a line the sale screen asks about.
type SchemeQuoteLine struct {
	ItemID    uuid.UUID    `json:"item_id"`
	Qty       dec.Decimal  `json:"qty"`
	UomID     uuid.UUID    `json:"uom_id"`
	UnitPrice *dec.Decimal `json:"unit_price"`
}

// SchemeQuoteInput asks what the customer's schemes give a sale.
type SchemeQuoteInput struct {
	CompanyID  uuid.UUID         `json:"-"`
	CustomerID uuid.UUID         `json:"customer_id"`
	Date       string            `json:"date"`
	Lines      []SchemeQuoteLine `json:"lines"`
}

// SchemeQuote is what the schemes give each line (in the order asked) and the discount in all.
type SchemeQuote struct {
	Lines    []inventory.SchemeLine `json:"lines"`
	Discount dec.Decimal            `json:"discount_total"`
}

// QuoteSchemes answers what a sale with apply_schemes would give, without posting anything.
func (s *Service) QuoteSchemes(ctx context.Context, in SchemeQuoteInput) (SchemeQuote, error) {
	in.CompanyID = s.company(ctx, in.CompanyID)
	out := SchemeQuote{Lines: make([]inventory.SchemeLine, len(in.Lines)), Discount: dec.Zero}
	if len(in.Lines) > 500 {
		return out, apperr.Validation("too_many_lines", "a sale has at most 500 lines")
	}
	date := docDate(time.Time{})
	if in.Date != "" {
		d, err := parseDate(in.Date)
		if err != nil {
			return out, err
		}
		date = d
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		sale := SaleInput{CompanyID: in.CompanyID, CustomerID: in.CustomerID}
		var itemIDs []uuid.UUID
		for _, l := range in.Lines {
			sale.Lines = append(sale.Lines, SaleLine{ItemID: l.ItemID, Qty: l.Qty, UomID: l.UomID, UnitPrice: l.UnitPrice})
			itemIDs = append(itemIDs, l.ItemID)
		}
		items, err := inventory.GetItems(ctx, tx, itemIDs)
		if err != nil {
			return err
		}
		for id, it := range items {
			if it.CompanyID != in.CompanyID {
				delete(items, id)
			}
		}
		env := saleEnv{companyID: in.CompanyID, date: date}
		if in.CustomerID != uuid.Nil {
			c, err := loadCustomer(ctx, tx, in.CompanyID, in.CustomerID)
			if err != nil {
				return err
			}
			env.priceListID = c.PriceListID
		}
		_, uses, err := applySchemes(ctx, tx, sale, items, env, time.Now())
		if err != nil {
			return err
		}
		for _, u := range uses {
			var name string
			if err := tx.QueryRow(ctx, `SELECT name FROM inventory.promotions WHERE id = $1`, u.promotionID).Scan(&name); err != nil {
				return err
			}
			out.Lines[u.src] = inventory.SchemeLine{PromotionID: u.promotionID, Name: name, Discount: u.discount, FreeQty: u.free}
			out.Discount = out.Discount.Add(u.discount)
		}
		return nil
	})
	return out, err
}

// recordSchemes keeps what every scheme gave, for the schemes report.
func recordSchemes(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, in SaleInput, invoiceID uuid.UUID, date time.Time, uses []schemeUse) error {
	for _, u := range uses {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sales.scheme_uses (id, tenant_id, company_id, promotion_id, invoice_id, doc_date, customer_id, line_no, item_id, qty, discount, free_qty)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			ids.New(), tenant, in.CompanyID, u.promotionID, invoiceID, date, nullUUID(in.CustomerID), u.line+1, u.itemID, u.qty, u.discount, u.free); err != nil {
			return err
		}
	}
	return nil
}

// ---- salesperson targets ----

// Target is a salesperson's sales target for a month and what was sold: the invoices' sales after
// discounts and before tax, less sales returns.
type Target struct {
	SalespersonID   uuid.UUID   `json:"salesperson_id"`
	SalespersonName string      `json:"salesperson_name"`
	Month           string      `json:"month"`
	Target          dec.Decimal `json:"target"`
	Achieved        dec.Decimal `json:"achieved"`
	Percent         dec.Decimal `json:"percent"`
}

// TargetInput sets a target ("2027-01" and an amount; zero removes it).
type TargetInput struct {
	CompanyID     uuid.UUID   `json:"-"`
	SalespersonID uuid.UUID   `json:"salesperson_id"`
	Month         string      `json:"month"`
	Amount        dec.Decimal `json:"amount"`
}

func parseMonth(m string) (time.Time, error) {
	t, err := time.Parse("2006-01", strings.TrimSpace(m))
	if err != nil {
		return t, apperr.Validation("bad_month", "month must look like 2027-01")
	}
	return t, nil
}

// TargetsSQL lists the targets of a month ($1 company, $2 first day) with what each salesperson sold.
var TargetsSQL = `
	SELECT t.salesperson_id, ` + SalespersonNameSQL("t.salesperson_id") + `, t.amount,
	       coalesce((SELECT sum(i.subtotal - i.discount_total) FROM sales.invoices i
	                 WHERE i.company_id = t.company_id AND i.salesperson_id = t.salesperson_id AND i.status = 'posted'
	                   AND i.doc_date >= t.month AND i.doc_date < t.month + interval '1 month'), 0)
	     - coalesce((SELECT sum(r.total - r.tax_total)
	                 FROM sales.sales_returns r JOIN sales.invoices i ON i.id = r.invoice_id
	                 WHERE r.company_id = t.company_id AND i.salesperson_id = t.salesperson_id AND r.status = 'posted'
	                   AND r.doc_date >= t.month AND r.doc_date < t.month + interval '1 month'), 0)
	FROM sales.targets t WHERE t.company_id = $1 AND t.month = $2
	ORDER BY 2, 1`

// ListTargets lists a month's targets.
func (s *Service) ListTargets(ctx context.Context, companyID uuid.UUID, month string) ([]Target, error) {
	companyID = s.company(ctx, companyID)
	m, err := parseMonth(month)
	if err != nil {
		return nil, err
	}
	out := []Target{}
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		out, err = TargetsTx(ctx, tx, companyID, m)
		return err
	})
	return out, err
}

// TargetsTx reads a month's targets with what was achieved.
func TargetsTx(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, month time.Time) ([]Target, error) {
	out := []Target{}
	rows, err := tx.Query(ctx, TargetsSQL, companyID, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		t := Target{Month: month.Format("2006-01")}
		if err := rows.Scan(&t.SalespersonID, &t.SalespersonName, &t.Target, &t.Achieved); err != nil {
			return nil, err
		}
		t.Achieved = dec.Money(t.Achieved)
		t.Percent = dec.Zero
		if t.Target.IsPositive() {
			t.Percent = dec.Div(t.Achieved.Mul(dec.I(100)), t.Target).Round(2)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetTarget sets (or with zero removes) a salesperson's target for a month.
func (s *Service) SetTarget(ctx context.Context, in TargetInput) ([]Target, error) {
	in.CompanyID = s.company(ctx, in.CompanyID)
	m, err := parseMonth(in.Month)
	if err != nil {
		return nil, err
	}
	if in.SalespersonID == uuid.Nil {
		return nil, apperr.Validation("salesperson_required", "choose the salesperson")
	}
	if in.Amount.IsNegative() {
		return nil, apperr.Validation("bad_amount", "a target cannot be negative")
	}
	var out []Target
	err = tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		tid, err := tenantID(ctx)
		if err != nil {
			return err
		}
		if in.Amount.IsZero() {
			_, err = tx.Exec(ctx, `DELETE FROM sales.targets WHERE company_id = $1 AND salesperson_id = $2 AND month = $3`, in.CompanyID, in.SalespersonID, m)
		} else {
			_, err = tx.Exec(ctx, `
				INSERT INTO sales.targets (id, tenant_id, company_id, salesperson_id, month, amount, updated_by) VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (tenant_id, company_id, salesperson_id, month) DO UPDATE SET amount = EXCLUDED.amount, updated_at = now(), updated_by = EXCLUDED.updated_by`,
				ids.New(), tid, in.CompanyID, in.SalespersonID, m, dec.Money(in.Amount), userID(ctx))
		}
		if err != nil {
			return err
		}
		out, err = TargetsTx(ctx, tx, in.CompanyID, m)
		return err
	})
	return out, err
}
