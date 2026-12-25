package templates

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/hr"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/payroll"
	posmod "github.com/erp/erp/internal/modules/pos"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/modules/wms"
	"github.com/erp/erp/internal/testkit"
)

// swapLoader replaces a loader for one test and puts the real one back afterwards.
func swapLoader(t *testing.T, docType string, fn Loader) {
	t.Helper()
	old, had := LoaderFor(docType)
	RegisterLoader(docType, fn)
	t.Cleanup(func() {
		if had {
			RegisterLoader(docType, old)
		} else {
			loaders.Delete(docType)
		}
	})
}

// mustErr carries a setup error from must to failOnPanic.
type mustErr struct{ err error }

// must unwraps a service call made during test setup. Go cannot pass t next to a multi-value
// call, so a failure panics with mustErr and failOnPanic, deferred by the caller, turns it into
// t.Fatal.
func must[T any](v T, err error) T {
	if err != nil {
		panic(mustErr{err})
	}
	return v
}

func failOnPanic(t *testing.T) {
	if r := recover(); r != nil {
		if e, ok := r.(mustErr); ok {
			t.Fatalf("setup: %v", e.err)
		}
		panic(r)
	}
}

// printCase is one document printed by id, with what its output must contain.
type printCase struct {
	name    string
	docType string
	id      uuid.UUID
	params  map[string]string
	html    []string // in the HTML output
	escpos  []string // in the ESC/POS job
	absent  []string // in neither
}

// docs posts one document of every printable type through the modules' own services.
type docs struct {
	invoice, quick, posSale  sales.SaleResult
	creditNote               sales.ReturnResult
	walkInReturn             sales.NoInvoiceReturnResult
	quotation                sales.DocResult
	order, pickOrder         sales.OrderResult // pickOrder is the one the picks are for
	delivery                 sales.DeliveryResult
	payment                  acct.PaymentResult
	po                       purchase.Order
	grn                      purchase.GRN
	bill, quickBill          purchase.PurchaseResult
	purchaseReturn           purchase.ReturnResult
	payslip                  payroll.Payslip
	wave                     wms.Wave
	customer, vendor, riceID uuid.UUID
	waveBin, registerName    string
}

