package reports

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
)

// FMCG reports (X10, ADR-0050): van settlement, salesman performance, primary and secondary sales.

// VanStockRow is one item in one route's van over the period. Quantities are in base units and count only
// available stock (goods on the road to the van show once received).
type VanStockRow struct {
	Route    string      `json:"route"`
	Van      string      `json:"van"`
	Code     string      `json:"item_code"`
	Item     string      `json:"item"`
	Opening  dec.Decimal `json:"opening"`
	Loaded   dec.Decimal `json:"loaded"`
	Sold     dec.Decimal `json:"sold"`
	Free     dec.Decimal `json:"free"`
	Returned dec.Decimal `json:"returned"`
	Unloaded dec.Decimal `json:"unloaded"`
	Other    dec.Decimal `json:"other"`
	Closing  dec.Decimal `json:"closing"`
}

// Sold includes the free goods (shown again on their own in free).
const vanStockSQL = `
	WITH vans AS (
		SELECT r.code, r.warehouse_id FROM sales.routes r
		WHERE r.company_id = $1 AND r.warehouse_id IS NOT NULL AND ($4::uuid IS NULL OR r.id = $4))
	SELECT v.code, w.name, it.code, it.name,
	       coalesce(sum(m.qty) FILTER (WHERE m.move_date < $2), 0),
	       coalesce(sum(m.qty) FILTER (WHERE m.move_date >= $2 AND m.move_type = 'transfer_in'), 0),
	       coalesce(-sum(m.qty) FILTER (WHERE m.move_date >= $2 AND m.move_type = 'sale'), 0),
	       coalesce((SELECT sum(il.qty) FROM sales.invoice_lines il JOIN sales.invoices i ON i.id = il.invoice_id
	                 WHERE i.company_id = $1 AND i.warehouse_id = v.warehouse_id AND i.status = 'posted' AND i.doc_date BETWEEN $2 AND $3
	                   AND il.item_id = it.id AND il.is_free), 0),
	       coalesce(sum(m.qty) FILTER (WHERE m.move_date >= $2 AND m.move_type = 'sale_return'), 0),
	       coalesce(-sum(m.qty) FILTER (WHERE m.move_date >= $2 AND m.move_type = 'transfer_out'), 0),
	       coalesce(sum(m.qty) FILTER (WHERE m.move_date >= $2 AND m.move_type NOT IN ('transfer_in', 'transfer_out', 'sale', 'sale_return')), 0),
	       coalesce(sum(m.qty), 0)
	FROM vans v
	JOIN core.warehouses w ON w.id = v.warehouse_id
	JOIN inventory.stock_moves m ON m.company_id = $1 AND m.warehouse_id = v.warehouse_id AND m.state = 'available' AND m.move_date <= $3
	JOIN inventory.items it ON it.id = m.item_id
	GROUP BY v.code, v.warehouse_id, w.name, it.id, it.code, it.name
	ORDER BY v.code, it.code`

// SalesmanRow is one salesperson's work in the period. Sales are after discounts and before tax.
type SalesmanRow struct {
	Salesperson string      `json:"salesperson"`
	Customers   int64       `json:"customers"`
	Productive  int64       `json:"customers_sold"`
	Invoices    int64       `json:"invoices"`
	Lines       int64       `json:"lines"`
	PerInvoice  dec.Decimal `json:"lines_per_invoice"`
	Sales       dec.Decimal `json:"sales"`
	Returns     dec.Decimal `json:"returns"`
	Net         dec.Decimal `json:"net_sales"`
	SchemeCost  dec.Decimal `json:"scheme_cost"`
	Target      dec.Decimal `json:"target"`
	Percent     dec.Decimal `json:"target_percent"`
}

