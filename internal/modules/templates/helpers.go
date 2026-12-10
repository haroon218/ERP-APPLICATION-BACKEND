package templates

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"
)

type helperFunc func(r *renderer, args []any, hash map[string]any) (any, error)

// helpers is the complete set of functions a template can call. There is no way to add one from a
// template, and none of them reads anything but its arguments.
var helpers map[string]helperFunc

func init() {
	helpers = map[string]helperFunc{
		"money":    hMoney,
		"qty":      hQty,
		"num":      hNum,
		"date":     hDate,
		"datetime": hDateTime,
		"upper": func(r *renderer, a []any, _ map[string]any) (any, error) {
			return strings.ToUpper(r.str(arg(a, 0))), nil
		},
		"lower": func(r *renderer, a []any, _ map[string]any) (any, error) {
			return strings.ToLower(r.str(arg(a, 0))), nil
		},
		"pad":      hPad,
		"truncate": hTruncate,
		"default":  hDefault,
		"t":        hLabel,
		"words":    hWords,
		"count":    hCount,
		"sum":      hSum,
		"barcode":  hBarcode,
		"qr":       hQR,
		"eq":       func(_ *renderer, a []any, _ map[string]any) (any, error) { return compare(a) == 0, needArgs(a, 2) },
		"ne":       func(_ *renderer, a []any, _ map[string]any) (any, error) { return compare(a) != 0, needArgs(a, 2) },
		"gt":       func(_ *renderer, a []any, _ map[string]any) (any, error) { return compare(a) > 0, needArgs(a, 2) },
		"gte":      func(_ *renderer, a []any, _ map[string]any) (any, error) { return compare(a) >= 0, needArgs(a, 2) },
		"lt":       func(_ *renderer, a []any, _ map[string]any) (any, error) { return compare(a) < 0, needArgs(a, 2) },
		"lte":      func(_ *renderer, a []any, _ map[string]any) (any, error) { return compare(a) <= 0, needArgs(a, 2) },
		"and": func(_ *renderer, a []any, _ map[string]any) (any, error) {
			for _, v := range a {
				if !truthy(v) {
					return false, nil
				}
			}
			return true, nil
		},
		"or": func(_ *renderer, a []any, _ map[string]any) (any, error) {
			for _, v := range a {
				if truthy(v) {
					return true, nil
				}
			}
			return false, nil
		},
		"not": func(_ *renderer, a []any, _ map[string]any) (any, error) { return !truthy(arg(a, 0)), needArgs(a, 1) },
	}
}

func isHelper(name string) bool { _, ok := helpers[name]; return ok }

// HelperNames lists the helpers a template may call, for the editor's autocomplete.
func HelperNames() []string {
	return []string{"money", "qty", "num", "date", "datetime", "upper", "lower", "pad", "truncate", "default", "t", "words",
		"count", "sum", "barcode", "qr", "eq", "ne", "gt", "gte", "lt", "lte", "and", "or", "not"}
}

func arg(a []any, i int) any {
	if i < len(a) {
		return a[i]
	}
	return nil
}

func needArgs(a []any, n int) error {
	if len(a) < n {
		return fmt.Errorf("needs %d argument(s), got %d", n, len(a))
	}
	return nil
}

// toDecimal reads a number from a decimal or a numeric string.
func toDecimal(v any) (decimal.Decimal, bool) {
	switch v := v.(type) {
	case decimal.Decimal:
		return v, true
	case string:
		d, err := decimal.NewFromString(strings.TrimSpace(v))
		return d, err == nil
	case bool, nil:
		return decimal.Zero, false
	}
	return decimal.Zero, false
}

func hashInt(hash map[string]any, key string, def int) int {
	if d, ok := toDecimal(hash[key]); ok {
		return int(d.IntPart())
	}
	return def
}

func hashStr(hash map[string]any, key, def string) string {
	if s, ok := hash[key].(string); ok && s != "" {
		return s
	}
	return def
}

// compare orders two values: as numbers when both are numeric, as times when both are times,
// otherwise as text.
func compare(a []any) int {
	x, y := arg(a, 0), arg(a, 1)
	dx, okx := toDecimal(x)
	dy, oky := toDecimal(y)
	if okx && oky {
		return dx.Cmp(dy)
	}
	if tx, ok := x.(time.Time); ok {
		if ty, ok := y.(time.Time); ok {
			return tx.Compare(ty)
		}
	}
	if bx, ok := x.(bool); ok {
		if by, ok := y.(bool); ok && bx == by {
			return 0
		}
	}
	return strings.Compare(plain(x), plain(y))
}

