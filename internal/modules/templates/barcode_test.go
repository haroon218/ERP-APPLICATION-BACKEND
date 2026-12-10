package templates

import (
	"reflect"
	"strings"
	"testing"
)

func TestCode128Values(t *testing.T) {
	cases := []struct {
		text string
		want []int
	}{
		// Start B, A B C, check (104 + 33·1 + 34·2 + 35·3) mod 103 = 1, stop
		{"ABC", []int{104, 33, 34, 35, 1, 106}},
		// all digits: start C, pairs, check (105 + 12 + 34·2 + 56·3 + 78·4 + 90·5) mod 103 = 85
		{"1234567890", []int{105, 12, 34, 56, 78, 90, 85, 106}},
		// letters then a digit run at the end: switch to C (99)
		{"AB12345678", []int{104, 33, 34, 99, 12, 34, 56, 78, 57, 106}},
		// an odd run keeps its first digit in B
		{"X12345", []int{104, 56, 17, 99, 23, 45, 87, 106}},
		// a short run stays in B
		{"A1B", []int{104, 33, 17, 34, (104 + 33 + 17*2 + 34*3) % 103, 106}},
		// two digits alone start in C
		{"42", []int{105, 42, (105 + 42) % 103, 106}},
	}
	for _, c := range cases {
		got, err := Code128Values(c.text)
		if err != nil {
			t.Fatalf("%s: %v", c.text, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v want %v", c.text, got, c.want)
		}
	}
	if _, err := Code128Values("Café"); err == nil {
		t.Error("non-ASCII text was accepted")
	}
	if _, err := Code128Values(""); err == nil {
		t.Error("empty text was accepted")
	}
}

func TestCode128Modules(t *testing.T) {
	m, err := Code128Modules("ABC")
	if err != nil {
		t.Fatal(err)
	}
	const startB, letterA, stop = "11010010000", "10100011000", "1100011101011"
	if len(m) != 5*11+13 {
		t.Fatalf("length %d", len(m))
	}
	if !strings.HasPrefix(m, startB+letterA) || !strings.HasSuffix(m, stop) {
		t.Fatalf("modules %s", m)
	}
	for v, w := range code128Widths {
		sum := 0
		for _, c := range w {
			sum += int(c - '0')
		}
		want := 11
		if v == code128Stop {
			want = 13
		}
		if sum != want {
			t.Errorf("symbol %d is %d modules wide", v, sum)
		}
	}
	svg, err := Code128SVG("ABC", BarcodeOptions{Height: 30, ModuleWidth: 2, ShowText: true})
	if err != nil {
		t.Fatal(err)
	}
	// 68 modules + 2×10 quiet zone, 2 units each
	if !strings.Contains(svg, `width="176" height="42"`) || !strings.Contains(svg, ">ABC</text>") {
		t.Fatalf("svg %s", svg)
	}
}

func TestEAN13(t *testing.T) {
	for first12, want := range map[string]int{"400638133393": 1, "590123412345": 7, "978020137962": 4, "000000000000": 0} {
		got, err := EAN13CheckDigit(first12)
		if err != nil || got != want {
			t.Errorf("check digit of %s: got %d, %v; want %d", first12, got, err, want)
		}
	}
	if full, err := EAN13Normalize("590123412345"); err != nil || full != "5901234123457" {
		t.Errorf("normalize: %s %v", full, err)
	}
	if _, err := EAN13Normalize("4006381333932"); err == nil || !strings.Contains(err.Error(), "expected 1") {
		t.Errorf("wrong check digit accepted: %v", err)
	}
	if _, err := EAN13Normalize("40063813339A"); err == nil {
		t.Error("letters accepted")
	}
	m, err := EAN13Modules("5901234123457")
	if err != nil {
		t.Fatal(err)
	}
	// first digit 5 → parity LGGLLG; left 9 0 1 2 3 4, right 1 2 3 4 5 7
	want := "101" +
		"0001011" + "0100111" + "0110011" + "0010011" + "0111101" + "0011101" +
		"01010" +
		"1100110" + "1101100" + "1000010" + "1011100" + "1001110" + "1000100" +
		"101"
	if m != want {
		t.Fatalf("EAN-13 modules\n got %s\nwant %s", m, want)
	}
	svg, err := EAN13SVG("590123412345", BarcodeOptions{})
	if err != nil || !strings.Contains(svg, "5901234123457") {
		t.Fatalf("svg: %v %s", err, svg)
	}
	out := mustRender(t, `{{barcode a type="auto"}}{{barcode b type="auto"}}`, map[string]any{"a": "5901234123457", "b": "CHK-BR"}, nil)
	if strings.Count(out, "<svg") != 2 {
		t.Fatalf("auto barcodes: %s", out)
	}
}
