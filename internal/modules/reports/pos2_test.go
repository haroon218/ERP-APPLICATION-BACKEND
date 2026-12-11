package reports

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// posDay: register R1 (line discounts up to 10%) on day 2, float 5,000; shampoo 250 cost, 320 price.
//
//	r1 2 pcs, cash 1,000 (640)          r4 1 pc, 20 off by the cashier (300, exact cash)
//	r2 3 pcs, card 500 + cash 500 (960)  r5 1 pc, 50 off by the owner, over the limit (270, cash)
//	r3 1 pc, wallet (320)                r6 1 pc, cash 500 (320), voided
//	one piece of r1 returned for cash (320); counted 6,300 against 6,350 expected: 50 short.
type posDay struct {
	f                  *testkit.Fixture
	term               pos.Terminal
	shift              pos.Shift
	r1, r4, r5, r6     pos.SaleResult
	shampoo            inventory.Item
	soldAt, beforeSold time.Time
}

func seedPOS(t *testing.T) *posDay {
	t.Helper()
	f := testkit.StandardCompany(t)
	ps := pos.New(f.Pool)
	p := &posDay{f: f}
	p.shampoo = f.Item(inventory.ItemInput{Code: "SH200", Name: "Shampoo 200ml", SalePrice: d("320")})
	f.Stock(p.shampoo.ID, uuid.Nil, d("100"), dec.Zero, d("25000"))
	limit := d("10")
	p.term = must(ps.CreateTerminal(f.Ctx, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID, MaxLineDiscountPct: &limit,
		VarianceThreshold: d("20")})) // the -50 variance at close needs (self-)approval
	p.shift = must(ps.OpenShift(f.Ctx, pos.OpenShiftInput{TerminalID: p.term.ID, OpeningFloat: d("5000"), Date: testkit.Day(2)}))
	lines := func(qty, discount string) []sales.SaleLine {
		return []sales.SaleLine{{ItemID: p.shampoo.ID, Qty: d(qty), Discount: d(discount)}}
	}
	tender := func(method, amount string) sales.Tender {
		x := sales.Tender{Method: method}
		if amount != "" {
			x.Amount = d(amount)
		}
		return x
	}
	cashier := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{pos.PermSaleCreate: true, sales.PermDiscountApply: true}})
	p.beforeSold = time.Now()
	p.r1 = must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: p.shift.ID, Lines: lines("2", "0"), Tenders: []sales.Tender{tender("cash", "1000")}}))
	must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: p.shift.ID, Lines: lines("3", "0"), Tenders: []sales.Tender{tender("card", "500"), tender("cash", "500")}}))
	must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: p.shift.ID, Lines: lines("1", "0"), Tenders: []sales.Tender{tender("wallet", "320")}}))
	p.r4 = must(ps.Sell(cashier, pos.SaleInput{ShiftID: p.shift.ID, Lines: lines("1", "20"), Tenders: []sales.Tender{tender("cash", "")}}))
	p.r5 = must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: p.shift.ID, Lines: lines("1", "50"), Tenders: []sales.Tender{tender("cash", "")}}))
	p.r6 = must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: p.shift.ID, Lines: lines("1", "0"), Tenders: []sales.Tender{tender("cash", "500")}}))
	p.soldAt = time.Now()
	if err := ps.Void(f.Ctx, pos.VoidInput{InvoiceID: p.r6.ID, Reason: "Customer changed mind"}); err != nil {
		t.Fatal(err)
	}
	must(ps.Return(f.Ctx, pos.ReturnInput{ShiftID: p.shift.ID, ReceiptNo: p.r1.DocNo, Lines: []pos.ReturnLine{{LineNo: 1, Qty: d("1")}}, Reason: "Wrong size"}))
	closed := must(ps.CloseShift(f.Ctx, pos.CloseShiftInput{ShiftID: p.shift.ID, Denominations: []pos.Denomination{
		{Value: d("5000"), Count: 1}, {Value: d("1000"), Count: 1}, {Value: d("100"), Count: 3}}}))
	eq(t, "expected cash", *closed.Shift.ExpectedCash, "6350")
	eq(t, "variance", *closed.Shift.Variance, "-50")
	f.AssertInvariants()
	return p
}

func day2() Range { return Range{From: testkit.Day(2), To: testkit.Day(2)} }

