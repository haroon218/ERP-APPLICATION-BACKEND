package reports

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/shared/dec"
)

// Restaurant reports (R6, ADR-0043): sales by order type and by table, menu choice sales, dishes taken back
// after they went to the kitchen, kitchen times by station, deliveries by rider, coupons and food cost by
// category. Each is small (a row per order type, table, station…) and comes whole as one page. Filters are the
// POS ones: business dates and register; the caller's warehouses limit the registers.

// restaurantRows runs a report query with the POS arguments ($1 company, $2 from, $3 to, $4 register or NULL,
// $5 the caller's warehouses or NULL) and scans each row.
func restaurantRows[T any](ctx context.Context, s *Service, f POSFilter, sql string, scan func(pgx.CollectableRow) (T, error)) ([]T, error) {
	args, _, err := s.posArgs(ctx, f)
	if err != nil {
		return nil, err
	}
	var out []T
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, scan)
		return err
	})
	if out == nil {
		out = []T{}
	}
	return out, err
}

func share(part, total dec.Decimal) dec.Decimal {
	if total.IsZero() {
		return dec.Zero
	}
	return part.Mul(dec.I(100)).Div(total).Round(2)
}

// ---- sales by order type ----

// OrderTypeRow is one way of serving: dine-in, takeaway, delivery (or none, for shop sales).
type OrderTypeRow struct {
	OrderType  string      `json:"order_type"`
	Receipts   int64       `json:"receipts"`
	Covers     int64       `json:"covers"`
	Revenue    dec.Decimal `json:"revenue"`
	PerReceipt dec.Decimal `json:"per_receipt"`
	SharePct   dec.Decimal `json:"share_pct"`
}

// RestaurantTotals are the totals of a restaurant report.
type RestaurantTotals struct {
	Receipts int64       `json:"receipts"`
	Revenue  dec.Decimal `json:"revenue"`
}

// Revenue is the receipt before tax: its lines after discounts (service and delivery charges included).
const orderTypeSQL = `
	SELECT coalesce(i.order_type, 'none'), count(*), coalesce(sum(i.covers), 0), coalesce(sum(i.total - i.tax_total), 0)
	` + posReceipts + ` AND i.status = 'posted'
	GROUP BY 1 ORDER BY 4 DESC, 1`

func (s *Service) SalesByOrderType(ctx context.Context, f POSFilter) ([]OrderTypeRow, RestaurantTotals, error) {
	rows, err := restaurantRows(ctx, s, f, orderTypeSQL, func(r pgx.CollectableRow) (OrderTypeRow, error) {
		var x OrderTypeRow
		err := r.Scan(&x.OrderType, &x.Receipts, &x.Covers, &x.Revenue)
		return x, err
	})
	t := RestaurantTotals{Revenue: dec.Zero}
	for _, x := range rows {
		t.Receipts += x.Receipts
		t.Revenue = t.Revenue.Add(x.Revenue)
	}
	for i := range rows {
		rows[i].PerReceipt = dec.Money(dec.Div(rows[i].Revenue, dec.I(rows[i].Receipts)))
		rows[i].SharePct = share(rows[i].Revenue, t.Revenue)
	}
	return rows, t, err
}

// ---- sales by table ----

// TableSalesRow is one table's bills.
type TableSalesRow struct {
	Table      string      `json:"table"`
	Area       string      `json:"area"`
	Receipts   int64       `json:"receipts"`
	Covers     int64       `json:"covers"`
	Revenue    dec.Decimal `json:"revenue"`
	PerCover   dec.Decimal `json:"per_cover"`
	PerReceipt dec.Decimal `json:"per_receipt"`
}

const tableSalesSQL = `
	SELECT tb.code, coalesce(tb.area, ''), count(*), coalesce(sum(i.covers), 0), coalesce(sum(i.total - i.tax_total), 0)
	` + posReceipts + ` AND i.status = 'posted' AND i.table_id IS NOT NULL
	GROUP BY tb.id, tb.code, tb.area ORDER BY 5 DESC, 1`

