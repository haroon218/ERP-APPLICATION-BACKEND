package templates

import (
	"bytes"
	"strings"
	"time"
	"unicode/utf8"
)

// ESC/POS encoder for thermal receipt printers. The bytes are sent to the printer by a local print
// agent (raw USB, serial or TCP port 9100); the server never talks to a printer itself.
//
// Text mode prints only what the printer's code page holds. Urdu and Arabic need glyph shaping that
// ESC/POS text mode does not do: print those receipts from the HTML template (raster) instead.

// Paper widths in characters of font A.
const (
	Chars58mm = 32
	Chars80mm = 48
)

// CodePage maps text to the bytes of one printer code page.
type CodePage struct {
	Name string
	// Number is the argument of ESC t. Numbers differ between printer makes; these are Epson's.
	Number byte
	// high holds the characters of bytes 0x80–0xFF. Nil means the text is sent as UTF-8.
	high []rune
}

const cp437High = "ÇüéâäàåçêëèïîìÄÅÉæÆôöòûùÿÖÜ¢£¥₧ƒáíóúñÑªº¿⌐¬½¼¡«»░▒▓│┤╡╢╖╕╣║╗╝╜╛┐└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀αßΓπΣσµτΦΘΩδ∞φε∩≡±≥≤⌠⌡÷≈°∙·√ⁿ²■ "

const cp1252C1 = "€�‚ƒ„…†‡ˆ‰Š‹Œ�Ž��‘’“”•–—˜™š›œ�žŸ"

var (
	// CP437 is the power-on default of most printers (ESC t 0).
	CP437 = CodePage{Name: "cp437", Number: 0, high: []rune(cp437High)}
	// CP1252 is Windows Latin 1 (ESC t 16).
	CP1252 = CodePage{Name: "cp1252", Number: 16, high: cp1252Runes()}
	// UTF8 sends text unchanged, for printers set to UTF-8 mode. No ESC t is sent.
	UTF8 = CodePage{Name: "utf8"}
)

func cp1252Runes() []rune {
	out := []rune(cp1252C1)
	for c := rune(0xA0); c <= 0xFF; c++ {
		out = append(out, c)
	}
	return out
}

// CodePageByName returns a code page by name; ok is false for an unknown name.
func CodePageByName(name string) (CodePage, bool) {
	switch strings.ToLower(strings.ReplaceAll(name, "-", "")) {
	case "", "cp437", "437":
		return CP437, true
	case "cp1252", "1252", "windows1252", "latin1":
		return CP1252, true
	case "utf8":
		return UTF8, true
	}
	return CodePage{}, false
}

// Encode converts text to the code page. Characters the page does not hold become '?'.
func (cp CodePage) Encode(s string) []byte {
	if cp.high == nil && cp.Name == "utf8" {
		return []byte(s)
	}
	out := make([]byte, 0, len(s))
	for _, r := range s {
		switch {
		case r < 0x80:
			out = append(out, byte(r))
		default:
			b := byte('?')
			for i, h := range cp.high {
				if h == r && h != utf8.RuneError {
					b = byte(0x80 + i)
					break
				}
			}
			out = append(out, b)
		}
	}
	return out
}

// Align values for ESCPOS.Align and Column.Align.
const (
	AlignLeft   = 0
	AlignCenter = 1
	AlignRight  = 2
)

// ESCPOS builds a print job.
type ESCPOS struct {
	buf   bytes.Buffer
	width int
	cp    CodePage
	wide  bool // double width is on: a line holds half the characters
}

// NewESCPOS starts a job for a printer with the given line width in characters (32 for 58 mm,
// 48 for 80 mm; 42 for 80 mm printers with the wider font).
func NewESCPOS(width int) *ESCPOS {
	if width <= 0 {
		width = Chars80mm
	}
	return &ESCPOS{width: width, cp: CP437}
}

// Bytes returns the job.
func (e *ESCPOS) Bytes() []byte { return e.buf.Bytes() }