func plain(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case decimal.Decimal:
		return v.String()
	case bool:
		if v {
			return "true"
		}
		return "false"
	case time.Time:
		return v.Format(time.RFC3339)
	}
	return fmt.Sprint(v)
}

// ---- numbers ----

type numberStyle struct {
	group   string // thousands separator
	point   string // decimal separator
	indian  bool   // 12,34,567 grouping
	digits  []rune // native digits, nil for 0-9
	minus   string
	rtlMark bool
}

func styleFor(opt *RenderOptions) numberStyle {
	lang, region, _ := strings.Cut(strings.ToLower(strings.ReplaceAll(opt.Locale, "_", "-")), "-")
	st := numberStyle{group: ",", point: ".", minus: "-"}
	switch lang {
	case "de", "es", "it", "nl", "tr", "id", "pt":
		st.group, st.point = ".", ","
	case "fr", "ru", "pl", "sv", "nb", "fi", "cs":
		st.group, st.point = " ", ","
	case "hi", "bn", "ne":
		st.indian = true
	}
	if region == "in" {
		st.indian = true
	}
	if opt.NativeDigits {
		switch lang {
		case "ar":
			st.digits = []rune("٠١٢٣٤٥٦٧٨٩")
			st.group, st.point = "٬", "٫"
		case "ur", "fa", "ps":
			st.digits = []rune("۰۱۲۳۴۵۶۷۸۹")
			st.group, st.point = "٬", "٫"
		}
	}
	return st
}

func localizeDigits(s string, opt *RenderOptions) string {
	st := styleFor(opt)
	if st.digits == nil {
		return s
	}
	var sb strings.Builder
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			sb.WriteRune(st.digits[c-'0'])
		case c == '.':
			sb.WriteString(st.point)
		default:
			sb.WriteRune(c)
		}
	}
	return sb.String()
}

// formatNumber rounds half away from zero to places decimals and applies grouping. With trim the
// trailing zeros (and a bare decimal point) are removed.
func formatNumber(d decimal.Decimal, places int32, trim bool, group bool, opt *RenderOptions) string {
	st := styleFor(opt)
	s := d.Round(places).StringFixed(places)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	ip, fp, _ := strings.Cut(s, ".")
	if trim {
		fp = strings.TrimRight(fp, "0")
	}
	if neg && strings.Trim(ip, "0") == "" && strings.Trim(fp, "0") == "" {
		neg = false // -0.00 prints as 0.00
	}
	if group {
		ip = groupDigits(ip, st)
	}
	out := ip
	if fp != "" {
		out += st.point + fp
	}
	if st.digits != nil {
		var sb strings.Builder
		for _, c := range out {
			if c >= '0' && c <= '9' {
				sb.WriteRune(st.digits[c-'0'])
			} else {
				sb.WriteRune(c)
			}
		}
		out = sb.String()
	}
	if neg {
		out = st.minus + out
	}
	return out
}

func groupDigits(ip string, st numberStyle) string {
	if len(ip) <= 3 {
		return ip
	}
	var parts []string
	head, tail := ip[:len(ip)-3], ip[len(ip)-3:]
	parts = append(parts, tail)
	size := 3
	if st.indian {
		size = 2
	}
	for len(head) > size {
		parts = append([]string{head[len(head)-size:]}, parts...)
		head = head[:len(head)-size]
	}
	parts = append([]string{head}, parts...)
	return strings.Join(parts, st.group)
}

