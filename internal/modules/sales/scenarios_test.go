package sales_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/testkit"
)

// Scenario 0 step 3: POS sale of a simple product to a walk-in customer.
func TestS00SimpleProductSale(t *testing.T) {
	f := testkit.StandardCompany(t)
	sh := f.Item(inventory.ItemInput{Name: "Shampoo 200ml", Barcode: "8961000000017", Uom: "pcs", CostPrice: d("250"), SalePrice: d("320")})
	f.Stock(sh.ID, uuid.Nil, d("100"), dec.Zero, d("25000"))
	s := svc(f)

	res := sell(t, f, s, sales.SaleInput{Kind: "pos", Date: testkit.Day(1),
		Lines: []sales.SaleLine{{ItemID: sh.ID, Qty: d("30")}}, Payments: cash("9600")})
	if !strings.HasPrefix(res.DocNo, "POS-") {
		t.Errorf("doc no %s", res.DocNo)
	}
	eq(t, "total", res.Total, "9600")
	eq(t, "cost", res.CostTotal, "7500")
	eq(t, "profit", res.Profit, "2100")
	eq(t, "unit cost", res.Lines[0].UnitCost, "250")
	eq(t, "stock", f.StockQty(sh.ID), "70")
	eq(t, "stock value", f.StockValue(sh.ID), "17500")
	eq(t, "cash", f.AccountBalance("1100"), "109600")
	eq(t, "sales", f.AccountBalance("4100"), "-9600")
	eq(t, "cogs", f.AccountBalance("5100"), "7500")

	rows := must(s.ProfitByProduct(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID}))
	if len(rows) != 1 {
		t.Fatalf("profit rows %d", len(rows))
	}
	eq(t, "pbp qty", rows[0].Qty, "30")
	eq(t, "pbp revenue", rows[0].Revenue, "9600")
	eq(t, "pbp cost", rows[0].Cost, "7500")
	eq(t, "pbp profit", rows[0].Profit, "2100")
	if n := count(t, f, `SELECT count(*) FROM core.outbox WHERE event_type = 'sales.invoice.posted' AND aggregate_id = $1`, res.ID); n != 1 {
		t.Errorf("outbox events %d", n)
	}
	if n := count(t, f, `SELECT count(*) FROM audit.audit_log WHERE entity = 'sales.invoice' AND entity_id = $1 AND action = 'post'`, res.ID); n != 1 {
		t.Errorf("audit rows %d", n)
	}
}