// Width returns the line width in characters at the current size.
func (e *ESCPOS) Width() int {
	if e.wide {
		return e.width / 2
	}
	return e.width
}

// Init resets the printer (ESC @).
func (e *ESCPOS) Init() *ESCPOS {
	e.buf.Write([]byte{0x1B, 0x40})
	e.wide = false
	return e
}

// CodePage selects the character table (ESC t n) and encodes later text with it.
func (e *ESCPOS) CodePage(cp CodePage) *ESCPOS {
	e.cp = cp
	if cp.Name != "utf8" {
		e.buf.Write([]byte{0x1B, 0x74, cp.Number})
	}
	return e
}

// Align sets the justification (ESC a n).
func (e *ESCPOS) Align(a int) *ESCPOS {
	if a < AlignLeft || a > AlignRight {
		a = AlignLeft
	}
	e.buf.Write([]byte{0x1B, 0x61, byte(a)})
	return e
}

// Bold turns emphasis on or off (ESC E n).
func (e *ESCPOS) Bold(on bool) *ESCPOS {
	e.buf.Write([]byte{0x1B, 0x45, b2b(on)})
	return e
}

// Underline turns underline on or off (ESC - n).
func (e *ESCPOS) Underline(on bool) *ESCPOS {
	e.buf.Write([]byte{0x1B, 0x2D, b2b(on)})
	return e
}

// Size sets double width and double height (GS ! n).
func (e *ESCPOS) Size(doubleWidth, doubleHeight bool) *ESCPOS {
	var n byte
	if doubleWidth {
		n |= 0x10
	}
	if doubleHeight {
		n |= 0x01
	}
	e.buf.Write([]byte{0x1D, 0x21, n})
	e.wide = doubleWidth
	return e
}

func b2b(on bool) byte {
	if on {
		return 1
	}
	return 0
}

// Text prints text without a line feed.
func (e *ESCPOS) Text(s string) *ESCPOS {
	e.buf.Write(e.cp.Encode(s))
	return e
}

// Line prints text and a line feed.
func (e *ESCPOS) Line(s string) *ESCPOS {
	e.buf.Write(e.cp.Encode(s))
	e.buf.WriteByte(0x0A)
	return e
}

// Feed feeds n lines (ESC d n).
func (e *ESCPOS) Feed(n int) *ESCPOS {
	e.buf.Write([]byte{0x1B, 0x64, byte(clamp(n, 0, 255))})
	return e
}

// Rule prints a full line of one character, by default '-'.
func (e *ESCPOS) Rule(ch rune) *ESCPOS {
	if ch == 0 {
		ch = '-'
	}
	return e.Line(strings.Repeat(string(ch), e.Width()))
}

// Column is one cell of a row. Width is in characters; one column may have Width 0 and takes the
// rest of the line.
type Column struct {
	Text  string
	Width int
	Align int
}

// Row prints cells side by side. Text longer than its cell wraps onto following lines when the
// cell is left aligned, and is cut otherwise.
func (e *ESCPOS) Row(cols ...Column) *ESCPOS {
	for _, l := range LayoutColumns(e.Width(), cols...) {
		e.Line(l)
	}
	return e
}

// LayoutColumns formats cells into lines of exactly width characters.
func LayoutColumns(width int, cols ...Column) []string {
	if len(cols) == 0 {
		return nil
	}
	fixed, flex := 0, -1
	for i, c := range cols {
		if c.Width <= 0 && flex < 0 {
			flex = i
		} else {
			fixed += max(c.Width, 0)
		}
	}
	gaps := len(cols) - 1
	widths := make([]int, len(cols))
	for i, c := range cols {
		widths[i] = max(c.Width, 0)
	}
	if flex >= 0 {
		widths[flex] = max(width-fixed-gaps, 1)
	}
	cells := make([][]string, len(cols))
	rows := 1
	for i, c := range cols {
		if c.Align == AlignLeft {
			cells[i] = wrapText(c.Text, widths[i])
		} else {
			cells[i] = []string{c.Text}
		}
		rows = max(rows, len(cells[i]))
	}
	out := make([]string, 0, rows)
	for r := 0; r < rows; r++ {
		var sb strings.Builder
		for i, c := range cols {
			if i > 0 {
				sb.WriteByte(' ')
			}
			s := ""
			if r < len(cells[i]) {
				s = cells[i][r]
			}
			align := "left"
			switch c.Align {
			case AlignRight:
				align = "right"
			case AlignCenter:
				align = "center"
			}
			sb.WriteString(padText(s, widths[i], align, " "))
		}
		line := []rune(sb.String())
		if len(line) > width {
			line = line[:width]
		}
		out = append(out, string(line))
	}
	return out
}

