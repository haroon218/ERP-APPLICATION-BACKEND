package apitest

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Scenario 0 over HTTP — simple product. New item and parties, Quick Purchase paid in cash,
// Quick Sale partly on credit, Receive Payment for the rest; every check reads a GET endpoint.
//
// Spec numbers: Shampoo 100 @ 250 cash = 25,000; 30 sold @ 320 = 9,600, cost 7,500, profit 2,100;
// 70 left worth 17,500 at 250; on the reorder list at 70 ≤ 75. Over HTTP the sale goes to a
// customer (4,000 cash, 5,600 on 15 days' credit) so the credit flow has something to settle.
func TestE2EScenario0(t *testing.T) {
	a := newAPI(t)
	s, p := a.signUp("Zero")

	// The HTTP contract itself: no token, unknown fields, problem+json.
	r := a.do(http.MethodGet, "/api/v1/inventory/stock", nil, nil)
	expectProblem(t, r, http.StatusUnauthorized, "")

	// Step 1: category and item with the simple fields only.
	var cat idBody
	s.post("/api/v1/inventory/categories", map[string]any{"name": "Toiletries"}, &cat)
	sh := s.item(map[string]any{
		"name": "Shampoo 200ml", "barcode": "8961000000017", "unit": "pcs",
		"cost_price": "250", "sale_price": "320", "category_id": cat.ID, "reorder_level": "75",
	})
	var got itemBody
	s.get("/api/v1/inventory/items/"+sh.ID, &got)
	if got.Name != "Shampoo 200ml" || got.BaseUom != "pcs" || got.ItemType != "stockable" || got.CategoryID == nil || *got.CategoryID != cat.ID {
		t.Errorf("item read back: %+v", got)
	}
	eq(t, "item sale price", got.SalePrice, "320")
	if got.ReorderLevel == nil {
		t.Fatal("item reorder level missing")
	}
	eq(t, "item reorder level", *got.ReorderLevel, "75")

	// Parties: vendor X on 30 days, customer Bilal with a 50,000 limit on 15 days.
	x := s.vendor("Vendor X", 30)
	bilal := s.customer("Bilal", "50000", 15)

	// The list envelope pages with an opaque cursor and does not repeat rows.
	var p1, p2 page[idBody]
	s.get("/api/v1/core/parties?limit=1", &p1)
	if len(p1.Items) != 1 || p1.NextCursor == "" {
		t.Fatalf("parties page 1: %+v", p1)
	}
	s.get("/api/v1/core/parties?limit=1&cursor="+p1.NextCursor, &p2)
	if len(p2.Items) != 1 || p2.Items[0].ID == p1.Items[0].ID {
		t.Errorf("parties page 2: %+v after %+v", p2, p1)
	}

	// Step 2: Quick Purchase from vendor X, 100 pcs @ 250, paid in cash.
	bill := s.quickPurchase(p, x, 1, map[string]any{"method": "cash"}, buyLine(sh.ID, "100", "250"))
	eq(t, "bill total", bill.Total, "25000")
	eq(t, "bill paid", bill.Paid, "25000")
	eq(t, "bill open", bill.Open, "0")
	eq(t, "vendor X balance", bill.VendorBalance, "0")
	s.get("/api/v1/inventory/items/"+sh.ID, &got)
	eq(t, "last cost", got.LastCost, "250")
	if onReorderList(t, s, sh.ID) != nil {
		t.Error("with 100 in stock Shampoo must not be on the reorder list (level 75)")
	}

	// Step 3: scan the barcode and sell 30 @ 320 to Bilal: 4,000 cash, 5,600 on credit.
	var hit struct {
		Item   itemBody `json:"item"`
		Qty    money    `json:"qty"`
		Source string   `json:"source"`
	}
	s.get("/api/v1/inventory/items/lookup?barcode=8961000000017", &hit)
	if hit.Item.ID != sh.ID || hit.Source != "barcode" {
		t.Fatalf("barcode lookup: %+v", hit)
	}
	eq(t, "scanned qty", hit.Qty, "1")

	saleBody := map[string]any{
		"customer_id": bilal, "warehouse_id": p.WarehouseID, "date": day(2),
		"lines":    []map[string]any{{"item_id": hit.Item.ID, "qty": "30", "unit_price": "320"}},
		"payments": []map[string]any{{"method": "cash", "amount": "4000"}},
	}
	// A body with a field the API does not know is refused before anything is posted.
	bad := map[string]any{"colour": "red"}
	for k, v := range saleBody {
		bad[k] = v
	}
	expectProblem(t, s.do(http.MethodPost, "/api/v1/sales/quick-sales", bad), http.StatusUnprocessableEntity, "unknown_field")

	// Posted with an Idempotency-Key; the retry replays the stored answer and posts nothing.
	key := newKey()
	r = s.postKey("/api/v1/sales/quick-sales", key, saleBody)
	if r.status != http.StatusCreated {
		t.Fatalf("quick sale: status %d; body %s", r.status, r.body)
	}
	var sale saleResult
	r.decode(t, &sale)
	retry := s.postKey("/api/v1/sales/quick-sales", key, saleBody)
	var again saleResult
	retry.decode(t, &again)
	if retry.status != http.StatusCreated || retry.header.Get("Idempotent-Replay") != "true" || again.ID != sale.ID {
		t.Errorf("retry: status %d, replay header %q, id %s (first %s)", retry.status, retry.header.Get("Idempotent-Replay"), again.ID, sale.ID)
	}
	saleBody["notes"] = "changed"
	expectProblem(t, s.postKey("/api/v1/sales/quick-sales", key, saleBody), http.StatusUnprocessableEntity, "idempotency_key_reused")

	eq(t, "sale total", sale.Total, "9600")
	eq(t, "sale paid", sale.Paid, "4000")
	eq(t, "sale on credit", sale.Credit, "5600")
	eq(t, "sale cost", sale.CostTotal, "7500")
	eq(t, "sale profit", sale.Profit, "2100")
	eq(t, "Bilal owes", sale.PartyBalance, "5600")
	if sale.DueDate == nil || !sameDay(*sale.DueDate, 17) {
		t.Errorf("due date %v, want %s (day 2 + 15 credit days)", sale.DueDate, day(17))
	}
	if len(sale.Lines) != 1 {
		t.Fatalf("sale lines: %+v", sale.Lines)
	}
	eq(t, "line unit cost", sale.Lines[0].UnitCost, "250")
	assertDecimalStrings(t, r.body, "total", "paid_amount", "credit_amount", "cost_total", "profit", "party_balance")

	// Stock after the sale (the replay did not sell twice): 70 pcs worth 17,500 at 250.
	qty, value := s.stock(t, sh.ID)
	eq(t, "stock", qty, "70")
	eq(t, "stock value", value, "17500")
	var summary page[struct {
		ItemID  string `json:"item_id"`
		Qty     money  `json:"qty"`
		Value   money  `json:"value"`
		AvgCost money  `json:"avg_cost"`
	}]
	s.get("/api/v1/inventory/stock?q=Shampoo", &summary)
	if len(summary.Items) != 1 || summary.Items[0].ItemID != sh.ID {
		t.Fatalf("stock summary: %+v", summary.Items)
	}
	eq(t, "summary qty", summary.Items[0].Qty, "70")
	eq(t, "summary value", summary.Items[0].Value, "17500")
	eq(t, "average cost", summary.Items[0].AvgCost, "250")

	// What Bilal owes before paying: one open item of 9,600 with 5,600 open, due day 17.
	var out outstandingBody
	s.get("/api/v1/sales/customers/"+bilal+"/outstanding?as_of="+day(2), &out)
	eq(t, "outstanding balance", out.Balance, "5600")
	eq(t, "credit limit", out.CreditLimit, "50000")
	if len(out.OpenItems) != 1 || !sameDay(out.OpenItems[0].DueDate, 17) {
		t.Fatalf("open items: %+v", out.OpenItems)
	}
	eq(t, "open item amount", out.OpenItems[0].Amount, "9600")
	eq(t, "open item open", out.OpenItems[0].Open, "5600")

	// Receive Payment, day 10: Bilal pays the 5,600 in cash; the bill is settled in full.
	var rcpt paymentResult
	s.post("/api/v1/sales/receipts", map[string]any{"customer_id": bilal, "date": day(10), "method": "cash", "amount": "5600"}, &rcpt)
	eq(t, "Bilal after receipt", rcpt.Balance, "0")
	eq(t, "unallocated", rcpt.Unallocated, "0")
	if len(rcpt.Allocations) != 1 {
		t.Fatalf("allocations: %+v", rcpt.Allocations)
	}
	eq(t, "allocated", rcpt.Allocations[0].Amount, "5600")

	// Khata: sale +9,600, cash at the sale −4,000, receipt −5,600 = 0.
	var k khataBody
	s.get("/api/v1/sales/customers/"+bilal+"/khata?from="+day(1)+"&to="+day(31), &k)
	checkKhata(t, k, [][3]string{{"9600", "0", "9600"}, {"0", "4000", "5600"}, {"0", "5600", "0"}})
	eq(t, "khata closing", k.Closing, "0")
	s.get("/api/v1/sales/customers/"+bilal+"/outstanding?as_of="+day(20), &out)
	eq(t, "Bilal balance", out.Balance, "0")
	eq(t, "Bilal overdue", out.Overdue, "0")
	if len(out.OpenItems) != 0 {
		t.Errorf("open items after payment: %+v", out.OpenItems)
	}
	if d := s.dueList(20); len(d.Customers) != 0 {
		t.Errorf("overdue list on day 20: %+v", d.Customers)
	}

	// Profit by product: qty 30, revenue 9,600, cost 7,500, profit 2,100.
	pr, ok := s.profitByProduct()[sh.ID]
	if !ok {
		t.Fatal("Shampoo is missing from profit by product")
	}
	eq(t, "profit qty", pr.Qty, "30")
	eq(t, "profit revenue", pr.Revenue, "9600")
	eq(t, "profit cost", pr.Cost, "7500")
	eq(t, "profit", pr.Profit, "2100")

	// Vendor X ledger: bill 25,000 and payment 25,000, balance 0; nothing payable.
	var led struct {
		Closing money `json:"closing_balance"`
		Rows    []struct {
			Debit  money `json:"debit"`
			Credit money `json:"credit"`
		} `json:"rows"`
	}
	s.get("/api/v1/purchase/vendors/"+x+"/ledger", &led)
	if len(led.Rows) != 2 {
		t.Fatalf("vendor X ledger rows: %+v", led.Rows)
	}
	var dr, cr = dec(t, "0"), dec(t, "0")
	for _, row := range led.Rows {
		dr, cr = dr.Add(dec(t, row.Debit)), cr.Add(dec(t, row.Credit))
	}
	eq(t, "ledger bills", cr, "25000")
	eq(t, "ledger payments", dr, "25000")
	eq(t, "ledger closing", led.Closing, "0")
	var pay page[struct {
		VendorID string `json:"vendor_id"`
	}]
	s.get("/api/v1/purchase/payables?as_of="+day(2), &pay)
	if len(pay.Items) != 0 {
		t.Errorf("payables: %+v, want none", pay.Items)
	}

	// Reorder report: 70 ≤ 75, so Shampoo is listed now.
	row := onReorderList(t, s, sh.ID)
	if row == nil {
		t.Fatal("Shampoo (70 ≤ 75) is missing from the reorder list")
	}
	eq(t, "reorder on hand", row.OnHand, "70")
	eq(t, "reorder level", row.ReorderLevel, "75")
}

