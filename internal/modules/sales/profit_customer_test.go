package sales_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// ProfitByCustomer: one row per customer (walk-in sales together), net of returns on the invoice
// and of returns without an invoice, best profit first, with the customer and date filters.
func TestProfitByCustomer(t *testing.T) {
	f := testkit.StandardCompany(t)
	s := svc(f)
	w := f.Item(inventory.ItemInput{Name: "Widget", SalePrice: d("100")})
	f.Stock(w.ID, uuid.Nil, d("100"), dec.Zero, d("5000")) // 50 each
	ali := f.Customer("Ali", d("100000"), 30)
	bea := f.Customer("Bea", d("100000"), 30)

	// Ali 10 × 100 on credit, Bea 4 × 100 on credit, a walk-in 2 × 100 in cash.
	aliSale := sell(t, f, s, sales.SaleInput{CustomerID: ali, Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("10")}}})
	sell(t, f, s, sales.SaleInput{CustomerID: bea, Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("4")}}})
	sell(t, f, s, sales.SaleInput{Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: w.ID, Qty: d("2")}}, Payments: cash("200")})

	// Ali returns 2 on his invoice (day 5); Bea returns 1 without an invoice at 90 (day 6).
	must(s.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: aliSale.ID, Date: testkit.Day(5),
		Lines: []sales.ReturnLine{{InvoiceLineID: aliSale.Lines[0].ID, Qty: d("2")}}}))
	f.AssertInvariants()
	must(s.CreateReturnWithoutInvoice(f.Ctx, sales.NoInvoiceReturnInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(6),
		CustomerID: bea, Reason: "receipt lost", Lines: []sales.NoInvoiceReturnLine{{ItemID: w.ID, Qty: d("1"), UnitPrice: p("90")}}}))
	f.AssertInvariants()

	type want struct {
		id                                         uuid.UUID
		name, qty, revenue, cost, profit, returned string
	}
	check := func(what string, rows []sales.ProfitRow, ws []want) {
		t.Helper()
		if len(rows) != len(ws) {
			t.Fatalf("%s: %d rows, want %d: %+v", what, len(rows), len(ws), rows)
		}
		for i, w := range ws {
			r := rows[i]
			if r.CustomerID != w.id || r.CustomerName != w.name {
				t.Fatalf("%s row %d: customer %s %q, want %s %q", what, i, r.CustomerID, r.CustomerName, w.id, w.name)
			}
			eq(t, what+" "+w.name+" qty", r.Qty, w.qty)
			eq(t, what+" "+w.name+" revenue", r.Revenue, w.revenue)
			eq(t, what+" "+w.name+" cost", r.Cost, w.cost)
			eq(t, what+" "+w.name+" profit", r.Profit, w.profit)
			eq(t, what+" "+w.name+" returned", r.Returned, w.returned)
		}
	}

	// All dates: Ali 8 (800 / 400), Bea 4 − 1 (400 − 90 / 200 − 50), walk-in 2 (200 / 100).
	all := must(s.ProfitByCustomer(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID}))
	check("all", all, []want{
		{ali, "Ali", "8", "800", "400", "400", "200"},
		{bea, "Bea", "3", "310", "150", "160", "90"},
		{uuid.Nil, "Walk-in", "2", "200", "100", "100", "0"},
	})

	// One customer: her invoice and her return without an invoice.
	check("bea", must(s.ProfitByCustomer(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID, CustomerID: bea})), []want{
		{bea, "Bea", "3", "310", "150", "160", "90"},
	})

	// Up to day 3: the invoice return stays on its line (net of it); the day-6 return is out.
	check("to day 3", must(s.ProfitByCustomer(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID, To: testkit.Day(3)})), []want{
		{ali, "Ali", "8", "800", "400", "400", "200"},
		{bea, "Bea", "4", "400", "200", "200", "0"},
		{uuid.Nil, "Walk-in", "2", "200", "100", "100", "0"},
	})

	// From day 4: only the return without an invoice is in the period.
	check("from day 4", must(s.ProfitByCustomer(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID, From: testkit.Day(4)})), []want{
		{bea, "Bea", "-1", "-90", "-50", "-40", "90"},
	})
}
