package templates

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The thonky.com QR tutorial example: "HELLO WORLD" as version 1-M data codewords and the ten error
// correction codewords the standard gives for them.
func TestReedSolomonKnownVector(t *testing.T) {
	data := []byte{32, 91, 11, 120, 209, 114, 220, 77, 67, 64, 236, 17, 236, 17, 236, 17}
	want := []byte{196, 35, 39, 119, 235, 215, 231, 226, 93, 23}
	if got := rsRemainder(data, 10); !bytes.Equal(got, want) {
		t.Fatalf("EC codewords %v, want %v", got, want)
	}
}

// Format strings for level M from ISO/IEC 18004 Annex C, mask 0 to 7, and version strings 7–10.
func TestFormatAndVersionBits(t *testing.T) {
	format := []string{"101010000010010", "101000100100101", "101111001111100", "101101101001011",
		"100010111111001", "100000011001110", "100111110010111", "100101010100000"}
	for mask, want := range format {
		if got := fmt.Sprintf("%015b", qrFormatBits(mask)); got != want {
			t.Errorf("format M/%d: %s want %s", mask, got, want)
		}
	}
	version := map[int]string{7: "000111110010010100", 8: "001000010110111100", 9: "001001101010011001", 10: "001010010011010011"}
	for v, want := range version {
		if got := fmt.Sprintf("%018b", qrVersionBits(v)); got != want {
			t.Errorf("version %d: %s want %s", v, got, want)
		}
	}
}

func TestQRCapacity(t *testing.T) {
	want := []int{0, 14, 26, 42, 62, 84, 106, 122, 152, 180, 213} // byte mode, level M
	for v := 1; v <= 10; v++ {
		if got := qrCapacity(v); got != want[v] {
			t.Errorf("version %d holds %d bytes, want %d", v, got, want[v])
		}
	}
	for n, v := range map[int]int{1: 1, 14: 1, 15: 2, 106: 6, 107: 7, 213: 10} {
		q, err := EncodeQR(bytes.Repeat([]byte("a"), n))
		if err != nil || q.Version != v || q.Size != 17+4*v {
			t.Errorf("%d bytes: version %v, %v; want %d", n, q, err, v)
		}
	}
	if _, err := EncodeQR(bytes.Repeat([]byte("a"), 214)); err == nil {
		t.Error("214 bytes accepted")
	}
}