func (s *Service) SalesByTable(ctx context.Context, f POSFilter) ([]TableSalesRow, RestaurantTotals, error) {
	sql := tableSalesSQL
	// pos.tables joins after the receipt's register.
	sql = replaceOnce(sql, "JOIN pos.terminals t ON t.id = r.terminal_id", "JOIN pos.terminals t ON t.id = r.terminal_id\n\tJOIN pos.tables tb ON tb.id = i.table_id")
	rows, err := restaurantRows(ctx, s, f, sql, func(r pgx.CollectableRow) (TableSalesRow, error) {
		var x TableSalesRow
		err := r.Scan(&x.Table, &x.Area, &x.Receipts, &x.Covers, &x.Revenue)
		return x, err
	})
	t := RestaurantTotals{Revenue: dec.Zero}
	for i, x := range rows {
		t.Receipts += x.Receipts
		t.Revenue = t.Revenue.Add(x.Revenue)
		rows[i].PerReceipt = dec.Money(dec.Div(x.Revenue, dec.I(x.Receipts)))
		rows[i].PerCover = dec.Zero
		if x.Covers > 0 {
			rows[i].PerCover = dec.Money(dec.Div(x.Revenue, dec.I(x.Covers)))
		}
	}
	return rows, t, err
}

// ---- menu choice sales ----

// ModifierSalesRow is one menu choice sold as its own line (a size, a topping, an add-on with a stock item).
type ModifierSalesRow struct {
	Group   string      `json:"group"`
	Option  string      `json:"option"`
	Qty     dec.Decimal `json:"qty"`
	Lines   int64       `json:"lines"`
	Revenue dec.Decimal `json:"revenue"`
	Cost    dec.Decimal `json:"cost"`
}

const modifierSalesSQL = `
	SELECT g.name, o.name, sum(l.qty), count(*), sum(l.line_total), sum(l.cost_total)
	` + posReceipts + ` AND i.status = 'posted'
	GROUP BY g.id, g.name, o.id, o.name ORDER BY 3 DESC, 1, 2`

func (s *Service) ModifierSales(ctx context.Context, f POSFilter) ([]ModifierSalesRow, RestaurantTotals, error) {
	sql := replaceOnce(modifierSalesSQL, "JOIN pos.terminals t ON t.id = r.terminal_id", `JOIN pos.terminals t ON t.id = r.terminal_id
	JOIN sales.invoice_lines l ON l.invoice_id = i.id AND l.doc_date = i.doc_date AND l.modifier_option_id IS NOT NULL
	JOIN inventory.modifier_options o ON o.id = l.modifier_option_id
	JOIN inventory.modifier_groups g ON g.id = o.group_id`)
	rows, err := restaurantRows(ctx, s, f, sql, func(r pgx.CollectableRow) (ModifierSalesRow, error) {
		var x ModifierSalesRow
		err := r.Scan(&x.Group, &x.Option, &x.Qty, &x.Lines, &x.Revenue, &x.Cost)
		return x, err
	})
	t := RestaurantTotals{Revenue: dec.Zero}
	for _, x := range rows {
		t.Receipts += x.Lines
		t.Revenue = t.Revenue.Add(x.Revenue)
	}
	return rows, t, err
}

// ---- dishes taken back after they went to the kitchen ----

// KitchenVoidRow is one take-back from pos.kitchen_voids.
type KitchenVoidRow struct {
	At         time.Time   `json:"at"`
	Ticket     int         `json:"ticket"`
	Station    string      `json:"station"`
	Dish       string      `json:"dish"`
	Qty        dec.Decimal `json:"qty"`
	Stage      string      `json:"stage"`
	Reason     string      `json:"reason"`
	By         string      `json:"by"`
	ApprovedBy string      `json:"approved_by"`
}

