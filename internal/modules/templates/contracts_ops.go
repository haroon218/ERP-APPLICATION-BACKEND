package templates

import (
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Contracts, sample data, labels and ESC/POS layouts of the operational papers: the X and Z shift
// reports, the kitchen order ticket (KOT) and the packing slip (docs/14 §1).

// ---- X and Z shift reports ----

// TenderRow is what one payment method took in a shift.
type TenderRow struct {
	Method string          `json:"method"`
	Count  int             `json:"count"`
	Amount decimal.Decimal `json:"amount"`
}

// CategoryRow is what one item category sold in a shift.
type CategoryRow struct {
	Name     string          `json:"name"`
	Receipts int             `json:"receipts"`
	Qty      decimal.Decimal `json:"qty"`
	Sales    decimal.Decimal `json:"sales"`
}

// ShiftReport is the contract of an X report (a snapshot of a shift, open or closed) and of a Z
// report (the report stored when the shift was closed). The figures are those of the POS module's
// report (pos/shifts.go):
//
//	expected cash = opening float + cash sales − cash refunds + cash in − cash out − drops
type ShiftReport struct {
	Header
	DocType      string    `json:"doc_type"`
	Title        string    `json:"title"`
	DocNo        string    `json:"doc_no"` // X-<till>-<shift no> or Z-<till>-<shift no>
	Kind         string    `json:"kind"`   // x or z
	Register     string    `json:"register"`
	RegisterCode string    `json:"register_code"`
	ShiftNo      string    `json:"shift_no"`
	Status       string    `json:"status"` // open or closed
	Cashier      string    `json:"cashier"`
	ClosedBy     string    `json:"closed_by"`
	BusinessDate time.Time `json:"business_date"`
	OpenedAt     time.Time `json:"opened_at"`
	ClosedAt     time.Time `json:"closed_at"`
	GeneratedAt  time.Time `json:"generated_at"`

	Receipts     int             `json:"receipts"`
	FirstReceipt string          `json:"first_receipt"`
	LastReceipt  string          `json:"last_receipt"`
	GrossSales   decimal.Decimal `json:"gross_sales"`
	Discounts    decimal.Decimal `json:"discounts"`
	Rounding     decimal.Decimal `json:"rounding"`
	Tax          decimal.Decimal `json:"tax"`
	NetSales     decimal.Decimal `json:"net_sales"`
	CreditSales  decimal.Decimal `json:"credit_sales"`
	Voids        int             `json:"voids"`
	VoidTotal    decimal.Decimal `json:"void_total"`
	Returns      int             `json:"returns"`
	ReturnsTotal decimal.Decimal `json:"returns_total"`
	CashRefunds  decimal.Decimal `json:"cash_refunds"`
	OtherRefunds decimal.Decimal `json:"other_refunds"`

	Tenders    []TenderRow   `json:"tenders"`
	Categories []CategoryRow `json:"categories"`

	OpeningFloat decimal.Decimal `json:"opening_float"`
	CashSales    decimal.Decimal `json:"cash_sales"`
	CashIn       decimal.Decimal `json:"cash_in"`
	CashOut      decimal.Decimal `json:"cash_out"`
	Drops        decimal.Decimal `json:"drops"`
	ExpectedCash decimal.Decimal `json:"expected_cash"`
	Counted      bool            `json:"counted"` // the blind count was done (always for a Z report)
	CountedCash  decimal.Decimal `json:"counted_cash"`
	Variance     decimal.Decimal `json:"variance"` // counted − expected; negative is short
	HeldCarts    int             `json:"held_carts"`
	DrawerOpens  int             `json:"drawer_opens"`
	// Revision counts reissues of a Z report after receipts that arrived late through offline sync.
	Revision     int    `json:"revision"`
	LateReceipts int    `json:"late_receipts"`
	Notes        string `json:"notes"`
}

// ---- kitchen order ticket ----

// KOTLine is one dish or drink for the kitchen.
type KOTLine struct {
	No        int             `json:"no"`
	Code      string          `json:"code"`
	Name      string          `json:"name"`
	Qty       decimal.Decimal `json:"qty"`
	UOM       string          `json:"uom"`
	Modifiers []string        `json:"modifiers"` // "no onion", "extra cheese"
	Notes     string          `json:"notes"`
	Course    string          `json:"course"` // starter, main, dessert
	Void      bool            `json:"void"`   // a line taken off an order already sent
}

// KOT is the contract of a kitchen order ticket. It carries no prices.
type KOT struct {
	Header
	DocType   string          `json:"doc_type"`
	Title     string          `json:"title"`
	DocNo     string          `json:"doc_no"` // ticket number
	Date      time.Time       `json:"date"`   // when the order was sent to the kitchen
	OrderNo   string          `json:"order_no"`
	OrderType string          `json:"order_type"` // dine_in, takeaway, delivery
	Table     string          `json:"table"`
	Covers    int             `json:"covers"`
	Waiter    string          `json:"waiter"`
	Station   string          `json:"station"` // kitchen, bar, grill
	Lines     []KOTLine       `json:"lines"`
	TotalQty  decimal.Decimal `json:"total_qty"`
	Notes     string          `json:"notes"`
}

// ---- packing slip ----

// PackLine is one item in a carton.
type PackLine struct {
	No    int             `json:"no"`
	Code  string          `json:"code"`
	Item  string          `json:"item"`
	LotNo string          `json:"lot_no"`
	Qty   decimal.Decimal `json:"qty"`
	UOM   string          `json:"uom"`
}

// PackCarton is one carton of a packing slip.
type PackCarton struct {
	No         int             `json:"no"`
	DocNo      string          `json:"doc_no"`
	CartonType string          `json:"carton_type"`
	Weight     decimal.Decimal `json:"weight"`
	Dimensions string          `json:"dimensions"` // "40 × 30 × 20"
	TrackingNo string          `json:"tracking_no"`
	Status     string          `json:"status"`
	Lines      []PackLine      `json:"lines"`
	TotalQty   decimal.Decimal `json:"total_qty"`
}

// PackingSlip is the contract of the paper that goes with the goods of one order or delivery:
// carton by carton, what is inside.
type PackingSlip struct {
	Header
	DocType     string          `json:"doc_type"`
	Title       string          `json:"title"`
	DocNo       string          `json:"doc_no"` // the delivery's number, else the order's
	Date        time.Time       `json:"date"`
	OrderNo     string          `json:"order_no"`
	DeliveryNo  string          `json:"delivery_no"`
	Customer    Party           `json:"customer"`
	ShipTo      string          `json:"ship_to"`
	Warehouse   string          `json:"warehouse"`
	Carrier     string          `json:"carrier"`
	TrackingNo  string          `json:"tracking_no"`
	Vehicle     string          `json:"vehicle"`
	Cartons     []PackCarton    `json:"cartons"`
	CartonCount int             `json:"carton_count"`
	TotalQty    decimal.Decimal `json:"total_qty"`
	TotalWeight decimal.Decimal `json:"total_weight"`
	Notes       string          `json:"notes"`
}

// ---- labels ----

var opsLabelsEN = map[string]string{
	"x_report": "X Report", "z_report": "Z Report", "kot": "Kitchen Order", "packing_slip": "Packing Slip",
	"business_date": "Business date", "opened": "Opened", "closed": "Closed", "closed_by": "Closed by",
	"receipts": "Receipts", "first_receipt": "First receipt", "last_receipt": "Last receipt",
	"gross_sales": "Gross sales", "net_sales": "Net sales", "credit_sales": "Credit sales", "voids": "Voids",
	"returns": "Returns", "cash_refunds": "Cash refunds", "other_refunds": "Other refunds", "tenders": "Tenders",
	"categories": "Categories", "cash_drawer": "Cash drawer", "opening_float": "Opening float", "cash_sales": "Cash sales",
	"cash_in": "Cash in", "cash_out": "Cash out", "drops": "Safe drops", "expected_cash": "Expected cash",
	"counted_cash": "Counted cash", "variance": "Variance", "held_carts": "Held carts", "drawer_opens": "No-sale drawer opens",
	"revision": "Revision", "late_receipts": "Late receipts", "x_not_final": "Snapshot only - not a closing report",
	"table": "Table", "covers": "Covers", "waiter": "Waiter", "station": "Station", "order": "Order", "order_type": "Order type",
	"dine_in": "Dine in", "takeaway": "Takeaway", "delivery": "Delivery", "void_line": "VOID",
	"carton": "Carton", "cartons": "Cartons", "carrier": "Carrier", "tracking_no": "Tracking no.", "total_weight": "Total weight",
	"packed_by": "Packed by", "checked_by": "Checked by",
}

var opsLabelsUR = map[string]string{
	"x_report": "ایکس رپورٹ", "z_report": "زیڈ رپورٹ", "kot": "کچن آرڈر", "packing_slip": "پیکنگ سلپ",
	"net_sales": "خالص فروخت", "gross_sales": "مجموعی فروخت", "expected_cash": "متوقع نقدی", "counted_cash": "گنی گئی نقدی",
	"variance": "فرق", "table": "میز", "carton": "کارٹن", "cartons": "کارٹن",
}

var opsLabelsAR = map[string]string{
	"x_report": "تقرير X", "z_report": "تقرير Z", "kot": "طلب المطبخ", "packing_slip": "قائمة التعبئة",
	"net_sales": "صافي المبيعات", "gross_sales": "إجمالي المبيعات", "expected_cash": "النقد المتوقع", "counted_cash": "النقد المعدود",
	"variance": "الفرق", "table": "الطاولة", "carton": "كرتونة", "cartons": "الكراتين",
}

func init() {
	for set, add := range map[*map[string]string]map[string]string{&labelsEN: opsLabelsEN, &labelsUR: opsLabelsUR, &labelsAR: opsLabelsAR} {
		for k, v := range add {
			if _, ok := (*set)[k]; !ok {
				(*set)[k] = v
			}
		}
	}
}

// ---- sample data ----

func sampleShiftReport(docType, locale string) ShiftReport {
	r := ShiftReport{
		Header: sampleHeader(locale), DocType: docType, Kind: "z", Title: "Z Report", DocNo: "Z-T1-0031",
		Register: "Till 1", RegisterCode: "T1", ShiftNo: "31", Status: "closed", Cashier: "Ayesha Khan", ClosedBy: "Ayesha Khan",
		BusinessDate: day(2027, 1, 15), OpenedAt: time.Date(2027, 1, 15, 9, 0, 0, 0, time.UTC),
		ClosedAt: time.Date(2027, 1, 15, 21, 5, 0, 0, time.UTC), GeneratedAt: time.Date(2027, 1, 15, 21, 5, 0, 0, time.UTC),
		Receipts: 84, FirstReceipt: "POS-2027-000901", LastReceipt: "POS-2027-000986",
		GrossSales: dm("152400"), Discounts: dm("2400"), Rounding: dm("-3.50"), Tax: dm("8120"), NetSales: dm("149996.50"),
		CreditSales: dm("4500"), Voids: 2, VoidTotal: dm("1850"), Returns: 1, ReturnsTotal: dm("560"), CashRefunds: dm("560"),
		Tenders: []TenderRow{{Method: "Cash", Count: 61, Amount: dm("98496.50")}, {Method: "Card", Count: 21, Amount: dm("47000")}},
		Categories: []CategoryRow{
			{Name: "Grocery", Receipts: 70, Qty: dm("212"), Sales: dm("101250")},
			{Name: "Poultry", Receipts: 18, Qty: dm("64.350"), Sales: dm("48746.50")},
		},
		OpeningFloat: dm("5000"), CashSales: dm("98496.50"), CashIn: dm("0"), CashOut: dm("1200"), Drops: dm("80000"),
		ExpectedCash: dm("21736.50"), Counted: true, CountedCash: dm("21686.50"), Variance: dm("-50"), HeldCarts: 0, DrawerOpens: 1,
	}
	if docType == DocXReport {
		r.Kind, r.Title, r.DocNo, r.Status, r.ClosedBy = "x", "X Report", "X-T1-0031", "open", ""
		r.ClosedAt, r.Counted, r.CountedCash, r.Variance = time.Time{}, false, decimal.Zero, decimal.Zero
		r.GeneratedAt, r.HeldCarts = time.Date(2027, 1, 15, 16, 30, 0, 0, time.UTC), 2
	}
	return r
}

func sampleKOT(locale string) KOT {
	return KOT{
		Header: sampleHeader(locale), DocType: DocKOT, Title: "Kitchen Order", DocNo: "KOT-0457", Date: time.Date(2027, 1, 15, 13, 42, 0, 0, time.UTC),
		OrderNo: "ORD-2027-001233", OrderType: "dine_in", Table: "T-12", Covers: 4, Waiter: "Hamza", Station: "Kitchen",
		Lines: []KOTLine{
			{No: 1, Code: "CHK-KRH", Name: "Chicken Karahi (half)", Qty: dm("1"), UOM: "plate", Modifiers: []string{"Less oil", "Extra green chillies"}, Course: "main"},
			{No: 2, Code: "NAAN", Name: "Garlic Naan", Qty: dm("4"), UOM: "pc", Course: "main"},
			{No: 3, Code: "RAITA", Name: "Raita", Qty: dm("2"), UOM: "bowl", Notes: "One without mint"},
		},
		TotalQty: dm("7"), Notes: "Birthday table - serve dessert with a candle.",
	}
}

func samplePackingSlip(locale string) PackingSlip {
	return PackingSlip{
		Header: sampleHeader(locale), DocType: DocPackingSlip, Title: "Packing Slip", DocNo: "DN-2027-000071", Date: day(2027, 1, 15),
		OrderNo: "SO-2027-000098", DeliveryNo: "DN-2027-000071",
		Customer: Party{Code: "C-0042", Name: "Rahim General Store", Phone: "+92 300 1234567", Address: "Shop 7, Anarkali Bazaar, Lahore"},
		ShipTo:   "Shop 7, Anarkali Bazaar, Lahore", Warehouse: "Main Warehouse", Carrier: "TCS", TrackingNo: "TCS-77120034", Vehicle: "LEA-1234",
		Cartons: []PackCarton{
			{No: 1, DocNo: "PKG-2027-000210", CartonType: "Large box", Weight: dm("62.5"), Dimensions: "60 × 40 × 40", TrackingNo: "TCS-77120034",
				Lines: []PackLine{{No: 1, Code: "RICE-5KG", Item: "Basmati Rice 5 kg", Qty: dm("12"), UOM: "bag"}}, TotalQty: dm("12")},
			{No: 2, DocNo: "PKG-2027-000211", CartonType: "Medium box", Weight: dm("24.8"),
				Lines: []PackLine{{No: 1, Code: "OIL-1L", Item: "Cooking Oil 1 litre", LotNo: "L-0107", Qty: dm("24"), UOM: "pc"}}, TotalQty: dm("24")},
		},
		CartonCount: 2, TotalQty: dm("36"), TotalWeight: dm("87.3"), Notes: "Handle with care.",
	}
}

// ---- ESC/POS ----

func (j *escposJob) datetime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	base := j.opt.Format.DateFormat
	if base == "" {
		base = "dd MMM yyyy"
	}
	return formatTime(t, base+" HH:mm", "", j.opt.Format)
}

