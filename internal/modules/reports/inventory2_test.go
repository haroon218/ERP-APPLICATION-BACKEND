package reports

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/testkit"
)

// pick returns the first item that matches.
func pick[T any](items []T, ok func(T) bool) (T, bool) {
	for _, x := range items {
		if ok(x) {
			return x, true
		}
	}
	var zero T
	return zero, false
}

// adjustShampoo adds two adjustments to the seeded month: day 15, 2 shampoo damaged (500 lost at
// the 250 average cost); day 16, 1 shampoo found (250 gained).
func adjustShampoo(t *testing.T, m *month) {
	t.Helper()
	f := m.f
	inv := &inventory.Service{Pool: f.Pool}
	must(inv.Adjust(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(15), ReasonCode: "DAMAGED",
		Notes: "Crushed in the store room", Lines: []inventory.AdjustLine{{ItemID: m.shampoo.ID, Qty: d("-2")}}}))
	must(inv.Adjust(f.Ctx, inventory.AdjustInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(16), ReasonCode: "FOUND",
		Lines: []inventory.AdjustLine{{ItemID: m.shampoo.ID, Qty: d("1")}}}))
	f.AssertInvariants()
}

// TestStockLedgerReport: every move of one item with running balances, opening balance before the
// range, and the running balance carried across pages.
func TestStockLedgerReport(t *testing.T) {
	m := seedMonth(t)
	adjustShampoo(t, m)
	f := m.f
	s := &Service{Pool: f.Pool}

	// Shampoo in January: bought 100 × 250, sold 30, 2 damaged, 1 found.
	lf := LedgerFilter{CompanyID: f.CompanyID, ItemID: m.shampoo.ID, Range: jan()}
	led := must(s.StockLedger(f.Ctx, lf, PageReq{}))
	if len(led.Items) != 4 {
		t.Fatalf("ledger rows %d: %+v", len(led.Items), led.Items)
	}
	want := []struct{ date, move, qty, bal, balV string }{
		{"2027-01-02", "purchase", "100", "100", "25000"},
		{"2027-01-12", "sale", "-30", "70", "17500"},
		{"2027-01-15", "adjust_out", "-2", "68", "17000"},
		{"2027-01-16", "adjust_in", "1", "69", "17250"},
	}
	for i, w := range want {
		r := led.Items[i]
		if r.Date != w.date || r.MoveType != w.move {
			t.Errorf("row %d: %s %s, want %s %s", i, r.Date, r.MoveType, w.date, w.move)
		}
		eq(t, "ledger qty", r.Qty, w.qty)
		eq(t, "ledger balance", r.BalanceQty, w.bal)
		if r.BalanceValue == nil {
			t.Fatalf("row %d: no balance value on a company-wide ledger", i)
		}
		eq(t, "ledger balance value", *r.BalanceValue, w.balV)
		if r.DocNo == "" {
			t.Errorf("row %d: no document number", i)
		}
	}
	if led.Items[0].PartyName == nil || *led.Items[0].PartyName != "Vendor X" {
		t.Errorf("purchase party %v", led.Items[0].PartyName)
	}
	tot := led.Totals.(LedgerTotals)
	eq(t, "opening qty", tot.OpeningQty, "0")
	eq(t, "in qty", tot.InQty, "101")
	eq(t, "out qty", tot.OutQty, "32")
	eq(t, "closing qty", tot.ClosingQty, "69")
	eq(t, "closing value", *tot.ClosingValue, "17250")
	eq(t, "closing = stock", tot.ClosingQty, f.StockQty(m.shampoo.ID).String())
	if tot.Moves != 4 || tot.Name != "Shampoo 200ml" {
		t.Errorf("totals %+v", tot)
	}

	// From day 13: the opening balance carries the purchase and the sale.
	late := must(s.StockLedger(f.Ctx, LedgerFilter{CompanyID: f.CompanyID, ItemID: m.shampoo.ID,
		Range: Range{From: testkit.Day(13), To: testkit.Day(31)}}, PageReq{}))
	lt := late.Totals.(LedgerTotals)
	eq(t, "opening qty day 13", lt.OpeningQty, "70")
	eq(t, "opening value day 13", *lt.OpeningValue, "17500")
	if len(late.Items) != 2 {
		t.Fatalf("late ledger rows %d", len(late.Items))
	}
	eq(t, "first balance after opening", late.Items[0].BalanceQty, "68")

	// Two pages of two: the running balance continues on page 2.
	p1 := must(s.StockLedger(f.Ctx, lf, PageReq{Limit: 2}))
	if len(p1.Items) != 2 || p1.NextCursor == "" {
		t.Fatalf("page 1: %d rows, cursor %q", len(p1.Items), p1.NextCursor)
	}
	p2 := must(s.StockLedger(f.Ctx, lf, PageReq{Limit: 2, Cursor: p1.NextCursor}))
	if len(p2.Items) != 2 || p2.NextCursor != "" {
		t.Fatalf("page 2: %d rows, cursor %q", len(p2.Items), p2.NextCursor)
	}
	eq(t, "page 2 balance", p2.Items[0].BalanceQty, "68")
	eq(t, "page 2 balance value", *p2.Items[0].BalanceValue, "17000")
	if p2.Totals != nil {
		t.Errorf("totals on page 2")
	}

	// The item is required; costs are hidden without inventory.cost.view.
	if _, err := s.StockLedger(f.Ctx, LedgerFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{}); err == nil {
		t.Errorf("ledger without an item accepted")
	}
	blind := must(s.StockLedger(as(f, PermInventory), lf, PageReq{}))
	if blind.Items[0].Value != nil || blind.Items[0].BalanceValue != nil || blind.Totals.(LedgerTotals).ClosingValue != nil {
		t.Errorf("cost shown without inventory.cost.view")
	}
	eq(t, "qty still shown", blind.Items[3].BalanceQty, "69")
}