// kitchenScope limits kitchen tickets k (joined to pos.terminals t) to the POS arguments, by business date.
const kitchenScope = `
	JOIN pos.terminals t ON t.id = k.terminal_id
	WHERE k.company_id = $1 AND k.business_date >= $2 AND k.business_date <= $3
	  AND ($4::uuid IS NULL OR k.terminal_id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5))`

const kitchenVoidsSQL = `
	SELECT v.created_at, k.ticket_no, coalesce(st.name, ''), kl.name, v.qty, v.status_at_void, v.reason,
	       coalesce(ub.full_name, ''), coalesce(ua.full_name, '')
	FROM pos.kitchen_voids v
	JOIN pos.kitchen_lines kl ON kl.id = v.line_id
	JOIN pos.kitchen_tickets k ON k.id = kl.ticket_id
	LEFT JOIN pos.kitchen_stations st ON st.id = kl.station_id
	LEFT JOIN core.users ub ON ub.id = v.voided_by
	LEFT JOIN core.users ua ON ua.id = v.approved_by` + kitchenScope + `
	ORDER BY v.created_at, v.id`

func (s *Service) KitchenVoids(ctx context.Context, f POSFilter) ([]KitchenVoidRow, any, error) {
	rows, err := restaurantRows(ctx, s, f, kitchenVoidsSQL, func(r pgx.CollectableRow) (KitchenVoidRow, error) {
		var x KitchenVoidRow
		err := r.Scan(&x.At, &x.Ticket, &x.Station, &x.Dish, &x.Qty, &x.Stage, &x.Reason, &x.By, &x.ApprovedBy)
		return x, err
	})
	qty := dec.Zero
	for _, x := range rows {
		qty = qty.Add(x.Qty)
	}
	return rows, map[string]any{"voids": len(rows), "qty": qty}, err
}

// ---- kitchen times ----

// KitchenTimeRow is one station's speed: minutes from the ticket to started, to ready and to served.
type KitchenTimeRow struct {
	Station      string       `json:"station"`
	Dishes       int64        `json:"dishes"`
	ToStart      *dec.Decimal `json:"to_start"`
	ToReady      *dec.Decimal `json:"to_ready"`
	ToServe      *dec.Decimal `json:"to_serve"`
	SlowestReady *dec.Decimal `json:"slowest_ready"`
	LateOver15   int64        `json:"late_over_15"`
}

const kitchenTimesSQL = `
	SELECT coalesce(st.name, 'Kitchen'), count(*),
	       round(avg(extract(epoch FROM kl.started_at - kl.created_at) / 60)::numeric, 1),
	       round(avg(extract(epoch FROM kl.ready_at - kl.created_at) / 60)::numeric, 1),
	       round(avg(extract(epoch FROM kl.served_at - kl.created_at) / 60)::numeric, 1),
	       round(max(extract(epoch FROM kl.ready_at - kl.created_at) / 60)::numeric, 1),
	       count(*) FILTER (WHERE kl.ready_at - kl.created_at > interval '15 minutes')
	FROM pos.kitchen_lines kl
	JOIN pos.kitchen_tickets k ON k.id = kl.ticket_id
	LEFT JOIN pos.kitchen_stations st ON st.id = kl.station_id` + kitchenScope + ` AND kl.status <> 'voided'
	GROUP BY st.id, st.name ORDER BY 1`

func (s *Service) KitchenTimes(ctx context.Context, f POSFilter) ([]KitchenTimeRow, any, error) {
	rows, err := restaurantRows(ctx, s, f, kitchenTimesSQL, func(r pgx.CollectableRow) (KitchenTimeRow, error) {
		var x KitchenTimeRow
		err := r.Scan(&x.Station, &x.Dishes, &x.ToStart, &x.ToReady, &x.ToServe, &x.SlowestReady, &x.LateOver15)
		return x, err
	})
	return rows, nil, err
}

// ---- deliveries by rider ----

