package templates

import (
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
)

// BarcodeOptions size a barcode. ModuleWidth and Height are SVG user units (CSS pixels at 96 dpi).
type BarcodeOptions struct {
	Height      int  // bar height, default 40
	ModuleWidth int  // width of the narrowest bar, default 1
	ShowText    bool // print the code under the bars
}

func (o BarcodeOptions) norm() BarcodeOptions {
	if o.Height <= 0 {
		o.Height = 40
	}
	if o.ModuleWidth <= 0 {
		o.ModuleWidth = 1
	}
	return o
}

// code128Widths holds the bar and space widths of symbol values 0–106 (ISO/IEC 15417). Each symbol
// is 11 modules wide (three bars, three spaces); the stop symbol (106) is 13 modules.
var code128Widths = [107]string{
	"212222", "222122", "222221", "121223", "121322", "131222", "122213", "122312", "132212", "221213",
	"221312", "231212", "112232", "122132", "122231", "113222", "123122", "123221", "223211", "221132",
	"221231", "213212", "223112", "312131", "311222", "321122", "321221", "312212", "322112", "322211",
	"212123", "212321", "232121", "111323", "131123", "131321", "112313", "132113", "132311", "211313",
	"231113", "231311", "112133", "112331", "132131", "113123", "113321", "133121", "313121", "211331",
	"231131", "213113", "213311", "213131", "311123", "311321", "331121", "312113", "312311", "332111",
	"314111", "221411", "431111", "111224", "111422", "121124", "121421", "141122", "141221", "112214",
	"112412", "122114", "122411", "142112", "142211", "241211", "221114", "413111", "241112", "134111",
	"111242", "121142", "121241", "114212", "124112", "124211", "411212", "421112", "421211", "212141",
	"214121", "412121", "111143", "111341", "131141", "114113", "114311", "411113", "411311", "113141",
	"114131", "311141", "411131", "211412", "211214", "211232", "2331112",
}

const (
	code128StartB = 104
	code128StartC = 105
	code128CodeB  = 100
	code128CodeC  = 99
	code128Stop   = 106
)

// Code128Values encodes text as Code 128 symbol values: start, data, check symbol, stop. Runs of
// four or more digits use code set C (two digits per symbol); everything else uses code set B,
// which covers printable ASCII (space to ~).
func Code128Values(text string) ([]int, error) {
	if text == "" {
		return nil, errors.New("barcode is empty")
	}
	if len(text) > 80 {
		return nil, errors.New("barcode is longer than 80 characters")
	}
	for _, r := range text {
		if r < 32 || r > 126 {
			return nil, fmt.Errorf("character %q cannot be put in a Code 128 barcode", r)
		}
	}
	digitRun := func(i int) int {
		n := 0
		for i+n < len(text) && text[i+n] >= '0' && text[i+n] <= '9' {
			n++
		}
		return n
	}
	var vals []int
	set := byte('B')
	i := 0
	// Start in C when the text opens with at least four digits, or is exactly two digits.
	if n := digitRun(0); n >= 4 || (n == 2 && len(text) == 2) {
		set = 'C'
		vals = append(vals, code128StartC)
	} else {
		vals = append(vals, code128StartB)
	}
	for i < len(text) {
		if set == 'C' {
			if digitRun(i) >= 2 {
				vals = append(vals, int(text[i]-'0')*10+int(text[i+1]-'0'))
				i += 2
				continue
			}
			vals = append(vals, code128CodeB)
			set = 'B'
			continue
		}
		// In B: switch to C for a run of digits that is worth it (4+ at the end, 6+ in the middle).
		if n := digitRun(i); n >= 4 {
			atEnd := i+n == len(text)
			if atEnd || n >= 6 {
				if n%2 == 1 { // an odd run keeps its first digit in B
					vals = append(vals, int(text[i])-32)
					i++
				}
				vals = append(vals, code128CodeC)
				set = 'C'
				continue
			}
		}
		vals = append(vals, int(text[i])-32)
		i++
	}
	sum := vals[0]
	for k, v := range vals[1:] {
		sum += v * (k + 1)
	}
	vals = append(vals, sum%103, code128Stop)
	return vals, nil
}

// Code128Modules returns the bars as a string of 1 (dark) and 0 (light), one character per module.
func Code128Modules(text string) (string, error) {
	vals, err := Code128Values(text)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, v := range vals {
		for k, w := range code128Widths[v] {
			c := "1"
			if k%2 == 1 {
				c = "0"
			}
			sb.WriteString(strings.Repeat(c, int(w-'0')))
		}
	}
	return sb.String(), nil
}