// wrapText breaks text into lines of at most width characters, at spaces where possible.
func wrapText(s string, width int) []string {
	if width <= 0 {
		return []string{""}
	}
	var lines []string
	for _, para := range strings.Split(s, "\n") {
		cur := ""
		for _, word := range strings.Fields(para) {
			for utf8.RuneCountInString(word) > width { // a word longer than the cell is cut
				if cur != "" {
					lines = append(lines, cur)
					cur = ""
				}
				rs := []rune(word)
				lines = append(lines, string(rs[:width]))
				word = string(rs[width:])
			}
			switch {
			case cur == "":
				cur = word
			case utf8.RuneCountInString(cur)+1+utf8.RuneCountInString(word) <= width:
				cur += " " + word
			default:
				lines = append(lines, cur)
				cur = word
			}
		}
		lines = append(lines, cur)
	}
	return lines
}

// LeftRight prints left text and right text on one line, the common "label … amount" row.
func (e *ESCPOS) LeftRight(left, right string) *ESCPOS {
	rw := utf8.RuneCountInString(right)
	if rw >= e.Width() {
		return e.Line(left).Line(right)
	}
	return e.Row(Column{Text: left}, Column{Text: right, Width: rw, Align: AlignRight})
}

// Barcode prints a Code 128 barcode with the text below it (GS h, GS w, GS H, GS k 73).
func (e *ESCPOS) Barcode(code string) *ESCPOS {
	if code == "" || len(code) > 250 {
		return e
	}
	data := append([]byte("{B"), []byte(strings.ReplaceAll(code, "{", "{{"))...)
	e.buf.Write([]byte{0x1D, 0x68, 64, 0x1D, 0x77, 2, 0x1D, 0x48, 2})
	e.buf.Write([]byte{0x1D, 0x6B, 73, byte(len(data))})
	e.buf.Write(data)
	return e
}

// QR prints a QR code with the printer's own encoder (GS ( k), model 2, level M. size is the module
// size in dots, 1–16.
func (e *ESCPOS) QR(payload string, size int) *ESCPOS {
	if payload == "" || len(payload) > 7000 {
		return e
	}
	n := len(payload) + 3
	e.buf.Write([]byte{0x1D, 0x28, 0x6B, 4, 0, 0x31, 0x41, 50, 0})                    // model 2
	e.buf.Write([]byte{0x1D, 0x28, 0x6B, 3, 0, 0x31, 0x43, byte(clamp(size, 1, 16))}) // module size
	e.buf.Write([]byte{0x1D, 0x28, 0x6B, 3, 0, 0x31, 0x45, 49})                       // level M
	e.buf.Write([]byte{0x1D, 0x28, 0x6B, byte(n), byte(n >> 8), 0x31, 0x50, 0x30})    // store
	e.buf.WriteString(payload)
	e.buf.Write([]byte{0x1D, 0x28, 0x6B, 3, 0, 0x31, 0x51, 0x30}) // print
	return e
}

// Cut feeds to the cutter and cuts (GS V 66 n); partial leaves one point uncut (GS V 65 n).
func (e *ESCPOS) Cut(partial bool) *ESCPOS {
	m := byte(66)
	if partial {
		m = 65
	}
	e.buf.Write([]byte{0x1D, 0x56, m, 0})
	return e
}