type reorderRow struct {
	ItemID       string `json:"item_id"`
	OnHand       money  `json:"on_hand"`
	ReorderLevel money  `json:"reorder_level"`
}

func onReorderList(t *testing.T, s session, itemID string) *reorderRow {
	t.Helper()
	var rl page[reorderRow]
	s.get("/api/v1/inventory/reorder-suggestions", &rl)
	for i := range rl.Items {
		if rl.Items[i].ItemID == itemID {
			return &rl.Items[i]
		}
	}
	return nil
}

// expectProblem checks an error answer: status, application/problem+json, and the code if given.
func expectProblem(t *testing.T, r resp, status int, code string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("%s %s: status %d, want %d; body %s", r.method, r.path, r.status, status, r.body)
	}
	if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("%s %s: content type %q, want application/problem+json", r.method, r.path, ct)
	}
	var pb struct {
		Type   string `json:"type"`
		Title  string `json:"title"`
		Status int    `json:"status"`
		Code   string `json:"code"`
	}
	r.decode(t, &pb)
	if pb.Status != status || pb.Type == "" || pb.Title == "" || pb.Code == "" {
		t.Errorf("%s %s: problem body %s", r.method, r.path, r.body)
	}
	if code != "" && pb.Code != code {
		t.Errorf("%s %s: problem code %q, want %q", r.method, r.path, pb.Code, code)
	}
}

// assertDecimalStrings checks that the named top-level fields are JSON strings, as the spec says
// for money and quantities.
func assertDecimalStrings(t *testing.T, body []byte, fields ...string) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	for _, f := range fields {
		v, ok := m[f]
		if !ok || len(v) == 0 || v[0] != '"' {
			t.Errorf("field %s = %s, want a decimal string", f, v)
		}
	}
}

func checkKhata(t *testing.T, k khataBody, want [][3]string) {
	t.Helper()
	if len(k.Rows) != len(want) {
		t.Fatalf("khata rows: %+v, want %d", k.Rows, len(want))
	}
	for i, w := range want {
		eq(t, "khata debit", k.Rows[i].Debit, w[0])
		eq(t, "khata credit", k.Rows[i].Credit, w[1])
		eq(t, "khata balance", k.Rows[i].Balance, w[2])
	}
}