// RiderRow is one rider's deliveries in the range (by the receipt's business date).
type RiderRow struct {
	Rider      string       `json:"rider"`
	Deliveries int64        `json:"deliveries"`
	Delivered  int64        `json:"delivered"`
	Returned   int64        `json:"returned"`
	OnTheRoad  int64        `json:"on_the_road"`
	Value      dec.Decimal  `json:"value"`
	COD        dec.Decimal  `json:"cod"`
	Settled    dec.Decimal  `json:"settled"`
	Unsettled  dec.Decimal  `json:"unsettled"`
	AvgMinutes *dec.Decimal `json:"avg_minutes"`
}

// Value counts delivered orders; COD is the cash collected at the door on them, settled what was handed in.
const riderSQL = `
	SELECT coalesce(rd.name, 'No rider'), count(*),
	       count(*) FILTER (WHERE dl.status = 'delivered'), count(*) FILTER (WHERE dl.status = 'returned'),
	       count(*) FILTER (WHERE dl.status IN ('preparing', 'out')),
	       coalesce(sum(dl.total) FILTER (WHERE dl.status = 'delivered'), 0),
	       coalesce(sum(dl.cod_amount) FILTER (WHERE dl.status = 'delivered'), 0),
	       coalesce(sum(dl.cod_amount) FILTER (WHERE dl.status = 'delivered' AND dl.settled_at IS NOT NULL), 0),
	       round(avg(extract(epoch FROM dl.delivered_at - dl.out_at) / 60) FILTER (WHERE dl.status = 'delivered')::numeric, 1)
	FROM pos.deliveries dl
	JOIN sales.invoices i ON i.id = dl.invoice_id
	JOIN pos.receipts r ON r.invoice_id = i.id
	JOIN pos.terminals t ON t.id = r.terminal_id
	LEFT JOIN pos.riders rd ON rd.id = dl.rider_id
	WHERE dl.company_id = $1 AND i.doc_date >= $2 AND i.doc_date <= $3
	  AND ($4::uuid IS NULL OR r.terminal_id = $4) AND ($5::uuid[] IS NULL OR t.warehouse_id = ANY($5))
	GROUP BY rd.id, rd.name ORDER BY 1`

func (s *Service) DeliveriesByRider(ctx context.Context, f POSFilter) ([]RiderRow, any, error) {
	rows, err := restaurantRows(ctx, s, f, riderSQL, func(r pgx.CollectableRow) (RiderRow, error) {
		var x RiderRow
		err := r.Scan(&x.Rider, &x.Deliveries, &x.Delivered, &x.Returned, &x.OnTheRoad, &x.Value, &x.COD, &x.Settled, &x.AvgMinutes)
		x.Unsettled = x.COD.Sub(x.Settled)
		return x, err
	})
	return rows, nil, err
}

// ---- coupons ----

// CouponUseRow is one coupon's uses on receipts that stand (voided receipts give their use back).
type CouponUseRow struct {
	Code     string      `json:"code"`
	Name     string      `json:"name"`
	Uses     int64       `json:"uses"`
	Discount dec.Decimal `json:"discount"`
	Sales    dec.Decimal `json:"sales"`
}

const couponUseSQL = `
	SELECT c.code, c.name, count(*), sum(u.discount), sum(i.total - i.tax_total)
	` + posReceipts + ` AND i.status = 'posted'
	GROUP BY c.id, c.code, c.name ORDER BY 3 DESC, 1`

func (s *Service) CouponUses(ctx context.Context, f POSFilter) ([]CouponUseRow, any, error) {
	sql := replaceOnce(couponUseSQL, "JOIN pos.terminals t ON t.id = r.terminal_id", `JOIN pos.terminals t ON t.id = r.terminal_id
	JOIN pos.coupon_uses u ON u.invoice_id = i.id
	JOIN pos.coupons c ON c.id = u.coupon_id`)
	rows, err := restaurantRows(ctx, s, f, sql, func(r pgx.CollectableRow) (CouponUseRow, error) {
		var x CouponUseRow
		err := r.Scan(&x.Code, &x.Name, &x.Uses, &x.Discount, &x.Sales)
		return x, err
	})
	return rows, nil, err
}