// DrawerKick opens the cash drawer on connector pin 2 (pin=0) or pin 5 (pin=1): ESC p m t1 t2.
func (e *ESCPOS) DrawerKick(pin int) *ESCPOS {
	e.buf.Write([]byte{0x1B, 0x70, byte(clamp(pin, 0, 1)), 25, 250})
	return e
}

// Raw appends bytes unchanged, for commands this encoder does not cover.
func (e *ESCPOS) Raw(b ...byte) *ESCPOS {
	e.buf.Write(b)
	return e
}

// ESCPOSOptions shape a receipt job.
type ESCPOSOptions struct {
	Width      int      // characters per line, default 48
	CodePage   CodePage // default CP437
	OpenDrawer bool
	NoCut      bool
	Copies     int
	// Format prints numbers; nil uses two decimals and thousands separators.
	Format *RenderOptions
}

// escposJob holds what every ESC/POS document shares: options, number formats and the builder.
type escposJob struct {
	opt ESCPOSOptions
	e   *ESCPOS
}

func newESCPOSJob(locale string, opt ESCPOSOptions) *escposJob {
	if opt.Width <= 0 {
		opt.Width = Chars80mm
	}
	if opt.CodePage.Name == "" {
		opt.CodePage = CP437
	}
	if opt.Format == nil {
		opt.Format = &RenderOptions{Locale: locale}
	}
	opt.Copies = clamp(opt.Copies, 1, 10)
	return &escposJob{opt: opt, e: NewESCPOS(opt.Width)}
}

func (j *escposJob) money(v any) string {
	dv, _ := toDecimal(v)
	return formatNumber(dv, j.opt.Format.moneyDecimals(), false, true, j.opt.Format)
}

func (j *escposJob) qty(v any) string {
	dv, _ := toDecimal(v)
	return formatNumber(dv, j.opt.Format.qtyDecimals(), true, true, j.opt.Format)
}

func (j *escposJob) date(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return formatTime(t, j.opt.Format.DateFormat, "dd MMM yyyy", j.opt.Format)
}

// wrapped prints text wrapped to the paper width.
func (j *escposJob) wrapped(s string) {
	for _, l := range wrapText(s, j.opt.Width) {
		j.e.Line(l)
	}
}

// start begins one copy: reset, code page, drawer kick on the first copy, and the company block
// (name, branch, address, phone, tax id) centred, ending with a rule.
func (j *escposJob) start(copyNo int, h Header) {
	e := j.e
	e.Init().CodePage(j.opt.CodePage)
	if j.opt.OpenDrawer && copyNo == 0 {
		e.DrawerKick(0)
	}
	e.Align(AlignCenter).Bold(true).Size(true, true).Line(h.Company.Name).Size(false, false).Bold(false)
	for _, s := range []string{h.Branch.Name, h.Branch.Address, h.Company.Address} {
		if s != "" {
			j.wrapped(s)
		}
	}
	if p := firstNonEmpty(h.Branch.Phone, h.Company.Phone); p != "" {
		e.Line("Tel: " + p)
	}
	if h.Company.TaxID != "" {
		e.Line("Tax ID: " + h.Company.TaxID)
	}
	if h.Copy != "" {
		e.Bold(true).Line("*** " + h.Copy + " ***").Bold(false)
	}
	e.Align(AlignLeft).Rule('-')
}

// finish ends one copy: an optional barcode of the document number, the footer and the cut.
func (j *escposJob) finish(barcode, footer string) {
	e := j.e
	e.Align(AlignCenter)
	if barcode != "" {
		e.Feed(1).Barcode(barcode)
	}
	if footer != "" {
		e.Feed(1)
		j.wrapped(footer)
	}
	e.Align(AlignLeft)
	if j.opt.NoCut {
		e.Feed(4)
	} else {
		e.Cut(false)
	}
}

// amountWidth is the width of the amount column.
func (j *escposJob) amountWidth() int {
	if j.opt.Width < 40 {
		return 10
	}
	return 12
}