// Scenario 1 steps 7-10: credit sale with part payment, receipt, due list, return.
func TestS01GiftSetOnCredit(t *testing.T) {
	f := testkit.StandardCompany(t)
	gift := f.Item(inventory.ItemInput{Name: "Bridal Gift Set", ItemType: "kit", SalePrice: d("3500")})
	f.Stock(gift.ID, uuid.Nil, d("10"), dec.Zero, d("23000"))
	ali := f.Customer("Ali", d("50000"), 20)
	s := svc(f)

	// Step 7, day 3.
	res := sell(t, f, s, sales.SaleInput{Kind: "quick", Date: testkit.Day(3), CustomerID: ali,
		Lines: []sales.SaleLine{{ItemID: gift.ID, Qty: d("6"), UnitPrice: p("3500")}}, Payments: cash("10000")})
	eq(t, "total", res.Total, "21000")
	eq(t, "paid", res.Paid, "10000")
	eq(t, "on credit", res.Credit, "11000")
	if res.DueDate == nil || !res.DueDate.Equal(testkit.Day(23)) {
		t.Errorf("due date %v, want day 23", res.DueDate)
	}
	eq(t, "line unit cost", res.Lines[0].UnitCost, "2300")
	eq(t, "line cost", res.Lines[0].CostTotal, "13800")
	eq(t, "line profit", res.Lines[0].Profit, "7200")
	eq(t, "Ali balance", f.PartyBalance(ali, "ar"), "11000")
	eq(t, "stock", f.StockQty(gift.ID), "4")
	eq(t, "stock value", f.StockValue(gift.ID), "9200")
	eq(t, "cogs", f.AccountBalance("5100"), "13800")

	// Step 9, day 18.
	pay := must(s.ReceivePayment(f.Ctx, sales.ReceiptInput{CompanyID: f.CompanyID, CustomerID: ali, Date: testkit.Day(18), Method: "cash", Amount: d("5000")}))
	eq(t, "balance after receipt", pay.Balance, "6000")
	f.AssertInvariants()
	out := must(s.Outstanding(f.Ctx, f.CompanyID, ali, testkit.Day(18)))
	if len(out.OpenItems) != 1 {
		t.Fatalf("open items %d", len(out.OpenItems))
	}
	eq(t, "open item amount", out.OpenItems[0].Amount, "21000")
	eq(t, "open item open", out.OpenItems[0].Open, "6000")
	eq(t, "available credit", out.AvailableCredit, "44000")

	due := must(s.DueList(f.Ctx, sales.DueFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(22), OverdueOnly: true}))
	if len(due.Rows) != 0 {
		t.Errorf("day 22 overdue list should be empty, got %d rows", len(due.Rows))
	}
	due = must(s.DueList(f.Ctx, sales.DueFilter{CompanyID: f.CompanyID, AsOf: testkit.Day(24), OverdueOnly: true}))
	if len(due.Customers) != 1 || due.Customers[0].PartyID != ali {
		t.Fatalf("day 24 overdue list: %+v", due.Customers)
	}
	eq(t, "overdue Ali", due.Customers[0].Overdue, "6000")
	eq(t, "bucket 1-7", due.Customers[0].D1to7, "6000")
	if due.Customers[0].MaxDaysOverdue != 1 || due.Rows[0].Bucket != "1-7" {
		t.Errorf("days overdue %d bucket %s", due.Customers[0].MaxDaysOverdue, due.Rows[0].Bucket)
	}

	// Step 10, day 25: return 1.
	ret := must(s.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: res.ID, Date: testkit.Day(25),
		Lines: []sales.ReturnLine{{InvoiceLineID: res.Lines[0].ID, Qty: d("1")}}}))
	f.AssertInvariants()
	eq(t, "return total", ret.Total, "3500")
	eq(t, "return cost", ret.CostTotal, "2300")
	eq(t, "invoice reduced", ret.InvoiceLess, "3500")
	eq(t, "Ali balance after return", f.PartyBalance(ali, "ar"), "2500")
	eq(t, "stock after return", f.StockQty(gift.ID), "5")
	eq(t, "stock value after return", f.StockValue(gift.ID), "11500")
	eq(t, "sales", f.AccountBalance("4100"), "-21000")
	eq(t, "sales returns", f.AccountBalance("4110"), "3500")
	eq(t, "cogs net", f.AccountBalance("5100"), "11500")
	eq(t, "cash", f.AccountBalance("1100"), "115000")

	rows := must(s.ProfitByProduct(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID}))
	eq(t, "pbp qty", rows[0].Qty, "5")
	eq(t, "pbp revenue", rows[0].Revenue, "17500")
	eq(t, "pbp cost", rows[0].Cost, "11500")
	eq(t, "pbp profit", rows[0].Profit, "6000")

	k := must(s.Khata(f.Ctx, sales.KhataFilter{CompanyID: f.CompanyID, PartyID: ali}))
	if len(k.Rows) != 4 {
		t.Fatalf("khata rows %d", len(k.Rows))
	}
	want := []struct{ dr, cr, bal string }{{"21000", "0", "21000"}, {"0", "10000", "11000"}, {"0", "5000", "6000"}, {"0", "3500", "2500"}}
	for i, w := range want {
		eq(t, "khata debit", k.Rows[i].Debit, w.dr)
		eq(t, "khata credit", k.Rows[i].Credit, w.cr)
		eq(t, "khata balance", k.Rows[i].Balance, w.bal)
	}
	eq(t, "khata closing", k.Closing, "2500")

	// Returning more than is left is rejected and changes nothing.
	_, err := s.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: res.ID, Date: testkit.Day(26),
		Lines: []sales.ReturnLine{{InvoiceLineID: res.Lines[0].ID, Qty: d("6")}}})
	wantCode(t, err, "over_return")
	eq(t, "stock unchanged", f.StockQty(gift.ID), "5")
	f.AssertInvariants()
}