// ---- food cost ----

// FoodCostRow is one category's revenue and the cost of what it used (stock issued at sale, recipes included).
type FoodCostRow struct {
	Category    string      `json:"category"`
	Qty         dec.Decimal `json:"qty"`
	Revenue     dec.Decimal `json:"revenue"`
	Cost        dec.Decimal `json:"cost"`
	FoodCostPct dec.Decimal `json:"food_cost_pct"`
	Profit      dec.Decimal `json:"profit"`
}

// Service lines (service and delivery charges, the deal itself) are not food and are left out; a dish sold in a
// deal counts its share of the deal's price.
const foodCostSQL = `
	SELECT coalesce(c.name, 'Uncategorised'), sum(l.qty), sum(l.line_total + coalesce(l.deal_share, 0)), sum(l.cost_total)
	` + posReceipts + ` AND i.status = 'posted' AND it.item_type <> 'service'
	GROUP BY c.id, c.name ORDER BY 3 DESC, 1`

func (s *Service) FoodCost(ctx context.Context, f POSFilter) ([]FoodCostRow, any, error) {
	sql := replaceOnce(foodCostSQL, "JOIN pos.terminals t ON t.id = r.terminal_id", `JOIN pos.terminals t ON t.id = r.terminal_id
	JOIN sales.invoice_lines l ON l.invoice_id = i.id AND l.doc_date = i.doc_date
	JOIN inventory.items it ON it.id = l.item_id
	LEFT JOIN inventory.item_categories c ON c.id = it.category_id`)
	rows, err := restaurantRows(ctx, s, f, sql, func(r pgx.CollectableRow) (FoodCostRow, error) {
		var x FoodCostRow
		err := r.Scan(&x.Category, &x.Qty, &x.Revenue, &x.Cost)
		x.FoodCostPct, x.Profit = share(x.Cost, x.Revenue), x.Revenue.Sub(x.Cost)
		return x, err
	})
	var rev, cost dec.Decimal
	for _, x := range rows {
		rev, cost = rev.Add(x.Revenue), cost.Add(x.Cost)
	}
	return rows, map[string]any{"revenue": rev, "cost": cost, "food_cost_pct": share(cost, rev)}, err
}