func postDocuments(t *testing.T, f *testkit.Fixture) docs {
	t.Helper()
	defer failOnPanic(t)
	var x docs
	ctx := f.Ctx
	rice := f.Item(inventory.ItemInput{Code: "RICE-5KG", Name: "Basmati Rice 5kg", Barcode: "RICE5KG", Uom: "pcs", CostPrice: dm("120"), SalePrice: dm("200")})
	x.riceID = rice.ID
	f.Stock(rice.ID, uuid.Nil, dm("100"), decimal.Zero, dm("12000"))
	x.customer = f.Customer("Rahim Store", dm("100000"), 30)
	x.vendor = f.Vendor("Punjab Suppliers")
	ss := &sales.Service{Pool: f.Pool}

	// Sales: an invoice partly paid with the rest in three installments, a walk-in quick sale, a
	// POS receipt with change, and a credit note for one bag of the invoice.
	x.invoice = must(ss.CreateSale(ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Kind: "invoice", CustomerID: x.customer,
		Date: testkit.Day(2), Lines: []sales.SaleLine{{ItemID: rice.ID, Qty: dm("10")}},
		Payments: []sales.Tender{{Method: "cash", Amount: dm("500")}}, Installments: &sales.InstallmentInput{Frequency: "monthly", Count: 3},
		Notes: "Deliver to the back door"}))
	x.quick = must(ss.CreateSale(ctx, sales.SaleInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Kind: "quick", Date: testkit.Day(2),
		Lines: []sales.SaleLine{{ItemID: rice.ID, Qty: dm("2")}}, Payments: []sales.Tender{{Method: "cash", Amount: dm("400")}}}))
	ps := &posmod.Service{Pool: f.Pool, Sales: ss}
	x.registerName = "Till One"
	term := must(ps.CreateTerminal(ctx, posmod.TerminalInput{Code: "T1", Name: x.registerName, WarehouseID: f.WarehouseID, BranchID: f.BranchID}))
	shift := must(ps.OpenShift(ctx, posmod.OpenShiftInput{TerminalID: term.ID, Date: testkit.Day(3)}))
	sold := must(ps.Sell(ctx, posmod.SaleInput{ShiftID: shift.ID, Lines: []sales.SaleLine{{ItemID: rice.ID, Qty: dm("3")}},
		Tenders: []sales.Tender{{Method: "cash", Amount: dm("1000")}}}))
	x.posSale = sold.SaleResult
	x.creditNote = must(ss.CreateReturn(ctx, sales.ReturnInput{CompanyID: f.CompanyID, InvoiceID: x.invoice.ID, Date: testkit.Day(4),
		Lines: []sales.ReturnLine{{InvoiceLineID: x.invoice.Lines[0].ID, Qty: dm("1")}}, Reason: "Torn bag"}))
	// A walk-in brings a bag back without the invoice: refunded in cash at 180, no customer.
	refund := dm("180")
	x.walkInReturn = must(ss.CreateReturnWithoutInvoice(ctx, sales.NoInvoiceReturnInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID,
		Date: testkit.Day(4), RefundMethod: "cash", Reason: "Receipt lost at the old shop",
		Lines: []sales.NoInvoiceReturnLine{{ItemID: rice.ID, Qty: dm("1"), UnitPrice: &refund}}}))

	// Quotation → sales order → delivery.
	x.quotation = must(ss.CreateQuotation(ctx, sales.QuotationInput{CompanyID: f.CompanyID, CustomerID: x.customer, Date: testkit.Day(5),
		Lines: []sales.OrderLine{{ItemID: rice.ID, Qty: dm("5")}}}))
	x.order = must(ss.CreateSalesOrder(ctx, sales.OrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(6), QuotationID: x.quotation.ID}))
	x.delivery = must(ss.DeliverOrder(ctx, sales.DeliveryInput{CompanyID: f.CompanyID, OrderID: x.order.ID, Date: testkit.Day(7)}))

	// The customer pays 300.
	x.payment = must((&acct.Service{Pool: f.Pool}).ReceivePayment(ctx, acct.PaymentInput{CompanyID: f.CompanyID, Date: testkit.Day(8), Direction: "in",
		PartyID: x.customer, Method: "bank", Amount: dm("300"), Reference: "TRX-77"}))

	// Purchase: order → receipt → bill, a return against the bill, and a quick purchase half paid.
	pc := &purchase.Service{Pool: f.Pool}
	x.po = must(pc.CreateOrder(ctx, purchase.OrderInput{VendorID: x.vendor, Date: testkit.Day(9),
		Lines: []purchase.OrderLineInput{{ItemID: rice.ID, Qty: dm("50"), UnitPrice: dm("110")}}}))
	must(pc.SetOrderStatus(ctx, x.po.ID, purchase.ActionApprove, 0, ""))
	x.grn = must(pc.ReceiveGoods(ctx, purchase.ReceiveInput{OrderID: x.po.ID, Date: testkit.Day(10), VendorRef: "DC-881"}))
	x.bill = must(pc.BillGRN(ctx, purchase.BillGRNInput{GRNID: x.grn.ID, Date: testkit.Day(11), VendorRef: "SUP-INV-42"}))
	x.purchaseReturn = must(pc.ReturnPurchase(ctx, purchase.ReturnInput{BillID: x.bill.BillID, Date: testkit.Day(12), Reason: "Wet bags",
		Lines: []purchase.ReturnLine{{BillLineID: x.bill.Lines[0].ID, Qty: dm("5")}}}))
	x.quickBill = must(pc.QuickPurchase(ctx, purchase.QuickPurchaseInput{VendorID: x.vendor, Date: testkit.Day(13),
		Lines:   []purchase.QuickPurchaseLine{{ItemID: rice.ID, Qty: dm("20"), UnitPrice: dm("115")}},
		Payment: &purchase.PaymentInput{Method: "cash", Amount: dm("1000")}}))

	// Payroll: one employee on a fixed basic salary with a fixed deduction.
	pay := &payroll.Service{Pool: f.Pool}
	people := &hr.Service{Pool: f.Pool}
	group := must(pay.CreatePayGroup(ctx, payroll.PayGroupInput{CompanyID: f.CompanyID, Code: "MONTHLY", Frequency: "monthly"}))
	for _, c := range []payroll.ComponentInput{
		{CompanyID: f.CompanyID, Code: "BASIC", Name: "Basic salary", Kind: payroll.KindEarning, Calc: payroll.CalcFixed, Taxable: true, AccountRole: "salary_expense", Sort: 10},
		{CompanyID: f.CompanyID, Code: "EOBI", Name: "EOBI", Kind: payroll.KindDeduct, Calc: payroll.CalcFixed, AccountRole: "social_security_payable", Sort: 20},
	} {
		must(pay.CreateComponent(ctx, c))
	}
	eobi := dm("370")
	structure := must(pay.CreateStructure(ctx, payroll.StructureInput{CompanyID: f.CompanyID, Code: "STAFF",
		Lines: []payroll.StructureLineInput{{Component: "BASIC"}, {Component: "EOBI", DefaultValue: &eobi}}}))
	dept := must(people.CreateDepartment(ctx, hr.OrgUnitInput{CompanyID: f.CompanyID, Code: "SAL", Name: "Sales"}))
	emp := must(people.CreateEmployee(ctx, hr.EmployeeInput{CompanyID: f.CompanyID, Name: "Ali Raza", DepartmentID: dept, JoinDate: hr.Date(2026, 6, 1),
		PayGroupID: group, PayType: "monthly", Bank: []byte(`{"bank_name":"HBL","account_no":"0012345678"}`)}))
	must(pay.SetSalary(ctx, payroll.SalaryInput{CompanyID: f.CompanyID, EmployeeID: emp.ID, StructureID: structure, EffectiveFrom: hr.Date(2026, 12, 1),
		Values: map[string]decimal.Decimal{"BASIC": dm("50000")}}))
	run := must(pay.CreateRun(ctx, payroll.RunInput{CompanyID: f.CompanyID, PayGroupID: group, PeriodStart: hr.Date(2027, 1, 1), PeriodEnd: hr.Date(2027, 1, 31)}))
	must(pay.Compute(ctx, run.ID))
	x.payslip = must(pay.EmployeePayslip(ctx, run.ID, emp.ID))

	// Warehouse: a pick bin holding 30 bags and a wave picking 4 of them for the sales order.
	ws := &wms.Service{Pool: f.Pool}
	x.waveBin = "A-01"
	bin := must(ws.CreateBin(ctx, wms.BinInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Level: "bin", Code: x.waveBin, BinType: wms.BinPick, PickSequence: 10}))
	stg := must(ws.CreateBin(ctx, wms.BinInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Level: "bin", Code: "STG", BinType: wms.BinStaging, PickSequence: 99}))
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		return wms.ReceiveIntoBin(ctx, tx, wms.PlaceInput{CompanyID: f.CompanyID, BinID: bin.ID, ItemID: rice.ID, Qty: dm("30")})
	})
	// x.order is already delivered: the picks are for another one.
	x.pickOrder = must(ss.CreateSalesOrder(ctx, sales.OrderInput{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Date: testkit.Day(8), CustomerID: x.customer,
		Lines: []sales.OrderLine{{ItemID: rice.ID, Qty: dm("4")}}}))
	plan := must(ws.CreatePicks(ctx, wms.PickRequest{CompanyID: f.CompanyID, WarehouseID: f.WarehouseID, Strategy: wms.PickBatch, StagingBinID: stg.ID,
		Orders: []wms.PickOrder{{SourceType: "sales.order", SourceID: x.pickOrder.ID, Lines: []wms.PickLine{{LineID: x.pickOrder.Lines[0].ID, ItemID: rice.ID, Qty: dm("4")}}}}}))
	if len(plan.Waves) != 1 {
		t.Fatalf("pick plan: %+v", plan)
	}
	x.wave = plan.Waves[0]
	f.AssertInvariants()
	return x
}