// Scenario 2: sell in kg, sell by amount, rounding.
func TestS02SellByWeightAndAmount(t *testing.T) {
	f := testkit.StandardCompany(t)
	rice := f.Item(inventory.ItemInput{Name: "Basmati Rice", Uom: "kg", SalePrice: d("260"),
		AltUoms: []inventory.AltUom{{UomCode: "bag", Factor: d("25"), PurchaseDefault: true}}})
	f.Stock(rice.ID, uuid.Nil, d("250"), dec.Zero, d("50000"))
	s := svc(f)

	r1 := sell(t, f, s, sales.SaleInput{Kind: "pos", Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: rice.ID, Qty: d("7.5")}}, Payments: cash("1950")})
	eq(t, "sale 1 total", r1.Total, "1950")
	eq(t, "sale 1 cost", r1.CostTotal, "1500")
	eq(t, "sale 1 profit", r1.Profit, "450")

	r2 := sell(t, f, s, sales.SaleInput{Kind: "pos", Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: rice.ID, Amount: d("520")}}, Payments: []sales.Tender{{Method: "cash"}}})
	eq(t, "sale 2 qty", r2.Lines[0].Qty, "2")
	eq(t, "sale 2 total", r2.Total, "520")
	eq(t, "sale 2 cost", r2.CostTotal, "400")
	eq(t, "rice", f.StockQty(rice.ID), "240.5")
	eq(t, "rice value", f.StockValue(rice.ID), "48100")

	r3 := sell(t, f, s, sales.SaleInput{Kind: "pos", Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: rice.ID, Amount: d("500")}}, Payments: []sales.Tender{{Method: "cash"}}})
	eq(t, "sale 3 qty", r3.Lines[0].Qty, "1.923")
	eq(t, "sale 3 line", r3.Lines[0].LineTotal, "499.98")
	eq(t, "sale 3 rounding", r3.Rounding, "0.02")
	eq(t, "sale 3 total", r3.Total, "500")
	eq(t, "sale 3 cost", r3.CostTotal, "384.6")
	eq(t, "rounding account", f.AccountBalance("6320"), "-0.02")
	eq(t, "cash", f.AccountBalance("1100"), "102970")

	// One bag at the bag price (25 × 260).
	r4 := sell(t, f, s, sales.SaleInput{Kind: "pos", Date: testkit.Day(3), Lines: []sales.SaleLine{{ItemID: rice.ID, Qty: d("1"), Uom: "bag"}}, Payments: []sales.Tender{{Method: "cash"}}})
	eq(t, "bag qty", r4.Lines[0].Qty, "25")
	eq(t, "bag total", r4.Total, "6500")
	eq(t, "bag cost", r4.CostTotal, "5000")
}

// Scenario 3: same item from two vendors, three valuation settings.
func TestS03TwoVendors(t *testing.T) {
	notebook := func(f *testkit.Fixture, in inventory.ItemInput) inventory.Item {
		in.Name, in.SalePrice = "Notebook", d("80")
		return f.Item(in)
	}
	t.Run("wavg", func(t *testing.T) {
		f := testkit.StandardCompany(t)
		nb := notebook(f, inventory.ItemInput{})
		f.Stock(nb.ID, uuid.Nil, d("100"), dec.Zero, d("5000"))
		f.Stock(nb.ID, uuid.Nil, d("100"), dec.Zero, d("6000"))
		r := sell(t, f, svc(f), sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: nb.ID, Qty: d("50")}}, Payments: cash("4000")})
		eq(t, "cost", r.CostTotal, "2750")
		eq(t, "profit", r.Profit, "1250")
		eq(t, "stock", f.StockQty(nb.ID), "150")
		eq(t, "value", f.StockValue(nb.ID), "8250")
	})
	t.Run("fifo", func(t *testing.T) {
		f := testkit.NewCompany(t, testkit.Options{Valuation: "fifo", OpeningCash: d("100000"), OpeningBank: d("100000")})
		nb := notebook(f, inventory.ItemInput{})
		f.Stock(nb.ID, uuid.Nil, d("100"), dec.Zero, d("5000"))
		f.Stock(nb.ID, uuid.Nil, d("100"), dec.Zero, d("6000"))
		r := sell(t, f, svc(f), sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: nb.ID, Qty: d("50")}}, Payments: cash("4000")})
		eq(t, "cost", r.CostTotal, "2500")
		eq(t, "profit", r.Profit, "1500")
		eq(t, "value", f.StockValue(nb.ID), "8500")
	})
	t.Run("by lot", func(t *testing.T) {
		f := testkit.StandardCompany(t)
		nb := notebook(f, inventory.ItemInput{Lots: true, CostByLot: true})
		lx, ly := f.Lot(nb.ID, "X", dec.Zero), f.Lot(nb.ID, "Y", dec.Zero)
		f.Stock(nb.ID, lx, d("100"), dec.Zero, d("5000"))
		f.Stock(nb.ID, ly, d("100"), dec.Zero, d("6000"))
		s := svc(f)
		r1 := sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: nb.ID, Qty: d("50"), LotID: lx}}, Payments: cash("4000")})
		r2 := sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: nb.ID, Qty: d("50"), LotID: ly}}, Payments: cash("4000")})
		eq(t, "cost X", r1.CostTotal, "2500")
		eq(t, "profit X", r1.Profit, "1500")
		eq(t, "cost Y", r2.CostTotal, "3000")
		eq(t, "profit Y", r2.Profit, "1000")
		eq(t, "value", f.StockValue(nb.ID), "5500")
		if r1.Lines[0].LotID != lx || r2.Lines[0].LotID != ly {
			t.Error("lot not stored on the invoice line")
		}
	})
}