// ReceiptESCPOS builds the print job of a trade document (POS receipt, invoice, credit note,
// delivery note, purchase documents) straight from its data contract, without HTML: header, lines,
// totals, payments, barcode of the document number, tax QR code, footer, cut. Documents that hide
// prices (delivery notes, goods received notes) print quantities only.
func ReceiptESCPOS(d Document, opt ESCPOSOptions) []byte {
	j := newESCPOSJob(d.Locale, opt)
	e := j.e
	amountW := j.amountWidth()
	for c := 0; c < j.opt.Copies; c++ {
		j.start(c, d.Header)
		e.LeftRight(firstNonEmpty(d.Title, "Receipt")+" "+d.DocNo, j.date(d.Date))
		if d.Cashier != "" {
			e.LeftRight("Cashier: "+d.Cashier, d.Register)
		}
		if d.Customer.Name != "" {
			e.Line("Customer: " + d.Customer.Name)
		}
		if d.Vendor.Name != "" {
			e.Line("Supplier: " + d.Vendor.Name)
		}
		if d.SourceNo != "" {
			e.Line("Ref: " + d.SourceNo)
		}
		if d.Reference != "" {
			j.wrapped("Reference: " + d.Reference)
		}
		e.Rule('-')
		for _, l := range d.Lines {
			e.Line(strings.Join(wrapText(l.Name, j.opt.Width), "\n"))
			if d.HidePrices {
				q := "  " + j.qty(l.Qty) + " " + l.UOM
				if !l.Qty2.IsZero() {
					q += " / " + j.qty(l.Qty2) + " " + l.UOM2
				}
				e.Line(q)
				continue
			}
			e.Row(Column{Text: "  " + j.qty(l.Qty) + " " + l.UOM + " x " + j.money(l.UnitPrice)}, Column{Text: j.money(l.LineTotal), Width: amountW, Align: AlignRight})
			if l.Discount.IsPositive() {
				e.Row(Column{Text: "  Discount"}, Column{Text: "-" + j.money(l.Discount), Width: amountW, Align: AlignRight})
			}
		}
		e.Rule('-')
		if d.HidePrices {
			e.Bold(true).LeftRight("Total qty", j.qty(d.TotalQty)).Bold(false)
		} else {
			e.LeftRight("Subtotal", j.money(d.Subtotal))
			if d.DiscountTotal.IsPositive() {
				e.LeftRight("Discount", "-"+j.money(d.DiscountTotal))
			}
			for _, t := range d.Taxes {
				e.LeftRight(t.Name, j.money(t.Amount))
			}
			if !d.Rounding.IsZero() {
				e.LeftRight("Rounding", j.money(d.Rounding))
			}
			e.Bold(true).Size(false, true).LeftRight("TOTAL", j.money(d.Total)).Size(false, false).Bold(false)
			for _, p := range d.Payments {
				e.LeftRight(p.Method, j.money(p.Amount))
			}
			if d.ChangeDue.IsPositive() {
				e.LeftRight("Change", j.money(d.ChangeDue))
			}
			if d.CreditAmount.IsPositive() {
				e.LeftRight("On credit", j.money(d.CreditAmount))
				switch {
				case d.Vendor.Name != "":
					e.LeftRight("Balance after", j.money(d.Vendor.BalanceAfter))
				case d.Customer.Name != "":
					e.LeftRight("Balance after", j.money(d.Customer.BalanceAfter))
				}
			}
		}
		if d.Notes != "" {
			e.Rule('-')
			j.wrapped(d.Notes)
		}
		if d.Fiscal.QRPayload != "" {
			e.Align(AlignCenter).Feed(1)
			if d.Fiscal.InvoiceNo != "" {
				e.Line("Fiscal invoice: " + d.Fiscal.InvoiceNo)
			}
			e.QR(d.Fiscal.QRPayload, 5)
			e.Align(AlignLeft)
		}
		j.finish(d.DocNo, firstNonEmpty(d.Footer, d.Company.Footer))
	}
	return e.Bytes()
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}
