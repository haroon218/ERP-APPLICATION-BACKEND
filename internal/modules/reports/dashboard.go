package reports

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
)

// OwnerDashboard is the owner's one-screen month view (docs/23 Scenario 9). Field names match
// web/src/app/features/dashboard/dashboard.page.ts. Money is a decimal string.
type OwnerDashboard struct {
	From          string       `json:"from"`
	To            string       `json:"to"`
	Purchases     dec.Decimal  `json:"purchases"`     // posted vendor bills less purchase returns
	Sales         dec.Decimal  `json:"sales"`         // net: revenue less returns and discounts (GL)
	COGS          dec.Decimal  `json:"cogs"`          // cost of goods sold, net of returns (GL)
	GrossProfit   dec.Decimal  `json:"gross_profit"`  // sales − cogs
	OtherIncome   dec.Decimal  `json:"other_income"`  // late fees, inventory gains
	Expenses      dec.Decimal  `json:"expenses"`      // every other expense incl. inventory losses
	NetProfit     dec.Decimal  `json:"net_profit"`    // gross profit + other income − expenses
	CashInHand    dec.Decimal  `json:"cash_in_hand"`  // as of To
	BankBalance   dec.Decimal  `json:"bank_balance"`  // as of To
	Receivable    dec.Decimal  `json:"receivable"`    // AR as of To
	Payable       dec.Decimal  `json:"payable"`       // AP as of To
	StockValue    dec.Decimal  `json:"stock_value"`   // Inventory accounts as of To
	OverdueCount  int          `json:"overdue_count"` // customers with an overdue bill on To
	OverdueAmount dec.Decimal  `json:"overdue_amount"`
	LowStockCount int          `json:"low_stock_count"`
	Overdue       []Overdue    `json:"overdue"`
	TopProfit     []ItemProfit `json:"top_profit"`
	LossMaking    []ItemProfit `json:"loss_making"`
	Alerts        []Alert      `json:"alerts"`
}

// Overdue is a customer with open bills past their due date.
type Overdue struct {
	PartyID     uuid.UUID   `json:"party_id"`
	Name        string      `json:"name"`
	Phone       string      `json:"phone,omitempty"`
	Amount      dec.Decimal `json:"amount"`
	DaysOverdue int         `json:"days_overdue"`
}

// ItemProfit is an item's profit in the period, net of returns.
type ItemProfit struct {
	ItemID  uuid.UUID   `json:"item_id"`
	Name    string      `json:"name"`
	Qty     dec.Decimal `json:"qty"`
	Revenue dec.Decimal `json:"revenue"`
	Profit  dec.Decimal `json:"profit"`
}

// Alert is something the owner should look at.
type Alert struct {
	Kind    string `json:"kind"` // low_stock, expiry, overdue
	Message string `json:"message"`
	Route   string `json:"route,omitempty"`
}

const (
	dashboardTopN       = 5
	dashboardAlertItems = 5
	expiryAlertDays     = 30
)

// overdueMessage says how many customers are late and with how much.
func overdueMessage(n int, amount dec.Decimal) string {
	if n == 1 {
		return "1 customer is overdue, " + groupMoney(amount)
	}
	return fmt.Sprintf("%d customers are overdue, %s in total", n, groupMoney(amount))
}

func moreLowStock(n int) string {
	if n == 1 {
		return "1 more item is at or below its reorder level"
	}
	return fmt.Sprintf("%d more items are at or below their reorder level", n)
}

// groupMoney writes an amount as the screens do: two decimals and a comma between thousands.
func groupMoney(d dec.Decimal) string {
	s := d.StringFixed(2)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	whole, frac, _ := strings.Cut(s, ".")
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	return sign + whole + "." + frac
}