// Scenario 4: a virtual combo deducts its components.
func TestS04VirtualCombo(t *testing.T) {
	f := testkit.StandardCompany(t)
	tea := f.Item(inventory.ItemInput{Name: "Tea", SalePrice: d("45")})
	bis := f.Item(inventory.ItemInput{Name: "Biscuit", SalePrice: d("30")})
	combo := f.Item(inventory.ItemInput{Name: "Tea + Biscuit", ItemType: "combo", SalePrice: d("70")})
	f.Stock(tea.ID, uuid.Nil, d("100"), dec.Zero, d("3000"))
	f.Stock(bis.ID, uuid.Nil, d("100"), dec.Zero, d("2000"))

	_, err := svc(f).CreateSale(f.Ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(2),
		Lines: []sales.SaleLine{{ItemID: combo.ID, Qty: d("1")}}, Payments: cash("70")})
	wantCode(t, err, "combo_no_recipe")

	s := &sales.Service{Pool: f.Pool, Combos: func(ctx context.Context, tx pgx.Tx, itemID uuid.UUID) ([]sales.Component, bool, error) {
		if itemID != combo.ID {
			return nil, false, nil
		}
		return []sales.Component{{ItemID: tea.ID, Qty: d("1")}, {ItemID: bis.ID, Qty: d("1")}}, true, nil
	}}
	r := sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: combo.ID, Qty: d("1")}}, Payments: cash("70")})
	eq(t, "total", r.Total, "70")
	eq(t, "cost", r.CostTotal, "50")
	eq(t, "profit", r.Profit, "20")
	eq(t, "tea", f.StockQty(tea.ID), "99")
	eq(t, "biscuit", f.StockQty(bis.ID), "99")
	if n := count(t, f, `SELECT count(*) FROM sales.invoice_line_components WHERE invoice_line_id = $1`, r.Lines[0].ID); n != 2 {
		t.Errorf("component rows %d", n)
	}
	eq(t, "tea component cost", scalar(t, f, `SELECT cost FROM sales.invoice_line_components WHERE invoice_line_id = $1 AND item_id = $2`, r.Lines[0].ID, tea.ID), "30")

	// Returning the combo brings both components back at their cost.
	ret := must(s.CreateReturn(f.Ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: r.ID, Date: testkit.Day(3),
		Lines: []sales.ReturnLine{{InvoiceLineID: r.Lines[0].ID, Qty: d("1")}}}))
	f.AssertInvariants()
	eq(t, "refund", ret.Refunded, "70")
	eq(t, "tea back", f.StockQty(tea.ID), "100")
	eq(t, "tea value", f.StockValue(tea.ID), "3000")
	eq(t, "biscuit value", f.StockValue(bis.ID), "2000")
	eq(t, "cash", f.AccountBalance("1100"), "100000")
}

