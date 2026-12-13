package sales_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

func TestQuotationOrderDeliveryInvoice(t *testing.T) {
	f := testkit.StandardCompany(t)
	it := f.Item(inventory.ItemInput{Name: "Chair", SalePrice: d("150")})
	f.Stock(it.ID, uuid.Nil, d("20"), dec.Zero, d("2000"))
	omar := f.Customer("Omar", d("100000"), 15)
	s := svc(f)

	q := must(s.CreateQuotation(f.Ctx, sales.QuotationInput{CompanyID: f.CompanyID, CustomerID: omar, Date: testkit.Day(1),
		Lines: []sales.OrderLine{{ItemID: it.ID, Qty: d("5")}}}))
	eq(t, "quotation", q.Total, "750")
	f.AssertInvariants() // nothing posted

	so := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2), QuotationID: q.ID}))
	eq(t, "order total", so.Total, "750")
	eq(t, "reserved", so.Lines[0].Reserved, "5")
	if n := count(t, f, `SELECT count(*) FROM sales.quotations WHERE id = $1 AND status = 'converted'`, q.ID); n != 1 {
		t.Error("quotation not converted")
	}
	_, err := s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: omar, WarehouseID: f.WarehouseID, Date: testkit.Day(2), QuotationID: q.ID})
	wantCode(t, err, "quotation_closed")
	// 15 are free: an order for 16 needs a backorder.
	_, err = s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: omar, WarehouseID: f.WarehouseID, Date: testkit.Day(2),
		Lines: []sales.OrderLine{{ItemID: it.ID, Qty: d("16")}}})
	wantCode(t, err, "insufficient_stock")

	// Partial delivery, then the rest.
	dl1 := must(s.DeliverOrder(f.Ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(3),
		Lines: []sales.DeliveryLine{{OrderLineID: so.Lines[0].ID, Qty: d("2")}}}))
	f.AssertInvariants()
	eq(t, "delivery 1 cost", dl1.CostTotal, "200")
	if dl1.OrderStatus != "partially_delivered" {
		t.Errorf("order status %s", dl1.OrderStatus)
	}
	od := must(s.GetOrder(f.Ctx, f.CompanyID, so.ID))
	if od.Status != "partially_delivered" || od.QuotationID != q.ID || od.CustomerName != "Omar" || len(od.Lines) != 1 || od.Lines[0].ItemName != "Chair" {
		t.Errorf("order detail %+v", od)
	}
	eq(t, "detail delivered", od.Lines[0].QtyDelivered, "2")
	eq(t, "detail qty", od.Qty, "5")
	_, err = s.GetOrder(f.Ctx, f.CompanyID, uuid.New())
	wantCode(t, err, "not_found")
	dl2 := must(s.DeliverOrder(f.Ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(4)}))
	f.AssertInvariants()
	eq(t, "delivery 2 cost", dl2.CostTotal, "300")
	if dl2.OrderStatus != "delivered" {
		t.Errorf("order status %s", dl2.OrderStatus)
	}
	eq(t, "stock", f.StockQty(it.ID), "15")
	eq(t, "cogs before invoice", f.AccountBalance("5100"), "500")
	eq(t, "no revenue yet", f.AccountBalance("4100"), "0")
	eq(t, "reservations released", scalar(t, f, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_reservations WHERE source_id = $1 AND released_at IS NULL`, so.ID), "0")

	inv := must(s.InvoiceOrder(f.Ctx, sales.OrderInvoiceInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(5)}))
	f.AssertInvariants()
	eq(t, "invoice total", inv.Total, "750")
	eq(t, "invoice cost", inv.CostTotal, "500")
	eq(t, "invoice profit", inv.Profit, "250")
	eq(t, "cogs unchanged", f.AccountBalance("5100"), "500")
	eq(t, "revenue", f.AccountBalance("4100"), "-750")
	eq(t, "Omar", f.PartyBalance(omar, "ar"), "750")
	if n := count(t, f, `SELECT count(*) FROM sales.sales_orders WHERE id = $1 AND status = 'closed'`, so.ID); n != 1 {
		t.Error("order not closed")
	}
	_, err = s.InvoiceOrder(f.Ctx, sales.OrderInvoiceInput{CompanyID: f.CompanyID, OrderID: so.ID, Date: testkit.Day(5)})
	wantCode(t, err, "nothing_to_invoice")

	// A return against the invoice brings the goods back at the delivery cost.
	ret := must(s.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: inv.ID, Date: testkit.Day(6),
		Lines: []sales.ReturnLine{{InvoiceLineID: inv.Lines[0].ID, Qty: d("1")}}}))
	f.AssertInvariants()
	eq(t, "return", ret.Total, "150")
	eq(t, "return cost", ret.CostTotal, "100")
	eq(t, "stock after return", f.StockQty(it.ID), "16")

	// Cancelling an undelivered order releases its reservation.
	so2 := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: omar, WarehouseID: f.WarehouseID, Date: testkit.Day(7),
		Lines: []sales.OrderLine{{ItemID: it.ID, Qty: d("16")}}}))
	eq(t, "reserved all", so2.Lines[0].Reserved, "16")
	if err := s.CancelOrder(f.Ctx, f.CompanyID, so2.ID, "customer changed mind"); err != nil {
		t.Fatal(err)
	}
	eq(t, "released", scalar(t, f, `SELECT coalesce(sum(qty), 0) FROM inventory.stock_reservations WHERE source_id = $1 AND released_at IS NULL`, so2.ID), "0")
	wantCode(t, s.CancelOrder(f.Ctx, f.CompanyID, so.ID, "too late"), "order_delivered")
	f.AssertInvariants()
}

func TestHTTPQuickSaleAndList(t *testing.T) {
	f := testkit.StandardCompany(t)
	w := widget(f)
	h := svc(f).Routes()
	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf).WithContext(context.WithoutCancel(f.Ctx))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := do(http.MethodPost, "/quick-sales", map[string]any{
		"warehouse_id": f.WarehouseID, "date": "2027-01-02",
		"lines":    []map[string]any{{"item_id": w.ID, "qty": "3"}},
		"payments": []map[string]any{{"method": "cash"}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("quick sale: %d %s", rec.Code, rec.Body.String())
	}
	var res sales.SaleResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	eq(t, "total", res.Total, "300")
	eq(t, "profit", res.Profit, "120")
	f.AssertInvariants()

	rec = do(http.MethodPost, "/quick-sales", map[string]any{"warehouse_id": f.WarehouseID, "lines": []map[string]any{{"item_id": w.ID, "qty": "1"}}, "nope": 1})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("unknown field: %d", rec.Code)
	}
	rec = do(http.MethodGet, "/invoices?limit=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Items      []sales.InvoiceRow `json:"items"`
		NextCursor string             `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != res.ID || page.NextCursor != "" {
		t.Errorf("page %+v", page)
	}
	rec = do(http.MethodGet, "/invoices/"+res.ID.String(), nil)
	if rec.Code != http.StatusOK {
		t.Errorf("get invoice: %d", rec.Code)
	}
	rec = do(http.MethodGet, "/profit/products", nil)
	if rec.Code != http.StatusOK {
		t.Errorf("profit: %d %s", rec.Code, rec.Body.String())
	}
}
