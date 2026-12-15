package reports

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
)

// Wholesale reports (X2, ADR-0049): sales by route (van sales), salesperson targets and trade schemes.

// RouteSalesRow is one route's sales in the period.
type RouteSalesRow struct {
	Code        string      `json:"code"`
	Route       string      `json:"route"`
	Salesperson string      `json:"salesperson"`
	Van         string      `json:"van"`
	OnRoute     int64       `json:"customers_on_route"`
	Visited     int64       `json:"customers_sold"`
	Invoices    int64       `json:"invoices"`
	Sales       dec.Decimal `json:"sales"`
	Cash        dec.Decimal `json:"cash"`
	Credit      dec.Decimal `json:"credit"`
}

var routeSalesSQL = `
	SELECT r.code, r.name, ` + sales.SalespersonNameSQL("r.salesperson_id") + `, coalesce(w.name, ''),
	       (SELECT count(*) FROM sales.route_customers rc WHERE rc.route_id = r.id),
	       count(DISTINCT i.customer_id), count(i.id), coalesce(sum(i.total), 0), coalesce(sum(i.paid_amount), 0), coalesce(sum(i.credit_amount), 0)
	FROM sales.routes r
	LEFT JOIN core.warehouses w ON w.id = r.warehouse_id
	LEFT JOIN sales.invoices i ON i.route_id = r.id AND i.company_id = r.company_id AND i.status = 'posted' AND i.doc_date BETWEEN $2 AND $3
	WHERE r.company_id = $1 AND ($4::uuid IS NULL OR r.id = $4)
	GROUP BY r.id, r.code, r.name, r.salesperson_id, w.name
	ORDER BY r.code`

// SchemeRow is what one trade scheme gave in the period.
type SchemeRow struct {
	Scheme    string      `json:"scheme"`
	Kind      string      `json:"kind"`
	Invoices  int64       `json:"invoices"`
	Customers int64       `json:"customers"`
	Qty       dec.Decimal `json:"qty"`
	Discount  dec.Decimal `json:"discount"`
	FreeQty   dec.Decimal `json:"free_qty"`
	FreeCost  dec.Decimal `json:"free_cost"`
}

const schemesSQL = `
	SELECT p.name, p.kind, count(DISTINCT u.invoice_id), count(DISTINCT u.customer_id), sum(u.qty), sum(u.discount), sum(u.free_qty),
	       coalesce(sum(il.cost_total), 0)
	FROM sales.scheme_uses u
	JOIN inventory.promotions p ON p.id = u.promotion_id
	JOIN sales.invoices i ON i.id = u.invoice_id AND i.doc_date = u.doc_date AND i.status = 'posted'
	LEFT JOIN sales.invoice_lines il ON il.invoice_id = u.invoice_id AND il.doc_date = u.doc_date AND il.line_no = u.line_no AND u.free_qty > 0
	WHERE u.company_id = $1 AND u.doc_date BETWEEN $2 AND $3
	GROUP BY p.id, p.name, p.kind
	ORDER BY p.name`

func init() {
	wrap(listReport{ID: "sales.route_sales", Title: "Sales by route", Permission: PermSales,
		Header: []string{"Code", "Route", "Salesperson", "Van", "Customers on route", "Customers sold to", "Invoices", "Sales", "Cash", "Credit"}},
		func(ctx context.Context, s *Service, p Params) ([]RouteSalesRow, any, error) {
			rg, err := p.rangeOf()
			if err != nil {
				return nil, nil, err
			}
			routeID, err := p.uuid("route_id")
			if err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			if rg, err = defaultRange(rg); err != nil {
				return nil, nil, err
			}
			out := []RouteSalesRow{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, routeSalesSQL, co, rg.From, rg.To, nullUUID(routeID))
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (RouteSalesRow, error) {
					var x RouteSalesRow
					err := r.Scan(&x.Code, &x.Route, &x.Salesperson, &x.Van, &x.OnRoute, &x.Visited, &x.Invoices, &x.Sales, &x.Cash, &x.Credit)
					return x, err
				})
				return err
			})
			tot := map[string]any{}
			var sum, cash, credit dec.Decimal
			var n int64
			for _, x := range out {
				sum, cash, credit, n = sum.Add(x.Sales), cash.Add(x.Cash), credit.Add(x.Credit), n+x.Invoices
			}
			tot["sales"], tot["cash"], tot["credit"], tot["invoices"] = sum, cash, credit, n
			return out, tot, err
		},
		func(x RouteSalesRow) []string {
			return []string{x.Code, x.Route, x.Salesperson, x.Van, i64(x.OnRoute), i64(x.Visited), i64(x.Invoices), ds(x.Sales), ds(x.Cash), ds(x.Credit)}
		})

	wrap(listReport{ID: "sales.targets", Title: "Salesperson targets", Permission: PermSales,
		Header: []string{"Salesperson", "Month", "Target", "Achieved", "%"}},
		func(ctx context.Context, s *Service, p Params) ([]sales.Target, any, error) {
			rg, err := p.rangeOf()
			if err != nil {
				return nil, nil, err
			}
			if rg, err = defaultRange(rg); err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			month := time.Date(rg.From.Year(), rg.From.Month(), 1, 0, 0, 0, 0, time.UTC)
			var out []sales.Target
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				out, err = sales.TargetsTx(ctx, tx, co, month)
				return err
			})
			var target, achieved dec.Decimal
			for _, x := range out {
				target, achieved = target.Add(x.Target), achieved.Add(x.Achieved)
			}
			return out, map[string]any{"target": target, "achieved": achieved}, err
		},
		func(x sales.Target) []string {
			return []string{x.SalespersonName, x.Month, ds(x.Target), ds(x.Achieved), ds(x.Percent)}
		})

	wrap(listReport{ID: "sales.schemes", Title: "Trade schemes", Permission: PermSales,
		Header: []string{"Scheme", "Kind", "Invoices", "Customers", "Qty bought", "Discount", "Free qty", "Free goods cost"}},
		func(ctx context.Context, s *Service, p Params) ([]SchemeRow, any, error) {
			rg, err := p.rangeOf()
			if err != nil {
				return nil, nil, err
			}
			if rg, err = defaultRange(rg); err != nil {
				return nil, nil, err
			}
			co, err := company(ctx, uuid.Nil)
			if err != nil {
				return nil, nil, err
			}
			out := []SchemeRow{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, schemesSQL, co, rg.From, rg.To)
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (SchemeRow, error) {
					var x SchemeRow
					err := r.Scan(&x.Scheme, &x.Kind, &x.Invoices, &x.Customers, &x.Qty, &x.Discount, &x.FreeQty, &x.FreeCost)
					return x, err
				})
				return err
			})
			var disc, cost dec.Decimal
			for _, x := range out {
				disc, cost = disc.Add(x.Discount), cost.Add(x.FreeCost)
			}
			return out, map[string]any{"discount": disc, "free_cost": cost}, err
		},
		func(x SchemeRow) []string {
			return []string{x.Scheme, x.Kind, i64(x.Invoices), i64(x.Customers), ds(x.Qty), ds(x.Discount), ds(x.FreeQty), ds(x.FreeCost)}
		})
}