// ShiftReportESCPOS prints an X or Z report on the till's receipt printer.
func ShiftReportESCPOS(r ShiftReport, opt ESCPOSOptions) []byte {
	j := newESCPOSJob(r.Locale, opt)
	e := j.e
	amountW := j.amountWidth()
	title := "X REPORT"
	if r.Kind == "z" || r.DocType == DocZReport {
		title = "Z REPORT"
	}
	minus := func(d decimal.Decimal) string {
		if d.IsZero() {
			return j.money(d)
		}
		return "-" + j.money(d)
	}
	for c := 0; c < j.opt.Copies; c++ {
		j.start(c, r.Header)
		e.Align(AlignCenter).Bold(true).Size(false, true).Line(title).Size(false, false).Bold(false)
		if title == "X REPORT" {
			e.Line(Label(r.Locale, "x_not_final"))
		}
		e.Align(AlignLeft)
		e.LeftRight(r.DocNo, j.date(r.BusinessDate))
		e.LeftRight("Till: "+firstNonEmpty(r.Register, r.RegisterCode), "Shift "+r.ShiftNo)
		if r.Cashier != "" {
			e.Line("Cashier: " + r.Cashier)
		}
		e.LeftRight("Opened", j.datetime(r.OpenedAt))
		if !r.ClosedAt.IsZero() {
			e.LeftRight("Closed", j.datetime(r.ClosedAt))
		}
		if r.Revision > 0 {
			e.Bold(true).Line("Revision " + strconv.Itoa(r.Revision) + " (" + strconv.Itoa(r.LateReceipts) + " late receipts)").Bold(false)
		}
		e.Rule('-')
		e.LeftRight("Receipts", strconv.Itoa(r.Receipts))
		if r.FirstReceipt != "" {
			e.LeftRight("  First", r.FirstReceipt)
			e.LeftRight("  Last", r.LastReceipt)
		}
		e.LeftRight("Gross sales", j.money(r.GrossSales))
		e.LeftRight("Discounts", minus(r.Discounts))
		if !r.Rounding.IsZero() {
			e.LeftRight("Rounding", j.money(r.Rounding))
		}
		e.LeftRight("Tax included", j.money(r.Tax))
		e.Bold(true).LeftRight("NET SALES", j.money(r.NetSales)).Bold(false)
		e.LeftRight("Credit sales", j.money(r.CreditSales))
		e.LeftRight("Voids x"+strconv.Itoa(r.Voids), j.money(r.VoidTotal))
		e.LeftRight("Returns x"+strconv.Itoa(r.Returns), j.money(r.ReturnsTotal))
		if r.Returns > 0 {
			e.LeftRight("  Cash refunds", j.money(r.CashRefunds))
			e.LeftRight("  Other refunds", j.money(r.OtherRefunds))
		}
		if len(r.Tenders) > 0 {
			e.Rule('-').Bold(true).Line("Tenders").Bold(false)
			for _, t := range r.Tenders {
				e.Row(Column{Text: "  " + t.Method + " x" + strconv.Itoa(t.Count)}, Column{Text: j.money(t.Amount), Width: amountW, Align: AlignRight})
			}
		}
		if len(r.Categories) > 0 {
			e.Rule('-').Bold(true).Line("Categories").Bold(false)
			for _, x := range r.Categories {
				e.Row(Column{Text: "  " + x.Name + " " + j.qty(x.Qty)}, Column{Text: j.money(x.Sales), Width: amountW, Align: AlignRight})
			}
		}
		e.Rule('-').Bold(true).Line("Cash drawer").Bold(false)
		e.LeftRight("Opening float", j.money(r.OpeningFloat))
		e.LeftRight("+ Cash sales", j.money(r.CashSales))
		e.LeftRight("- Cash refunds", j.money(r.CashRefunds))
		e.LeftRight("+ Cash in", j.money(r.CashIn))
		e.LeftRight("- Cash out", j.money(r.CashOut))
		e.LeftRight("- Safe drops", j.money(r.Drops))
		e.Bold(true).LeftRight("EXPECTED CASH", j.money(r.ExpectedCash)).Bold(false)
		if r.Counted {
			e.LeftRight("Counted cash", j.money(r.CountedCash))
			label := "Variance"
			switch {
			case r.Variance.IsNegative():
				label = "Variance (short)"
			case r.Variance.IsPositive():
				label = "Variance (over)"
			}
			e.Bold(true).LeftRight(label, j.money(r.Variance)).Bold(false)
		}
		if r.HeldCarts > 0 {
			e.LeftRight("Held carts", strconv.Itoa(r.HeldCarts))
		}
		e.LeftRight("No-sale drawer opens", strconv.Itoa(r.DrawerOpens))
		if r.Notes != "" {
			j.wrapped(r.Notes)
		}
		e.Feed(1).LeftRight("Printed", j.datetime(r.PrintedAt))
		e.Feed(2).Line("Cashier:    " + strings.Repeat("_", max(j.opt.Width-12, 4)))
		e.Feed(1).Line("Supervisor: " + strings.Repeat("_", max(j.opt.Width-12, 4)))
		j.finish("", "")
	}
	return e.Bytes()
}