func TestPOSReports(t *testing.T) {
	p := seedPOS(t)
	f := p.f
	s := &Service{Pool: f.Pool}

	// Daily summary: five receipts (2,490 after 70 of discounts), one return of 320, one void.
	ds := must(s.POSDailySummary(f.Ctx, POSFilter{Range: jan()}, PageReq{}))
	if len(ds.Items) != 1 || ds.Items[0].Date != "2027-01-02" || ds.Items[0].TerminalCode != "R1" || ds.Items[0].Receipts != 5 || ds.Items[0].Voids != 1 {
		t.Fatalf("daily summary %+v", ds.Items)
	}
	x := ds.Items[0]
	eq(t, "discounts", x.Discounts, "70")
	eq(t, "sales", x.Sales, "2490")
	eq(t, "returns", x.Returns, "320")
	eq(t, "net", x.Net, "2170")
	eq(t, "void total", x.VoidTotal, "320")
	eq(t, "tax", x.Tax, "0")
	dt := ds.Totals.(POSDailyTotals)
	if dt.Receipts != 5 || dt.Voids != 1 {
		t.Errorf("daily totals %+v", dt)
	}
	eq(t, "total net", dt.Net, "2170")

	// Shift variance.
	sv := must(s.ShiftVariance(f.Ctx, POSFilter{Range: jan()}, PageReq{}))
	if len(sv.Items) != 1 || sv.Items[0].ShiftID != p.shift.ID || sv.Items[0].BusinessDate != "2027-01-02" || sv.Items[0].ClosedBy == nil || *sv.Items[0].ClosedBy != "Owner" {
		t.Fatalf("shift variance %+v", sv.Items)
	}
	eq(t, "expected", *sv.Items[0].Expected, "6350")
	eq(t, "counted", *sv.Items[0].Counted, "6300")
	eq(t, "shift variance", *sv.Items[0].Variance, "-50")
	st := sv.Totals.(ShiftVarianceTotals)
	eq(t, "short", st.Short, "50")
	eq(t, "over", st.Over, "0")

	// Payment methods: cash 640 + 460 + 300 + 270 = 1,670; card 500; wallet 320.
	pm := must(s.POSPaymentMethods(f.Ctx, POSFilter{Range: day2()}, PageReq{Limit: 2}))
	if len(pm.Items) != 2 || pm.Items[0].Method != "card" || pm.Items[1].Method != "cash" || pm.NextCursor == "" {
		t.Fatalf("payment methods %+v", pm.Items)
	}
	eq(t, "card", pm.Items[0].Amount, "500")
	eq(t, "cash", pm.Items[1].Amount, "1670")
	eq(t, "cash share", *pm.Items[1].SharePct, "67.07")
	if pm.Items[1].Receipts != 4 || pm.Items[1].Payments != 4 {
		t.Errorf("cash counts %+v", pm.Items[1])
	}
	eq(t, "tendered total", pm.Totals.(PaymentMethodTotals).Amount, "2490")
	pm = must(s.POSPaymentMethods(f.Ctx, POSFilter{Range: day2()}, PageReq{Cursor: pm.NextCursor, Limit: 2}))
	if len(pm.Items) != 1 || pm.Items[0].Method != "wallet" || pm.NextCursor != "" {
		t.Fatalf("payment methods page 2 %+v", pm.Items)
	}
	eq(t, "wallet", pm.Items[0].Amount, "320")

	// Cashier performance: one cashier.
	cp := must(s.CashierPerformance(f.Ctx, POSFilter{Range: day2()}, PageReq{}))
	if len(cp.Items) != 1 || cp.Items[0].Name != "Owner" || cp.Items[0].Receipts != 5 || cp.Items[0].Voids != 1 {
		t.Fatalf("cashiers %+v", cp.Items)
	}
	eq(t, "items", cp.Items[0].Items, "8")
	eq(t, "revenue", cp.Items[0].Revenue, "2490")
	eq(t, "avg basket", *cp.Items[0].AvgBasket, "498")
	eq(t, "cashier discounts", cp.Items[0].Discounts, "70")
	eq(t, "cashier voids", cp.Items[0].VoidTotal, "320")

	// Voids, discounts and overrides.
	va := must(s.VoidDiscountAudit(f.Ctx, POSFilter{Range: day2()}, "", PageReq{}))
	got := map[string]VoidAuditRow{}
	for _, r := range va.Items {
		got[r.Action] = r
	}
	if len(va.Items) != 4 || len(got) != 4 {
		t.Fatalf("void/discount audit %+v", va.Items)
	}
	if r := got["discount"]; r.Receipt != p.r4.DocNo || r.ApprovedBy != nil || r.LineNo == nil || *r.LineNo != 1 {
		t.Errorf("discount %+v", r)
	}
	eq(t, "discount", *got["discount"].Amount, "20")
	if r := got["discount_override"]; r.Receipt != p.r5.DocNo || r.ApprovedBy == nil || *r.ApprovedBy != "Owner" {
		t.Errorf("override %+v", r)
	}
	eq(t, "override discount", *got["discount_override"].Amount, "50")
	if r := got["void"]; r.Receipt != p.r6.DocNo || r.Reason == nil || *r.Reason != "Customer changed mind" || r.By == nil || *r.By != "Owner" {
		t.Errorf("void %+v", r)
	}
	eq(t, "void amount", *got["void"].Amount, "320")
	if r := got["variance_override"]; r.Receipt != "R1 #1" || r.ApprovedBy == nil {
		t.Errorf("variance override %+v", r)
	}
	eq(t, "variance amount", *got["variance_override"].Amount, "-50")
	if only := must(s.VoidDiscountAudit(f.Ctx, POSFilter{Range: day2()}, "void", PageReq{})); len(only.Items) != 1 {
		t.Errorf("voids only %+v", only.Items)
	}

	// Heat map: every receipt was rung up now, in the company's time zone (Asia/Karachi, UTC+5).
	hm := must(s.POSHourlyHeatmap(f.Ctx, POSFilter{Range: day2()}, PageReq{}))
	ht := hm.Totals.(POSHeatTotals)
	if ht.Receipts != 5 || ht.Peak == nil {
		t.Fatalf("heat map %+v %+v", hm.Items, ht)
	}
	eq(t, "heat revenue", ht.Revenue, "2490")
	pkt := time.FixedZone("PKT", 5*3600)
	cell := func(at time.Time) (int, int) {
		l := at.In(pkt)
		wd := int(l.Weekday())
		if wd == 0 {
			wd = 7
		}
		return wd, l.Hour()
	}
	w1, h1 := cell(p.beforeSold)
	w2, h2 := cell(p.soldAt)
	for _, c := range hm.Items {
		if (c.Weekday != w1 || c.Hour != h1) && (c.Weekday != w2 || c.Hour != h2) {
			t.Errorf("heat cell %+v outside %d/%d..%d/%d", c, w1, h1, w2, h2)
		}
	}
}