// {{money amount}} {{money amount decimals=0}} {{money amount symbol=true}} {{money amount currency="PKR"}}
func hMoney(r *renderer, a []any, hash map[string]any) (any, error) {
	if err := needArgs(a, 1); err != nil {
		return nil, err
	}
	d, ok := toDecimal(a[0])
	if !ok {
		if a[0] == nil || a[0] == "" {
			d = decimal.Zero
		} else {
			return nil, errors.New("value is not a number")
		}
	}
	places := r.opt.moneyDecimals()
	if _, ok := hash["decimals"]; ok {
		places = int32(clamp(hashInt(hash, "decimals", 2), 0, 6))
	}
	s := formatNumber(d, places, false, true, r.opt)
	if truthy(hash["blank_zero"]) && d.IsZero() {
		return "", nil
	}
	switch c := hash["currency"].(type) {
	case string:
		if c != "" {
			s = c + " " + s
		}
	case bool:
		if c && r.opt.Currency != "" {
			s = r.opt.Currency + " " + s
		}
	}
	if truthy(hash["symbol"]) {
		sym := r.opt.CurrencySymbol
		if v, ok := hash["symbol"].(string); ok {
			sym = v
		}
		if sym != "" {
			s = sym + " " + s
		}
	}
	return s, nil
}

// {{qty line.qty}} {{qty line.qty uom=line.uom}} {{qty line.qty decimals=2}}
func hQty(r *renderer, a []any, hash map[string]any) (any, error) {
	if err := needArgs(a, 1); err != nil {
		return nil, err
	}
	d, ok := toDecimal(a[0])
	if !ok {
		if a[0] == nil || a[0] == "" {
			return "", nil
		}
		return nil, errors.New("value is not a number")
	}
	places := r.opt.qtyDecimals()
	trim := true
	if _, ok := hash["decimals"]; ok {
		places, trim = int32(clamp(hashInt(hash, "decimals", 3), 0, 6)), false
	}
	s := formatNumber(d, places, trim, true, r.opt)
	if u := r.str(hash["uom"]); u != "" {
		s += " " + u
	}
	return s, nil
}

