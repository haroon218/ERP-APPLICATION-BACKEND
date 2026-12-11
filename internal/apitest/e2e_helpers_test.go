package apitest

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// Helpers for the scenarios driven over HTTP. They speak only JSON to the server handler: no
// service calls, no SQL. Response structs read money and quantities into money (a string), so
// a decimal sent as a JSON number fails the decode instead of passing silently.

type money = string

// day is a business date in January 2027, the month the scenarios run in.
func day(n int) string { return fmt.Sprintf("2027-01-%02d", n) }

// at is the same day as an RFC 3339 time (mfg, wms and hr bodies take time.Time).
func at(n int) string { return day(n) + "T00:00:00Z" }

// sameDay reports whether an API date or date-time falls on day n.
func sameDay(got string, n int) bool { return strings.HasPrefix(got, day(n)) }

func (s session) post(path string, body, dst any) resp {
	s.a.t.Helper()
	return s.call(http.MethodPost, path, body, http.StatusCreated, dst)
}

func (s session) get(path string, dst any) resp {
	s.a.t.Helper()
	return s.call(http.MethodGet, path, nil, http.StatusOK, dst)
}

// postKey sends a POST with a fixed Idempotency-Key.
func (s session) postKey(path, key string, body any) resp {
	s.a.t.Helper()
	return s.a.do(http.MethodPost, path, body, map[string]string{
		"Authorization": "Bearer " + s.token, "X-Company-Id": s.company, "Idempotency-Key": key,
	})
}

type idBody struct {
	ID string `json:"id"`
}

// vendor creates a vendor with credit days.
func (s session) vendor(name string, creditDays int) string {
	s.a.t.Helper()
	var p idBody
	s.post("/api/v1/core/parties", map[string]any{
		"name": name, "is_vendor": true, "vendor": map[string]any{"credit_days": creditDays},
	}, &p)
	return p.ID
}

// customer creates a customer with a credit limit and credit days.
func (s session) customer(name, limit string, creditDays int) string {
	s.a.t.Helper()
	var p idBody
	s.post("/api/v1/core/parties", map[string]any{
		"name": name, "is_customer": true,
		"customer": map[string]any{"credit_limit": limit, "credit_days": creditDays},
	}, &p)
	return p.ID
}

type itemBody struct {
	ID           string  `json:"id"`
	Code         string  `json:"code"`
	Name         string  `json:"name"`
	ItemType     string  `json:"item_type"`
	BaseUom      string  `json:"base_uom"`
	SalePrice    money   `json:"sale_price"`
	LastCost     money   `json:"last_cost"`
	ReorderLevel *money  `json:"reorder_level"`
	CategoryID   *string `json:"category_id"`
	Version      int     `json:"version"`
}

// item creates an item from the simple fields of the New Item screen.
func (s session) item(body map[string]any) itemBody {
	s.a.t.Helper()
	var it itemBody
	s.post("/api/v1/inventory/items", body, &it)
	if it.ID == "" {
		s.a.t.Fatalf("create item %v: no id", body["name"])
	}
	return it
}

type purchaseResult struct {
	ID            string `json:"id"`
	DocNo         string `json:"doc_no"`
	DueDate       string `json:"due_date"`
	Subtotal      money  `json:"subtotal"`
	Total         money  `json:"total"`
	Paid          money  `json:"paid_amount"`
	Open          money  `json:"open_amount"`
	VendorBalance money  `json:"vendor_balance"`
}

// quickPurchase posts a Quick Purchase into the provisioned warehouse.
func (s session) quickPurchase(p provisioned, vendorID string, d int, payment map[string]any, lines ...map[string]any) purchaseResult {
	s.a.t.Helper()
	body := map[string]any{"vendor_id": vendorID, "warehouse_id": p.WarehouseID, "doc_date": day(d), "lines": lines}
	if payment != nil {
		body["payment"] = payment
	}
	var r purchaseResult
	s.post("/api/v1/purchase/quick-purchases", body, &r)
	return r
}