// TestStockAgingReport: on-hand quantity spread over age buckets by receipt date.
func TestStockAgingReport(t *testing.T) {
	m := seedMonth(t)
	adjustShampoo(t, m)
	f := m.f
	s := &Service{Pool: f.Pool}

	ag := must(s.StockAging(f.Ctx, AgingFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(31)}, PageReq{}))
	sh, ok := pick(ag.Items, func(x AgingRow) bool { return x.ItemID == m.shampoo.ID })
	if !ok {
		t.Fatalf("no shampoo row: %+v", ag.Items)
	}
	eq(t, "aging qty", sh.Qty, "69")
	eq(t, "aging value", *sh.Value, "17250")
	if sh.OldestDate == nil || *sh.OldestDate != "2027-01-02" {
		t.Errorf("oldest receipt %v", sh.OldestDate)
	}
	if len(sh.Buckets) != 5 || sh.Buckets[0].Label != "0-30" || sh.Buckets[4].Label != "181+" {
		t.Fatalf("default buckets %+v", sh.Buckets)
	}
	eq(t, "all under 30 days", sh.Buckets[0].Qty, "69")
	if _, ok := pick(ag.Items, func(x AgingRow) bool { return x.ItemID == m.lamp.ID }); ok {
		t.Errorf("sold-out lamp listed")
	}
	at := ag.Totals.(AgingTotals)
	if at.AsOf != "2027-01-31" || len(at.Buckets) != 5 {
		t.Errorf("aging totals %+v", at)
	}

	// Buckets of 10 and 20 days: on-hand stock sits on the latest receipts first, so the found unit
	// (day 16, 15 days old) is 11-20 and the 68 left of the day-2 purchase (29 days) are 21+.
	ag = must(s.StockAging(f.Ctx, AgingFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(31), Edges: []int{10, 20}}, PageReq{}))
	sh, _ = pick(ag.Items, func(x AgingRow) bool { return x.ItemID == m.shampoo.ID })
	if len(sh.Buckets) != 3 {
		t.Fatalf("custom buckets %+v", sh.Buckets)
	}
	eq(t, "0-10", sh.Buckets[0].Qty, "0")
	eq(t, "11-20", sh.Buckets[1].Qty, "1")
	eq(t, "21+", sh.Buckets[2].Qty, "68")
	eq(t, "21+ value", *sh.Buckets[2].Value, "17000")

	// Header follows the buckets parameter.
	h := agingHeader(Params{"buckets": "10,20"})
	if len(h) != 6+2*3 || h[6] != "0-10 days qty" || h[11] != "21+ days value" {
		t.Errorf("aging header %v", h)
	}
	if _, err := parseEdges("20,10"); err == nil {
		t.Errorf("descending buckets accepted")
	}
}