// Dashboard computes the owner dashboard for [r.From, r.To]. P&L tiles come from the general
// ledger (so they agree with the P&L), balances are as of r.To, profit by product comes from the
// sales module's profit report, and overdue / alerts are evaluated on r.To.
func (s *Service) Dashboard(ctx context.Context, companyID uuid.UUID, r Range) (OwnerDashboard, error) {
	var d OwnerDashboard
	co, err := company(ctx, companyID)
	if err != nil {
		return d, err
	}
	if r, err = defaultRange(r); err != nil {
		return d, err
	}
	d.From, d.To = r.From.Format("2006-01-02"), r.To.Format("2006-01-02")
	err = s.read(ctx, interactiveTimeout, func(ctx context.Context, tx pgx.Tx) error {
		// Tile 1: P&L for the period.
		period, err := glNet(ctx, tx, co, r.From, r.To)
		if err != nil {
			return err
		}
		for _, a := range period {
			switch {
			case a.Type == "income" && (a.Subtype == "revenue" || a.Subtype == "revenue_contra"):
				d.Sales = d.Sales.Sub(a.Net)
			case a.Type == "income":
				d.OtherIncome = d.OtherIncome.Sub(a.Net)
			case a.Type == "expense" && a.Subtype == "cogs":
				d.COGS = d.COGS.Add(a.Net)
			case a.Type == "expense":
				d.Expenses = d.Expenses.Add(a.Net)
			}
		}
		d.GrossProfit = d.Sales.Sub(d.COGS)
		d.NetProfit = d.GrossProfit.Add(d.OtherIncome).Sub(d.Expenses)

		// Tile 2: balances as of the end of the period.
		bal, err := glNet(ctx, tx, co, minDate, r.To)
		if err != nil {
			return err
		}
		for _, a := range bal {
			switch {
			case a.Type == "asset" && a.Subtype == "cash":
				d.CashInHand = d.CashInHand.Add(a.Net)
			case a.Type == "asset" && a.Subtype == "bank":
				d.BankBalance = d.BankBalance.Add(a.Net)
			}
			if a.hasRole(acct.RoleAR) {
				d.Receivable = d.Receivable.Add(a.Net)
			}
			if a.hasRole(acct.RoleAP) {
				d.Payable = d.Payable.Sub(a.Net)
			}
			if a.hasRole(acct.RoleInventory) {
				d.StockValue = d.StockValue.Add(a.Net)
			}
		}

		// Tile 3: purchases in the period (posted vendor bills less returns to vendors).
		if err := tx.QueryRow(ctx, `
			SELECT coalesce((SELECT sum(total) FROM purchase.vendor_bills
			                 WHERE company_id = $1 AND status = 'posted' AND doc_date BETWEEN $2 AND $3), 0)
			     - coalesce((SELECT sum(total) FROM purchase.purchase_returns
			                 WHERE company_id = $1 AND status = 'posted' AND doc_date BETWEEN $2 AND $3), 0)`,
			co, r.From, r.To).Scan(&d.Purchases); err != nil {
			return err
		}

		// Tile 4: overdue customers on r.To (open receivables past due).
		if d.Overdue, err = overdueCustomers(ctx, tx, co, r.To, 50); err != nil {
			return err
		}
		for _, o := range d.Overdue {
			d.OverdueCount++
			d.OverdueAmount = d.OverdueAmount.Add(o.Amount)
		}

		// Tile 5: alerts (low stock, lots expiring soon). The company says how early it wants to know: medicines months
		// ahead, meat a day or two (settings.expiry_alert_days; the first, nearest, warning).
		alertDays := expiryAlertDays
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT min(d::int) FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(settings->'expiry_alert_days') = 'array'
			THEN settings->'expiry_alert_days' ELSE '[]'::jsonb END) d WHERE d ~ '^[0-9]{1,4}$'), $2) FROM core.companies WHERE id = $1`, co, expiryAlertDays).Scan(&alertDays); err != nil {
			return err
		}
		var low []lowStock
		if low, d.LowStockCount, err = lowStockItems(ctx, tx, co, dashboardAlertItems); err != nil {
			return err
		}
		for _, l := range low {
			d.Alerts = append(d.Alerts, Alert{Kind: "low_stock", Route: "/inventory/stock",
				Message: fmt.Sprintf("%s: %s %s left (reorder at %s)", l.Name, l.Available.String(), l.Uom, l.ReorderLevel.String())})
		}
		if d.LowStockCount > len(low) {
			d.Alerts = append(d.Alerts, Alert{Kind: "low_stock", Route: "/inventory/stock",
				Message: moreLowStock(d.LowStockCount - len(low))})
		}
		exp, err := expiringLots(ctx, tx, co, r.To, alertDays, dashboardAlertItems)
		if err != nil {
			return err
		}
		for _, e := range exp {
			verb := "expires"
			if e.DaysLeft < 0 {
				verb = "expired"
			}
			d.Alerts = append(d.Alerts, Alert{Kind: "expiry", Route: "/items/" + e.ItemID.String() + "/story",
				Message: fmt.Sprintf("%s lot %s %s on %s (%s %s)", e.Name, e.LotNo, verb, e.ExpiryDate.Format("2006-01-02"), e.Qty.String(), e.Uom)})
		}
		if d.OverdueCount > 0 {
			d.Alerts = append(d.Alerts, Alert{Kind: "overdue", Route: "/credit/due",
				Message: overdueMessage(d.OverdueCount, d.OverdueAmount)})
		}
		return nil
	})
	if err != nil {
		return d, err
	}

	// Tile 6: products by profit, from the sales module (same numbers as its profit reports).
	rows, err := s.sales().ProfitByProduct(ctx, sales.ProfitFilter{CompanyID: co, From: r.From, To: r.To})
	if err != nil {
		return d, err
	}
	d.TopProfit, d.LossMaking = splitProfit(rows, dashboardTopN)
	if d.Overdue == nil {
		d.Overdue = []Overdue{}
	}
	if d.Alerts == nil {
		d.Alerts = []Alert{}
	}
	return d, nil
}

func splitProfit(rows []sales.ProfitRow, n int) (top, loss []ItemProfit) {
	top, loss = []ItemProfit{}, []ItemProfit{}
	for _, r := range rows {
		ip := ItemProfit{ItemID: r.ItemID, Name: r.ItemName, Qty: r.Qty, Revenue: r.Revenue, Profit: r.Profit}
		switch {
		case r.Profit.IsPositive():
			top = append(top, ip)
		case r.Profit.IsNegative():
			loss = append(loss, ip)
		}
	}
	sort.SliceStable(top, func(i, j int) bool { return top[i].Profit.GreaterThan(top[j].Profit) })
	sort.SliceStable(loss, func(i, j int) bool { return loss[i].Profit.LessThan(loss[j].Profit) })
	if len(top) > n {
		top = top[:n]
	}
	if len(loss) > n {
		loss = loss[:n]
	}
	return top, loss
}

// overdueCustomers lists customers whose open receivables were due before asOf, most overdue
// amount first. Open amounts are today's (open items are not replayed to a past date).
func overdueCustomers(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, asOf time.Time, limit int) ([]Overdue, error) {
	rows, err := tx.Query(ctx, `
		SELECT o.party_id, p.name, coalesce(p.phone, ''), sum(o.open_amount), ($2::date - min(o.due_date))::int
		FROM acct.open_items o
		JOIN core.parties p ON p.id = o.party_id
		WHERE o.company_id = $1 AND o.side = 'ar' AND o.open_amount > 0 AND o.due_date < $2
		GROUP BY o.party_id, p.name, p.phone
		ORDER BY sum(o.open_amount) DESC, o.party_id
		LIMIT $3`, companyID, asOf, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Overdue, error) {
		var o Overdue
		err := r.Scan(&o.PartyID, &o.Name, &o.Phone, &o.Amount, &o.DaysOverdue)
		return o, err
	})
}

type lowStock struct {
	ItemID       uuid.UUID
	Name, Uom    string
	Available    dec.Decimal
	ReorderLevel dec.Decimal
}

// lowStockItems returns up to limit items whose available stock is at or below their reorder
// level (lowest cover first), and how many such items there are in total.
func lowStockItems(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, limit int) ([]lowStock, int, error) {
	rows, err := tx.Query(ctx, `
		WITH low AS (
			SELECT i.id, i.name, u.code AS uom, coalesce(b.available, 0) AS available, i.reorder_level
			FROM inventory.items i
			JOIN inventory.uoms u ON u.id = i.base_uom_id
			LEFT JOIN (SELECT item_id, sum(qty) AS available FROM inventory.stock_balances
			           WHERE company_id = $1 AND state = 'available' GROUP BY item_id) b ON b.item_id = i.id
			WHERE i.company_id = $1 AND i.deleted_at IS NULL AND i.status = 'active'
			  AND i.reorder_level IS NOT NULL AND coalesce(b.available, 0) <= i.reorder_level)
		SELECT id, name, uom, available, reorder_level, count(*) OVER ()
		FROM low ORDER BY available - reorder_level, name, id LIMIT $2`, companyID, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []lowStock
	total := 0
	for rows.Next() {
		var l lowStock
		if err := rows.Scan(&l.ItemID, &l.Name, &l.Uom, &l.Available, &l.ReorderLevel, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, l)
	}
	return out, total, rows.Err()
}

type expiring struct {
	ItemID     uuid.UUID
	Name, Uom  string
	LotNo      string
	ExpiryDate time.Time
	DaysLeft   int
	Qty        dec.Decimal
}

// expiringLots returns lots with stock that expire within days of asOf (or already have).
func expiringLots(ctx context.Context, tx pgx.Tx, companyID uuid.UUID, asOf time.Time, days, limit int) ([]expiring, error) {
	rows, err := tx.Query(ctx, `
		SELECT l.item_id, i.name, u.code, l.lot_no, l.expiry_date, (l.expiry_date - $2::date)::int, b.qty
		FROM inventory.lots l
		JOIN inventory.items i ON i.id = l.item_id
		JOIN inventory.uoms u ON u.id = i.base_uom_id
		JOIN LATERAL (SELECT sum(qty) AS qty FROM inventory.stock_balances sb
		              WHERE sb.company_id = l.company_id AND sb.item_id = l.item_id AND sb.lot_id = l.id) b ON b.qty > 0
		WHERE l.company_id = $1 AND l.expiry_date IS NOT NULL AND l.expiry_date <= $2::date + $3::int
		ORDER BY l.expiry_date, l.id
		LIMIT $4`, companyID, asOf, days, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (expiring, error) {
		var e expiring
		err := r.Scan(&e.ItemID, &e.Name, &e.Uom, &e.LotNo, &e.ExpiryDate, &e.DaysLeft, &e.Qty)
		return e, err
	})
}