// Scenario 6: goods on approval.
func TestS06OnApproval(t *testing.T) {
	f := testkit.StandardCompany(t)
	nk := f.Item(inventory.ItemInput{Name: "Necklace", SalePrice: d("1800")})
	f.Stock(nk.ID, uuid.Nil, d("5"), dec.Zero, d("6000"))
	sara := f.Customer("Sara", dec.Zero, 0)
	s := svc(f)

	note := must(s.IssueApproval(f.Ctx, sales.ApprovalInput{CompanyID: f.CompanyID, CustomerID: sara, WarehouseID: f.WarehouseID, Date: testkit.Day(2),
		Lines: []sales.ApprovalLine{{ItemID: nk.ID, Qty: d("3"), UnitPrice: p("1800")}}}))
	f.AssertInvariants()
	eq(t, "available", f.StockQtyState(nk.ID, inventory.StateAvailable), "2")
	eq(t, "on approval", f.StockQtyState(nk.ID, inventory.StateOnApproval), "3")
	eq(t, "value", f.StockValue(nk.ID), "6000")
	eq(t, "Sara", f.PartyBalance(sara, "ar"), "0")
	rows := must(s.ItemsOnApproval(f.Ctx, f.CompanyID, uuid.Nil))
	if len(rows) != 1 || rows[0].CustomerID != sara {
		t.Fatalf("items on approval %+v", rows)
	}
	eq(t, "on approval qty", rows[0].Qty, "3")
	eq(t, "on approval value", rows[0].SaleValue, "5400")

	res := must(s.SettleApproval(f.Ctx, sales.SettleInput{CompanyID: f.CompanyID, NoteID: note.ID, Date: testkit.Day(5),
		Lines: []sales.SettleLine{{LineID: note.Lines[0].ID, Kept: d("1"), Returned: d("2")}}}))
	f.AssertInvariants()
	if res.Status != "closed" || res.Invoice == nil {
		t.Fatalf("settle: status %s invoice %v", res.Status, res.Invoice)
	}
	eq(t, "invoice", res.Invoice.Total, "1800")
	eq(t, "profit", res.Invoice.Profit, "600")
	eq(t, "available after", f.StockQtyState(nk.ID, inventory.StateAvailable), "4")
	eq(t, "on approval after", f.StockQtyState(nk.ID, inventory.StateOnApproval), "0")
	eq(t, "value after", f.StockValue(nk.ID), "4800")
	eq(t, "Sara after", f.PartyBalance(sara, "ar"), "1800")
	if rows := must(s.ItemsOnApproval(f.Ctx, f.CompanyID, sara)); len(rows) != 0 {
		t.Errorf("nothing should be on approval, got %d rows", len(rows))
	}
	_, err := s.SettleApproval(f.Ctx, sales.SettleInput{CompanyID: f.CompanyID, NoteID: note.ID, Date: testkit.Day(6),
		Lines: []sales.SettleLine{{LineID: note.Lines[0].ID, Returned: d("1")}}})
	wantCode(t, err, "note_closed")
}

// Scenario 7: cash lent and recovered.
func TestS07CashLoan(t *testing.T) {
	f := testkit.StandardCompany(t)
	bilal := f.Customer("Bilal", dec.Zero, 0)
	s := svc(f)

	loan := must(s.LendCash(f.Ctx, sales.LoanInput{CompanyID: f.CompanyID, PartyID: bilal, Date: testkit.Day(1), Principal: d("10000"),
		Installments: 4, FirstDue: testkit.Day(31)}))
	f.AssertInvariants()
	eq(t, "cash", f.AccountBalance("1100"), "90000")
	eq(t, "loan balance", f.PartyBalance(bilal, "loan"), "10000")
	if len(loan.Schedule) != 4 {
		t.Fatalf("schedule %d", len(loan.Schedule))
	}
	wantDue := []string{"2027-01-31", "2027-02-28", "2027-03-31", "2027-04-30"}
	for i, l := range loan.Schedule {
		eq(t, "installment", l.Amount, "2500")
		if l.DueDate.Format("2006-01-02") != wantDue[i] {
			t.Errorf("installment %d due %s, want %s", i+1, l.DueDate.Format("2006-01-02"), wantDue[i])
		}
	}
	for _, day := range []int{31, 61} {
		must(s.RepayLoan(f.Ctx, sales.LoanRepaymentInput{CompanyID: f.CompanyID, PartyID: bilal, Date: testkit.Day(day), Method: "cash", Amount: d("2500")}))
		f.AssertInvariants()
	}
	eq(t, "cash after 2", f.AccountBalance("1100"), "95000")
	eq(t, "loan after 2", f.PartyBalance(bilal, "loan"), "5000")
	if got := must(s.GetLoan(f.Ctx, loan.ID)); got.PaidCount != 2 {
		t.Errorf("paid %d of 4", got.PaidCount)
	}
	for _, day := range []int{91, 121} {
		must(s.RepayLoan(f.Ctx, sales.LoanRepaymentInput{CompanyID: f.CompanyID, PartyID: bilal, Date: testkit.Day(day), Method: "cash", Amount: d("2500")}))
		f.AssertInvariants()
	}
	eq(t, "cash after 4", f.AccountBalance("1100"), "100000")
	eq(t, "loan after 4", f.PartyBalance(bilal, "loan"), "0")
	eq(t, "revenue", f.AccountBalance("4100"), "0")
	eq(t, "trade balance", f.PartyBalance(bilal, "ar"), "0")
	got := must(s.GetLoan(f.Ctx, loan.ID))
	if got.PaidCount != 4 {
		t.Errorf("paid %d of 4", got.PaidCount)
	}
	eq(t, "outstanding", got.Outstanding, "0")
	sum := must(s.LoanSummary(f.Ctx, f.CompanyID, testkit.Day(0), testkit.Day(200), testkit.Day(200)))
	eq(t, "lent", sum.Lent, "10000")
	eq(t, "recovered", sum.Recovered, "10000")
	eq(t, "outstanding total", sum.Outstanding, "0")

	_, err := s.RepayLoan(f.Ctx, sales.LoanRepaymentInput{CompanyID: f.CompanyID, PartyID: bilal, Date: testkit.Day(130), Method: "cash", Amount: d("1")})
	wantCode(t, err, "over_payment")
}