// Salespeople: anyone with an invoice in the period, a target in its first month, or customers.
var salesmanSQL = `
	WITH sp AS (
		SELECT salesperson_id AS id FROM sales.invoices
		WHERE company_id = $1 AND status = 'posted' AND doc_date BETWEEN $2 AND $3 AND salesperson_id IS NOT NULL
		UNION SELECT salesperson_id FROM sales.targets WHERE company_id = $1 AND month = date_trunc('month', $2::date)::date
	)
	SELECT ` + sales.SalespersonNameSQL("sp.id") + `,
	       (SELECT count(*) FROM core.customer_profiles cp WHERE cp.salesperson_id = sp.id),
	       inv.customers, inv.invoices,
	       (SELECT count(*) FROM sales.invoice_lines il JOIN sales.invoices i ON i.id = il.invoice_id
	        WHERE i.company_id = $1 AND i.salesperson_id = sp.id AND i.status = 'posted' AND i.doc_date BETWEEN $2 AND $3 AND NOT il.is_free),
	       inv.sales,
	       coalesce((SELECT sum(r.total - r.tax_total) FROM sales.sales_returns r JOIN sales.invoices i ON i.id = r.invoice_id
	                 WHERE r.company_id = $1 AND i.salesperson_id = sp.id AND r.status = 'posted' AND r.doc_date BETWEEN $2 AND $3), 0),
	       coalesce((SELECT sum(u.discount) FROM sales.scheme_uses u JOIN sales.invoices i ON i.id = u.invoice_id AND i.status = 'posted'
	                 WHERE u.company_id = $1 AND i.salesperson_id = sp.id AND u.doc_date BETWEEN $2 AND $3), 0)
	     + coalesce((SELECT sum(il.cost_total) FROM sales.scheme_uses u JOIN sales.invoices i ON i.id = u.invoice_id AND i.status = 'posted'
	                 JOIN sales.invoice_lines il ON il.invoice_id = u.invoice_id AND il.doc_date = u.doc_date AND il.line_no = u.line_no
	                 WHERE u.company_id = $1 AND i.salesperson_id = sp.id AND u.doc_date BETWEEN $2 AND $3 AND u.free_qty > 0), 0),
	       coalesce((SELECT t.amount FROM sales.targets t WHERE t.company_id = $1 AND t.salesperson_id = sp.id
	                 AND t.month = date_trunc('month', $2::date)::date), 0)
	FROM sp
	CROSS JOIN LATERAL (
		SELECT count(DISTINCT i.customer_id) AS customers, count(*) AS invoices, coalesce(sum(i.subtotal - i.discount_total), 0) AS sales
		FROM sales.invoices i
		WHERE i.company_id = $1 AND i.salesperson_id = sp.id AND i.status = 'posted' AND i.doc_date BETWEEN $2 AND $3) inv
	ORDER BY 1`

// PrimarySecondaryRow is one item: what came in from the principal (primary: purchases less purchase returns, at
// cost) and what went out to the trade (secondary: sales less sales returns, at the selling price).
type PrimarySecondaryRow struct {
	Code           string      `json:"item_code"`
	Item           string      `json:"item"`
	PrimaryQty     dec.Decimal `json:"primary_qty"`
	PrimaryValue   dec.Decimal `json:"primary_value"`
	SecondaryQty   dec.Decimal `json:"secondary_qty"`
	SecondaryValue dec.Decimal `json:"secondary_value"`
	Stock          dec.Decimal `json:"stock"`
}

const primarySecondarySQL = `
	SELECT it.code, it.name,
	       coalesce(sum(m.qty) FILTER (WHERE m.move_date >= $2 AND m.move_type IN ('purchase', 'purchase_return')), 0),
	       coalesce(sum(m.value) FILTER (WHERE m.move_date >= $2 AND m.move_type IN ('purchase', 'purchase_return')), 0),
	       coalesce(-sum(m.qty) FILTER (WHERE m.move_date >= $2 AND m.move_type IN ('sale', 'sale_return')), 0),
	       coalesce((SELECT sum(l.line_total - l.returned_amount) FROM sales.invoice_lines l JOIN sales.invoices i ON i.id = l.invoice_id
	                 WHERE i.company_id = $1 AND i.status = 'posted' AND i.doc_date BETWEEN $2 AND $3 AND l.item_id = it.id), 0),
	       coalesce(sum(m.qty) FILTER (WHERE m.state = 'available' OR m.state = 'in_transit'), 0)
	FROM inventory.items it
	JOIN inventory.stock_moves m ON m.company_id = $1 AND m.item_id = it.id AND m.move_date <= $3
	WHERE it.company_id = $1 AND ($4::uuid IS NULL OR it.id = $4)
	GROUP BY it.id, it.code, it.name
	HAVING sum(abs(m.qty)) FILTER (WHERE m.move_date >= $2) > 0
	ORDER BY it.code`