// TestPrintByID posts real documents through the modules and prints each one by id as HTML and
// as ESC/POS; another tenant asking for the same ids gets 404.
func TestPrintByID(t *testing.T) {
	defer failOnPanic(t)
	f := testkit.StandardCompany(t)
	x := postDocuments(t, f)
	api := newAPI(t, f, nil)

	cases := []printCase{
		{name: "invoice", docType: DocSalesInvoice, id: x.invoice.ID,
			html:   []string{x.invoice.DocNo, "Rahim Store", "Basmati Rice 5kg", "RICE-5KG", "2,000.00", "1,500.00", "Deliver to the back door", "Main Warehouse", "Demo Traders"},
			escpos: []string{x.invoice.DocNo, "Rahim Store", "TOTAL", "2,000.00", "On credit", "1,500.00", "Cash"}},
		{name: "quick sale", docType: DocSalesInvoice, id: x.quick.ID,
			html:   []string{x.quick.DocNo, "Sales Receipt", "400.00", "Basmati Rice 5kg"},
			escpos: []string{x.quick.DocNo, "400.00"}},
		{name: "pos receipt", docType: DocPOSReceipt, id: x.posSale.ID,
			html:   []string{x.posSale.DocNo, "600.00", "Basmati Rice 5kg", x.registerName},
			escpos: []string{x.posSale.DocNo, "Cashier: Owner", "600.00", "Change", "400.00"}},
		{name: "credit note", docType: DocCreditNote, id: x.creditNote.ID,
			html:   []string{x.creditNote.DocNo, x.invoice.DocNo, "Rahim Store", "200.00", "Torn bag"},
			escpos: []string{x.creditNote.DocNo, "Rahim Store", "Ref: " + x.invoice.DocNo, "200.00"},
			absent: []string{NoInvoiceReturn}},
		{name: "return without invoice", docType: DocCreditNote, id: x.walkInReturn.ID,
			html:   []string{x.walkInReturn.DocNo, NoInvoiceReturn, "Receipt lost at the old shop", "180.00", "Basmati Rice 5kg", "Refund: Cash"},
			escpos: []string{x.walkInReturn.DocNo, "Reference: " + NoInvoiceReturn, "Receipt lost at the old shop", "180.00", "Refund: Cash"},
			absent: []string{"Rahim Store", "Ref: "}},
		{name: "quotation", docType: DocQuotation, id: x.quotation.ID,
			html:   []string{x.quotation.DocNo, "Rahim Store", "1,000.00", "Basmati Rice 5kg"},
			escpos: []string{x.quotation.DocNo, "1,000.00"}},
		{name: "sales order", docType: DocSalesOrder, id: x.order.ID,
			html:   []string{x.order.DocNo, x.quotation.DocNo, "Rahim Store", "1,000.00"},
			escpos: []string{x.order.DocNo, "1,000.00"}},
		{name: "delivery note", docType: DocDeliveryNote, id: x.delivery.ID,
			html:   []string{x.delivery.DocNo, x.order.DocNo, "Rahim Store", "Basmati Rice 5kg", "Total quantity"},
			escpos: []string{x.delivery.DocNo, "Rahim Store", "Total qty"},
			absent: []string{"1,000.00"}},
		{name: "payment receipt", docType: DocPayment, id: x.payment.ID,
			html:   []string{x.payment.DocNo, "Rahim Store", "300.00", "TRX-77", "Bank transfer", "1,000.00"},
			escpos: []string{x.payment.DocNo, "Received from:", "Rahim Store", "AMOUNT", "300.00", "Balance after", "1,000.00"}},
		{name: "statement", docType: DocStatement, id: x.customer, params: map[string]string{"from": "2027-01-01", "to": "2027-01-31"},
			html:   []string{"Rahim Store", x.invoice.DocNo, x.creditNote.DocNo, x.payment.DocNo, "2,000.00", "1,000.00"},
			escpos: []string{"Rahim Store", x.invoice.DocNo, "BALANCE", "1,000.00"}},
		{name: "purchase order", docType: DocPurchaseOrder, id: x.po.ID,
			html:   []string{x.po.DocNo, "Punjab Suppliers", "5,500.00", "Basmati Rice 5kg"},
			escpos: []string{x.po.DocNo, "Supplier: Punjab Suppliers", "5,500.00"}},
		{name: "goods received note", docType: DocGRN, id: x.grn.ID,
			html:   []string{x.grn.DocNo, x.po.DocNo, "DC-881", "Punjab Suppliers", "Basmati Rice 5kg"},
			escpos: []string{x.grn.DocNo, "Punjab Suppliers", "Total qty"},
			absent: []string{"5,500.00"}},
		{name: "vendor bill", docType: DocVendorBill, id: x.bill.BillID,
			html:   []string{x.bill.DocNo, "Punjab Suppliers", "SUP-INV-42", x.grn.DocNo, "5,500.00", "Purchase Invoice"},
			escpos: []string{x.bill.DocNo, "Punjab Suppliers", "5,500.00", "On credit"}},
		{name: "quick purchase", docType: DocVendorBill, id: x.quickBill.BillID,
			html:   []string{x.quickBill.DocNo, "Punjab Suppliers", "2,300.00", "1,000.00", "1,300.00", "6,250.00"},
			escpos: []string{x.quickBill.DocNo, "2,300.00", "Balance after", "6,250.00"}},
		{name: "purchase return", docType: DocPurchaseReturn, id: x.purchaseReturn.ID,
			html:   []string{x.purchaseReturn.DocNo, x.bill.DocNo, "Punjab Suppliers", "550.00", "Wet bags"},
			escpos: []string{x.purchaseReturn.DocNo, "550.00"}},
		{name: "payslip", docType: DocPayslip, id: x.payslip.ID,
			html:   []string{"Ali Raza", "Sales", "Basic salary", "EOBI", "50,000.00", "49,630.00", "HBL ****5678", "January 2027"},
			escpos: []string{"Ali Raza", "NET PAY", "49,630.00", "Basic salary"},
			absent: []string{"0012345678"}},
		{name: "pick list", docType: DocPickList, id: x.wave.ID,
			html:   []string{x.wave.DocNo, x.waveBin, "Basmati Rice 5kg", x.pickOrder.DocNo, "Main Warehouse"},
			escpos: []string{x.wave.DocNo, "[ ] " + x.waveBin, "Basmati Rice 5kg", x.pickOrder.DocNo}},
	}

	other := testkit.NewCompany(t, testkit.Options{})
	stranger := newAPI(t, other, nil)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := map[string]any{"doc_type": c.docType, "id": c.id, "params": c.params}
			w := api.do("POST", "/print", body)
			if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
				t.Fatalf("html: %d %s", w.Code, w.Body)
			}
			out := w.Body.String()
			if strings.Contains(out, "{{") {
				t.Errorf("html has template syntax left")
			}
			for _, s := range c.html {
				if !strings.Contains(out, s) {
					t.Errorf("html is missing %q", s)
				}
			}
			body["output"] = "escpos"
			w = api.do("POST", "/print", body)
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/octet-stream" || !bytes.HasPrefix(w.Body.Bytes(), []byte{0x1B, 0x40}) {
				t.Fatalf("escpos: %d %s", w.Code, w.Body)
			}
			job := w.Body.String()
			for _, s := range c.escpos {
				if !strings.Contains(job, s) {
					t.Errorf("escpos job is missing %q", s)
				}
			}
			for _, s := range c.absent {
				if strings.Contains(out, s) || strings.Contains(job, s) {
					t.Errorf("%q should not be printed", s)
				}
			}
			// RLS: the same id in another tenant does not exist.
			delete(body, "output")
			if w := stranger.do("POST", "/print", body); w.Code != http.StatusNotFound {
				t.Errorf("other tenant: %d %s", w.Code, w.Body)
			}
		})
	}

	// Balances read from the party ledger at the moment of each document.
	f.Tx(func(ctx context.Context, tx pgx.Tx) error {
		check := func(what string, got decimal.Decimal, want string) {
			t.Helper()
			if !got.Equal(dm(want)) {
				t.Errorf("%s = %s, want %s", what, got, want)
			}
		}
		v, err := loadSalesInvoice(ctx, tx, x.invoice.ID)
		if err != nil {
			return err
		}
		inv := v.(Document)
		check("invoice balance before", inv.Customer.BalanceBefore, "0")
		check("invoice balance after", inv.Customer.BalanceAfter, "1500")
		if len(inv.Installments) != 3 || len(inv.Payments) != 1 || inv.Payments[0].Method != "Cash" || inv.Title != "Invoice" {
			t.Errorf("invoice: installments %v payments %v title %q", inv.Installments, inv.Payments, inv.Title)
		}
		v, err = loadCreditNote(ctx, tx, x.creditNote.ID)
		if err != nil {
			return err
		}
		check("credit note balance before", v.(Document).Customer.BalanceBefore, "1500")
		check("credit note balance after", v.(Document).Customer.BalanceAfter, "1300")
		v, err = loadPayment(ctx, tx, x.payment.ID)
		if err != nil {
			return err
		}
		p := v.(Payment)
		check("payment balance before", p.BalanceBefore, "1300")
		check("payment balance after", p.BalanceAfter, "1000")
		if len(p.Allocations) == 0 || p.Title != "Payment Receipt" || p.CollectedBy != "Owner" {
			t.Errorf("payment: %+v", p)
		}
		v, err = loadVendorBill(ctx, tx, x.quickBill.BillID)
		if err != nil {
			return err
		}
		check("quick purchase vendor balance before", v.(Document).Vendor.BalanceBefore, "4950")
		check("quick purchase vendor balance after", v.(Document).Vendor.BalanceAfter, "6250")
		check("quick purchase still owed", v.(Document).CreditAmount, "1300")

		st, err := loadStatement(WithParams(ctx, map[string]string{"from": "2027-01-03", "to": "2027-01-31"}), tx, x.customer)
		if err != nil {
			return err
		}
		s := st.(Statement)
		check("statement opening", s.OpeningBalance, "1500") // the invoice and its cash part are before the 3rd
		check("statement closing", s.ClosingBalance, "1000")
		if len(s.Rows) != 2 || !s.Rows[1].Balance.Equal(dm("1000")) {
			t.Errorf("statement rows: %+v", s.Rows)
		}
		// A supplier: the ap side by default, owed amounts positive; from defaults to 90 days before
		// to (to itself defaults to today, before these January 2027 test dates).
		vst, err := loadStatement(WithParams(ctx, map[string]string{"to": "2027-01-31"}), tx, x.vendor)
		if err != nil {
			return err
		}
		check("vendor statement closing", vst.(Statement).ClosingBalance, "6250")
		return nil
	})

	// Statement parameters are checked.
	if w := api.do("POST", "/print", map[string]any{"doc_type": DocStatement, "id": x.customer, "params": map[string]string{"side": "xx"}}); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("bad side: %d %s", w.Code, w.Body)
	}
	if w := api.do("POST", "/print", map[string]any{"doc_type": DocStatement, "id": x.customer, "params": map[string]string{"from": "2027-02-01", "to": "2027-01-01"}}); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("reversed period: %d %s", w.Code, w.Body)
	}
	// A label cannot be printed by id; ESC/POS is refused for it.
	if w := api.do("POST", "/print", map[string]any{"doc_type": DocLabel, "id": uuid.New(), "output": "escpos"}); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("label escpos: %d", w.Code)
	}
	// Preview of a stored template with a real document.
	tp := must((&Service{Pool: f.Pool}).Create(f.Ctx, TemplateInput{DocType: DocStatement, Name: "Short khata", HTML: "<p>{{party.name}} {{money opening_balance}} {{money closing_balance}}</p>"}))
	w := api.do("POST", "/print-templates/"+tp.ID.String()+"/preview", map[string]any{"source_id": x.customer, "params": map[string]string{"from": "2027-01-03", "to": "2027-01-31"}})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<p>Rahim Store 1,500.00 1,000.00</p>") {
		t.Errorf("preview with a real statement: %d %s", w.Code, w.Body)
	}
}
