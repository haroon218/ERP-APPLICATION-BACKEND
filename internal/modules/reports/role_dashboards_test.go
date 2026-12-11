package reports

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
	"github.com/erp/erp/internal/testkit"
)

// Role dashboards (cashier, storekeeper, accountant): figures, drill targets the caller may
// open, and the permission of each role.

func dashTile(t *testing.T, tiles []Tile, key string) Tile {
	t.Helper()
	for _, x := range tiles {
		if x.Key == key {
			return x
		}
	}
	t.Fatalf("no tile %s in %+v", key, tiles)
	return Tile{}
}

func dashGet[T any](t *testing.T, h http.Handler, ctx context.Context, path string) (T, int) {
	t.Helper()
	var out T
	rec := call(t, h, ctx, path)
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v: %s", path, err, rec.Body.String())
		}
	}
	return out, rec.Code
}

func TestCashierDashboard(t *testing.T) {
	f := testkit.StandardCompany(t)
	ps := pos.New(f.Pool)
	shampoo := f.Item(inventory.ItemInput{Code: "SH", Name: "Shampoo", SalePrice: d("320")})
	f.Stock(shampoo.ID, uuid.Nil, d("50"), dec.Zero, d("12500"))
	term := must(ps.CreateTerminal(f.Ctx, pos.TerminalInput{Code: "R1", Name: "Register 1", WarehouseID: f.WarehouseID}))
	shift := must(ps.OpenShift(f.Ctx, pos.OpenShiftInput{TerminalID: term.ID, OpeningFloat: d("5000"), Date: testkit.Day(2)}))
	sale := func(qty, method, amount string) pos.SaleResult {
		return must(ps.Sell(f.Ctx, pos.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{{ItemID: shampoo.ID, Qty: d(qty)}},
			Tenders: []sales.Tender{{Method: method, Amount: d(amount)}}}))
	}
	sale("2", "cash", "640")
	sale("3", "card", "960")
	voided := sale("1", "cash", "320")
	if err := ps.Void(f.Ctx, pos.VoidInput{InvoiceID: voided.ID, Reason: "Customer changed mind"}); err != nil {
		t.Fatal(err)
	}
	x := must(ps.XReport(f.Ctx, shift.ID))
	h := newRoot(f)

	// The cashier: their open shift's X report and their day.
	cashier := as(f, PermPOS)
	got, code := dashGet[CashierDashboard](t, h, cashier, "/dashboards/cashier?date=2027-01-02")
	if code != http.StatusOK {
		t.Fatalf("cashier dashboard %d", code)
	}
	if got.Role != "cashier" || got.Date != "2027-01-02" || got.Shift == nil || got.Shift.ShiftID != shift.ID || got.Shift.Kind != "x" {
		t.Fatalf("cashier dashboard %+v", got)
	}
	eq(t, "shift expected cash", got.Shift.ExpectedCash, x.ExpectedCash.String())
	eq(t, "shift net sales", got.Shift.NetSales, x.NetSales.String())
	eq(t, "expected cash", got.Shift.ExpectedCash, "5640") // 5,000 float + 640 cash (the void gave its 320 back)
	receipts := dashTile(t, got.Tiles, "receipts")
	eq(t, "receipts", receipts.Value, "2")
	if receipts.Drill == nil || receipts.Drill.Report != "pos.cashier_performance" || receipts.Drill.Params["user_id"] != f.UserID.String() ||
		receipts.Drill.Params["from"] != "2027-01-02" {
		t.Errorf("receipts drill %+v", receipts.Drill)
	}
	eq(t, "sales today", dashTile(t, got.Tiles, "sales").Value, "1600")
	voids := dashTile(t, got.Tiles, "voids")
	eq(t, "voids", voids.Value, "1")
	if !voids.Alert || voids.Note != "320" {
		t.Errorf("voids tile %+v", voids)
	}
	if r := dashTile(t, got.Tiles, "returns"); r.Drill != nil { // sales.returns needs reports.sales.view
		t.Errorf("returns drill offered to a cashier %+v", r.Drill)
	}
	drawer := dashTile(t, got.Tiles, "expected_cash")
	eq(t, "drawer", drawer.Value, "5640")
	if drawer.Drill == nil || drawer.Drill.DocType != "pos.shift" || drawer.Drill.DocID != shift.ID.String() {
		t.Errorf("drawer drill %+v", drawer.Drill)
	}

	// The same under /reports/dashboards.
	if _, code := dashGet[CashierDashboard](t, h, cashier, "/reports/dashboards/cashier?date=2027-01-02"); code != http.StatusOK {
		t.Errorf("/reports/dashboards/cashier: %d", code)
	}
	// Another cashier has no shift open and sold nothing.
	other := asUser(f, addUser(f, "Other cashier"), PermPOS)
	empty, _ := dashGet[CashierDashboard](t, h, other, "/dashboards/cashier?date=2027-01-02")
	if empty.Shift != nil || !dashTile(t, empty.Tiles, "receipts").Value.IsZero() {
		t.Errorf("other cashier %+v", empty)
	}
	// A storekeeper may not open the cashier's dashboard.
	if _, code := dashGet[CashierDashboard](t, h, as(f, PermInventory, PermWMS), "/dashboards/cashier"); code != http.StatusForbidden {
		t.Errorf("storekeeper on the cashier dashboard: %d", code)
	}
}