// {{num value decimals=1}} is a plain number without grouping.
func hNum(r *renderer, a []any, hash map[string]any) (any, error) {
	if err := needArgs(a, 1); err != nil {
		return nil, err
	}
	d, ok := toDecimal(a[0])
	if !ok {
		return "", nil
	}
	if _, ok := hash["decimals"]; ok {
		return formatNumber(d, int32(clamp(hashInt(hash, "decimals", 0), 0, 6)), false, false, r.opt), nil
	}
	return formatNumber(d, 6, true, false, r.opt), nil
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ---- dates ----

var dateTokens = []struct{ tok, layout string }{
	{"yyyy", "2006"}, {"yy", "06"}, {"MMMM", "January"}, {"MMM", "Jan"}, {"MM", "01"}, {"M", "1"},
	{"dd", "02"}, {"d", "2"}, {"EEEE", "Monday"}, {"EEE", "Mon"}, {"HH", "15"}, {"hh", "03"}, {"h", "3"},
	{"mm", "04"}, {"ss", "05"}, {"a", "PM"},
}

// goLayout converts "dd/MM/yyyy HH:mm" into a Go layout. Text in single quotes is literal.
func goLayout(format string) string {
	var sb strings.Builder
	for i := 0; i < len(format); {
		if format[i] == '\'' {
			j := strings.IndexByte(format[i+1:], '\'')
			if j < 0 {
				sb.WriteString(format[i+1:])
				break
			}
			sb.WriteString(format[i+1 : i+1+j])
			i += j + 2
			continue
		}
		matched := false
		for _, t := range dateTokens {
			if strings.HasPrefix(format[i:], t.tok) {
				sb.WriteString(t.layout)
				i += len(t.tok)
				matched = true
				break
			}
		}
		if !matched {
			sb.WriteByte(format[i])
			i++
		}
	}
	return sb.String()
}

func toTime(v any) (time.Time, bool) {
	switch v := v.(type) {
	case time.Time:
		return v, !v.IsZero()
	case string:
		for _, l := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
			if t, err := time.Parse(l, v); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

func formatTime(t time.Time, format, def string, opt *RenderOptions) string {
	if format == "" {
		format = def
	}
	if opt.Location != nil {
		t = t.In(opt.Location)
	}
	return localizeDigits(t.Format(goLayout(format)), opt)
}

// {{date doc.date}} {{date doc.date format="dd/MM/yyyy"}}
func hDate(r *renderer, a []any, hash map[string]any) (any, error) {
	t, ok := toTime(arg(a, 0))
	if !ok {
		return r.str(arg(a, 0)), nil
	}
	if f := hashStr(hash, "format", ""); f != "" {
		return formatTime(t, f, "", r.opt), nil
	}
	return formatTime(t, r.opt.DateFormat, "dd MMM yyyy", r.opt), nil
}

// {{datetime printed_at}} {{datetime printed_at format="dd/MM/yyyy hh:mm a"}}
func hDateTime(r *renderer, a []any, hash map[string]any) (any, error) {
	t, ok := toTime(arg(a, 0))
	if !ok {
		return r.str(arg(a, 0)), nil
	}
	if f := hashStr(hash, "format", ""); f != "" {
		return formatTime(t, f, "", r.opt), nil
	}
	base := r.opt.DateFormat
	if base == "" {
		base = "dd MMM yyyy"
	}
	return formatTime(t, base+" HH:mm", "", r.opt), nil
}

// ---- text ----

// {{pad name 20}} pads on the right; {{pad amount -10}} or {{pad amount 10 align="right"}} pads on
// the left; align="center" centres. Longer text is cut to the width. Width counts characters, which
// is what a thermal printer in text mode needs.
func hPad(r *renderer, a []any, hash map[string]any) (any, error) {
	if err := needArgs(a, 2); err != nil {
		return nil, err
	}
	w, ok := toDecimal(a[1])
	if !ok {
		return nil, errors.New("width is not a number")
	}
	width := int(w.IntPart())
	align := hashStr(hash, "align", "left")
	if width < 0 {
		width, align = -width, "right"
	}
	if width > 500 {
		return nil, errors.New("width is too large")
	}
	return padText(r.str(a[0]), width, align, hashStr(hash, "char", " ")), nil
}

func padText(s string, width int, align, fill string) string {
	if fill == "" {
		fill = " "
	}
	fr, _ := utf8.DecodeRuneInString(fill)
	rs := []rune(s)
	if len(rs) >= width {
		return string(rs[:width])
	}
	gap := width - len(rs)
	switch align {
	case "right":
		return strings.Repeat(string(fr), gap) + s
	case "center":
		return strings.Repeat(string(fr), gap/2) + s + strings.Repeat(string(fr), gap-gap/2)
	}
	return s + strings.Repeat(string(fr), gap)
}

// {{truncate name 24}}
func hTruncate(r *renderer, a []any, _ map[string]any) (any, error) {
	if err := needArgs(a, 2); err != nil {
		return nil, err
	}
	w, ok := toDecimal(a[1])
	if !ok || w.IntPart() < 0 {
		return nil, errors.New("length is not a number")
	}
	rs := []rune(r.str(a[0]))
	n := int(w.IntPart())
	if len(rs) <= n {
		return string(rs), nil
	}
	if n <= 1 {
		return string(rs[:n]), nil
	}
	return string(rs[:n-1]) + "…", nil
}

// {{default customer.name "Walk-in customer"}}
func hDefault(_ *renderer, a []any, _ map[string]any) (any, error) {
	for _, v := range a {
		if truthy(v) {
			return v, nil
		}
	}
	return arg(a, len(a)-1), nil
}

// {{t "total"}} prints a label in the template's language.
func hLabel(r *renderer, a []any, _ map[string]any) (any, error) {
	key := r.str(arg(a, 0))
	if v, ok := r.opt.Labels[key]; ok {
		return v, nil
	}
	return Label(r.opt.Locale, key), nil
}

// {{count lines}}
func hCount(_ *renderer, a []any, _ map[string]any) (any, error) {
	switch v := arg(a, 0).(type) {
	case []any:
		return decimal.NewFromInt(int64(len(v))), nil
	case map[string]any:
		return decimal.NewFromInt(int64(len(v))), nil
	}
	return decimal.Zero, nil
}

// {{sum lines "line_total"}} adds one field over a list; {{sum a b c}} adds numbers.
func hSum(_ *renderer, a []any, _ map[string]any) (any, error) {
	total := decimal.Zero
	if list, ok := arg(a, 0).([]any); ok {
		field, _ := arg(a, 1).(string)
		for _, item := range list {
			var v any = item
			if field != "" {
				for _, seg := range strings.Split(field, ".") {
					m, ok := v.(map[string]any)
					if !ok {
						v = nil
						break
					}
					v = m[seg]
				}
			}
			if d, ok := toDecimal(v); ok {
				total = total.Add(d)
			}
		}
		return total, nil
	}
	for _, v := range a {
		if d, ok := toDecimal(v); ok {
			total = total.Add(d)
		}
	}
	return total, nil
}

// {{words total}} spells an amount in English: "One thousand two hundred fifty and 50/100".
func hWords(_ *renderer, a []any, hash map[string]any) (any, error) {
	d, ok := toDecimal(arg(a, 0))
	if !ok {
		return "", nil
	}
	return AmountInWords(d, hashStr(hash, "currency", "")), nil
}

// {{barcode code}} {{barcode code type="ean13" height=40 width=2 text=false}}
func hBarcode(r *renderer, a []any, hash map[string]any) (any, error) {
	code := r.str(arg(a, 0))
	if code == "" {
		return safeHTML(""), nil
	}
	opt := BarcodeOptions{
		Height:      clamp(hashInt(hash, "height", 40), 8, 400),
		ModuleWidth: clamp(hashInt(hash, "width", 1), 1, 8),
		ShowText:    true,
	}
	if v, ok := hash["text"]; ok {
		opt.ShowText = truthy(v)
	}
	var svg string
	var err error
	kind := strings.ToLower(hashStr(hash, "type", "code128"))
	if kind == "auto" { // EAN-13 when the code is a valid EAN, else Code 128
		kind = "code128"
		if _, err := EAN13Normalize(code); err == nil && (len(code) == 13 || len(code) == 12) {
			kind = "ean13"
		}
	}
	switch kind {
	case "code128":
		svg, err = Code128SVG(code, opt)
	case "ean13", "ean-13":
		svg, err = EAN13SVG(code, opt)
	default:
		return nil, errors.New(`type must be "code128", "ean13" or "auto"`)
	}
	if err != nil {
		return nil, err
	}
	return safeHTML(svg), nil
}

// {{qr fiscal.qr_payload size=120}}
func hQR(r *renderer, a []any, hash map[string]any) (any, error) {
	payload := r.str(arg(a, 0))
	if payload == "" {
		return safeHTML(""), nil
	}
	svg, err := QRSVG(payload, clamp(hashInt(hash, "size", 120), 21, 1200))
	if err != nil {
		return nil, err
	}
	return safeHTML(svg), nil
}

// ---- amount in words ----

var (
	onesWords = []string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten", "eleven", "twelve",
		"thirteen", "fourteen", "fifteen", "sixteen", "seventeen", "eighteen", "nineteen"}
	tensWords  = []string{"", "", "twenty", "thirty", "forty", "fifty", "sixty", "seventy", "eighty", "ninety"}
	scaleWords = []string{"", "thousand", "million", "billion", "trillion"}
)

func under1000(n int64) string {
	var parts []string
	if n >= 100 {
		parts = append(parts, onesWords[n/100]+" hundred")
		n %= 100
	}
	if n >= 20 {
		w := tensWords[n/10]
		if n%10 > 0 {
			w += "-" + onesWords[n%10]
		}
		parts = append(parts, w)
	} else if n > 0 {
		parts = append(parts, onesWords[n])
	}
	return strings.Join(parts, " ")
}

// AmountInWords spells a money amount in English, with the fraction as hundredths:
// 1250.5 → "One thousand two hundred fifty and 50/100". currency, when given, is put in front.
func AmountInWords(d decimal.Decimal, currency string) string {
	d = d.Round(2)
	neg := d.IsNegative()
	d = d.Abs()
	whole := d.Truncate(0)
	cents := d.Sub(whole).Shift(2).IntPart()
	var groups []string
	rest := whole
	thousand := decimal.NewFromInt(1000)
	for i := 0; rest.IsPositive(); i++ {
		n := rest.Mod(thousand).IntPart()
		rest = rest.Div(thousand).Truncate(0)
		if n == 0 {
			continue
		}
		w := under1000(n)
		if i < len(scaleWords) {
			if scaleWords[i] != "" {
				w += " " + scaleWords[i]
			}
		} else {
			return d.String() // beyond trillions: print the figure
		}
		groups = append([]string{w}, groups...)
	}
	s := strings.Join(groups, " ")
	if s == "" {
		s = "zero"
	}
	if cents > 0 {
		s += fmt.Sprintf(" and %02d/100", cents)
	}
	if neg {
		s = "minus " + s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if currency != "" {
		s = currency + " " + s
	}
	return s + " only"
}
