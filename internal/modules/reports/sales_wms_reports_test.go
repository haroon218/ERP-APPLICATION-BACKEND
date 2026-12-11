package reports

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// TestSalesDocumentReports: pending orders, deliveries waiting for an invoice, returns, discounts
// and commissions (doc 13 §3.5) on one January:
//
//	Day 3  SO-1 Ali: widget 10 × 100, gadget 5 × 200, promised day 10
//	Day 4  deliver 6 widgets of SO-1 (D-1); day 6 invoice SO-1 (takes D-1)
//	Day 5  SO-2 Bano: widget 3 × 100; day 6 delivered whole (D-2), not invoiced
//	Day 8  deliver 2 more widgets of SO-1 (D-3), not invoiced
//	Day 9  Sara sells Bano 4 widgets × 100 less 40 and a gadget free; Sara earns 5 % of revenue
//	Day 12 Bano returns 1 widget (90 back, cost 60); Sara's commission gives back 4.50
func TestSalesDocumentReports(t *testing.T) {
	f := testkit.StandardCompany(t)
	ss := &sales.Service{Pool: f.Pool}
	s := &Service{Pool: f.Pool}
	widget := f.Item(inventory.ItemInput{Code: "WA", Name: "Widget", Uom: "pcs", SalePrice: d("100")})
	gadget := f.Item(inventory.ItemInput{Code: "GB", Name: "Gadget", Uom: "pcs", SalePrice: d("200")})
	f.Stock(widget.ID, uuid.Nil, d("100"), dec.Zero, d("6000"))
	f.Stock(gadget.ID, uuid.Nil, d("50"), dec.Zero, d("6000"))
	ali, bano := f.Customer("Ali", d("100000"), 30), f.Customer("Bano", d("100000"), 30)
	sara := addUser(f, "Sara")
	price := func(v string) *dec.Decimal { x := d(v); return &x }

	so1 := must(ss.CreateSalesOrder(f.Ctx, sales.OrderInput{CustomerID: ali, WarehouseID: f.WarehouseID, Date: testkit.Day(3), ExpectedDate: testkit.Day(10),
		Lines: []sales.OrderLine{{ItemID: widget.ID, Qty: d("10"), UnitPrice: price("100")}, {ItemID: gadget.ID, Qty: d("5"), UnitPrice: price("200")}}}))
	must(ss.DeliverOrder(f.Ctx, sales.DeliveryInput{OrderID: so1.ID, Date: testkit.Day(4), Lines: []sales.DeliveryLine{{OrderLineID: so1.Lines[0].ID, Qty: d("6")}}}))
	so2 := must(ss.CreateSalesOrder(f.Ctx, sales.OrderInput{CustomerID: bano, WarehouseID: f.WarehouseID, Date: testkit.Day(5),
		Lines: []sales.OrderLine{{ItemID: widget.ID, Qty: d("3"), UnitPrice: price("100")}}}))
	must(ss.InvoiceOrder(f.Ctx, sales.OrderInvoiceInput{OrderID: so1.ID, Date: testkit.Day(6)}))
	d2 := must(ss.DeliverOrder(f.Ctx, sales.DeliveryInput{OrderID: so2.ID, Date: testkit.Day(6)}))
	d3 := must(ss.DeliverOrder(f.Ctx, sales.DeliveryInput{OrderID: so1.ID, Date: testkit.Day(8), Lines: []sales.DeliveryLine{{OrderLineID: so1.Lines[0].ID, Qty: d("2")}}}))

	must(ss.CreateCommissionRule(f.Ctx, sales.CommissionRuleInput{Name: "Sara", SalespersonID: sara, Rate: d("5")}))
	sale := sell(t, f, sales.SaleInput{CustomerID: bano, SalespersonID: sara, Date: testkit.Day(9), Lines: []sales.SaleLine{
		{ItemID: widget.ID, Qty: d("4"), UnitPrice: price("100"), Discount: d("40")}, {ItemID: gadget.ID, Qty: d("1"), IsFree: true}}})
	ret := must(ss.CreateReturn(f.Ctx, sales.ReturnInput{InvoiceID: sale.ID, Date: testkit.Day(12), Reason: "damaged",
		Lines: []sales.ReturnLine{{InvoiceLineID: sale.Lines[0].ID, Qty: d("1")}}}))
	f.AssertInvariants()
	asOf := testkit.Day(15)

	// Pending orders: SO-1 still owes 2 widgets and 5 gadgets, 5 days past its promise.
	po := must(s.PendingOrders(f.Ctx, SalesDocFilter{AsOf: asOf}, PageReq{}))
	if len(po.Items) != 2 || po.Items[0].OrderID != so1.ID || po.Items[0].ItemCode != "WA" || po.Items[1].ItemCode != "GB" {
		t.Fatalf("pending orders %+v", po.Items)
	}
	w, g := po.Items[0], po.Items[1]
	eq(t, "widget ordered", w.Ordered, "10")
	eq(t, "widget delivered", w.Delivered, "8")
	eq(t, "widget pending", w.Pending, "2")
	eq(t, "widget pending value", w.PendingValue, "200")
	eq(t, "gadget pending", g.Pending, "5")
	eq(t, "gadget pending value", g.PendingValue, "1000")
	if w.DaysLate == nil || *w.DaysLate != 5 || w.ExpectedDate == nil || *w.ExpectedDate != "2027-01-10" || w.Status != "partially_delivered" {
		t.Errorf("widget line %+v", w)
	}
	pot := po.Totals.(PendingOrderTotals)
	if pot.Orders != 1 || pot.Lines != 2 {
		t.Errorf("pending order totals %+v", pot)
	}
	eq(t, "pending value", pot.PendingValue, "1200")
	if none := must(s.PendingOrders(f.Ctx, SalesDocFilter{CustomerID: bano}, PageReq{})); len(none.Items) != 0 {
		t.Errorf("Bano's pending orders %+v", none.Items)
	}
	paged := must(s.PendingOrders(f.Ctx, SalesDocFilter{AsOf: asOf}, PageReq{Limit: 1}))
	if len(paged.Items) != 1 || paged.NextCursor == "" {
		t.Fatalf("first page %+v", paged)
	}
	if rest := must(s.PendingOrders(f.Ctx, SalesDocFilter{AsOf: asOf}, PageReq{Limit: 1, Cursor: paged.NextCursor})); len(rest.Items) != 1 || rest.Items[0].ItemCode != "GB" || rest.Totals != nil {
		t.Errorf("second page %+v", rest)
	}

	// Pending deliveries: D-2 (Bano, 3 widgets, 9 days) and D-3 (Ali, 2 widgets, 7 days).
	pd := must(s.PendingDeliveries(f.Ctx, SalesDocFilter{AsOf: asOf}, PageReq{}))
	if len(pd.Items) != 2 || pd.Items[0].DeliveryID != d2.ID || pd.Items[1].DeliveryID != d3.ID {
		t.Fatalf("pending deliveries %+v", pd.Items)
	}
	eq(t, "D-2 qty", pd.Items[0].Delivered, "3")
	eq(t, "D-2 value", pd.Items[0].Value, "300")
	eq(t, "D-3 qty", pd.Items[1].Delivered, "2")
	eq(t, "D-3 order delivered", pd.Items[1].OrderDelivered, "8")
	eq(t, "D-3 order invoiced", pd.Items[1].OrderInvoiced, "6")
	eq(t, "D-3 value", pd.Items[1].Value, "200")
	if pd.Items[0].DaysWaiting != 9 || pd.Items[1].DaysWaiting != 7 || pd.Items[1].OrderNo == nil || *pd.Items[1].OrderNo != so1.DocNo {
		t.Errorf("pending delivery rows %+v", pd.Items)
	}
	pdt := pd.Totals.(PendingDeliveryTotals)
	eq(t, "waiting value", pdt.Value, "500")
	if pdt.Deliveries != 2 {
		t.Errorf("pending delivery totals %+v", pdt)
	}

	// Returns: one credit note line.
	rt := must(s.SalesReturns(f.Ctx, SalesDocFilter{Range: jan()}, PageReq{}))
	if len(rt.Items) != 1 {
		t.Fatalf("returns %+v", rt.Items)
	}
	r := rt.Items[0]
	if r.ReturnID != ret.ID || r.InvoiceNo == nil || *r.InvoiceNo != sale.DocNo || r.CustomerName != "Bano" || r.RefundMethod != "credit_account" ||
		r.Reason == nil || *r.Reason != "damaged" || r.Date != "2027-01-12" || r.ItemCode != "WA" {
		t.Errorf("return row %+v", r)
	}
	eq(t, "returned qty", r.Qty, "1")
	eq(t, "returned amount", r.Amount, "90")
	eq(t, "returned cost", *r.Cost, "60")
	eq(t, "returns total", rt.Totals.(SalesReturnTotals).Amount, "90")
	if none := must(s.SalesReturns(f.Ctx, SalesDocFilter{Range: jan(), ItemID: gadget.ID}, PageReq{})); len(none.Items) != 0 {
		t.Errorf("gadget returns %+v", none.Items)
	}

	// Discounts: 40 off the widgets and a gadget given free (list price 200), posted by the owner.
	dc := must(s.Discounts(f.Ctx, SalesDocFilter{Range: jan()}, PageReq{}))
	if len(dc.Items) != 2 || dc.Items[0].ItemCode != "WA" || dc.Items[1].ItemCode != "GB" {
		t.Fatalf("discounts %+v", dc.Items)
	}
	eq(t, "widget discount", dc.Items[0].Discount, "40")
	eq(t, "widget line total", dc.Items[0].LineTotal, "360")
	eq(t, "widget list price", dc.Items[0].ListPrice, "100")
	if !dc.Items[1].Free || dc.Items[0].Free || dc.Items[0].UserName == nil || *dc.Items[0].UserName != "Owner" || dc.Items[0].InvoiceID != sale.ID {
		t.Errorf("discount rows %+v", dc.Items)
	}
	eq(t, "free value", dc.Items[1].FreeValue, "200")
	eq(t, "gadget given", dc.Items[1].Given, "200")
	dt := dc.Totals.(DiscountTotals)
	eq(t, "discounts", dt.Discount, "40")
	eq(t, "free", dt.FreeValue, "200")
	eq(t, "given", dt.Given, "240")
	if byUser := must(s.Discounts(f.Ctx, SalesDocFilter{Range: jan(), UserID: sara}, PageReq{})); len(byUser.Items) != 0 {
		t.Errorf("discounts posted by Sara %+v", byUser.Items)
	}
	if byItem := must(s.Discounts(f.Ctx, SalesDocFilter{Range: jan(), ItemID: gadget.ID}, PageReq{})); len(byItem.Items) != 1 {
		t.Errorf("gadget discounts %+v", byItem.Items)
	}

	// Commissions: Sara sold 360 and got back 90 → 270; 18 accrued, 4.50 reversed, 13.50 net, 5 %.
	cm := must(s.Commissions(f.Ctx, SalesDocFilter{Range: jan()}, PageReq{}))
	if len(cm.Items) != 1 || cm.Items[0].SalespersonID != sara || cm.Items[0].SalespersonName != "Sara" || cm.Items[0].Invoices != 1 {
		t.Fatalf("commissions %+v", cm.Items)
	}
	c := cm.Items[0]
	eq(t, "commissionable sales", c.Sales, "270")
	eq(t, "accrued", c.Accrued, "18")
	eq(t, "reversed", c.Reversed, "-4.5")
	eq(t, "commission", c.Commission, "13.5")
	eq(t, "rate", *c.RatePct, "5")
	eq(t, "commission total", cm.Totals.(CommissionTotals).Commission, "13.5")

	// Through the catalog: every row drills to its document, and the documents exist.
	h := newRoot(f)
	janQ := url.Values{"from": {"2027-01-01"}, "to": {"2027-01-31"}}
	for id, q := range map[string]url.Values{"sales.pending_orders": {"as_of": {"2027-01-15"}}, "sales.pending_deliveries": nil,
		"sales.returns": janQ, "sales.discounts": janQ} {
		run := engineRunReport(t, h, f.Ctx, id, q)
		if _, docs := engineCheckDrills(t, f, h, id, run); docs == 0 || docs != len(run.Items) {
			t.Errorf("%s: %d document drills for %d rows", id, docs, len(run.Items))
		}
	}
	// Sales by salesperson → Sara's commissions → her profit.
	bySP := engineRunReport(t, h, f.Ctx, "sales.by_salesperson", janQ)
	found := false
	for i, row := range bySP.Items {
		if row["key"] == sara.String() {
			found = true
			if d := bySP.Drill[i]; d == nil || d.Report != "sales.commissions" || d.Params["salesperson_id"] != sara.String() {
				t.Errorf("salesperson drill %+v", d)
			}
		}
	}
	if !found {
		t.Errorf("Sara not in sales by salesperson %+v", bySP.Items)
	}
	comm := engineRunReport(t, h, f.Ctx, "sales.commissions", url.Values{"salesperson_id": {sara.String()}, "from": {"2027-01-01"}, "to": {"2027-01-31"}})
	if len(comm.Items) != 1 || comm.Drill[0] == nil || comm.Drill[0].Report != "profit.by_salesperson" || comm.Drill[0].Params["from"] != "2027-01-01" {
		t.Errorf("commission run %+v", comm)
	}
	engineCheckDrills(t, f, h, "sales.commissions", comm)
	// CSV export of a new report.
	recs := runCSV(t, h, f.Ctx, "/reports/run/sales.discounts?format=csv&from=2027-01-01&to=2027-01-31")
	if len(recs) != 3 || cell(t, recs, 2, "Free value") != "200" {
		t.Errorf("discounts CSV %v", recs)
	}
	// A user without the sales reports cannot run them.
	if rec := call(t, h, as(f, PermInventory), "/reports/run/sales.discounts"); rec.Code != 403 {
		t.Errorf("discounts without permission: %d", rec.Code)
	}
}