func init() {
	pos := func(id, title string, header ...string) listReport {
		return listReport{ID: id, Title: title, Permission: PermPOS, Header: header}
	}
	posRun := func(p Params) (POSFilter, error) { return posFilterFrom(p) }
	wrap(pos("pos.order_types", "Sales by order type", "Order type", "Receipts", "Guests", "Revenue", "Per receipt", "Share %"),
		func(ctx context.Context, s *Service, p Params) ([]OrderTypeRow, any, error) {
			f, err := posRun(p)
			if err != nil {
				return nil, nil, err
			}
			return toAny(s.SalesByOrderType(ctx, f))
		},
		func(x OrderTypeRow) []string {
			return []string{x.OrderType, i64(x.Receipts), i64(x.Covers), ds(x.Revenue), ds(x.PerReceipt), ds(x.SharePct)}
		})
	wrap(pos("pos.tables", "Sales by table", "Table", "Area", "Receipts", "Guests", "Revenue", "Per guest", "Per receipt"),
		func(ctx context.Context, s *Service, p Params) ([]TableSalesRow, any, error) {
			f, err := posRun(p)
			if err != nil {
				return nil, nil, err
			}
			return toAny(s.SalesByTable(ctx, f))
		},
		func(x TableSalesRow) []string {
			return []string{x.Table, x.Area, i64(x.Receipts), i64(x.Covers), ds(x.Revenue), ds(x.PerCover), ds(x.PerReceipt)}
		})
	wrap(pos("pos.modifier_sales", "Menu choice sales", "Choice group", "Choice", "Qty", "Lines", "Revenue", "Cost"),
		func(ctx context.Context, s *Service, p Params) ([]ModifierSalesRow, any, error) {
			f, err := posRun(p)
			if err != nil {
				return nil, nil, err
			}
			return toAny(s.ModifierSales(ctx, f))
		},
		func(x ModifierSalesRow) []string {
			return []string{x.Group, x.Option, ds(x.Qty), i64(x.Lines), ds(x.Revenue), ds(x.Cost)}
		})
	wrap(pos("pos.kitchen_voids", "Dishes taken back after the kitchen", "Time", "Ticket", "Station", "Dish", "Qty", "Kitchen had", "Reason", "By", "Approved by"),
		func(ctx context.Context, s *Service, p Params) ([]KitchenVoidRow, any, error) {
			f, err := posRun(p)
			if err != nil {
				return nil, nil, err
			}
			return s.KitchenVoids(ctx, f)
		},
		func(x KitchenVoidRow) []string {
			return []string{ts(x.At), ii(x.Ticket), x.Station, x.Dish, ds(x.Qty), x.Stage, x.Reason, x.By, x.ApprovedBy}
		})
	wrap(pos("pos.kitchen_times", "Kitchen times", "Station", "Dishes", "Minutes to start", "Minutes to ready", "Minutes to serve", "Slowest to ready", "Ready after 15 min"),
		func(ctx context.Context, s *Service, p Params) ([]KitchenTimeRow, any, error) {
			f, err := posRun(p)
			if err != nil {
				return nil, nil, err
			}
			return s.KitchenTimes(ctx, f)
		},
		func(x KitchenTimeRow) []string {
			return []string{x.Station, i64(x.Dishes), dp(x.ToStart), dp(x.ToReady), dp(x.ToServe), dp(x.SlowestReady), i64(x.LateOver15)}
		})
	wrap(pos("pos.riders", "Deliveries by rider", "Rider", "Deliveries", "Delivered", "Came back", "On the road", "Delivered value", "Cash collected", "Handed in", "Still with rider", "Minutes on the road"),
		func(ctx context.Context, s *Service, p Params) ([]RiderRow, any, error) {
			f, err := posRun(p)
			if err != nil {
				return nil, nil, err
			}
			return s.DeliveriesByRider(ctx, f)
		},
		func(x RiderRow) []string {
			return []string{x.Rider, i64(x.Deliveries), i64(x.Delivered), i64(x.Returned), i64(x.OnTheRoad), ds(x.Value), ds(x.COD), ds(x.Settled), ds(x.Unsettled), dp(x.AvgMinutes)}
		})
	wrap(pos("pos.coupons", "Coupons used", "Code", "Description", "Uses", "Discount", "Sales"),
		func(ctx context.Context, s *Service, p Params) ([]CouponUseRow, any, error) {
			f, err := posRun(p)
			if err != nil {
				return nil, nil, err
			}
			return s.CouponUses(ctx, f)
		},
		func(x CouponUseRow) []string {
			return []string{x.Code, x.Name, i64(x.Uses), ds(x.Discount), ds(x.Sales)}
		})
	wrap(pos("pos.food_cost", "Food cost by category", "Category", "Qty", "Revenue", "Cost", "Food cost %", "Profit"),
		func(ctx context.Context, s *Service, p Params) ([]FoodCostRow, any, error) {
			f, err := posRun(p)
			if err != nil {
				return nil, nil, err
			}
			return s.FoodCost(ctx, f)
		},
		func(x FoodCostRow) []string {
			return []string{x.Category, ds(x.Qty), ds(x.Revenue), ds(x.Cost), ds(x.FoodCostPct), ds(x.Profit)}
		})
}

func toAny[T any](rows []T, t RestaurantTotals, err error) ([]T, any, error) { return rows, t, err }