// TestABCAndTurnoverReports: items ranked by sales or by consumption, and cost of goods used.
func TestABCAndTurnoverReports(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	s := &Service{Pool: f.Pool}

	// By sales: gift sets 17,500, shampoo 9,600 (cumulative 63% before it: A), lamp 500 (98%: C).
	abc := must(s.ABC(f.Ctx, ABCFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{}))
	if len(abc.Items) != 3 || abc.Items[0].ItemID != m.set.ID || abc.Items[1].ItemID != m.shampoo.ID || abc.Items[2].ItemID != m.lamp.ID {
		t.Fatalf("abc order %+v", abc.Items)
	}
	if abc.Items[0].Class != "A" || abc.Items[1].Class != "A" || abc.Items[2].Class != "C" {
		t.Errorf("abc classes %s %s %s", abc.Items[0].Class, abc.Items[1].Class, abc.Items[2].Class)
	}
	eq(t, "gift set value", *abc.Items[0].Value, "17500")
	eq(t, "gift set share", abc.Items[0].SharePct, "63.41")
	eq(t, "lamp cumulative", abc.Items[2].CumPct, "100")
	at := abc.Totals.(ABCTotals)
	if at.Basis != "sales" || at.Items != 3 || at.A != 2 || at.B != 0 || at.C != 1 {
		t.Errorf("abc totals %+v", at)
	}
	eq(t, "abc total", *at.Value, "27600")

	// By consumption (cost of sales and production use): necklace 12,000, gift sets 11,500,
	// shampoo 7,500, ring 6,000 are A; earrings 4,000 B; lamp 600, box 500, ribbon 100 C.
	abc = must(s.ABC(f.Ctx, ABCFilter{CompanyID: f.CompanyID, Range: jan(), Basis: "consumption"}, PageReq{}))
	at = abc.Totals.(ABCTotals)
	if at.Items != 8 || at.A != 4 || at.B != 1 || at.C != 3 || abc.Items[0].ItemID != m.necklace.ID {
		t.Errorf("abc by consumption %+v %+v", at, abc.Items)
	}
	eq(t, "consumption total", *at.Value, "42200")

	// Paging by value keeps the classes of the whole list.
	p1 := must(s.ABC(f.Ctx, ABCFilter{CompanyID: f.CompanyID, Range: jan(), Basis: "consumption"}, PageReq{Limit: 5}))
	p2 := must(s.ABC(f.Ctx, ABCFilter{CompanyID: f.CompanyID, Range: jan(), Basis: "consumption"}, PageReq{Limit: 5, Cursor: p1.NextCursor}))
	if len(p1.Items) != 5 || len(p2.Items) != 3 || p2.Items[0].Class != "C" || p2.Items[2].ItemID != m.ribbon.ID {
		t.Errorf("abc paging %d + %d", len(p1.Items), len(p2.Items))
	}
	if _, err := s.ABC(f.Ctx, ABCFilter{CompanyID: f.CompanyID, Range: jan(), APct: 90, BPct: 80}, PageReq{}); err == nil {
		t.Errorf("B below A accepted")
	}
	if _, err := s.ABC(f.Ctx, ABCFilter{CompanyID: f.CompanyID, Range: jan(), Basis: "weather"}, PageReq{}); err == nil {
		t.Errorf("unknown basis accepted")
	}

	// Turnover: cost of goods used per item.
	to := must(s.Turnover(f.Ctx, TurnoverFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{}))
	sh, ok := pick(to.Items, func(x TurnoverRow) bool { return x.ItemID == m.shampoo.ID })
	if !ok || sh.COGS == nil {
		t.Fatalf("no shampoo turnover: %+v", to.Items)
	}
	eq(t, "shampoo cogs", *sh.COGS, "7500")
	set, _ := pick(to.Items, func(x TurnoverRow) bool { return x.ItemID == m.set.ID })
	eq(t, "gift set cogs", *set.COGS, "11500")
	tt := to.Totals.(TurnoverTotals)
	eq(t, "turnover cogs", *tt.COGS, "42200")
	if tt.Days != 31 {
		t.Errorf("turnover days %d", tt.Days)
	}
	blind := must(s.Turnover(as(f, PermInventory), TurnoverFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{}))
	if blind.Items[0].COGS != nil {
		t.Errorf("turnover cost shown without inventory.cost.view")
	}
}

