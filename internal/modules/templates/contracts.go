package templates

import (
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Document types a template can be written for (docs/14-templates-and-printing.md §3).
const (
	DocPOSReceipt     = "pos.receipt"
	DocSalesInvoice   = "sales.invoice"
	DocQuotation      = "sales.quotation"
	DocSalesOrder     = "sales.sales_order"
	DocDeliveryNote   = "sales.delivery"
	DocCreditNote     = "sales.sales_return"
	DocPurchaseOrder  = "purchase.purchase_order"
	DocGRN            = "purchase.grn"
	DocPurchaseReturn = "purchase.purchase_return"
	DocVendorBill     = "purchase.vendor_bill"
	DocPayment        = "acct.payment"
	DocStatement      = "acct.party_statement"
	DocPayslip        = "payroll.payslip"
	DocLabel          = "inventory.label"
	DocPickList       = "wms.pick_list"
	DocPackingSlip    = "wms.packing_slip"
	DocXReport        = "pos.x_report"
	DocZReport        = "pos.z_report"
	DocKOT            = "pos.kot"
	DocPartial        = "partial"
)

// Paper sizes.
const (
	PaperThermal58 = "thermal58"
	PaperThermal80 = "thermal80"
	PaperA4        = "a4"
	PaperLetter    = "letter"
	PaperLabel     = "label"
)

// Papers lists the paper sizes in menu order.
func Papers() []string {
	return []string{PaperThermal58, PaperThermal80, PaperA4, PaperLetter, PaperLabel}
}

// DocTypeInfo describes a document type for the template editor.
type DocTypeInfo struct {
	DocType      string `json:"doc_type"`
	Name         string `json:"name"`
	DefaultPaper string `json:"default_paper"`
}

var docTypes = []DocTypeInfo{
	{DocPOSReceipt, "POS receipt", PaperThermal80},
	{DocSalesInvoice, "Sales invoice", PaperA4},
	{DocQuotation, "Quotation", PaperA4},
	{DocSalesOrder, "Sales order", PaperA4},
	{DocDeliveryNote, "Delivery note", PaperA4},
	{DocCreditNote, "Credit note", PaperA4},
	{DocPurchaseOrder, "Purchase order", PaperA4},
	{DocGRN, "Goods received note", PaperA4},
	{DocPurchaseReturn, "Purchase return", PaperA4},
	{DocVendorBill, "Vendor bill (purchase invoice)", PaperA4},
	{DocPayment, "Payment receipt", PaperA4},
	{DocStatement, "Customer statement", PaperA4},
	{DocPayslip, "Payslip", PaperA4},
	{DocLabel, "Barcode / shelf label", PaperLabel},
	{DocPickList, "Pick list", PaperA4},
	{DocPackingSlip, "Packing slip", PaperA4},
	{DocXReport, "X report (shift snapshot)", PaperThermal80},
	{DocZReport, "Z report (shift close)", PaperThermal80},
	{DocKOT, "Kitchen order ticket", PaperThermal80},
}

// DocTypes lists the document types that have a data contract.
func DocTypes() []DocTypeInfo { return append([]DocTypeInfo(nil), docTypes...) }

// ValidDocType reports whether a template may be stored for docType ("partial" included).
func ValidDocType(docType string) bool {
	if docType == DocPartial {
		return true
	}
	for _, d := range docTypes {
		if d.DocType == docType {
			return true
		}
	}
	return false
}

// ValidPaper reports whether paper is a known paper size.
func ValidPaper(paper string) bool {
	for _, p := range Papers() {
		if p == paper {
			return true
		}
	}
	return false
}

// ---- shared parts ----

// Company is the seller's identity and branding, present in every contract.
type Company struct {
	Name      string `json:"name"`
	LegalName string `json:"legal_name"`
	Address   string `json:"address"`
	Phone     string `json:"phone"`
	Email     string `json:"email"`
	Website   string `json:"website"`
	TaxID     string `json:"tax_id"`
	LogoURL   string `json:"logo_url"` // https or data: URL
	Color     string `json:"color"`    // brand colour, #rrggbb
	Footer    string `json:"footer"`
	Terms     string `json:"terms"`
	Currency  string `json:"currency"`
}

// Branch is the outlet that issued the document.
type Branch struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Phone   string `json:"phone"`
}

// Header is common to every contract.
type Header struct {
	Company   Company   `json:"company"`
	Branch    Branch    `json:"branch"`
	Locale    string    `json:"locale"`
	PrintedAt time.Time `json:"printed_at"`
	PrintedBy string    `json:"printed_by"`
	Copy      string    `json:"copy"` // "", "Duplicate", "Reprint"
}