// orderTypeLabel is how an order type prints on a kitchen ticket.
func orderTypeLabel(locale, t string) string {
	switch t {
	case "dine_in", "takeaway", "delivery":
		return strings.ToUpper(Label(locale, t))
	}
	return strings.ToUpper(t)
}

// KOTESCPOS prints a kitchen order ticket: no company block, no prices, large quantities and
// names so the cook can read it from a distance, modifiers and notes under each line. Voided
// lines are marked so the kitchen stops making them.
func KOTESCPOS(k KOT, opt ESCPOSOptions) []byte {
	opt.OpenDrawer = false // a kitchen printer has no drawer
	j := newESCPOSJob(k.Locale, opt)
	e := j.e
	for c := 0; c < j.opt.Copies; c++ {
		e.Init().CodePage(j.opt.CodePage)
		e.Align(AlignCenter).Bold(true).Size(true, true).Line(strings.ToUpper(firstNonEmpty(k.Station, k.Title, "Kitchen Order"))).Size(false, false)
		if k.Copy != "" {
			e.Line("*** " + k.Copy + " ***")
		}
		e.Bold(false).Align(AlignLeft)
		if k.Table != "" {
			e.Bold(true).Size(true, true).Line("Table "+k.Table).Size(false, false).Bold(false)
		}
		if k.OrderType != "" {
			e.Bold(true).Line(orderTypeLabel(k.Locale, k.OrderType)).Bold(false)
		}
		e.LeftRight(k.DocNo, j.datetime(k.Date))
		if k.OrderNo != "" {
			e.Line("Order: " + k.OrderNo)
		}
		if k.Waiter != "" || k.Covers > 0 {
			right := ""
			if k.Covers > 0 {
				right = "Covers " + strconv.Itoa(k.Covers)
			}
			e.LeftRight("Waiter: "+k.Waiter, right)
		}
		e.Rule('=')
		course := ""
		for _, l := range k.Lines {
			if l.Course != "" && l.Course != course {
				course = l.Course
				e.Align(AlignCenter).Line("-- " + strings.ToUpper(course) + " --").Align(AlignLeft)
			}
			name := j.qty(l.Qty) + " x " + l.Name
			if l.Void {
				name = "VOID " + name
			}
			e.Bold(true).Size(false, true)
			for _, s := range wrapText(name, j.opt.Width) {
				e.Line(s)
			}
			e.Size(false, false).Bold(false)
			for _, m := range l.Modifiers {
				j.wrapped("   + " + m)
			}
			if l.Notes != "" {
				j.wrapped("   ** " + l.Notes)
			}
		}
		e.Rule('=')
		e.LeftRight("Items "+strconv.Itoa(len(k.Lines)), "Qty "+j.qty(k.TotalQty))
		if k.Notes != "" {
			e.Bold(true)
			j.wrapped(k.Notes)
			e.Bold(false)
		}
		j.finish("", "")
	}
	return e.Bytes()
}