// Code128SVG draws a Code 128 barcode as inline SVG with a 10-module quiet zone on each side.
func Code128SVG(text string, opt BarcodeOptions) (string, error) {
	mods, err := Code128Modules(text)
	if err != nil {
		return "", err
	}
	return barsSVG(mods, 10, text, opt.norm()), nil
}

// ---- EAN-13 ----

var (
	eanL      = [10]string{"0001101", "0011001", "0010011", "0111101", "0100011", "0110001", "0101111", "0111011", "0110111", "0001011"}
	eanParity = [10]string{"LLLLLL", "LLGLGG", "LLGGLG", "LLGGGL", "LGLLGG", "LGGLLG", "LGGGLL", "LGLGLG", "LGLGGL", "LGGLGL"}
)

// EAN13CheckDigit returns the check digit of the first 12 digits.
func EAN13CheckDigit(first12 string) (int, error) {
	if len(first12) != 12 {
		return 0, errors.New("EAN-13 needs 12 digits before the check digit")
	}
	sum := 0
	for i := 0; i < 12; i++ {
		c := first12[i]
		if c < '0' || c > '9' {
			return 0, errors.New("EAN-13 holds digits only")
		}
		if i%2 == 0 {
			sum += int(c - '0')
		} else {
			sum += 3 * int(c-'0')
		}
	}
	return (10 - sum%10) % 10, nil
}

// EAN13Normalize returns the full 13 digits: it appends the check digit to 12 digits, and checks
// the last digit of 13.
func EAN13Normalize(code string) (string, error) {
	code = strings.TrimSpace(code)
	switch len(code) {
	case 12:
		cd, err := EAN13CheckDigit(code)
		if err != nil {
			return "", err
		}
		return code + strconv.Itoa(cd), nil
	case 13:
		cd, err := EAN13CheckDigit(code[:12])
		if err != nil {
			return "", err
		}
		if int(code[12]-'0') != cd {
			return "", fmt.Errorf("EAN-13 check digit is wrong: expected %d", cd)
		}
		return code, nil
	}
	return "", errors.New("EAN-13 needs 12 or 13 digits")
}

// EAN13Modules returns the 95 modules of an EAN-13 symbol as 1 (dark) and 0 (light).
func EAN13Modules(code string) (string, error) {
	full, err := EAN13Normalize(code)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString("101")
	parity := eanParity[full[0]-'0']
	for i := 1; i <= 6; i++ {
		l := eanL[full[i]-'0']
		if parity[i-1] == 'L' {
			sb.WriteString(l)
		} else { // G is the R pattern reversed; R is L inverted
			for k := 6; k >= 0; k-- {
				sb.WriteByte(l[k] ^ 1)
			}
		}
	}
	sb.WriteString("01010")
	for i := 7; i <= 12; i++ {
		for k := 0; k < 7; k++ { // R
			sb.WriteByte(eanL[full[i]-'0'][k] ^ 1)
		}
	}
	sb.WriteString("101")
	return sb.String(), nil
}

// EAN13SVG draws an EAN-13 barcode as inline SVG. The quiet zones are 11 modules left, 7 right.
func EAN13SVG(code string, opt BarcodeOptions) (string, error) {
	mods, err := EAN13Modules(code)
	if err != nil {
		return "", err
	}
	full, _ := EAN13Normalize(code)
	return barsSVG(mods, 11, full, opt.norm()), nil
}

// barsSVG draws modules as one path of rectangles.
func barsSVG(mods string, quiet int, text string, opt BarcodeOptions) string {
	mw := opt.ModuleWidth
	width := (len(mods) + 2*quiet) * mw
	textH := 0
	if opt.ShowText {
		textH = 12
	}
	var path strings.Builder
	for i := 0; i < len(mods); {
		if mods[i] != '1' {
			i++
			continue
		}
		j := i
		for j < len(mods) && mods[j] == '1' {
			j++
		}
		fmt.Fprintf(&path, "M%d 0h%dv%dh-%dz", (quiet+i)*mw, (j-i)*mw, opt.Height, (j-i)*mw)
		i = j
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, `<svg xmlns="http://www.w3.org/2000/svg" class="barcode" width="%d" height="%d" viewBox="0 0 %d %d" shape-rendering="crispEdges" role="img" aria-label="%s">`,
		width, opt.Height+textH, width, opt.Height+textH, html.EscapeString(text))
	fmt.Fprintf(&sb, `<rect width="%d" height="%d" fill="#fff"/><path d="%s" fill="#000"/>`, width, opt.Height+textH, path.String())
	if opt.ShowText {
		fmt.Fprintf(&sb, `<text x="%d" y="%d" text-anchor="middle" font-family="monospace" font-size="10" fill="#000">%s</text>`,
			width/2, opt.Height+10, html.EscapeString(text))
	}
	sb.WriteString("</svg>")
	return sb.String()
}