func TestStorekeeperDashboard(t *testing.T) {
	m := seedPurchases(t)
	f := m.f
	ps := &purchase.Service{Pool: f.Pool}
	ws := &wms.Service{Pool: f.Pool}

	// A fourth order, promised for day 4 and not received: late on day 6.
	exp := testkit.Day(4)
	po4 := must(ps.CreateOrder(f.Ctx, purchase.OrderInput{VendorID: m.alpha, Date: testkit.Day(2), ExpectedDate: &exp,
		Lines: []purchase.OrderLineInput{{ItemID: m.bolt.ID, Qty: d("5"), UnitPrice: d("50")}}}))
	must(ps.SetOrderStatus(f.Ctx, po4.ID, purchase.ActionSubmit, po4.Version, ""))
	must(ps.SetOrderStatus(f.Ctx, po4.ID, purchase.ActionApprove, 0, ""))

	// Stock: an item below its reorder level, a lot expiring on day 20.
	low := f.Item(inventory.ItemInput{Code: "LOW", Name: "Low item", Uom: "pcs", ReorderLevel: pd("50")})
	f.Stock(low.ID, uuid.Nil, d("20"), dec.Zero, d("200"))
	milk := f.Item(inventory.ItemInput{Code: "MILK", Name: "Milk", Uom: "pcs"})
	lot := f.Lot(milk.ID, "L-1", dec.Zero)
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE inventory.lots SET expiry_date = $2 WHERE id = $1`, lot, testkit.Day(20))
		return err
	})
	f.Stock(milk.ID, lot, d("10"), dec.Zero, d("100"))

	// Warehouse work: putaway waiting, a short pick and an open pick, a carton not shipped, and a
	// cycle count of two lines, one exact.
	p1 := wmsBin(t, f, ws, "P-01", wms.BinPick, 1, nil)
	stg := wmsBin(t, f, ws, "STG", wms.BinStaging, 99, nil)
	rcv := wmsBin(t, f, ws, "RCV", wms.BinReceiving, 0, nil)
	b1 := wmsBin(t, f, ws, "B-01", wms.BinBulk, 2, nil)
	wmsBin(t, f, ws, "B-02", wms.BinBulk, 3, nil)
	sp := f.Item(inventory.ItemInput{Code: "SP", Name: "Spice", Uom: "pcs"})
	pa := f.Item(inventory.ItemInput{Code: "PA", Name: "Pasta", Uom: "pcs"})
	cb := f.Item(inventory.ItemInput{Code: "CB", Name: "Butter", Uom: "pcs"})
	f.Stock(sp.ID, uuid.Nil, d("10"), dec.Zero, d("100"))
	placeIn(f, p1.ID, sp.ID, "10")
	f.Stock(pa.ID, uuid.Nil, d("20"), dec.Zero, d("200"))
	placeIn(f, rcv.ID, pa.ID, "20")
	f.Stock(cb.ID, uuid.Nil, d("50"), dec.Zero, d("200"))
	placeIn(f, b1.ID, cb.ID, "50")
	placeIn(f, b1.ID, m.bolt.ID, "10")
	must(ws.CreatePutawayTasks(f.Ctx, wms.PutawayInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, FromBinID: rcv.ID,
		Lines: []wms.PutawayLine{{ItemID: pa.ID, Qty: d("12")}}}))
	order1, order2 := ids.New(), ids.New()
	picks := func(order uuid.UUID, qty string) wms.PickPlan {
		return must(ws.CreatePicks(f.Ctx, wms.PickRequest{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, StagingBinID: stg.ID,
			Orders: []wms.PickOrder{{SourceType: wms.SourceSalesOrder, SourceID: order, Lines: []wms.PickLine{{LineID: ids.New(), ItemID: sp.ID, Qty: d(qty)}}}}}))
	}
	plan := picks(order1, "12")
	must(ws.ConfirmTask(f.Ctx, wms.ConfirmInput{TaskID: plan.Tasks[0].ID, Qty: d("7"), Short: true}))
	picks(order2, "2")
	must(ws.Pack(f.Ctx, wms.PackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, SourceType: wms.SourceSalesOrder, SourceID: order1, BinID: stg.ID,
		CartonType: "BOX-M", Lines: []wms.PackLine{{ItemID: sp.ID, Qty: d("7")}}}))
	cnt := must(ws.CreateCount(f.Ctx, wms.CountInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(5), Kind: "cycle",
		TolerancePct: d("10"), BinIDs: []uuid.UUID{b1.ID}}))
	for _, l := range must(ws.CountSheet(f.Ctx, cnt.ID)) {
		qty := "10"
		if l.ItemID == cb.ID {
			qty = "48"
		}
		must(ws.RecordCount(f.Ctx, wms.CountEntry{CountID: cnt.ID, LineID: l.LineID, Qty: d(qty)}))
	}
	must(ws.PostCount(f.Ctx, cnt.ID, testkit.Day(5)))

	s := &Service{Pool: f.Pool}
	putaway := must(s.PutawayPending(f.Ctx, PutawayPendingFilter{}, PageReq{})).Totals.(PutawayPendingTotals)
	h := newRoot(f)
	keeper := as(f, PermInventory, PermWMS)

	// Day 6: one receipt (PO-2's nuts), two order lines to receive (one late), the warehouse queue.
	got, code := dashGet[StorekeeperDashboard](t, h, keeper, "/dashboards/storekeeper?date=2027-01-06")
	if code != http.StatusOK {
		t.Fatalf("storekeeper dashboard %d", code)
	}
	value := func(key, want string) Tile {
		t.Helper()
		x := dashTile(t, got.Tiles, key)
		eq(t, key, x.Value, want)
		return x
	}
	value("receipts", "1")
	expected := value("expected", "2")
	if !expected.Alert || expected.Note != "1 late" || expected.Drill != nil { // purchase.pending_grn needs reports.purchase.view
		t.Errorf("expected tile %+v", expected)
	}
	pt := value("putaway", dec.I(putaway.Tasks).String())
	if putaway.Tasks == 0 || pt.Drill == nil || pt.Drill.Report != "wms.putaway_pending" {
		t.Errorf("putaway tile %+v (report %+v)", pt, putaway)
	}
	value("to_pick", "1")
	value("to_dispatch", "1")
	value("in_transit", "0")
	lowTile := value("low_stock", "1")
	if !lowTile.Alert || lowTile.Drill == nil || lowTile.Drill.Report != "stock.on_hand" || lowTile.Drill.Params["below_reorder"] != "true" {
		t.Errorf("low stock tile %+v", lowTile)
	}
	value("expiring", "1")
	acc := value("count_accuracy", "50")
	if acc.Note != "2 lines counted" || acc.Drill == nil || acc.Drill.Report != "wms.count_variance" {
		t.Errorf("count accuracy %+v", acc)
	}
	// The drill targets run for the storekeeper.
	for _, x := range got.Tiles {
		if x.Drill == nil {
			continue
		}
		q := make(map[string][]string)
		for k, v := range x.Drill.Params {
			q[k] = []string{v}
		}
		engineRunReport(t, h, keeper, x.Drill.Report, q)
	}

	// Today (real clock): the short pick and the owner's finished tasks.
	today := time.Now().UTC().Format("2006-01-02")
	now, _ := dashGet[StorekeeperDashboard](t, h, keeper, "/dashboards/storekeeper?date="+today)
	if pick := dashTile(t, now.Tiles, "to_pick"); !pick.Alert || pick.Note != "1 short today" {
		t.Errorf("pick tile today %+v", pick)
	}
	owner := false
	for _, w := range now.Workers {
		if w.UserID == f.UserID && w.Name == "Owner" && w.DoneToday >= 1 {
			owner = true
		}
	}
	if !owner {
		t.Errorf("workers %+v", now.Workers)
	}

	// Another warehouse shows nothing of this one.
	elsewhere, _ := dashGet[StorekeeperDashboard](t, h, keeper, "/dashboards/storekeeper?date=2027-01-06&warehouse_id="+ids.New().String())
	for _, x := range elsewhere.Tiles {
		if x.Key != "count_accuracy" && !x.Value.IsZero() {
			t.Errorf("other warehouse tile %+v", x)
		}
	}
	// A cashier may not open it; a warehouse outside the caller's scope is refused.
	if _, code := dashGet[StorekeeperDashboard](t, h, as(f, PermPOS), "/dashboards/storekeeper"); code != http.StatusForbidden {
		t.Errorf("cashier on the storekeeper dashboard: %d", code)
	}
}

func TestAccountantDashboard(t *testing.T) {
	m := seedMonth(t)
	f := m.f
	h := newRoot(f)
	accountant := as(f, PermAcct, PermCredit, PermCostView)

	got, code := dashGet[AccountantDashboard](t, h, accountant, "/dashboards/accountant?as_of=2027-01-31")
	if code != http.StatusOK {
		t.Fatalf("accountant dashboard %d", code)
	}
	value := func(d AccountantDashboard, key, want string) Tile {
		t.Helper()
		x := dashTile(t, d.Tiles, key)
		eq(t, key, x.Value, want)
		return x
	}
	value(got, "cash", f.AccountBalance("1100").String())
	value(got, "bank", f.AccountBalance("1200").String())
	ar := value(got, "receivables", "2500")
	if ar.Drill == nil || ar.Drill.Report != "acct.ar_aging" || ar.Drill.Params["as_of"] != "2027-01-31" {
		t.Errorf("receivables drill %+v", ar.Drill)
	}
	overdue := value(got, "overdue", "2500") // Ali's balance was due on day 28
	if !overdue.Alert || overdue.Drill == nil || overdue.Drill.Report != "credit.due_overdue" {
		t.Errorf("overdue tile %+v", overdue)
	}
	value(got, "payables", "4000") // Vendor B's earrings
	value(got, "payables_due", "4000")
	value(got, "net_sales", "27600")
	value(got, "net_profit", "5500")
	if len(got.Checks) != 4 {
		t.Fatalf("checks %+v", got.Checks)
	}
	for _, c := range got.Checks {
		if !c.OK {
			t.Errorf("check %+v", c)
		}
	}
	if failed := value(got, "checks_failed", "0"); failed.Alert {
		t.Errorf("checks tile %+v", failed)
	}

	// A receivable with no open item behind it: the AR check fails and the tile turns red.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := acct.Post(ctx, tx, acct.Journal{CompanyID: f.CompanyID, Date: testkit.Day(15), Kind: "manual",
			SourceType: "test.stray", SourceID: uuid.Must(uuid.NewV7()), Memo: "Stray receivable",
			Lines: []acct.Line{{AccountCode: "1300", Debit: d("70")}, {AccountCode: "1100", Credit: d("70")}}})
		return err
	})
	got, _ = dashGet[AccountantDashboard](t, h, accountant, "/dashboards/accountant?as_of=2027-01-31")
	if failed := value(got, "checks_failed", "1"); !failed.Alert {
		t.Errorf("checks tile after the stray posting %+v", failed)
	}
	for _, c := range got.Checks {
		if c.OK == (c.Name == "receivables_equal_gl") {
			t.Errorf("check after the stray posting %+v", c)
		}
	}

	// Without reports.credit.view the overdue tile has no drill; a storekeeper is refused.
	plain, _ := dashGet[AccountantDashboard](t, h, as(f, PermAcct), "/dashboards/accountant?as_of=2027-01-31")
	if dashTile(t, plain.Tiles, "overdue").Drill != nil {
		t.Errorf("overdue drill without reports.credit.view")
	}
	if _, code := dashGet[AccountantDashboard](t, h, as(f, PermInventory, PermWMS), "/dashboards/accountant"); code != http.StatusForbidden {
		t.Errorf("storekeeper on the accountant dashboard: %d", code)
	}
	if _, code := dashGet[AccountantDashboard](t, h, accountant, "/reports/dashboards/accountant?as_of=2027-01-31"); code != http.StatusOK {
		t.Errorf("/reports/dashboards/accountant: %d", code)
	}
}
