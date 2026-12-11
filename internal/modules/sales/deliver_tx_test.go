package sales_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// binsHandled records, per sales delivery, the BinsHandled flag of every stock move it posted, as
// the WMS bin hook sees them.
var binsHandled = struct {
	sync.Mutex
	byDelivery map[uuid.UUID][]bool
}{byDelivery: map[uuid.UUID][]bool{}}

func init() {
	inventory.RegisterAfterPost(func(_ context.Context, _ pgx.Tx, _ uuid.UUID, posted []inventory.Posted) error {
		binsHandled.Lock()
		defer binsHandled.Unlock()
		for _, p := range posted {
			if p.Move.SourceType == sales.SrcDelivery {
				binsHandled.byDelivery[p.Move.SourceID] = append(binsHandled.byDelivery[p.Move.SourceID], p.Move.BinsHandled)
			}
		}
		return nil
	})
}

func deliveryFlags(id uuid.UUID) []bool {
	binsHandled.Lock()
	defer binsHandled.Unlock()
	return append([]bool(nil), binsHandled.byDelivery[id]...)
}

// TestDeliverOrderTx: a WMS-style delivery inside the caller's transaction (one order line split
// over two named lots, BinsHandled passed to the moves); checks that fail before anything is
// posted; a caller that rolls back; the rest first-expiry-first-out; invoicing and a return on
// top; the HTTP endpoint with lots and without cost for a clerk.
func TestDeliverOrderTx(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f) // 100 at 60
	paint := f.Item(inventory.ItemInput{Name: "Paint", SalePrice: d("20"), Lots: true})
	glue := f.Item(inventory.ItemInput{Name: "Glue", SalePrice: d("5"), Lots: true})
	lot := func(item uuid.UUID, no string, expiry time.Time) uuid.UUID {
		var id uuid.UUID
		f.Tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			id, err = inventory.EnsureLot(ctx, tx, inventory.LotInput{CompanyID: f.CompanyID, ItemID: item, LotNo: no, ExpiryDate: &expiry})
			return err
		})
		return id
	}
	// Both lots cost 10 a tin, so the cost does not depend on the valuation method.
	early, late := lot(paint.ID, "EARLY", day(2030, 1, 31)), lot(paint.ID, "LATE", day(2030, 6, 30))
	f.Stock(paint.ID, late, d("10"), dec.Zero, d("100"))
	f.Stock(paint.ID, early, d("10"), dec.Zero, d("100"))
	glueLot := lot(glue.ID, "G1", day(2030, 1, 1))
	lotQty := func(l uuid.UUID) dec.Decimal {
		return scalar(t, f, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_balances WHERE item_id = $1 AND lot_id = $2 AND state = 'available'`, paint.ID, l)
	}

	omar := f.Customer("Omar", d("100000"), 30)
	so := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: omar, WarehouseID: f.WarehouseID, Date: testkit.Day(2),
		Lines: []sales.OrderLine{{ItemID: paint.ID, Qty: d("15")}, {ItemID: w.ID, Qty: d("4")}}}))
	pl, wl := so.Lines[0].ID, so.Lines[1].ID

	// Checks that fail before anything is posted.
	deliver := func(lines ...sales.DeliveryLine) error {
		_, err := s.DeliverOrder(f.Ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(3), Lines: lines})
		return err
	}
	wantCode(t, deliver(sales.DeliveryLine{OrderLineID: pl, LotID: glueLot, Qty: d("1")}), "lot_not_found")
	wantCode(t, deliver(sales.DeliveryLine{OrderLineID: wl, LotID: late, Qty: d("1")}), "lot_not_tracked")
	wantCode(t, deliver(sales.DeliveryLine{OrderLineID: pl, LotID: late, Qty: d("1"), Qty2: d("1")}), "qty2_not_dual")
	expired := lot(paint.ID, "OLD", day(2026, 12, 1)) // past its date on the delivery date
	wantCode(t, deliver(sales.DeliveryLine{OrderLineID: pl, LotID: expired, Qty: d("1")}), "lot_not_pickable")
	wantCode(t, deliver(sales.DeliveryLine{OrderLineID: pl, LotID: late, Qty: d("10")}, sales.DeliveryLine{OrderLineID: pl, LotID: early, Qty: d("6")}), "over_delivery")
	wantCode(t, deliver(sales.DeliveryLine{OrderLineID: uuid.New(), Qty: d("1")}), "line_not_found")
	wantCode(t, deliver(sales.DeliveryLine{OrderLineID: pl, Qty: dec.Zero}), "bad_qty")
	if n := count(t, f, `SELECT count(*) FROM sales.deliveries WHERE sales_order_id = $1`, so.ID); n != 0 {
		t.Fatalf("%d deliveries after failed calls", n)
	}

	// A caller that rolls back takes the delivery with it.
	errRollback := errors.New("rollback")
	err := tenancy.WithTx(f.Ctx, f.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := s.DeliverOrderTx(ctx, tx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(3),
			Lines: []sales.DeliveryLine{{OrderLineID: pl, LotID: late, Qty: d("1")}}}); err != nil {
			return err
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatalf("rollback: %v", err)
	}
	if n := count(t, f, `SELECT count(*) FROM sales.deliveries WHERE sales_order_id = $1`, so.ID); n != 0 {
		t.Fatal("the rolled-back delivery is still there")
	}
	eq(t, "paint after rollback", f.StockQty(paint.ID), "20")

	// WMS ships 3 tins of the late lot and 2 of the early one on the same order line, in its own
	// transaction, with the bins already handled.
	var dl1 sales.DeliveryResult
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		dl1, err = s.DeliverOrderTx(ctx, tx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(3), BinsHandled: true,
			Lines: []sales.DeliveryLine{{OrderLineID: pl, LotID: late, Qty: d("3")}, {OrderLineID: pl, LotID: early, Qty: d("2")}}})
		return err
	})
	f.AssertInvariants()
	if len(dl1.Lines) != 2 {
		t.Fatalf("delivery 1 lines: %+v", dl1.Lines)
	}
	if dl1.Lines[0].LotID != late || dl1.Lines[1].LotID != early || dl1.Lines[0].OrderLineID != pl || dl1.Lines[1].OrderLineID != pl {
		t.Errorf("delivery 1 lines: %+v", dl1.Lines)
	}
	eq(t, "line 1 cost", dl1.Lines[0].CostTotal, "30")
	eq(t, "line 2 cost", dl1.Lines[1].CostTotal, "20")
	eq(t, "delivery 1 cost", dl1.CostTotal, "50")
	if dl1.OrderStatus != "partially_delivered" {
		t.Errorf("order status %s", dl1.OrderStatus)
	}
	eq(t, "late lot", lotQty(late), "7")
	eq(t, "early lot", lotQty(early), "8")
	eq(t, "delivered on the paint line", scalar(t, f, `SELECT qty_delivered FROM sales.sales_order_lines WHERE id = $1`, pl), "5")
	eq(t, "paint still reserved", scalar(t, f, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_reservations WHERE source_line_id = $1 AND released_at IS NULL`, pl), "10")
	if n := count(t, f, `SELECT count(*) FROM sales.delivery_lines WHERE delivery_id = $1 AND lot_id IS NOT NULL`, dl1.ID); n != 2 {
		t.Errorf("delivery lines with their lot: %d", n)
	}
	if fl := deliveryFlags(dl1.ID); len(fl) != 2 || !fl[0] || !fl[1] {
		t.Errorf("BinsHandled on the moves of delivery 1: %v", fl)
	}
	eq(t, "cogs", f.AccountBalance("5100"), "50")

	// The rest, first-expiry-first-out: the 8 early tins, then 2 late ones; the 4 widgets.
	dl2 := must(s.DeliverOrder(f.Ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(4)}))
	f.AssertInvariants()
	if len(dl2.Lines) != 2 {
		t.Fatalf("delivery 2 lines: %+v", dl2.Lines)
	}
	if dl2.Lines[0].LotID != uuid.Nil || dl2.Lines[1].LotID != uuid.Nil {
		t.Errorf("a line over two lots and a widget line carry no lot: %+v", dl2.Lines)
	}
	eq(t, "paint line", dl2.Lines[0].Qty, "10")
	eq(t, "paint cost", dl2.Lines[0].CostTotal, "100")
	eq(t, "widget cost", dl2.Lines[1].CostTotal, "240")
	eq(t, "early lot empty", lotQty(early), "0")
	eq(t, "late lot", lotQty(late), "5")
	if dl2.OrderStatus != "delivered" {
		t.Errorf("order status %s", dl2.OrderStatus)
	}
	if fl := deliveryFlags(dl2.ID); len(fl) != 3 || fl[0] || fl[1] || fl[2] {
		t.Errorf("BinsHandled on the moves of delivery 2 (two paint lots, widgets): %v", fl)
	}

	// One invoice line per delivery line, at the delivery cost.
	inv := must(s.InvoiceOrder(f.Ctx, sales.OrderInvoiceInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(5)}))
	f.AssertInvariants()
	if len(inv.Lines) != 4 {
		t.Fatalf("invoice lines: %d", len(inv.Lines))
	}
	eq(t, "invoice total", inv.Total, "700")
	eq(t, "invoice cost", inv.CostTotal, "390")
	eq(t, "cogs once", f.AccountBalance("5100"), "390")

	// A tin from the line that took two lots comes back at its cost.
	ret := must(s.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: inv.ID, Date: testkit.Day(6),
		Lines: []sales.ReturnLine{{InvoiceLineID: inv.Lines[2].ID, Qty: d("1")}}}))
	f.AssertInvariants()
	eq(t, "return cost", ret.CostTotal, "10")
	eq(t, "paint back", f.StockQty(paint.ID), "6")

	// Over HTTP: a clerk delivers 2 late tins and sees the lots but no cost.
	so2 := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: omar, WarehouseID: f.WarehouseID, Date: testkit.Day(7),
		Lines: []sales.OrderLine{{ItemID: paint.ID, Qty: d("2")}}}))
	lateBefore := lotQty(late) // the returned tin went back to one of the two lots
	clerk := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{"sales.delivery.post": true}})
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(map[string]any{"date": "2027-01-07",
		"lines": []map[string]any{{"order_line_id": so2.Lines[0].ID, "lot_id": late, "qty": "2"}}})
	req := httptest.NewRequest(http.MethodPost, "/orders/"+so2.ID.String()+"/deliveries", &buf).WithContext(clerk)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("http delivery: %d %s", rec.Code, rec.Body.String())
	}
	var res sales.DeliveryResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Lines) != 1 || res.Lines[0].LotID != late {
		t.Fatalf("http lines: %+v", res.Lines)
	}
	eq(t, "clerk sees no cost", res.CostTotal, "0")
	eq(t, "clerk sees no line cost", res.Lines[0].CostTotal, "0")
	eq(t, "late lot after http", lotQty(late), lateBefore.Sub(d("2")).String())
	eq(t, "posted at cost all the same", scalar(t, f, `SELECT cost_total FROM sales.deliveries WHERE id = $1`, res.ID), "20")
	f.AssertInvariants()
}