// decodeQR reads a symbol back the way a scanner does, independently of the encoder's drawing
// code: it checks the finder and timing patterns, reads both format copies, removes the mask,
// collects the codewords in zigzag order, de-interleaves the blocks, checks every block's
// Reed–Solomon syndromes are zero and parses the byte-mode segment.
func decodeQR(t *testing.T, q *QRCode) []byte {
	t.Helper()
	n := q.Size
	ver := (n - 17) / 4
	m := q.Modules
	// finder patterns
	for _, c := range [][2]int{{3, 3}, {n - 4, 3}, {3, n - 4}} {
		for dy := -3; dy <= 3; dy++ {
			for dx := -3; dx <= 3; dx++ {
				d := max(abs(dx), abs(dy))
				if m[c[1]+dy][c[0]+dx] != (d != 2) {
					t.Fatalf("finder pattern at %v is wrong", c)
				}
			}
		}
	}
	// timing patterns
	for i := 8; i < n-8; i++ {
		if m[6][i] != (i%2 == 0) || m[i][6] != (i%2 == 0) {
			t.Fatalf("timing pattern is wrong at %d", i)
		}
	}
	if !m[n-8][8] {
		t.Fatal("dark module missing")
	}
	// format information, copy 1 (around the top-left finder) and copy 2
	bit := func(x, y int) int {
		if m[y][x] {
			return 1
		}
		return 0
	}
	var f1, f2 int
	pos1 := [][2]int{{8, 0}, {8, 1}, {8, 2}, {8, 3}, {8, 4}, {8, 5}, {8, 7}, {8, 8}, {7, 8}, {5, 8}, {4, 8}, {3, 8}, {2, 8}, {1, 8}, {0, 8}}
	for i, p := range pos1 {
		f1 |= bit(p[0], p[1]) << i
	}
	for i := 0; i < 8; i++ {
		f2 |= bit(n-1-i, 8) << i
	}
	for i := 8; i < 15; i++ {
		f2 |= bit(8, n-15+i) << i
	}
	if f1 != f2 {
		t.Fatalf("format copies differ: %015b %015b", f1, f2)
	}
	mask := -1
	for k := 0; k < 8; k++ {
		if qrFormatBits(k) == f1 {
			mask = k
		}
	}
	if mask != q.Mask {
		t.Fatalf("format says mask %d, encoder chose %d", mask, q.Mask)
	}
	// function modules: finders+separators+format, timing, alignment, version
	fn := make([][]bool, n)
	for i := range fn {
		fn[i] = make([]bool, n)
	}
	mark := func(x0, y0, w, h int) {
		for y := y0; y < y0+h; y++ {
			for x := x0; x < x0+w; x++ {
				if x >= 0 && y >= 0 && x < n && y < n {
					fn[y][x] = true
				}
			}
		}
	}
	mark(0, 0, 9, 9)
	mark(n-8, 0, 8, 9)
	mark(0, n-8, 9, 8)
	mark(6, 0, 1, n)
	mark(0, 6, n, 1)
	al := qrVersionsM[ver].align
	for i, cy := range al {
		for j, cx := range al {
			if (i == 0 && j == 0) || (i == 0 && j == len(al)-1) || (i == len(al)-1 && j == 0) {
				continue
			}
			mark(cx-2, cy-2, 5, 5)
		}
	}
	if ver >= 7 {
		mark(n-11, 0, 3, 6)
		mark(0, n-11, 6, 3)
	}
	// read codewords
	var bits []bool
	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		up := (right+1)&2 == 0
		for v := 0; v < n; v++ {
			y := v
			if up {
				y = n - 1 - v
			}
			for j := 0; j < 2; j++ {
				x := right - j
				if fn[y][x] {
					continue
				}
				bits = append(bits, m[y][x] != qrMaskBit(mask, x, y))
			}
		}
	}
	vi := qrVersionsM[ver]
	total := vi.dataCodewords() + (vi.blocks1+vi.blocks2)*vi.ecPerBlock
	cw := make([]byte, total)
	for i := range cw {
		for k := 0; k < 8; k++ {
			cw[i] <<= 1
			if bits[i*8+k] {
				cw[i] |= 1
			}
		}
	}
	// de-interleave
	nb := vi.blocks1 + vi.blocks2
	blocks := make([][]byte, nb)
	idx := 0
	for i := 0; i <= vi.data1; i++ {
		for b := 0; b < nb; b++ {
			size := vi.data1
			if b >= vi.blocks1 {
				size++
			}
			if i < size {
				blocks[b] = append(blocks[b], cw[idx])
				idx++
			}
		}
	}
	for i := 0; i < vi.ecPerBlock; i++ {
		for b := 0; b < nb; b++ {
			blocks[b] = append(blocks[b], cw[idx])
			idx++
		}
	}
	var data []byte
	for b, blk := range blocks {
		// syndromes: the codeword polynomial must vanish at α^0 … α^(ec-1)
		for i := 0; i < vi.ecPerBlock; i++ {
			var s byte
			for _, c := range blk {
				s = gfMul(s, gfExp[i]) ^ c
			}
			if s != 0 {
				t.Fatalf("block %d: syndrome %d is %d", b, i, s)
			}
		}
		data = append(data, blk[:len(blk)-vi.ecPerBlock]...)
	}
	// byte mode segment
	rd := 0
	read := func(k int) int {
		v := 0
		for i := 0; i < k; i++ {
			v <<= 1
			if data[(rd+i)/8]>>(7-(rd+i)%8)&1 == 1 {
				v |= 1
			}
		}
		rd += k
		return v
	}
	if mode := read(4); mode != 4 {
		t.Fatalf("mode %d, want byte mode", mode)
	}
	count := read(qrCountBits(ver))
	out := make([]byte, count)
	for i := range out {
		out[i] = byte(read(8))
	}
	return out
}

func TestQRRoundTrip(t *testing.T) {
	inputs := []string{
		"A", "HELLO WORLD", "https://e.fbr.gov.pk/verify?inv=FBR-193847562019",
		"شکریہ — ثمن ١٢٣", strings.Repeat("0123456789", 12), strings.Repeat("x", 213),
	}
	for _, in := range inputs {
		for mask := -1; mask < 8; mask++ {
			q, err := EncodeQRMask([]byte(in), mask)
			if err != nil {
				t.Fatal(err)
			}
			if got := decodeQR(t, q); string(got) != in {
				t.Fatalf("mask %d: decoded %q, want %q", mask, got, in)
			}
		}
	}
}

func TestQRMaskChoiceAndSVG(t *testing.T) {
	q, err := EncodeQR([]byte("ERP"))
	if err != nil {
		t.Fatal(err)
	}
	best := -1
	bestScore := 0
	for m := 0; m < 8; m++ {
		qq, _ := EncodeQRMask([]byte("ERP"), m)
		g := &qrGrid{size: qq.Size, mod: qq.Modules}
		if s := g.penalty(); best < 0 || s < bestScore {
			best, bestScore = m, s
		}
	}
	if q.Mask != best {
		t.Fatalf("encoder chose mask %d, lowest penalty is mask %d", q.Mask, best)
	}
	again, _ := EncodeQR([]byte("ERP"))
	if !reflect.DeepEqual(q.Modules, again.Modules) {
		t.Fatal("encoding is not deterministic")
	}
	svg := q.SVG(100)
	if !strings.HasPrefix(svg, `<svg xmlns="http://www.w3.org/2000/svg" class="qr" width="100" height="100" viewBox="0 0 29 29"`) {
		t.Fatalf("svg: %s", svg[:120])
	}
}