// Scenario 11: kg, pieces and sets (dual-unit items).
func TestS11KgPiecesSets(t *testing.T) {
	f := testkit.StandardCompany(t)
	ms := f.Item(inventory.ItemInput{Name: "Mixed Set", Uom: "set", SecondaryUom: "g", StdQty2PerQty: d("100"), SalePrice: d("300")})
	rings := f.Item(inventory.ItemInput{Name: "Rings", Uom: "g", SecondaryUom: "pcs", StdQty2PerQty: d("0.2"), Lots: true, SalePrice: d("4")})
	f.Stock(ms.ID, uuid.Nil, d("200"), d("20000"), d("33000"))
	lot := f.Lot(rings.ID, "R-1", d("0.2"))
	f.Stock(rings.ID, lot, d("8000"), d("1600"), d("16000"))
	s := svc(f)

	a := sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: ms.ID, Qty: d("10"), UnitPrice: p("300")}}, Payments: []sales.Tender{{Method: "cash"}}})
	eq(t, "A total", a.Total, "3000")
	eq(t, "A cost", a.CostTotal, "1650")
	eq(t, "A profit", a.Profit, "1350")
	eq(t, "A qty2", a.Lines[0].Qty2, "1000")

	b := sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: ms.ID, Qty: d("25"), PriceBasis: "qty2", PriceUom: "kg",
		Qty2: d("2.530"), UnitPrice: p("3000")}}, Payments: []sales.Tender{{Method: "cash"}}})
	eq(t, "B total", b.Total, "7590")
	eq(t, "B cost", b.CostTotal, "4125")
	eq(t, "B profit", b.Profit, "3465")
	eq(t, "B qty2", b.Lines[0].Qty2, "2530")
	eq(t, "weight variance", scalar(t, f, `SELECT diff_qty2 FROM inventory.weight_variances WHERE source_id = $1`, b.ID), "30")
	eq(t, "weight variance value", scalar(t, f, `SELECT value FROM inventory.weight_variances WHERE source_id = $1`, b.ID), "0")

	c := sell(t, f, s, sales.SaleInput{Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: rings.ID, Qty: d("1.5"), Uom: "kg", UnitPrice: p("4000")}}, Payments: []sales.Tender{{Method: "cash"}}})
	eq(t, "C total", c.Total, "6000")
	eq(t, "C cost", c.CostTotal, "3000")
	eq(t, "C profit", c.Profit, "3000")
	eq(t, "C qty", c.Lines[0].Qty, "1500")
	if c.Lines[0].LotID != lot {
		t.Error("lot not picked")
	}

	eq(t, "rings g", f.StockQty(rings.ID), "6500")
	eq(t, "rings pcs", f.StockQty2(rings.ID), "1300")
	eq(t, "rings value", f.StockValue(rings.ID), "13000")
	eq(t, "sets", f.StockQty(ms.ID), "165")
	eq(t, "sets g", f.StockQty2(ms.ID), "16470")
	eq(t, "sets value", f.StockValue(ms.ID), "27225")

	rev, cost, profit := dec.Zero, dec.Zero, dec.Zero
	for _, r := range must(s.ProfitByProduct(f.Ctx, sales.ProfitFilter{CompanyID: f.CompanyID})) {
		rev, cost, profit = rev.Add(r.Revenue), cost.Add(r.Cost), profit.Add(r.Profit)
	}
	eq(t, "revenue", rev, "16590")
	eq(t, "cost", cost, "8775")
	eq(t, "profit", profit, "7815")
	eq(t, "sales account", f.AccountBalance("4100"), "-16590")
	eq(t, "cogs account", f.AccountBalance("5100"), "8775")
}
