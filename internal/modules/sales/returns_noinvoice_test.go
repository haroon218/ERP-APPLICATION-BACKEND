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
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// TestReturnWithoutInvoice: a manager takes goods back that cannot be traced to an invoice. They
// come back at the item's current average cost; the customer is refunded in cash, by bank or with a
// credit note that the next sale uses.
func TestReturnWithoutInvoice(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	// 100 at 60 and 100 at 80: the current average cost is 70.
	w := f.Item(inventory.ItemInput{Name: "Widget", SalePrice: d("100")})
	f.Stock(w.ID, uuid.Nil, d("100"), dec.Zero, d("6000"))
	f.Stock(w.ID, uuid.Nil, d("100"), dec.Zero, d("8000"))
	cara := f.Customer("Cara", d("10000"), 30)
	dina := f.Customer("Dina", d("10000"), 30)
	base := sales.NoInvoiceReturnInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(3), Reason: "receipt lost",
		Lines: []sales.NoInvoiceReturnLine{{ItemID: w.ID, Qty: d("2")}}}

	// Only a manager may do it.
	clerk := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: f.TenantID, CompanyID: f.CompanyID, UserID: f.UserID,
		Permissions: map[string]bool{"sales.return.post": true}})
	_, err := s.CreateReturnWithoutInvoice(clerk, base)
	wantCode(t, err, "forbidden")
	noReason := base
	noReason.Reason = ""
	_, err = s.CreateReturnWithoutInvoice(f.Ctx, noReason)
	wantCode(t, err, "reason_required")
	noCustomer := base
	noCustomer.RefundMethod = "credit_note"
	_, err = s.CreateReturnWithoutInvoice(f.Ctx, noCustomer)
	wantCode(t, err, "customer_required")
	eq(t, "nothing posted", f.StockQty(w.ID), "200")

	// Walk-in, cash: 2 × 100 refunded, stock back at 2 × 70.
	r := must(s.CreateReturnWithoutInvoice(f.Ctx, base))
	f.AssertInvariants()
	eq(t, "total", r.Total, "200")
	eq(t, "cost", r.CostTotal, "140")
	eq(t, "refunded", r.Refunded, "200")
	eq(t, "unit cost", r.Lines[0].UnitCost, "70")
	if r.RefundMethod != "cash" {
		t.Errorf("refund method %s", r.RefundMethod)
	}
	eq(t, "cash", f.AccountBalance("1100"), "99800")
	eq(t, "sales returns", f.AccountBalance("4110"), "200")
	eq(t, "cogs", f.AccountBalance("5100"), "-140")
	eq(t, "stock", f.StockQty(w.ID), "202")
	eq(t, "stock value", f.StockValue(w.ID), "14140")
	if n := count(t, f, `SELECT count(*) FROM sales.sales_returns WHERE id = $1 AND invoice_id IS NULL AND refund_method = 'cash'`, r.ID); n != 1 {
		t.Error("return row")
	}
	if n := count(t, f, `SELECT count(*) FROM audit.audit_log WHERE entity_id = $1 AND action = 'override'`, r.ID); n != 1 {
		t.Error("the manager override is not audited")
	}

	// Cara gets a credit note of 90; her next sale of 100 uses it, leaving 10 on credit.
	cn := base
	cn.CustomerID, cn.Lines = cara, []sales.NoInvoiceReturnLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("90")}}
	r = must(s.CreateReturnWithoutInvoice(f.Ctx, cn))
	f.AssertInvariants()
	if r.RefundMethod != "credit_note" {
		t.Errorf("default for a customer: %s", r.RefundMethod)
	}
	eq(t, "credit kept", r.CreditKept, "90")
	eq(t, "cara owes", f.PartyBalance(cara, "ar"), "-90")
	sale := sell(t, f, s, sales.SaleInput{CustomerID: cara, Date: testkit.Day(4), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("1")}}})
	eq(t, "credit note used", sale.Paid, "90")
	eq(t, "left on credit", sale.Credit, "10")
	eq(t, "cara owes now", f.PartyBalance(cara, "ar"), "10")

	// Dina is refunded by bank; the goods are damaged.
	bk := base
	bk.CustomerID, bk.RefundMethod, bk.ToState = dina, "bank", inventory.StateDamaged
	bk.Lines = []sales.NoInvoiceReturnLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("95")}}
	r = must(s.CreateReturnWithoutInvoice(f.Ctx, bk))
	f.AssertInvariants()
	eq(t, "bank", f.AccountBalance("1200"), "99905")
	eq(t, "dina owes nothing", f.PartyBalance(dina, "ar"), "0")
	eq(t, "damaged", f.StockQtyState(w.ID, inventory.StateDamaged), "1")

	// Lot-tracked items need their lot; serial and service items cannot come back this way.
	lotted := f.Item(inventory.ItemInput{Name: "Paint", SalePrice: d("20"), Lots: true})
	bad := base
	bad.Lines = []sales.NoInvoiceReturnLine{{ItemID: lotted.ID, Qty: d("1")}}
	_, err = s.CreateReturnWithoutInvoice(f.Ctx, bad)
	wantCode(t, err, "lot_required")
	lot := f.Lot(lotted.ID, "L1", dec.Zero)
	f.Stock(lotted.ID, lot, d("10"), dec.Zero, d("120"))
	bad.Lines[0].LotID = lot
	r = must(s.CreateReturnWithoutInvoice(f.Ctx, bad))
	eq(t, "lot cost", r.CostTotal, "12")
	f.AssertInvariants()
	svcItem := f.Item(inventory.ItemInput{Name: "Fitting", SalePrice: d("50"), ItemType: "service"})
	bad.Lines = []sales.NoInvoiceReturnLine{{ItemID: svcItem.ID, Qty: d("1")}}
	_, err = s.CreateReturnWithoutInvoice(f.Ctx, bad)
	wantCode(t, err, "not_stocked")

	// Profit by product counts the returns on their day: sold 1 (100 / 70), returned 4 widgets
	// (200 + 90 + 95 = 385 refunded, 4 × 70 = 280 cost).
	rows := must(s.ProfitByProduct(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID, ItemID: w.ID}))
	if len(rows) != 1 {
		t.Fatalf("rows %+v", rows)
	}
	eq(t, "qty", rows[0].Qty, "-3")
	eq(t, "revenue", rows[0].Revenue, "-285")
	eq(t, "cost", rows[0].Cost, "-210")
	eq(t, "returned", rows[0].Returned, "385")

	// Over HTTP: the clerk is refused, the manager posts.
	h := s.Routes()
	do := func(ctx context.Context, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		_ = json.NewEncoder(&buf).Encode(body)
		req := httptest.NewRequest(http.MethodPost, "/returns/without-invoice", &buf).WithContext(context.WithoutCancel(ctx))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	body := map[string]any{"warehouse_id": f.WarehouseID, "date": "2027-01-05", "reason": "no receipt", "refund_method": "cash",
		"lines": []map[string]any{{"item_id": w.ID, "qty": "1"}}}
	if rec := do(clerk, body); rec.Code != http.StatusForbidden {
		t.Errorf("clerk: %d", rec.Code)
	}
	rec := do(f.Ctx, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("manager: %d %s", rec.Code, rec.Body.String())
	}
	var res sales.NoInvoiceReturnResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	eq(t, "http total", res.Total, "100")
	eq(t, "http cost", res.CostTotal, "70")
	f.AssertInvariants()
}