func init() {
	wrap(listReport{ID: "sales.van_stock", Title: "Van settlement", Permission: PermSales,
		Header: []string{"Route", "Van", "Item code", "Item", "Opening", "Loaded", "Sold", "Of which free", "Returned", "Unloaded", "Other", "Closing"}},
		func(ctx context.Context, s *Service, p Params) ([]VanStockRow, any, error) {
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
			out := []VanStockRow{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, vanStockSQL, co, rg.From, rg.To, nullUUID(routeID))
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (VanStockRow, error) {
					var x VanStockRow
					err := r.Scan(&x.Route, &x.Van, &x.Code, &x.Item, &x.Opening, &x.Loaded, &x.Sold, &x.Free, &x.Returned, &x.Unloaded, &x.Other, &x.Closing)
					return x, err
				})
				return err
			})
			var loaded, sold, closing dec.Decimal
			for _, x := range out {
				loaded, sold, closing = loaded.Add(x.Loaded), sold.Add(x.Sold), closing.Add(x.Closing)
			}
			return out, map[string]any{"loaded": loaded, "sold": sold, "closing": closing}, err
		},
		func(x VanStockRow) []string {
			return []string{x.Route, x.Van, x.Code, x.Item, ds(x.Opening), ds(x.Loaded), ds(x.Sold), ds(x.Free), ds(x.Returned), ds(x.Unloaded), ds(x.Other), ds(x.Closing)}
		})

	wrap(listReport{ID: "sales.salesman_performance", Title: "Salesman performance", Permission: PermSales,
		Header: []string{"Salesperson", "Customers", "Customers sold to", "Invoices", "Lines", "Lines per invoice", "Sales", "Returns", "Net sales", "Scheme cost", "Target", "Target %"}},
		func(ctx context.Context, s *Service, p Params) ([]SalesmanRow, any, error) {
			rg, err := p.rangeOf()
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
			out := []SalesmanRow{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, salesmanSQL, co, rg.From, rg.To)
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (SalesmanRow, error) {
					var x SalesmanRow
					err := r.Scan(&x.Salesperson, &x.Customers, &x.Productive, &x.Invoices, &x.Lines, &x.Sales, &x.Returns, &x.SchemeCost, &x.Target)
					return x, err
				})
				return err
			})
			var net dec.Decimal
			for i := range out {
				x := &out[i]
				x.Sales, x.Returns, x.SchemeCost = dec.Money(x.Sales), dec.Money(x.Returns), dec.Money(x.SchemeCost)
				x.Net = x.Sales.Sub(x.Returns)
				x.PerInvoice, x.Percent = dec.Zero, dec.Zero
				if x.Invoices > 0 {
					x.PerInvoice = dec.Div(dec.I(x.Lines), dec.I(x.Invoices)).Round(2)
				}
				if x.Target.IsPositive() {
					x.Percent = dec.Div(x.Net.Mul(dec.I(100)), x.Target).Round(2)
				}
				net = net.Add(x.Net)
			}
			return out, map[string]any{"net_sales": net}, err
		},
		func(x SalesmanRow) []string {
			return []string{x.Salesperson, i64(x.Customers), i64(x.Productive), i64(x.Invoices), i64(x.Lines), ds(x.PerInvoice), ds(x.Sales), ds(x.Returns), ds(x.Net), ds(x.SchemeCost), ds(x.Target), ds(x.Percent)}
		})

	wrap(listReport{ID: "sales.primary_secondary", Title: "Primary and secondary sales", Permission: PermSales,
		Header: []string{"Item code", "Item", "Primary qty", "Primary value", "Secondary qty", "Secondary value", "Stock"}},
		func(ctx context.Context, s *Service, p Params) ([]PrimarySecondaryRow, any, error) {
			rg, err := p.rangeOf()
			if err != nil {
				return nil, nil, err
			}
			itemID, err := p.uuid("item_id")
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
			out := []PrimarySecondaryRow{}
			err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, primarySecondarySQL, co, rg.From, rg.To, nullUUID(itemID))
				if err != nil {
					return err
				}
				out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (PrimarySecondaryRow, error) {
					var x PrimarySecondaryRow
					err := r.Scan(&x.Code, &x.Item, &x.PrimaryQty, &x.PrimaryValue, &x.SecondaryQty, &x.SecondaryValue, &x.Stock)
					return x, err
				})
				return err
			})
			var pv, sv dec.Decimal
			for _, x := range out {
				pv, sv = pv.Add(x.PrimaryValue), sv.Add(x.SecondaryValue)
			}
			return out, map[string]any{"primary_value": pv, "secondary_value": sv}, err
		},
		func(x PrimarySecondaryRow) []string {
			return []string{x.Code, x.Item, ds(x.PrimaryQty), ds(x.PrimaryValue), ds(x.SecondaryQty), ds(x.SecondaryValue), ds(x.Stock)}
		})
}
