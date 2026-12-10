package templates

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestESCPOSGoldenBytes(t *testing.T) {
	got := NewESCPOS(Chars58mm).Init().CodePage(CP437).
		Align(AlignCenter).Bold(true).Line("ABC").Bold(false).
		Size(true, true).Line("X").Size(false, false).
		Align(AlignLeft).LeftRight("Total", "1,250.00").
		Feed(2).Cut(false).DrawerKick(0).Bytes()

	var want []byte
	add := func(b ...byte) { want = append(want, b...) }
	add(0x1B, 0x40)       // ESC @ init
	add(0x1B, 0x74, 0x00) // ESC t 0: CP437
	add(0x1B, 0x61, 0x01) // ESC a 1: centre
	add(0x1B, 0x45, 0x01) // ESC E 1: bold on
	add('A', 'B', 'C', 0x0A)
	add(0x1B, 0x45, 0x00) // bold off
	add(0x1D, 0x21, 0x11) // GS ! 0x11: double width and height
	add('X', 0x0A)
	add(0x1D, 0x21, 0x00)
	add(0x1B, 0x61, 0x00) // left
	add([]byte("Total" + strings.Repeat(" ", 32-5-8) + "1,250.00")...)
	add(0x0A)
	add(0x1B, 0x64, 0x02)             // ESC d 2: feed
	add(0x1D, 0x56, 0x42, 0x00)       // GS V 66 0: full cut
	add(0x1B, 0x70, 0x00, 0x19, 0xFA) // ESC p 0 25 250: drawer kick pin 2
	if !bytes.Equal(got, want) {
		t.Fatalf("bytes\n got % X\nwant % X", got, want)
	}
}

func TestESCPOSWidthsAndColumns(t *testing.T) {
	e := NewESCPOS(Chars80mm)
	if e.Width() != 48 {
		t.Fatal(e.Width())
	}
	e.Size(true, false)
	if e.Width() != 24 {
		t.Fatalf("double width line holds %d characters", e.Width())
	}
	lines := LayoutColumns(32,
		Column{Text: "Basmati rice premium quality 5 kg bag"},
		Column{Text: "3,600.00", Width: 10, Align: AlignRight})
	want := []string{
		"Basmati rice premium    3,600.00",
		"quality 5 kg bag                ",
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("got %q", lines)
	}
	for _, l := range lines {
		if len([]rune(l)) != 32 {
			t.Fatalf("line %q is not 32 characters", l)
		}
	}
	lines = LayoutColumns(48, Column{Text: "2 x 560.00", Width: 20}, Column{Text: "Qty", Width: 0, Align: AlignCenter}, Column{Text: "1,680.00", Width: 12, Align: AlignRight})
	if len(lines) != 1 || len([]rune(lines[0])) != 48 || !strings.HasSuffix(lines[0], "    1,680.00") {
		t.Fatalf("three columns: %q", lines)
	}
	// a word longer than its cell is cut
	if got := wrapText("ABCDEFGHIJ KL", 4); !reflect.DeepEqual(got, []string{"ABCD", "EFGH", "IJ", "KL"}) {
		t.Fatalf("wrap: %q", got)
	}
}

func TestCodePages(t *testing.T) {
	if got := CP437.Encode("é£€a"); !bytes.Equal(got, []byte{0x82, 0x9C, '?', 'a'}) {
		t.Fatalf("cp437: % X", got)
	}
	if got := CP1252.Encode("é€’ü"); !bytes.Equal(got, []byte{0xE9, 0x80, 0x92, 0xFC}) {
		t.Fatalf("cp1252: % X", got)
	}
	if got := UTF8.Encode("é"); !bytes.Equal(got, []byte("é")) {
		t.Fatalf("utf8: % X", got)
	}
	if len([]rune(cp437High)) != 128 || len(cp1252Runes()) != 128 {
		t.Fatalf("code page tables: %d %d", len([]rune(cp437High)), len(cp1252Runes()))
	}
	got := NewESCPOS(32).CodePage(CP1252).Bytes()
	if !bytes.Equal(got, []byte{0x1B, 0x74, 16}) {
		t.Fatalf("ESC t: % X", got)
	}
	if got := NewESCPOS(32).CodePage(UTF8).Bytes(); len(got) != 0 {
		t.Fatalf("utf8 sends no ESC t: % X", got)
	}
}

func TestESCPOSBarcodeAndQR(t *testing.T) {
	got := NewESCPOS(48).Barcode("INV-1").Bytes()
	want := []byte{0x1D, 0x68, 64, 0x1D, 0x77, 2, 0x1D, 0x48, 2, 0x1D, 0x6B, 73, 7, '{', 'B', 'I', 'N', 'V', '-', '1'}
	if !bytes.Equal(got, want) {
		t.Fatalf("barcode\n got % X\nwant % X", got, want)
	}
	got = NewESCPOS(48).QR("ab", 4).Bytes()
	want = []byte{
		0x1D, 0x28, 0x6B, 4, 0, 0x31, 0x41, 50, 0,
		0x1D, 0x28, 0x6B, 3, 0, 0x31, 0x43, 4,
		0x1D, 0x28, 0x6B, 3, 0, 0x31, 0x45, 49,
		0x1D, 0x28, 0x6B, 5, 0, 0x31, 0x50, 0x30, 'a', 'b',
		0x1D, 0x28, 0x6B, 3, 0, 0x31, 0x51, 0x30,
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("qr\n got % X\nwant % X", got, want)
	}
}

func TestReceiptESCPOS(t *testing.T) {
	doc := sampleDocument(DocPOSReceipt, "en")
	job := ReceiptESCPOS(doc, ESCPOSOptions{Width: Chars58mm, OpenDrawer: true, Copies: 2})
	if !bytes.HasPrefix(job, []byte{0x1B, 0x40, 0x1B, 0x74, 0x00, 0x1B, 0x70, 0x00, 0x19, 0xFA}) {
		t.Fatalf("start: % X", job[:12])
	}
	if n := bytes.Count(job, []byte{0x1D, 0x56, 0x42, 0x00}); n != 2 {
		t.Fatalf("%d cuts, want 2 (two copies)", n)
	}
	if n := bytes.Count(job, []byte{0x1B, 0x70}); n != 1 {
		t.Fatalf("drawer opened %d times", n)
	}
	text := string(job)
	for _, s := range []string{"Demo Traders", "TOTAL", "9,710.00", "Basmati Rice 5 kg", "Cash", "FBR-193847562019", "POS-2027-000123"} {
		if !strings.Contains(text, s) {
			t.Errorf("receipt is missing %q", s)
		}
	}
	// every printed text line fits the 32-character paper
	for _, l := range strings.Split(text, "\n") {
		if i := strings.LastIndexByte(l, 0x1B); i >= 0 {
			continue // control sequences mixed in
		}
		if len([]rune(l)) > 32 && !strings.ContainsAny(l, "\x1d") {
			t.Errorf("line longer than 32: %q", l)
		}
	}
}