// TestAdjustmentsReport: adjustment lines with signed values, reasons and users; gains and losses
// in the totals.
func TestAdjustmentsReport(t *testing.T) {
	m := seedMonth(t)
	adjustShampoo(t, m)
	f := m.f
	s := &Service{Pool: f.Pool}

	adj := must(s.Adjustments(f.Ctx, AdjustmentFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{}))
	if len(adj.Items) != 2 {
		t.Fatalf("adjustment lines %d: %+v", len(adj.Items), adj.Items)
	}
	lost, found := adj.Items[0], adj.Items[1]
	if lost.Date != "2027-01-15" || lost.Status != "posted" || lost.ItemID != m.shampoo.ID || lost.Reason == nil || lost.DocNo == "" {
		t.Errorf("damaged line %+v", lost)
	}
	eq(t, "damaged qty", lost.QtyDelta, "-2")
	eq(t, "damaged value", *lost.Value, "-500")
	eq(t, "found qty", found.QtyDelta, "1")
	eq(t, "found value", *found.Value, "250")
	at := adj.Totals.(AdjustmentTotals)
	if at.Lines != 2 {
		t.Errorf("lines %d", at.Lines)
	}
	eq(t, "gain", *at.GainValue, "250")
	eq(t, "loss", *at.LossValue, "500")
	eq(t, "net", *at.NetValue, "-250")

	// Filter by reason: only the damaged line.
	damaged := firstID(t, f, `SELECT id FROM inventory.reason_codes WHERE code = 'DAMAGED'`)
	only := must(s.Adjustments(f.Ctx, AdjustmentFilter{CompanyID: f.CompanyID, Range: jan(), ReasonID: damaged}, PageReq{}))
	if len(only.Items) != 1 || only.Items[0].QtyDelta.String() != "-2" {
		t.Errorf("by reason %+v", only.Items)
	}
	// Filter by warehouse: a warehouse with nothing.
	none := must(s.Adjustments(f.Ctx, AdjustmentFilter{CompanyID: f.CompanyID, Range: jan(), WarehouseID: uuid.New()}, PageReq{}))
	if len(none.Items) != 0 {
		t.Errorf("other warehouse %+v", none.Items)
	}
	// Values hidden without inventory.cost.view.
	blind := must(s.Adjustments(as(f, PermInventory), AdjustmentFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{}))
	if blind.Items[0].Value != nil || blind.Totals.(AdjustmentTotals).LossValue != nil {
		t.Errorf("adjustment value shown without inventory.cost.view")
	}
	// One line per page.
	p1 := must(s.Adjustments(f.Ctx, AdjustmentFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{Limit: 1}))
	p2 := must(s.Adjustments(f.Ctx, AdjustmentFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{Limit: 1, Cursor: p1.NextCursor}))
	if len(p1.Items) != 1 || len(p2.Items) != 1 || p2.Items[0].Date != "2027-01-16" || p2.NextCursor != "" {
		t.Errorf("adjustment paging")
	}

	// The loss shows in profit.loss as a stock loss and in the cost reconciliation.
	loss := must(s.Losses(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: jan()}, LossStock, PageReq{}))
	if len(loss.Items) != 1 || loss.Items[0].Source != "stock" || loss.Items[0].Kind != "adjust_out" {
		t.Fatalf("stock losses %+v", loss.Items)
	}
	eq(t, "stock loss", loss.Items[0].Amount, "500")
	rec := must(s.CostReconciliation(f.Ctx, ProfitFilter{CompanyID: f.CompanyID, Range: jan()}, PageReq{}))
	lossLine, _ := pick(rec.Items, func(x ReconLine) bool { return x.Key == "loss" })
	gainLine, _ := pick(rec.Items, func(x ReconLine) bool { return x.Key == "gain" })
	eq(t, "recon loss", lossLine.Amount, "-500")
	eq(t, "recon gain", gainLine.Amount, "250")
	rt := rec.Totals.(ReconTotals)
	eq(t, "recon closing", rt.Closing, "28750")
	if len(rt.Checks) != 1 || !rt.Checks[0].OK {
		t.Errorf("stock = GL check %+v", rt.Checks)
	}
}
