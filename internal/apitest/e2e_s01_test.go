package apitest

import (
	"testing"
)

// Scenario 1 over HTTP — gift set on credit. Components from four vendors (cash, credit, bank,
// cash), a recipe with packing and labor, Quick Assembly of 10, then the credit part: Quick Sale to
// Ali partly on credit, due dates, Receive Payment, the overdue list, a return, the khata, stock
// and profit by product. Numbers are the spec's (Section 6A, Scenario 1); every check reads a GET
// endpoint or the answer of the POST that made the change.
func TestE2EScenario1(t *testing.T) {
	a := newAPI(t)
	s, p := a.signUp("Gifts")

	// Steps 1–4: four vendors on 30 days' credit and the items.
	va, vb, vc, vd := s.vendor("Vendor A", 30), s.vendor("Vendor B", 30), s.vendor("Vendor C", 30), s.vendor("Vendor D", 30)
	necklace := s.item(map[string]any{"name": "Necklace", "unit": "pcs", "sale_price": "1800"})
	earrings := s.item(map[string]any{"name": "Earrings", "unit": "pair"})
	ring := s.item(map[string]any{"name": "Ring", "unit": "pcs"})
	box := s.item(map[string]any{"name": "Gift Box", "unit": "pcs"})
	ribbon := s.item(map[string]any{"name": "Ribbon", "unit": "pcs"})
	set := s.item(map[string]any{"name": "Bridal Gift Set", "unit": "pcs", "item_type": "kit", "sale_price": "3500"})
	if set.ItemType != "kit" || earrings.BaseUom != "pair" {
		t.Errorf("items: set %+v, earrings %+v", set, earrings)
	}

	r := s.quickPurchase(p, va, 1, map[string]any{"method": "cash"}, buyLine(necklace.ID, "10", "1200"))
	eq(t, "step 1 bill", r.Total, "12000")
	eq(t, "step 1 paid", r.Paid, "12000")
	billB := s.quickPurchase(p, vb, 1, nil, buyLine(earrings.ID, "10", "400"))
	eq(t, "step 2 bill", billB.Total, "4000")
	eq(t, "step 2 open", billB.Open, "4000")
	eq(t, "vendor B balance", billB.VendorBalance, "4000")
	if !sameDay(billB.DueDate, 31) {
		t.Errorf("step 2: vendor B due %s, want %s", billB.DueDate, day(31))
	}
	r = s.quickPurchase(p, vc, 1, map[string]any{"method": "bank"}, buyLine(ring.ID, "10", "600"))
	eq(t, "step 3 bill", r.Total, "6000")
	eq(t, "step 3 paid", r.Paid, "6000")
	r = s.quickPurchase(p, vd, 1, map[string]any{"method": "cash"}, buyLine(box.ID, "10", "50"), buyLine(ribbon.ID, "10", "10"))
	eq(t, "step 4 bill", r.Total, "600")
	componentsValue := dec(t, "0")
	for _, c := range []itemBody{necklace, earrings, ring, box, ribbon} {
		_, v := s.stock(t, c.ID)
		componentsValue = componentsValue.Add(v)
	}
	eq(t, "components bought", componentsValue, "22600")

	// Step 5: the recipe; box and ribbon are packing, labor 40 per set.
	var bom struct {
		ID      string `json:"id"`
		ItemID  string `json:"item_id"`
		Lines   []any  `json:"lines"`
		Charges []struct {
			AmountPerUnit money  `json:"amount_per_unit"`
			CreditRole    string `json:"credit_role"`
		} `json:"charges"`
	}
	line := func(it itemBody, packing bool) map[string]any {
		return map[string]any{"item_id": it.ID, "qty": "1", "is_packing": packing}
	}
	s.post("/api/v1/mfg/boms", map[string]any{
		"item_id": set.ID,
		"lines":   []map[string]any{line(necklace, false), line(earrings, false), line(ring, false), line(box, true), line(ribbon, true)},
		"charges": []map[string]any{{"type": "labor", "description": "Labor", "amount_per_unit": "40"}},
	}, &bom)
	if bom.ItemID != set.ID || len(bom.Lines) != 5 || len(bom.Charges) != 1 || bom.Charges[0].CreditRole != "wages_payable" {
		t.Fatalf("step 5 recipe: %+v", bom)
	}
	eq(t, "labor per set", bom.Charges[0].AmountPerUnit, "40")

	// Step 6, day 2: Quick Assembly of 10 sets at 2,300 each.
	var asm struct {
		InputCost  money `json:"input_cost"`
		ChargeCost money `json:"charge_cost"`
		OutputCost money `json:"output_cost"`
		Outputs    []struct {
			ItemID   string `json:"item_id"`
			Qty      money  `json:"qty"`
			UnitCost money  `json:"unit_cost"`
		} `json:"outputs"`
	}
	s.post("/api/v1/mfg/assemblies", map[string]any{"warehouse_id": p.WarehouseID, "date": at(2), "item_id": set.ID, "qty": "10"}, &asm)
	eq(t, "assembly input cost", asm.InputCost, "22600")
	eq(t, "assembly labor", asm.ChargeCost, "400")
	if len(asm.Outputs) != 1 || asm.Outputs[0].ItemID != set.ID {
		t.Fatalf("assembly outputs: %+v", asm.Outputs)
	}
	eq(t, "sets made", asm.Outputs[0].Qty, "10")
	eq(t, "cost per set", asm.Outputs[0].UnitCost, "2300")
	for _, c := range []itemBody{necklace, earrings, ring, box, ribbon} {
		q, v := s.stock(t, c.ID)
		eq(t, c.Name+" on hand", q, "0")
		eq(t, c.Name+" value", v, "0")
	}
	q, v := s.stock(t, set.ID)
	eq(t, "gift sets", q, "10")
	eq(t, "gift set value", v, "23000")

	// Step 7, day 3: Quick Sale to Ali (limit 50,000, 20 days), 6 @ 3,500, 10,000 cash.
	ali := s.customer("Ali", "50000", 20)
	var inv saleResult
	s.post("/api/v1/sales/quick-sales", map[string]any{
		"customer_id": ali, "warehouse_id": p.WarehouseID, "date": day(3),
		"lines":    []map[string]any{{"item_id": set.ID, "qty": "6", "unit_price": "3500"}},
		"payments": []map[string]any{{"method": "cash", "amount": "10000"}},
	}, &inv)
	eq(t, "invoice total", inv.Total, "21000")
	eq(t, "received", inv.Paid, "10000")
	eq(t, "on credit", inv.Credit, "11000")
	eq(t, "Ali owes", inv.PartyBalance, "11000")
	if inv.DueDate == nil || !sameDay(*inv.DueDate, 23) {
		t.Errorf("due date %v, want %s", inv.DueDate, day(23))
	}
	if len(inv.Lines) != 1 {
		t.Fatalf("invoice lines: %+v", inv.Lines)
	}
	eq(t, "line unit cost", inv.Lines[0].UnitCost, "2300")
	eq(t, "line cost", inv.Lines[0].CostTotal, "13800")
	eq(t, "line profit", inv.Lines[0].Profit, "7200")

	// Step 8: 4 sets left worth 9,200; vendor B is the only payable, 4,000 due day 31.
	q, v = s.stock(t, set.ID)
	eq(t, "gift sets left", q, "4")
	eq(t, "gift set value left", v, "9200")
	var pay page[struct {
		VendorID string `json:"vendor_id"`
		DueDate  string `json:"due_date"`
		Open     money  `json:"open_amount"`
		Overdue  bool   `json:"overdue"`
	}]
	s.get("/api/v1/purchase/payables?as_of="+day(3), &pay)
	if len(pay.Items) != 1 || pay.Items[0].VendorID != vb || !sameDay(pay.Items[0].DueDate, 31) || pay.Items[0].Overdue {
		t.Errorf("payables: %+v, want vendor B 4,000 due %s", pay.Items, day(31))
	} else {
		eq(t, "vendor B open", pay.Items[0].Open, "4000")
	}
	var ledB struct {
		Closing money `json:"closing_balance"`
	}
	s.get("/api/v1/purchase/vendors/"+vb+"/ledger", &ledB)
	eq(t, "vendor B ledger", ledB.Closing, "4000")

	// Step 9, day 18: Receive Payment, Ali 5,000 cash; the open bill is taken oldest first.
	var rcpt paymentResult
	s.post("/api/v1/sales/receipts", map[string]any{"customer_id": ali, "date": day(18), "method": "cash", "amount": "5000"}, &rcpt)
	eq(t, "Ali after receipt", rcpt.Balance, "6000")
	eq(t, "unallocated", rcpt.Unallocated, "0")
	var out outstandingBody
	s.get("/api/v1/sales/customers/"+ali+"/outstanding?as_of="+day(18), &out)
	eq(t, "outstanding", out.Balance, "6000")
	eq(t, "overdue on day 18", out.Overdue, "0")
	if len(out.OpenItems) != 1 || !sameDay(out.OpenItems[0].DueDate, 23) {
		t.Fatalf("open items: %+v", out.OpenItems)
	}
	eq(t, "open item amount", out.OpenItems[0].Amount, "21000")
	eq(t, "open item open", out.OpenItems[0].Open, "6000")

	// Overdue list: empty on day 22; on day 24 Ali owes 6,000, one day overdue.
	if d := s.dueList(22); len(d.Customers) != 0 {
		t.Errorf("day 22 overdue list should be empty: %+v", d.Customers)
	}
	due := s.dueList(24)
	if len(due.Customers) != 1 || due.Customers[0].PartyID != ali {
		t.Fatalf("day 24 overdue list: %+v", due.Customers)
	}
	eq(t, "Ali overdue", due.Customers[0].Overdue, "6000")
	if due.Customers[0].MaxDaysOverdue != 1 {
		t.Errorf("Ali is %d days overdue, want 1", due.Customers[0].MaxDaysOverdue)
	}
	eq(t, "overdue total", due.Total, "6000")

	// Step 10, day 25: return 1 Gift Set, credited to Ali's account.
	var ret struct {
		Total        money `json:"total"`
		CostTotal    money `json:"cost_total"`
		Refunded     money `json:"refunded"`
		Reduced      money `json:"invoice_reduced"`
		PartyBalance money `json:"party_balance"`
	}
	s.post("/api/v1/sales/returns", map[string]any{
		"invoice_id": inv.ID, "date": day(25),
		"lines": []map[string]any{{"invoice_line_id": inv.Lines[0].ID, "qty": "1"}},
	}, &ret)
	eq(t, "return value", ret.Total, "3500")
	eq(t, "return cost", ret.CostTotal, "2300")
	eq(t, "refunded", ret.Refunded, "0")
	eq(t, "taken off the invoice", ret.Reduced, "3500")
	eq(t, "Ali after return", ret.PartyBalance, "2500")

	// Ali's khata: sale +21,000, cash −10,000, receipt −5,000, return −3,500 = 2,500.
	var k khataBody
	s.get("/api/v1/sales/customers/"+ali+"/khata?from="+day(1)+"&to="+day(31), &k)
	checkKhata(t, k, [][3]string{{"21000", "0", "21000"}, {"0", "10000", "11000"}, {"0", "5000", "6000"}, {"0", "3500", "2500"}})
	eq(t, "khata opening", k.Opening, "0")
	eq(t, "khata closing", k.Closing, "2500")
	s.get("/api/v1/sales/customers/"+ali+"/outstanding?as_of="+day(25), &out)
	eq(t, "Ali balance", out.Balance, "2500")

	// Stock: 5 sets worth 11,500.
	q, v = s.stock(t, set.ID)
	eq(t, "gift sets after return", q, "5")
	eq(t, "gift set value after return", v, "11500")

	// Profit by product: Bridal Gift Set 5 net, revenue 17,500, cost 11,500, profit 6,000.
	pr, ok := s.profitByProduct()[set.ID]
	if !ok {
		t.Fatal("the gift set is missing from profit by product")
	}
	eq(t, "profit qty", pr.Qty, "5")
	eq(t, "profit revenue", pr.Revenue, "17500")
	eq(t, "profit cost", pr.Cost, "11500")
	eq(t, "profit", pr.Profit, "6000")

	// Item Story input: bought from four vendors.
	var bills page[struct {
		VendorID string `json:"vendor_id"`
		Status   string `json:"status"`
	}]
	s.get("/api/v1/purchase/vendor-bills?from="+day(1)+"&to="+day(31), &bills)
	vendors := map[string]bool{}
	for _, b := range bills.Items {
		if b.Status == "posted" {
			vendors[b.VendorID] = true
		}
	}
	if len(vendors) != 4 {
		t.Errorf("bought from %d vendors, want 4: %+v", len(vendors), bills.Items)
	}
}