// TestFulfillmentTime: an order picked 2.5 h after it was placed, packed 1.5 h later, shipped the
// next morning and delivered the day after; a second order not started.
func TestFulfillmentTime(t *testing.T) {
	f := testkit.StandardCompany(t)
	ss := &sales.Service{Pool: f.Pool}
	ws := &wms.Service{Pool: f.Pool}
	s := &Service{Pool: f.Pool}
	pick := wmsBin(t, f, ws, "P-01", wms.BinPick, 1, nil)
	stg := wmsBin(t, f, ws, "STG", wms.BinStaging, 99, nil)
	item := f.Item(inventory.ItemInput{Code: "FT", Name: "Tea tin", Uom: "pcs", SalePrice: d("50")})
	f.Stock(item.ID, uuid.Nil, d("20"), dec.Zero, d("600"))
	placeIn(f, pick.ID, item.ID, "20")
	ali := f.Customer("Ali", d("100000"), 30)

	so1 := must(ss.CreateSalesOrder(f.Ctx, sales.OrderInput{CustomerID: ali, WarehouseID: f.WarehouseID, Date: testkit.Day(3),
		Lines: []sales.OrderLine{{ItemID: item.ID, Qty: d("5")}}}))
	so2 := must(ss.CreateSalesOrder(f.Ctx, sales.OrderInput{CustomerID: ali, WarehouseID: f.WarehouseID, Date: testkit.Day(4),
		Lines: []sales.OrderLine{{ItemID: item.ID, Qty: d("2")}}}))
	plan := must(ws.CreatePicks(f.Ctx, wms.PickRequest{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, StagingBinID: stg.ID,
		Orders: []wms.PickOrder{{SourceType: wms.SourceSalesOrder, SourceID: so1.ID, Lines: []wms.PickLine{{LineID: so1.Lines[0].ID, ItemID: item.ID, Qty: d("5")}}}}}))
	if len(plan.Tasks) != 1 {
		t.Fatalf("pick plan %+v", plan)
	}
	must(ws.ConfirmTask(f.Ctx, wms.ConfirmInput{TaskID: plan.Tasks[0].ID, Qty: d("5")}))
	carton := must(ws.Pack(f.Ctx, wms.PackInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, SourceType: wms.SourceSalesOrder, SourceID: so1.ID,
		BinID: stg.ID, CartonType: "BOX-S", Lines: []wms.PackLine{{ItemID: item.ID, Qty: d("5")}}}))
	shp := must(ws.Ship(f.Ctx, wms.ShipInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4), SourceType: wms.SourceSalesOrder,
		SourceID: so1.ID, Carrier: "TCS", PackageIDs: []uuid.UUID{carton.ID}}))
	if err := ws.ConfirmDelivery(f.Ctx, wms.PODInput{ShipmentID: shp.ID, PODRef: "POD-1", ReceivedBy: "Ali"}); err != nil {
		t.Fatal(err)
	}
	// The clocks of the steps, set to known times.
	at := func(day, hour, minute int) time.Time {
		return testkit.Day(day).Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
	}
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		for _, q := range []struct {
			sql string
			arg []any
		}{
			{`UPDATE sales.sales_orders SET created_at = $2 WHERE id = $1`, []any{so1.ID, at(3, 9, 0)}},
			{`UPDATE sales.sales_orders SET created_at = $2 WHERE id = $1`, []any{so2.ID, at(4, 10, 0)}},
			{`UPDATE wms.tasks SET done_at = $2 WHERE id = $1`, []any{plan.Tasks[0].ID, at(3, 11, 30)}},
			{`UPDATE wms.packages SET created_at = $2 WHERE id = $1`, []any{carton.ID, at(3, 13, 0)}},
			{`UPDATE wms.shipments SET dispatched_at = $2, delivered_at = $3 WHERE id = $1`, []any{shp.ID, at(4, 9, 0), at(5, 15, 0)}},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.arg...); err != nil {
				return err
			}
		}
		return nil
	})

	ft := must(s.FulfillmentTime(f.Ctx, FulfillmentFilter{Range: jan()}, PageReq{}))
	if len(ft.Items) != 2 || ft.Items[0].OrderID != so1.ID || ft.Items[1].OrderID != so2.ID {
		t.Fatalf("fulfilment rows %+v", ft.Items)
	}
	r := ft.Items[0]
	if r.PickTasks != 1 || r.Packages != 1 || r.PickedAt == nil || !r.PickedAt.Equal(at(3, 11, 30)) || r.ShippedAt == nil || !r.ShippedAt.Equal(at(4, 9, 0)) ||
		r.DeliveredAt == nil || !r.OrderedAt.Equal(at(3, 9, 0)) {
		t.Errorf("order 1 %+v", r)
	}
	eq(t, "pick hours", *r.PickHours, "2.5")
	eq(t, "pack hours", *r.PackHours, "1.5")
	eq(t, "ship hours", *r.ShipHours, "20")
	eq(t, "deliver hours", *r.DeliverHours, "30")
	eq(t, "order to ship hours", *r.TotalHours, "24")
	n := ft.Items[1]
	if n.PickTasks != 0 || n.PickedAt != nil || n.PackedAt != nil || n.ShippedAt != nil || n.PickHours != nil || n.TotalHours != nil {
		t.Errorf("order 2 not started %+v", n)
	}
	tt := ft.Totals.(FulfillmentTotals)
	if tt.Orders != 2 || tt.Picked != 1 || tt.Packed != 1 || tt.Shipped != 1 || tt.Delivered != 1 {
		t.Errorf("fulfilment totals %+v", tt)
	}
	eq(t, "avg pick hours", *tt.AvgPickHours, "2.5")
	eq(t, "avg total hours", *tt.AvgTotalHours, "24")
	eq(t, "avg deliver hours", *tt.AvgDeliverHours, "30")
	other := f.Customer("Other", d("1000"), 30)
	if none := must(s.FulfillmentTime(f.Ctx, FulfillmentFilter{Range: jan(), CustomerID: other}, PageReq{})); len(none.Items) != 0 {
		t.Errorf("other customer's orders %+v", none.Items)
	}

	// Through the catalog, each order drills to the sales order.
	h := newRoot(f)
	run := engineRunReport(t, h, f.Ctx, "wms.fulfillment_time", url.Values{"from": {"2027-01-01"}, "to": {"2027-01-31"}})
	if _, docs := engineCheckDrills(t, f, h, "wms.fulfillment_time", run); docs != 2 || run.Drill[0].DocType != "sales.sales_order" {
		t.Errorf("fulfilment drills %+v", run.Drill)
	}
	if rec := call(t, h, as(f, PermSales), "/reports/run/wms.fulfillment_time"); rec.Code != 403 {
		t.Errorf("fulfilment without reports.wms.view: %d", rec.Code)
	}
}
