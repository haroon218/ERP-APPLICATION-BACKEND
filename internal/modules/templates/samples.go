package templates

import (
	"time"

	"github.com/shopspring/decimal"
)

func dm(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func day(y int, m time.Month, dd int) time.Time { return time.Date(y, m, dd, 0, 0, 0, 0, time.UTC) }

func sampleHeader(locale string) Header {
	return Header{
		Company: Company{
			Name: "Demo Traders", LegalName: "Demo Traders (Pvt) Ltd", Address: "12 Market Road, Lahore", Phone: "+92 42 111 222 333",
			Email: "accounts@demo.example", Website: "www.demo.example", TaxID: "NTN 1234567-8", Color: "#0f5c8a",
			Footer: "Thank you for shopping with us.", Terms: "Goods once sold are returned within 7 days with the receipt.", Currency: "PKR",
		},
		Branch:    Branch{Name: "Head Office", Address: "12 Market Road, Lahore", Phone: "+92 42 111 222 333"},
		Locale:    locale,
		PrintedAt: time.Date(2027, 1, 15, 14, 30, 0, 0, time.UTC),
		PrintedBy: "Ayesha Khan",
	}
}

func sampleDocument(docType, locale string) Document {
	titles := map[string]string{
		DocPOSReceipt: "Receipt", DocSalesInvoice: "Tax Invoice", DocQuotation: "Quotation", DocSalesOrder: "Sales Order",
		DocDeliveryNote: "Delivery Note", DocCreditNote: "Credit Note", DocPurchaseOrder: "Purchase Order",
		DocGRN: "Goods Received Note", DocPurchaseReturn: "Purchase Return", DocVendorBill: "Purchase Invoice",
	}
	prefix := map[string]string{
		DocPOSReceipt: "POS", DocSalesInvoice: "INV", DocQuotation: "QUO", DocSalesOrder: "SO", DocDeliveryNote: "DN",
		DocCreditNote: "CN", DocPurchaseOrder: "PO", DocGRN: "GRN", DocPurchaseReturn: "PR", DocVendorBill: "BILL",
	}
	doc := Document{
		Header: sampleHeader(locale), DocType: docType, Title: titles[docType], DocNo: prefix[docType] + "-2027-000123",
		Date: day(2027, 1, 15), DueDate: day(2027, 2, 14), Status: "posted",
		Salesperson: "Bilal Ahmed", Warehouse: "Main Warehouse",
		Lines: []Line{
			{No: 1, Code: "RICE-5KG", Barcode: "5901234123457", Name: "Basmati Rice 5 kg", EnteredQty: dm("2"), Qty: dm("2"), UOM: "bag",
				UnitPrice: dm("1850"), Discount: dm("100"), TaxRate: dm("0"), TaxAmount: dm("0"), LineTotal: dm("3600")},
			{No: 2, Code: "OIL-1L", Barcode: "4006381333931", Name: "Cooking Oil 1 litre", EnteredQty: dm("3"), Qty: dm("3"), UOM: "pc",
				UnitPrice: dm("560"), Discount: dm("0"), TaxRate: dm("18"), TaxAmount: dm("302.40"), LineTotal: dm("1680")},
			{No: 3, Code: "CHK-BR", Name: "Chicken Broiler", EnteredQty: dm("4"), Qty: dm("4"), UOM: "pc", Qty2: dm("6.350"), UOM2: "kg",
				UnitPrice: dm("650"), Discount: dm("0"), TaxRate: dm("0"), TaxAmount: dm("0"), LineTotal: dm("4127.50"), LotNo: "L-0115"},
		},
		TotalQty: dm("9"), Subtotal: dm("9507.50"), DiscountTotal: dm("100"), TaxTotal: dm("302.40"),
		Taxes:    []Tax{{Name: "GST 18%", Rate: dm("18"), Taxable: dm("1680"), Amount: dm("302.40")}},
		Rounding: dm("0.10"), Total: dm("9710"), TotalWords: AmountInWords(dm("9710"), "PKR"),
		Notes: "Deliver before noon.",
	}
	party := Party{Code: "C-0042", Name: "Rahim General Store", Phone: "+92 300 1234567", Address: "Shop 7, Anarkali Bazaar, Lahore",
		TaxID: "NTN 7654321-0", BalanceBefore: dm("15000"), BalanceAfter: dm("19710"), CreditLimit: dm("50000")}
	switch docType {
	case DocPurchaseOrder, DocGRN, DocPurchaseReturn, DocVendorBill:
		doc.Vendor = party
		doc.Vendor.Code, doc.Vendor.Name = "V-0007", "Punjab Wholesale Suppliers"
		doc.Reference = "SUP-INV-8891"
	default:
		doc.Customer = party
		doc.Reference = "PO-7781"
		doc.ShipTo = party.Address
	}
	switch docType {
	case DocPOSReceipt:
		doc.Cashier, doc.Register, doc.ShiftNo = "Ayesha Khan", "Till 1", "SH-0031"
		doc.Payments = []PaymentLine{{Method: "Cash", Amount: dm("5000")}, {Method: "Card", Amount: dm("4710"), Reference: "**** 4421"}}
		doc.PaidAmount, doc.ChangeDue = dm("9710"), dm("0")
		doc.Customer.BalanceAfter = doc.Customer.BalanceBefore
		doc.Fiscal = Fiscal{InvoiceNo: "FBR-193847562019", QRPayload: "https://e.fbr.gov.pk/verify?inv=FBR-193847562019"}
	case DocSalesInvoice:
		doc.Payments = []PaymentLine{{Method: "Cash", Amount: dm("5000")}}
		doc.PaidAmount, doc.CreditAmount = dm("5000"), dm("4710")
		doc.Installments = []Installment{{No: 1, DueDate: day(2027, 2, 14), Amount: dm("2355")}, {No: 2, DueDate: day(2027, 3, 14), Amount: dm("2355")}}
		doc.Fiscal = Fiscal{InvoiceNo: "FBR-193847562019", QRPayload: "https://e.fbr.gov.pk/verify?inv=FBR-193847562019"}
	case DocQuotation:
		doc.ValidUntil = day(2027, 1, 30)
	case DocDeliveryNote, DocGRN:
		doc.HidePrices = true
		doc.SourceNo, doc.Vehicle, doc.Driver = "SO-2027-000098", "LEA-1234", "Imran"
	case DocCreditNote, DocPurchaseReturn:
		doc.SourceNo = "INV-2027-000101"
	}
	return doc
}

func samplePayment(locale string) Payment {
	return Payment{
		Header: sampleHeader(locale), DocType: DocPayment, Title: "Payment Receipt", DocNo: "RCT-2027-000045", Date: day(2027, 1, 15),
		Party:     Party{Code: "C-0042", Name: "Rahim General Store", Phone: "+92 300 1234567", Address: "Shop 7, Anarkali Bazaar, Lahore"},
		Direction: "in", Method: "Bank transfer", Reference: "TRX-99812", Amount: dm("12000"), AmountWords: AmountInWords(dm("12000"), "PKR"),
		Allocations: []Allocation{
			{DocNo: "INV-2027-000101", DocDate: day(2026, 12, 20), Amount: dm("8000")},
			{DocNo: "INV-2027-000117", DocDate: day(2027, 1, 5), Amount: dm("4000")},
		},
		BalanceBefore: dm("19710"), BalanceAfter: dm("7710"), CollectedBy: "Bilal Ahmed",
	}
}

func sampleStatement(locale string) Statement {
	return Statement{
		Header: sampleHeader(locale), DocType: DocStatement, Title: "Statement of Account",
		Party:  Party{Code: "C-0042", Name: "Rahim General Store", Phone: "+92 300 1234567", Address: "Shop 7, Anarkali Bazaar, Lahore", CreditLimit: dm("50000")},
		Period: Period{From: day(2027, 1, 1), To: day(2027, 1, 31), Name: "January 2027"}, OpeningBalance: dm("15000"),
		Rows: []StatementRow{
			{Date: day(2027, 1, 5), DocNo: "INV-2027-000117", Description: "Sales invoice", Debit: dm("4000"), Balance: dm("19000")},
			{Date: day(2027, 1, 15), DocNo: "INV-2027-000123", Description: "Sales invoice", Debit: dm("9710"), Balance: dm("28710")},
			{Date: day(2027, 1, 15), DocNo: "RCT-2027-000045", Description: "Payment received — bank transfer", Credit: dm("12000"), Balance: dm("16710")},
			{Date: day(2027, 1, 22), DocNo: "CN-2027-000004", Description: "Credit note — damaged goods", Credit: dm("560"), Balance: dm("16150")},
		},
		TotalDebit: dm("13710"), TotalCredit: dm("12560"), ClosingBalance: dm("16150"),
		Aging: Aging{NotDue: dm("9150"), D1_30: dm("4000"), D31_60: dm("3000")},
	}
}

func samplePayslip(locale string) Payslip {
	return Payslip{
		Header: sampleHeader(locale), DocType: DocPayslip, Title: "Payslip", DocNo: "PS-2027-01-0012",
		Employee:   Employee{No: "E-0012", Name: "Sana Tariq", Department: "Sales", Designation: "Senior Sales Officer", Bank: "HBL 0123-4567890-01", JoinDate: "2023-03-01"},
		Period:     Period{From: day(2027, 1, 1), To: day(2027, 1, 31), Name: "January 2027"},
		Attendance: Attendance{Present: dm("24"), Absent: dm("1"), Leave: dm("1"), OTHours: dm("6.5")},
		Earnings: []PayItem{{Name: "Basic salary", Amount: dm("60000")}, {Name: "House rent allowance", Amount: dm("24000")},
			{Name: "Overtime", Amount: dm("3250")}, {Name: "Sales commission", Amount: dm("7500")}},
		Deductions: []PayItem{{Name: "Income tax", Amount: dm("4200")}, {Name: "Provident fund", Amount: dm("3000")},
			{Name: "Loan installment", Amount: dm("5000")}, {Name: "Absent days", Amount: dm("2000")}},
		Gross: dm("94750"), TotalDeductions: dm("14200"), Net: dm("80550"), NetWords: AmountInWords(dm("80550"), "PKR"),
		YTD:    YTD{Gross: dm("94750"), Deductions: dm("14200"), Net: dm("80550")},
		PaidOn: day(2027, 1, 31), Method: "Bank transfer",
	}
}

func sampleLabels(locale string) Labels {
	return Labels{
		Header: sampleHeader(locale), DocType: DocLabel,
		Items: []LabelItem{
			{Code: "RICE-5KG", Name: "Basmati Rice 5 kg", Barcode: "5901234123457", Price: dm("1850"), UOM: "bag", Copies: 1},
			{Code: "OIL-1L", Name: "Cooking Oil 1 litre", Barcode: "4006381333931", Price: dm("560"), UOM: "pc", LotNo: "L-0107", ExpiryDate: "2027-12-31", Copies: 1},
			{Code: "CHK-BR", Name: "Chicken Broiler", Barcode: "CHK-BR-0115", Price: dm("650"), UOM: "kg", Weight: "1.585 kg", Copies: 1},
		},
	}
}

func samplePickList(locale string) PickList {
	return PickList{
		Header: sampleHeader(locale), DocType: DocPickList, Title: "Pick List", WaveNo: "WAVE-2027-0019", Date: day(2027, 1, 15),
		Warehouse: "Main Warehouse", Picker: "Usman", Orders: "SO-2027-000098, SO-2027-000099",
		Lines: []PickLine{
			{No: 1, Bin: "A-01-02", Code: "RICE-5KG", Item: "Basmati Rice 5 kg", Qty: dm("12"), UOM: "bag", Order: "SO-2027-000098"},
			{No: 2, Bin: "A-03-01", Code: "OIL-1L", Item: "Cooking Oil 1 litre", LotNo: "L-0107", Qty: dm("24"), UOM: "pc", Order: "SO-2027-000098"},
			{No: 3, Bin: "C-02-04", Code: "CHK-BR", Item: "Chicken Broiler", LotNo: "L-0115", Qty: dm("6.5"), UOM: "kg", Order: "SO-2027-000099"},
		},
	}
}

// SampleData returns realistic data for a document type, for the live preview in the template
// editor and for validating a template when it is saved. The data is fixed, so previews are stable.
// ok is false for an unknown document type.
func SampleData(docType, locale string) (map[string]any, bool) {
	if locale == "" {
		locale = "en"
	}
	switch docType {
	case DocPOSReceipt, DocSalesInvoice, DocQuotation, DocSalesOrder, DocDeliveryNote, DocCreditNote,
		DocPurchaseOrder, DocGRN, DocPurchaseReturn, DocVendorBill:
		return ToMap(sampleDocument(docType, locale)), true
	case DocPayment:
		return ToMap(samplePayment(locale)), true
	case DocStatement:
		return ToMap(sampleStatement(locale)), true
	case DocPayslip:
		return ToMap(samplePayslip(locale)), true
	case DocLabel:
		return ToMap(sampleLabels(locale)), true
	case DocPickList:
		return ToMap(samplePickList(locale)), true
	case DocPackingSlip:
		return ToMap(samplePackingSlip(locale)), true
	case DocXReport, DocZReport:
		return ToMap(sampleShiftReport(docType, locale)), true
	case DocKOT:
		return ToMap(sampleKOT(locale)), true
	}
	return nil, false
}