// PackingSlipESCPOS prints a packing slip on a receipt roll: the order and the customer, then
// carton by carton what is inside, with the totals and a signature line.
func PackingSlipESCPOS(p PackingSlip, opt ESCPOSOptions) []byte {
	j := newESCPOSJob(p.Locale, opt)
	e := j.e
	n := strconv.Itoa(len(p.Cartons))
	for c := 0; c < j.opt.Copies; c++ {
		j.start(c, p.Header)
		e.Align(AlignCenter).Bold(true).Line(firstNonEmpty(p.Title, "Packing Slip")).Bold(false).Align(AlignLeft)
		e.LeftRight(p.DocNo, j.date(p.Date))
		if p.OrderNo != "" && p.OrderNo != p.DocNo {
			e.Line("Order: " + p.OrderNo)
		}
		if p.Customer.Name != "" {
			e.Line("Customer: " + p.Customer.Name)
		}
		if p.ShipTo != "" {
			j.wrapped("Ship to: " + p.ShipTo)
		}
		if p.Carrier != "" || p.TrackingNo != "" {
			j.wrapped(strings.TrimSpace("Carrier: " + p.Carrier + " " + p.TrackingNo))
		}
		for _, ct := range p.Cartons {
			e.Rule('-')
			head := "Carton " + strconv.Itoa(ct.No) + "/" + n
			if ct.DocNo != "" {
				head += " " + ct.DocNo
			}
			w := ""
			if ct.Weight.IsPositive() {
				w = j.qty(ct.Weight) + " kg"
			}
			e.Bold(true).LeftRight(head, w).Bold(false)
			for _, l := range ct.Lines {
				j.wrapped("  " + l.Code + " " + l.Item)
				q := "    " + j.qty(l.Qty) + " " + l.UOM
				if l.LotNo != "" {
					q += "  lot " + l.LotNo
				}
				e.Line(q)
			}
		}
		e.Rule('-')
		e.Bold(true).LeftRight("Cartons "+strconv.Itoa(p.CartonCount), "Qty "+j.qty(p.TotalQty)).Bold(false)
		if p.TotalWeight.IsPositive() {
			e.LeftRight("Total weight", j.qty(p.TotalWeight)+" kg")
		}
		if p.Notes != "" {
			j.wrapped(p.Notes)
		}
		e.Feed(2).Line("Received by: " + strings.Repeat("_", max(j.opt.Width-13, 4)))
		j.finish(p.DocNo, p.Company.Footer)
	}
	return e.Bytes()
}
