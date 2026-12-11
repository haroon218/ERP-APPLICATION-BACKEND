package sales_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/testkit"
)

// TestDocumentLists: the keyset lists of quotations, sales orders, deliveries and returns, with
// their customer, status and date filters, paging by cursor, and the HTTP endpoints.
func TestDocumentLists(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := widget(f) // 100 at 60, sold at 100
	ann, ben := f.Customer("Ann", d("100000"), 30), f.Customer("Ben", d("100000"), 30)
	one := func(qty string) []sales.OrderLine { return []sales.OrderLine{{ItemID: w.ID, Qty: d(qty)}} }

	// Quotations: Ann's first becomes an order.
	q1 := must(s.CreateQuotation(f.Ctx, sales.QuotationInput{CompanyID: f.CompanyID, CustomerID: ann, Date: testkit.Day(1), Lines: one("2")}))
	q2 := must(s.CreateQuotation(f.Ctx, sales.QuotationInput{CompanyID: f.CompanyID, CustomerID: ben, Date: testkit.Day(2), Lines: one("1")}))
	q3 := must(s.CreateQuotation(f.Ctx, sales.QuotationInput{CompanyID: f.CompanyID, CustomerID: ann, Date: testkit.Day(3), Lines: one("3")}))

	// Orders: Ann's (from the quotation) is delivered and invoiced, Ben's partly delivered, Ann's
	// second cancelled.
	o1 := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(4), QuotationID: q1.ID}))
	o2 := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: ben, WarehouseID: f.WarehouseID, Date: testkit.Day(5), Lines: one("5")}))
	o3 := must(s.CreateSalesOrder(f.Ctx, sales.OrderInput{CompanyID: f.CompanyID, CustomerID: ann, WarehouseID: f.WarehouseID, Date: testkit.Day(6), Lines: one("1")}))
	dlBen := must(s.DeliverOrder(f.Ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: o2.ID, Date: testkit.Day(6),
		Lines: []sales.DeliveryLine{{OrderLineID: o2.Lines[0].ID, Qty: d("2")}}}))
	if err := s.CancelOrder(f.Ctx, f.CompanyID, o3.ID, "changed her mind"); err != nil {
		t.Fatal(err)
	}
	dlAnn := must(s.DeliverOrder(f.Ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: o1.ID, Date: testkit.Day(7)}))
	inv := must(s.InvoiceOrder(f.Ctx, sales.OrderInvoiceInput{CompanyID: f.CompanyID, OrderID: o1.ID, Date: testkit.Day(8)}))

	// Returns: one against Ann's invoice, one without an invoice (walk-in, cash).
	r1 := must(s.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: inv.ID, Date: testkit.Day(9),
		Lines: []sales.ReturnLine{{InvoiceLineID: inv.Lines[0].ID, Qty: d("1")}}}))
	r2 := must(s.CreateReturnWithoutInvoice(f.Ctx, sales.NoInvoiceReturnInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(10),
		Reason: "no receipt", RefundMethod: "cash", Lines: []sales.NoInvoiceReturnLine{{ItemID: w.ID, Qty: d("1")}}}))
	f.AssertInvariants()

	ids := func(n int, id func(i int) uuid.UUID) []uuid.UUID {
		out := make([]uuid.UUID, n)
		for i := range out {
			out[i] = id(i)
		}
		return out
	}
	same := func(what string, got []uuid.UUID, want ...uuid.UUID) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s: %d rows, want %d", what, len(got), len(want))
			return
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%s: row %d is %s, want %s", what, i+1, got[i], want[i])
			}
		}
	}

	// Quotations.
	qs := func(fl sales.DocFilter) []sales.QuotationRow {
		fl.CompanyID = f.CompanyID
		rows, _ := must2(s.ListQuotations(f.Ctx, fl))
		return rows
	}
	all := qs(sales.DocFilter{})
	same("quotations", ids(len(all), func(i int) uuid.UUID { return all[i].ID }), q3.ID, q2.ID, q1.ID)
	if all[2].Status != "converted" || all[2].OrderID != o1.ID || all[2].OrderNo != o1.DocNo || all[2].CustomerName != "Ann" {
		t.Errorf("converted quotation: %+v", all[2])
	}
	eq(t, "quotation total", all[0].Total, "300")
	annQ := qs(sales.DocFilter{CustomerID: ann})
	same("Ann's quotations", ids(len(annQ), func(i int) uuid.UUID { return annQ[i].ID }), q3.ID, q1.ID)
	openQ := qs(sales.DocFilter{Statuses: []string{"open"}})
	same("open quotations", ids(len(openQ), func(i int) uuid.UUID { return openQ[i].ID }), q3.ID, q2.ID)
	_, _, err := s.ListQuotations(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID, Statuses: []string{"posted"}})
	wantCode(t, err, "bad_status")

	// Orders, two to a page.
	p1, next, err := s.ListOrders(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID, Limit: 2})
	if err != nil || next == nil {
		t.Fatalf("orders page 1: %v, cursor %v", err, next)
	}
	same("orders page 1", ids(len(p1), func(i int) uuid.UUID { return p1[i].ID }), o3.ID, o2.ID)
	p2, next2, err := s.ListOrders(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID, Limit: 2, After: next})
	if err != nil || next2 != nil {
		t.Fatalf("orders page 2: %v, cursor %v", err, next2)
	}
	same("orders page 2", ids(len(p2), func(i int) uuid.UUID { return p2[i].ID }), o1.ID)
	ben2 := p1[1]
	if ben2.Status != "partially_delivered" || ben2.CustomerName != "Ben" || ben2.WarehouseID != f.WarehouseID || ben2.WarehouseName == "" {
		t.Errorf("Ben's order: %+v", ben2)
	}
	eq(t, "ordered", ben2.Qty, "5")
	eq(t, "delivered", ben2.QtyDelivered, "2")
	eq(t, "invoiced", ben2.QtyInvoiced, "0")
	eq(t, "order total", ben2.Total, "500")
	if p1[0].Status != "cancelled" || p2[0].Status != "closed" {
		t.Errorf("statuses: %s, %s", p1[0].Status, p2[0].Status)
	}
	eq(t, "Ann's invoiced", p2[0].QtyInvoiced, "2")
	orders := func(fl sales.DocFilter) []uuid.UUID {
		fl.CompanyID = f.CompanyID
		rows, _ := must2(s.ListOrders(f.Ctx, fl))
		return ids(len(rows), func(i int) uuid.UUID { return rows[i].ID })
	}
	same("open orders", orders(sales.DocFilter{Statuses: []string{"open"}}), o2.ID)
	same("orders of day 5", orders(sales.DocFilter{From: testkit.Day(5), To: testkit.Day(5)}), o2.ID)
	same("Ann's closed or cancelled orders", orders(sales.DocFilter{CustomerID: ann, Statuses: []string{"cancelled", "closed"}}), o3.ID, o1.ID)
	_, _, err = s.ListOrders(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID, From: testkit.Day(5), To: testkit.Day(4)})
	wantCode(t, err, "bad_range")

	// Deliveries.
	dls, _ := must2(s.ListDeliveries(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID}))
	same("deliveries", ids(len(dls), func(i int) uuid.UUID { return dls[i].ID }), dlAnn.ID, dlBen.ID)
	if dls[0].OrderID != o1.ID || dls[0].OrderNo != o1.DocNo || dls[0].InvoiceID != inv.ID || dls[0].InvoiceNo != inv.DocNo || dls[0].CustomerName != "Ann" {
		t.Errorf("Ann's delivery: %+v", dls[0])
	}
	eq(t, "Ann's delivery qty", dls[0].Qty, "2")
	eq(t, "Ann's delivery cost", dls[0].CostTotal, "120")
	if dls[1].InvoiceID != uuid.Nil || dls[1].InvoiceNo != "" || dls[1].OrderNo != o2.DocNo {
		t.Errorf("Ben's delivery: %+v", dls[1])
	}
	benD, _ := must2(s.ListDeliveries(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID, CustomerID: ben, Statuses: []string{"delivered"}}))
	same("Ben's deliveries", ids(len(benD), func(i int) uuid.UUID { return benD[i].ID }), dlBen.ID)

	// Returns, with and without an invoice.
	rs, _ := must2(s.ListReturns(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID}))
	same("returns", ids(len(rs), func(i int) uuid.UUID { return rs[i].ID }), r2.ID, r1.ID)
	if rs[0].InvoiceID != uuid.Nil || rs[0].InvoiceNo != "" || rs[0].CustomerID != uuid.Nil || rs[0].RefundMethod != "cash" || rs[0].Reason != "no receipt" {
		t.Errorf("return without an invoice: %+v", rs[0])
	}
	if rs[1].InvoiceID != inv.ID || rs[1].InvoiceNo != inv.DocNo || rs[1].CustomerName != "Ann" {
		t.Errorf("return against the invoice: %+v", rs[1])
	}
	eq(t, "return total", rs[1].Total, "100")
	eq(t, "return cost", rs[1].CostTotal, "60")
	annR, _ := must2(s.ListReturns(f.Ctx, sales.DocFilter{CompanyID: f.CompanyID, CustomerID: ann, Statuses: []string{"posted"}}))
	same("Ann's returns", ids(len(annR), func(i int) uuid.UUID { return annR[i].ID }), r1.ID)

	// Over HTTP.
	h := s.Routes()
	get := func(ctx context.Context, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(context.WithoutCancel(ctx))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	type page[T any] struct {
		Items      []T    `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	var op page[sales.OrderRow]
	rec := get(f.Ctx, "/orders?limit=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /orders: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &op); err != nil || len(op.Items) != 2 || op.NextCursor == "" {
		t.Fatalf("GET /orders: %v %s", err, rec.Body.String())
	}
	rec = get(f.Ctx, "/orders?limit=2&cursor="+op.NextCursor)
	op = page[sales.OrderRow]{}
	if err := json.Unmarshal(rec.Body.Bytes(), &op); err != nil || len(op.Items) != 1 || op.Items[0].ID != o1.ID || op.NextCursor != "" {
		t.Fatalf("GET /orders page 2: %v %s", err, rec.Body.String())
	}
	rec = get(f.Ctx, "/orders?status=open&customer_id="+ben.String())
	op = page[sales.OrderRow]{}
	if err := json.Unmarshal(rec.Body.Bytes(), &op); err != nil || len(op.Items) != 1 || op.Items[0].ID != o2.ID {
		t.Fatalf("GET /orders?status=open: %v %s", err, rec.Body.String())
	}
	rec = get(f.Ctx, "/quotations?from=2027-01-02&to=2027-01-03")
	var qp page[sales.QuotationRow]
	if err := json.Unmarshal(rec.Body.Bytes(), &qp); err != nil || len(qp.Items) != 2 {
		t.Fatalf("GET /quotations: %v %s", err, rec.Body.String())
	}
	if rec := get(f.Ctx, "/returns?status=bogus"); rec.Code < 400 || rec.Code >= 500 {
		t.Errorf("GET /returns?status=bogus: %d", rec.Code)
	}
	// A clerk who may see deliveries but not profit gets no cost, and no quotations.
	clerk := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{"sales.delivery.view": true, "sales.return.view": true}})
	rec = get(clerk, "/deliveries")
	var dp page[sales.DeliveryRow]
	if err := json.Unmarshal(rec.Body.Bytes(), &dp); err != nil || len(dp.Items) != 2 {
		t.Fatalf("clerk GET /deliveries: %v %s", err, rec.Body.String())
	}
	eq(t, "clerk sees no delivery cost", dp.Items[0].CostTotal, "0")
	rec = get(clerk, "/returns")
	var rp page[sales.ReturnRow]
	if err := json.Unmarshal(rec.Body.Bytes(), &rp); err != nil || len(rp.Items) != 2 {
		t.Fatalf("clerk GET /returns: %v %s", err, rec.Body.String())
	}
	eq(t, "clerk sees no return cost", rp.Items[1].CostTotal, "0")
	if rec := get(clerk, "/quotations"); rec.Code != http.StatusForbidden {
		t.Errorf("clerk GET /quotations: %d", rec.Code)
	}
}

// must2 is must for a list call that also returns a cursor.
func must2[T any, C any](rows T, cur C, err error) (T, C) {
	if err != nil {
		panic(err)
	}
	return rows, cur
}