// Party is the customer or vendor on a document.
type Party struct {
	Code          string          `json:"code"`
	Name          string          `json:"name"`
	Phone         string          `json:"phone"`
	Email         string          `json:"email"`
	Address       string          `json:"address"`
	TaxID         string          `json:"tax_id"`
	BalanceBefore decimal.Decimal `json:"balance_before"`
	BalanceAfter  decimal.Decimal `json:"balance_after"`
	CreditLimit   decimal.Decimal `json:"credit_limit"`
}

// Component is one part of a kit shown under its line.
type Component struct {
	Name string          `json:"name"`
	Qty  decimal.Decimal `json:"qty"`
	UOM  string          `json:"uom"`
}

// Line is one item line of a trade document.
type Line struct {
	No          int             `json:"no"`
	Code        string          `json:"code"`
	Barcode     string          `json:"barcode"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	EnteredQty  decimal.Decimal `json:"entered_qty"` // in the unit the user typed
	Qty         decimal.Decimal `json:"qty"`
	UOM         string          `json:"uom"`
	Qty2        decimal.Decimal `json:"qty2"` // second unit of a dual-unit item (pieces and kg)
	UOM2        string          `json:"uom2"`
	UnitPrice   decimal.Decimal `json:"unit_price"`
	Discount    decimal.Decimal `json:"discount"`
	TaxRate     decimal.Decimal `json:"tax_rate"`
	TaxAmount   decimal.Decimal `json:"tax_amount"`
	LineTotal   decimal.Decimal `json:"line_total"`
	LotNo       string          `json:"lot_no"`
	SerialNo    string          `json:"serial_no"`
	ExpiryDate  string          `json:"expiry_date"`
	Bin         string          `json:"bin"`
	Components  []Component     `json:"components"`
}

// Tax is one row of the tax summary.
type Tax struct {
	Name    string          `json:"name"`
	Rate    decimal.Decimal `json:"rate"`
	Taxable decimal.Decimal `json:"taxable"`
	Amount  decimal.Decimal `json:"amount"`
}

// PaymentLine is one tender on a receipt or invoice.
type PaymentLine struct {
	Method    string          `json:"method"`
	Amount    decimal.Decimal `json:"amount"`
	Reference string          `json:"reference"`
}

// Installment is one row of a payment plan.
type Installment struct {
	No      int             `json:"no"`
	DueDate time.Time       `json:"due_date"`
	Amount  decimal.Decimal `json:"amount"`
}

// Fiscal is what the tax authority's device returned for the invoice.
type Fiscal struct {
	InvoiceNo string `json:"invoice_no"`
	QRPayload string `json:"qr_payload"`
}

// Document is the contract of every trade document: POS receipt, sales invoice, quotation, sales
// order, delivery note, credit note, purchase order, goods received note and purchase return.
// For purchase documents Customer is empty and Vendor is filled.
type Document struct {
	Header
	DocType       string          `json:"doc_type"`
	Title         string          `json:"title"` // "Tax Invoice", "Quotation", …
	DocNo         string          `json:"doc_no"`
	Date          time.Time       `json:"date"`
	DueDate       time.Time       `json:"due_date"`
	ValidUntil    time.Time       `json:"valid_until"` // quotations
	Reference     string          `json:"reference"`   // customer PO number, vendor invoice number
	SourceNo      string          `json:"source_no"`   // the order behind a delivery, the invoice behind a credit note
	Status        string          `json:"status"`
	Customer      Party           `json:"customer"`
	Vendor        Party           `json:"vendor"`
	ShipTo        string          `json:"ship_to"`
	Salesperson   string          `json:"salesperson"`
	Cashier       string          `json:"cashier"`
	Register      string          `json:"register"`
	ShiftNo       string          `json:"shift_no"`
	Warehouse     string          `json:"warehouse"`
	Vehicle       string          `json:"vehicle"`
	Driver        string          `json:"driver"`
	Lines         []Line          `json:"lines"`
	TotalQty      decimal.Decimal `json:"total_qty"`
	Subtotal      decimal.Decimal `json:"subtotal"`
	DiscountTotal decimal.Decimal `json:"discount_total"`
	TaxTotal      decimal.Decimal `json:"tax_total"`
	Taxes         []Tax           `json:"taxes"`
	Rounding      decimal.Decimal `json:"rounding"`
	Total         decimal.Decimal `json:"total"`
	TotalWords    string          `json:"total_words"`
	Payments      []PaymentLine   `json:"payments"`
	PaidAmount    decimal.Decimal `json:"paid_amount"`
	ChangeDue     decimal.Decimal `json:"change_due"`
	CreditAmount  decimal.Decimal `json:"credit_amount"`
	Installments  []Installment   `json:"installments"`
	Fiscal        Fiscal          `json:"fiscal"`
	Notes         string          `json:"notes"`
	Terms         string          `json:"terms"`
	Footer        string          `json:"footer"`
	HidePrices    bool            `json:"hide_prices"` // delivery notes and goods received notes
}

// Allocation is one invoice a payment was applied to.
type Allocation struct {
	DocNo   string          `json:"doc_no"`
	DocDate time.Time       `json:"doc_date"`
	Amount  decimal.Decimal `json:"amount"`
}

// Payment is the contract of a payment receipt or payment voucher.
type Payment struct {
	Header
	DocType       string          `json:"doc_type"`
	Title         string          `json:"title"`
	DocNo         string          `json:"doc_no"`
	Date          time.Time       `json:"date"`
	Party         Party           `json:"party"`
	Direction     string          `json:"direction"` // in (received) or out (paid)
	Method        string          `json:"method"`
	Reference     string          `json:"reference"`
	Amount        decimal.Decimal `json:"amount"`
	AmountWords   string          `json:"amount_words"`
	Allocations   []Allocation    `json:"allocations"`
	Unallocated   decimal.Decimal `json:"unallocated"`
	BalanceBefore decimal.Decimal `json:"balance_before"`
	BalanceAfter  decimal.Decimal `json:"balance_after"`
	CollectedBy   string          `json:"collected_by"`
	Notes         string          `json:"notes"`
}

// StatementRow is one ledger entry of a statement.
type StatementRow struct {
	Date        time.Time       `json:"date"`
	DocNo       string          `json:"doc_no"`
	Description string          `json:"description"`
	Debit       decimal.Decimal `json:"debit"`
	Credit      decimal.Decimal `json:"credit"`
	Balance     decimal.Decimal `json:"balance"`
}

// Aging splits the closing balance by how late it is.
type Aging struct {
	NotDue  decimal.Decimal `json:"not_due"`
	D1_30   decimal.Decimal `json:"d1_30"`
	D31_60  decimal.Decimal `json:"d31_60"`
	D61_90  decimal.Decimal `json:"d61_90"`
	D90Plus decimal.Decimal `json:"d90_plus"`
}

// Period is a date range.
type Period struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	Name string    `json:"name"`
}

// Statement is the contract of a customer statement (khata) or vendor statement.
type Statement struct {
	Header
	DocType        string          `json:"doc_type"`
	Title          string          `json:"title"`
	Party          Party           `json:"party"`
	Period         Period          `json:"period"`
	OpeningBalance decimal.Decimal `json:"opening_balance"`
	Rows           []StatementRow  `json:"rows"`
	TotalDebit     decimal.Decimal `json:"total_debit"`
	TotalCredit    decimal.Decimal `json:"total_credit"`
	ClosingBalance decimal.Decimal `json:"closing_balance"`
	Aging          Aging           `json:"aging"`
	Notes          string          `json:"notes"`
}

// Employee is who a payslip is for.
type Employee struct {
	No          string `json:"no"`
	Name        string `json:"name"`
	Department  string `json:"department"`
	Designation string `json:"designation"`
	Bank        string `json:"bank"`
	JoinDate    string `json:"join_date"`
}

// Attendance is the month's summary on a payslip.
type Attendance struct {
	Present decimal.Decimal `json:"present"`
	Absent  decimal.Decimal `json:"absent"`
	Leave   decimal.Decimal `json:"leave"`
	OTHours decimal.Decimal `json:"ot_hours"`
}

// PayItem is one earning or deduction.
type PayItem struct {
	Name   string          `json:"name"`
	Amount decimal.Decimal `json:"amount"`
}

// YTD holds year-to-date totals.
type YTD struct {
	Gross      decimal.Decimal `json:"gross"`
	Deductions decimal.Decimal `json:"deductions"`
	Net        decimal.Decimal `json:"net"`
}

// Payslip is the contract of a salary slip.
type Payslip struct {
	Header
	DocType         string          `json:"doc_type"`
	Title           string          `json:"title"`
	DocNo           string          `json:"doc_no"`
	Employee        Employee        `json:"employee"`
	Period          Period          `json:"period"`
	Attendance      Attendance      `json:"attendance"`
	Earnings        []PayItem       `json:"earnings"`
	Deductions      []PayItem       `json:"deductions"`
	Gross           decimal.Decimal `json:"gross"`
	TotalDeductions decimal.Decimal `json:"total_deductions"`
	Net             decimal.Decimal `json:"net"`
	NetWords        string          `json:"net_words"`
	YTD             YTD             `json:"ytd"`
	PaidOn          time.Time       `json:"paid_on"`
	Method          string          `json:"method"`
}

// LabelItem is one label; Copies repeats it.
type LabelItem struct {
	Code       string          `json:"code"`
	Name       string          `json:"name"`
	Barcode    string          `json:"barcode"`
	Price      decimal.Decimal `json:"price"`
	UOM        string          `json:"uom"`
	LotNo      string          `json:"lot_no"`
	ExpiryDate string          `json:"expiry_date"`
	Weight     string          `json:"weight"`
	SerialNo   string          `json:"serial_no"`
	Copies     int             `json:"copies"`
}

// Labels is the contract of a barcode or shelf label run. Use ExpandCopies before rendering so
// that every copy is its own entry in Items.
type Labels struct {
	Header
	DocType string      `json:"doc_type"`
	Items   []LabelItem `json:"items"`
}

// ExpandCopies repeats every item Copies times (at least once, at most 500 labels in all).
func (l Labels) ExpandCopies() Labels {
	out := l
	out.Items = nil
	for _, it := range l.Items {
		n := it.Copies
		if n < 1 {
			n = 1
		}
		for i := 0; i < n && len(out.Items) < 500; i++ {
			c := it
			c.Copies = 1
			out.Items = append(out.Items, c)
		}
	}
	return out
}

// PickLine is one stop of a pick list, in walking order.
type PickLine struct {
	No     int             `json:"no"`
	Bin    string          `json:"bin"`
	Code   string          `json:"code"`
	Item   string          `json:"item"`
	LotNo  string          `json:"lot_no"`
	Qty    decimal.Decimal `json:"qty"`
	UOM    string          `json:"uom"`
	Order  string          `json:"order"`
	Picked bool            `json:"picked"`
}

// PickList is the contract of a warehouse pick list.
type PickList struct {
	Header
	DocType   string     `json:"doc_type"`
	Title     string     `json:"title"`
	WaveNo    string     `json:"wave_no"`
	Date      time.Time  `json:"date"`
	Warehouse string     `json:"warehouse"`
	Picker    string     `json:"picker"`
	Orders    string     `json:"orders"`
	Lines     []PickLine `json:"lines"`
	Notes     string     `json:"notes"`
}

// contractOf returns an empty contract value for a document type.
func contractOf(docType string) any {
	switch docType {
	case DocPOSReceipt, DocSalesInvoice, DocQuotation, DocSalesOrder, DocDeliveryNote, DocCreditNote,
		DocPurchaseOrder, DocGRN, DocPurchaseReturn, DocVendorBill:
		return Document{}
	case DocPayment:
		return Payment{}
	case DocStatement:
		return Statement{}
	case DocPayslip:
		return Payslip{}
	case DocLabel:
		return Labels{}
	case DocPickList:
		return PickList{}
	case DocPackingSlip:
		return PackingSlip{}
	case DocXReport, DocZReport:
		return ShiftReport{}
	case DocKOT:
		return KOT{}
	}
	return nil
}

// Field is one variable a template can use.
type Field struct {
	Path string `json:"path"` // company.name, lines[].qty
	Type string `json:"type"` // text, number, date, bool, list, object
}

// Schema lists every variable of a document type's contract, for the editor's variable picker.
// ok is false for an unknown document type.
func Schema(docType string) ([]Field, bool) {
	c := contractOf(docType)
	if c == nil {
		return nil, false
	}
	var out []Field
	walkSchema(reflect.TypeOf(c), "", &out, 0)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, true
}

func walkSchema(t reflect.Type, prefix string, out *[]Field, depth int) {
	if depth > 8 {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		ft := sf.Type
		if name == "" && sf.Anonymous && ft.Kind() == reflect.Struct {
			walkSchema(ft, prefix, out, depth+1)
			continue
		}
		path := prefix + name
		switch {
		case ft == decimalType:
			*out = append(*out, Field{path, "number"})
		case ft == timeType:
			*out = append(*out, Field{path, "date"})
		case ft.Kind() == reflect.Struct:
			*out = append(*out, Field{path, "object"})
			walkSchema(ft, path+".", out, depth+1)
		case ft.Kind() == reflect.Slice:
			*out = append(*out, Field{path, "list"})
			if ft.Elem().Kind() == reflect.Struct && ft.Elem() != decimalType && ft.Elem() != timeType {
				walkSchema(ft.Elem(), path+"[].", out, depth+1)
			}
		case ft.Kind() == reflect.Bool:
			*out = append(*out, Field{path, "bool"})
		case ft.Kind() == reflect.String:
			*out = append(*out, Field{path, "text"})
		default:
			*out = append(*out, Field{path, "number"})
		}
	}
}