func buyLine(itemID, qty, price string) map[string]any {
	return map[string]any{"item_id": itemID, "entered_qty": qty, "unit_price": price}
}

type saleResult struct {
	ID           string  `json:"id"`
	DocNo        string  `json:"doc_no"`
	Total        money   `json:"total"`
	Paid         money   `json:"paid_amount"`
	Credit       money   `json:"credit_amount"`
	CostTotal    money   `json:"cost_total"`
	Profit       money   `json:"profit"`
	DueDate      *string `json:"due_date"`
	PartyBalance money   `json:"party_balance"`
	Lines        []struct {
		ID        string `json:"id"`
		ItemID    string `json:"item_id"`
		Qty       money  `json:"qty"`
		LineTotal money  `json:"line_total"`
		UnitCost  money  `json:"unit_cost"`
		CostTotal money  `json:"cost_total"`
		Profit    money  `json:"profit"`
	} `json:"lines"`
}

type paymentResult struct {
	ID          string `json:"id"`
	DocNo       string `json:"doc_no"`
	Balance     money  `json:"party_balance"`
	Unallocated money  `json:"unallocated_amount"`
	Allocations []struct {
		OpenItemID string `json:"open_item_id"`
		Amount     money  `json:"amount"`
	} `json:"allocations"`
}

type khataBody struct {
	Opening money `json:"opening_balance"`
	Closing money `json:"closing_balance"`
	Rows    []struct {
		DocDate    string `json:"doc_date"`
		SourceType string `json:"source_type"`
		Debit      money  `json:"debit"`
		Credit     money  `json:"credit"`
		Balance    money  `json:"balance"`
	} `json:"rows"`
}

type outstandingBody struct {
	Balance     money `json:"balance"`
	Overdue     money `json:"overdue"`
	CreditLimit money `json:"credit_limit"`
	OpenItems   []struct {
		DueDate string `json:"due_date"`
		Amount  money  `json:"amount"`
		Open    money  `json:"open_amount"`
	} `json:"open_items"`
}

type dueBody struct {
	Total     money `json:"total"`
	Customers []struct {
		PartyID        string `json:"party_id"`
		Overdue        money  `json:"overdue"`
		MaxDaysOverdue int    `json:"max_days_overdue"`
	} `json:"customers"`
}

func (s session) dueList(asOf int) dueBody {
	s.a.t.Helper()
	var d dueBody
	s.get(fmt.Sprintf("/api/v1/sales/due?overdue_only=true&as_of=%s", day(asOf)), &d)
	return d
}

type profitRow struct {
	ItemID  string `json:"item_id"`
	Qty     money  `json:"qty"`
	Revenue money  `json:"revenue"`
	Cost    money  `json:"cost"`
	Profit  money  `json:"profit"`
}

// profitByProduct reads the profit report by product for January 2027.
func (s session) profitByProduct() map[string]profitRow {
	s.a.t.Helper()
	var pg page[profitRow]
	s.get("/api/v1/sales/profit/products?from="+day(1)+"&to="+day(31), &pg)
	out := map[string]profitRow{}
	for _, r := range pg.Items {
		out[r.ItemID] = r
	}
	return out
}

type stockDetail struct {
	Items []struct {
		WarehouseID string `json:"warehouse_id"`
		State       string `json:"state"`
		Qty         money  `json:"qty"`
		Value       money  `json:"value"`
	} `json:"items"`
}

// stock sums the stock rows of one item (all warehouses, lots and states).
func (s session) stock(t *testing.T, itemID string) (qty, value decimal.Decimal) {
	t.Helper()
	var sd stockDetail
	s.get("/api/v1/inventory/stock/"+itemID, &sd)
	for _, r := range sd.Items {
		qty = qty.Add(dec(t, r.Qty))
		value = value.Add(dec(t, r.Value))
	}
	return qty, value
}

func newKey() string { return "e2e-" + uuid.NewString() }