// TestAuditReports: what users did, field-by-field history, sign-ins, cancelled documents.
func TestAuditReports(t *testing.T) {
	p := seedPOS(t)
	f := p.f
	s := &Service{Pool: f.Pool}
	rg := realDays()

	// A document with a known history: created, then two fields changed.
	doc := ids.New()
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		if err := audit.Write(ctx, tx, "test.doc", doc, audit.ActionCreate, nil, map[string]any{"doc_no": "TD-1", "qty": 1}); err != nil {
			return err
		}
		return audit.Write(ctx, tx, "test.doc", doc, audit.ActionUpdate, map[string]any{"doc_no": "TD-1", "qty": 1, "note": "a"},
			map[string]any{"doc_no": "TD-1", "qty": 2, "note": "a", "paid": true})
	})
	dh := must(s.DocumentHistory(f.Ctx, uuid.Nil, "test.doc", doc, PageReq{Limit: 2}))
	all := dh.Items
	for next := dh.NextCursor; next != ""; {
		pg := must(s.DocumentHistory(f.Ctx, uuid.Nil, "test.doc", doc, PageReq{Cursor: next, Limit: 2}))
		all, next = append(all, pg.Items...), pg.NextCursor
	}
	// create: doc_no, qty; update: paid (new), qty (1 → 2). note did not change.
	if len(all) != 4 || all[0].Action != "create" || all[0].Field != "doc_no" || all[1].Field != "qty" ||
		all[2].Action != "update" || all[2].Field != "paid" || all[3].Field != "qty" || all[0].User == nil || *all[0].User != "Owner" {
		t.Fatalf("history %+v", all)
	}
	if string(all[3].Before) != "1" || string(all[3].After) != "2" || all[2].Before != nil || string(all[2].After) != "true" {
		t.Errorf("qty/paid change %s→%s, %s→%s", all[3].Before, all[3].After, all[2].Before, all[2].After)
	}
	if _, err := s.DocumentHistory(f.Ctx, uuid.Nil, "test.doc", uuid.Nil, PageReq{}); err == nil {
		t.Error("history without a document id")
	}

	// User activity, filtered to the test document.
	ua := must(s.UserActivity(f.Ctx, AuditFilter{Range: rg, Entity: "test.doc"}, PageReq{}))
	if len(ua.Items) != 2 || ua.Items[0].Action != "update" || ua.Items[1].Action != "create" || ua.Items[0].Document == nil || *ua.Items[0].Document != "TD-1" {
		t.Fatalf("activity %+v", ua.Items)
	}
	if at := ua.Totals.(ActivityTotals); at.Events != 2 || at.Users != 1 {
		t.Errorf("activity totals %+v", at)
	}
	everything := must(s.UserActivity(f.Ctx, AuditFilter{Range: rg, UserID: f.UserID}, PageReq{}))
	if everything.Totals.(ActivityTotals).Events < 8 {
		t.Errorf("owner did %d things", everything.Totals.(ActivityTotals).Events)
	}
	// Last year's range sees nothing.
	if old := must(s.UserActivity(f.Ctx, AuditFilter{Range: Range{From: rg.From.AddDate(-1, 0, 0), To: rg.To.AddDate(-1, 0, 0)}}, PageReq{})); len(old.Items) != 0 {
		t.Errorf("last year %+v", old.Items)
	}

	// Sign-ins: one success, one failure, one waiting for the second factor.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		for i, r := range []struct {
			ok     bool
			reason any
		}{{true, nil}, {false, "bad_password"}, {false, "mfa_pending"}} {
			if _, err := tx.Exec(ctx, `INSERT INTO audit.login_history (id, tenant_id, user_id, email, occurred_at, ip, user_agent, success, reason)
				VALUES ($1, $2, $3, 'owner@test.local', now() - make_interval(mins => $4), '10.0.0.1', 'Firefox', $5, $6)`,
				ids.New(), f.TenantID, f.UserID, 10-i, r.ok, r.reason); err != nil {
				return err
			}
		}
		return nil
	})
	lh := must(s.LoginHistory(f.Ctx, AuditFilter{Range: rg}, nil, PageReq{}))
	if len(lh.Items) != 3 || lh.Items[0].Result != "mfa_pending" || lh.Items[1].Result != "failed" || lh.Items[2].Result != "success" {
		t.Fatalf("logins %+v", lh.Items)
	}
	if lh.Items[0].Reason == nil || *lh.Items[0].Reason != "mfa_pending" || lh.Items[0].User == nil || *lh.Items[0].User != "Owner" {
		t.Errorf("newest login %+v", lh.Items[0])
	}
	if lt := lh.Totals.(LoginTotals); lt.Attempts != 3 || lt.Failed != 2 {
		t.Errorf("login totals %+v", lt)
	}
	no := false
	if failed := must(s.LoginHistory(f.Ctx, AuditFilter{Range: rg}, &no, PageReq{})); len(failed.Items) != 2 {
		t.Errorf("failed logins %+v", failed.Items)
	}

	// Cancelled documents: the voided receipt, recorded by the pos module and by the sales module.
	dv := must(s.DeletedVoided(f.Ctx, AuditFilter{Range: rg}, PageReq{}))
	byEntity := map[string]DeletedRow{}
	for _, r := range dv.Items {
		if r.Action != "cancel" || r.EntityID == nil || *r.EntityID != p.r6.ID {
			t.Errorf("cancelled row %+v", r)
		}
		byEntity[r.Entity] = r
	}
	if len(dv.Items) != 2 || byEntity["pos.receipt"].Reason == nil || *byEntity["pos.receipt"].Reason != "Customer changed mind" ||
		byEntity["sales.invoice"].Document == nil || *byEntity["sales.invoice"].Document != p.r6.DocNo {
		raw, _ := json.Marshal(dv.Items)
		t.Fatalf("deleted/voided %s", raw)
	}
	if dt := dv.Totals.(DeletedTotals); dt.Cancelled != 2 || dt.Deleted != 0 {
		t.Errorf("deleted totals %+v", dt)
	}
}
