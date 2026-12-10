package templates

import (
	"errors"
	"fmt"
	"strings"
)

// QR Code encoder (ISO/IEC 18004): byte mode, error correction level M, versions 1 to 10
// (up to 213 bytes). Text is stored as UTF-8.

// QRCode is an encoded symbol. Modules[y][x] is true for a dark module; there is no quiet zone.
type QRCode struct {
	Version int
	Size    int
	Mask    int
	Modules [][]bool
}

// qrVersion describes one version at level M.
type qrVersion struct {
	ecPerBlock int // error correction codewords per block
	blocks1    int // blocks in group 1
	data1      int // data codewords per block in group 1
	blocks2    int // blocks in group 2 (one more data codeword each)
	align      []int
}

var qrVersionsM = [11]qrVersion{
	{},
	{10, 1, 16, 0, nil},
	{16, 1, 28, 0, []int{6, 18}},
	{26, 1, 44, 0, []int{6, 22}},
	{18, 2, 32, 0, []int{6, 26}},
	{24, 2, 43, 0, []int{6, 30}},
	{16, 4, 27, 0, []int{6, 34}},
	{18, 4, 31, 0, []int{6, 22, 38}},
	{22, 2, 38, 2, []int{6, 24, 42}},
	{22, 3, 36, 2, []int{6, 26, 46}},
	{26, 4, 43, 1, []int{6, 28, 50}},
}

func (v qrVersion) dataCodewords() int { return v.blocks1*v.data1 + v.blocks2*(v.data1+1) }

// QRMaxBytes is the longest payload the encoder accepts.
const QRMaxBytes = 213

// qrCapacity is the number of payload bytes version ver holds at level M.
func qrCapacity(ver int) int {
	bits := qrVersionsM[ver].dataCodewords()*8 - 4 - qrCountBits(ver)
	return bits / 8
}

func qrCountBits(ver int) int {
	if ver >= 10 {
		return 16
	}
	return 8
}

// ---- Reed–Solomon over GF(256), polynomial x^8+x^4+x^3+x^2+1 ----

var gfExp [512]byte
var gfLog [256]byte

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		gfExp[i] = byte(x)
		gfLog[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		gfExp[i] = gfExp[i-255]
	}
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

// rsGenerator returns the generator polynomial of the given degree, highest power first, without
// the leading 1.
func rsGenerator(degree int) []byte {
	g := make([]byte, degree)
	g[degree-1] = 1
	root := byte(1)
	for i := 0; i < degree; i++ {
		for j := 0; j < degree; j++ {
			g[j] = gfMul(g[j], root)
			if j+1 < degree {
				g[j] ^= g[j+1]
			}
		}
		root = gfMul(root, 2)
	}
	return g
}

// rsRemainder returns the error correction codewords of data.
func rsRemainder(data []byte, degree int) []byte {
	gen := rsGenerator(degree)
	rem := make([]byte, degree)
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[degree-1] = 0
		for i := range rem {
			rem[i] ^= gfMul(gen[i], factor)
		}
	}
	return rem
}

// ---- encoding ----

// qrDataCodewords builds the data codewords: mode, length, payload, terminator and padding.
func qrDataCodewords(data []byte, ver int) []byte {
	total := qrVersionsM[ver].dataCodewords()
	bits := make([]bool, 0, total*8)
	put := func(v, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, v>>i&1 == 1)
		}
	}
	put(4, 4) // byte mode
	put(len(data), qrCountBits(ver))
	for _, b := range data {
		put(int(b), 8)
	}
	for i := 0; i < 4 && len(bits) < total*8; i++ { // terminator
		bits = append(bits, false)
	}
	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}
	out := make([]byte, 0, total)
	for i := 0; i < len(bits); i += 8 {
		var b byte
		for k := 0; k < 8; k++ {
			b <<= 1
			if bits[i+k] {
				b |= 1
			}
		}
		out = append(out, b)
	}
	for pad := byte(0xEC); len(out) < total; pad ^= 0xEC ^ 0x11 {
		out = append(out, pad)
	}
	return out
}

// qrInterleave splits the data codewords into blocks, adds error correction to each block and
// interleaves them into the final codeword sequence.
func qrInterleave(data []byte, ver int) []byte {
	v := qrVersionsM[ver]
	n := v.blocks1 + v.blocks2
	blocks := make([][]byte, n)
	ecs := make([][]byte, n)
	off := 0
	for i := 0; i < n; i++ {
		size := v.data1
		if i >= v.blocks1 {
			size++
		}
		blocks[i] = data[off : off+size]
		ecs[i] = rsRemainder(blocks[i], v.ecPerBlock)
		off += size
	}
	out := make([]byte, 0, len(data)+n*v.ecPerBlock)
	for i := 0; i <= v.data1; i++ {
		for _, b := range blocks {
			if i < len(b) {
				out = append(out, b[i])
			}
		}
	}
	for i := 0; i < v.ecPerBlock; i++ {
		for _, e := range ecs {
			out = append(out, e[i])
		}
	}
	return out
}

type qrGrid struct {
	size int
	mod  [][]bool
	fn   [][]bool // function modules: not masked, not used for data
}

func newQRGrid(ver int) *qrGrid {
	size := ver*4 + 17
	g := &qrGrid{size: size, mod: make([][]bool, size), fn: make([][]bool, size)}
	for i := range g.mod {
		g.mod[i] = make([]bool, size)
		g.fn[i] = make([]bool, size)
	}
	// timing patterns
	for i := 0; i < size; i++ {
		g.setFn(6, i, i%2 == 0)
		g.setFn(i, 6, i%2 == 0)
	}
	// finder patterns with separators
	g.finder(3, 3)
	g.finder(size-4, 3)
	g.finder(3, size-4)
	// alignment patterns
	al := qrVersionsM[ver].align
	for i, cy := range al {
		for j, cx := range al {
			if (i == 0 && j == 0) || (i == 0 && j == len(al)-1) || (i == len(al)-1 && j == 0) {
				continue // a finder pattern is there
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					g.setFn(cx+dx, cy+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	g.drawFormat(0) // reserves the format area; the real bits are drawn per mask
	g.drawVersion(ver)
	return g
}

func abs(a int) int {
	if a < 0 {
		return -a
	}
	return a
}

func (g *qrGrid) setFn(x, y int, dark bool) {
	g.mod[y][x] = dark
	g.fn[y][x] = true
}

func (g *qrGrid) finder(cx, cy int) {
	for dy := -4; dy <= 4; dy++ {
		for dx := -4; dx <= 4; dx++ {
			x, y := cx+dx, cy+dy
			if x < 0 || y < 0 || x >= g.size || y >= g.size {
				continue
			}
			d := max(abs(dx), abs(dy))
			g.setFn(x, y, d != 2 && d != 4)
		}
	}
}

// qrFormatBits returns the 15 format bits for level M and a mask: BCH(15,5) with generator 0x537,
// XOR 0x5412.
func qrFormatBits(mask int) int {
	data := 0<<3 | mask // level M is 00
	rem := data
	for i := 0; i < 10; i++ {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	return (data<<10 | rem) ^ 0x5412
}

// qrVersionBits returns the 18 version bits: BCH(18,6) with generator 0x1F25.
func qrVersionBits(ver int) int {
	rem := ver
	for i := 0; i < 12; i++ {
		rem = rem<<1 ^ (rem>>11)*0x1F25
	}
	return ver<<12 | rem
}

func (g *qrGrid) drawFormat(mask int) {
	bits := qrFormatBits(mask)
	bit := func(i int) bool { return bits>>i&1 == 1 }
	for i := 0; i <= 5; i++ {
		g.setFn(8, i, bit(i))
	}
	g.setFn(8, 7, bit(6))
	g.setFn(8, 8, bit(7))
	g.setFn(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		g.setFn(14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		g.setFn(g.size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		g.setFn(8, g.size-15+i, bit(i))
	}
	g.setFn(8, g.size-8, true) // the dark module
}

func (g *qrGrid) drawVersion(ver int) {
	if ver < 7 {
		return
	}
	bits := qrVersionBits(ver)
	for i := 0; i < 18; i++ {
		dark := bits>>i&1 == 1
		a, b := g.size-11+i%3, i/3
		g.setFn(a, b, dark)
		g.setFn(b, a, dark)
	}
}

// place writes the codewords in the zigzag order, skipping function modules.
func (g *qrGrid) place(cw []byte) {
	i := 0
	for right := g.size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < g.size; vert++ {
			for j := 0; j < 2; j++ {
				x := right - j
				y := vert
				if (right+1)&2 == 0 {
					y = g.size - 1 - vert
				}
				if g.fn[y][x] {
					continue
				}
				if i < len(cw)*8 {
					g.mod[y][x] = cw[i>>3]>>(7-i&7)&1 == 1
				}
				i++
			}
		}
	}
}

func qrMaskBit(mask, x, y int) bool {
	switch mask {
	case 0:
		return (x+y)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (x+y)%3 == 0
	case 4:
		return (x/3+y/2)%2 == 0
	case 5:
		return x*y%2+x*y%3 == 0
	case 6:
		return (x*y%2+x*y%3)%2 == 0
	}
	return ((x+y)%2+x*y%3)%2 == 0
}

func (g *qrGrid) applyMask(mask int) {
	for y := 0; y < g.size; y++ {
		for x := 0; x < g.size; x++ {
			if !g.fn[y][x] && qrMaskBit(mask, x, y) {
				g.mod[y][x] = !g.mod[y][x]
			}
		}
	}
}

// penalty scores a masked symbol by the four rules of the standard; lower is better.
func (g *qrGrid) penalty() int {
	n := g.size
	score := 0
	line := make([]bool, n)
	scoreLine := func() {
		// rule 1: runs of five or more
		run := 1
		for i := 1; i <= n; i++ {
			if i < n && line[i] == line[i-1] {
				run++
				continue
			}
			if run >= 5 {
				score += run - 2
			}
			run = 1
		}
		// rule 3: 1011101 with four light modules on either side
		for i := 0; i+11 <= n; i++ {
			if line[i] && !line[i+1] && line[i+2] && line[i+3] && line[i+4] && !line[i+5] && line[i+6] &&
				!line[i+7] && !line[i+8] && !line[i+9] && !line[i+10] {
				score += 40
			}
			if !line[i] && !line[i+1] && !line[i+2] && !line[i+3] && line[i+4] && !line[i+5] && line[i+6] &&
				line[i+7] && line[i+8] && !line[i+9] && line[i+10] {
				score += 40
			}
		}
	}
	dark := 0
	for y := 0; y < n; y++ {
		copy(line, g.mod[y])
		scoreLine()
		for x := 0; x < n; x++ {
			if g.mod[y][x] {
				dark++
			}
		}
	}
	for x := 0; x < n; x++ {
		for y := 0; y < n; y++ {
			line[y] = g.mod[y][x]
		}
		scoreLine()
	}
	// rule 2: 2×2 blocks of one colour
	for y := 0; y+1 < n; y++ {
		for x := 0; x+1 < n; x++ {
			c := g.mod[y][x]
			if c == g.mod[y][x+1] && c == g.mod[y+1][x] && c == g.mod[y+1][x+1] {
				score += 3
			}
		}
	}
	// rule 4: distance of the dark share from 50 %, in steps of 5 %
	total := n * n
	k := (abs(dark*20-total*10)+total-1)/total - 1
	if k > 0 {
		score += k * 10
	}
	return score
}

// EncodeQR encodes data in the smallest version that holds it and picks the best mask.
func EncodeQR(data []byte) (*QRCode, error) { return EncodeQRMask(data, -1) }

// EncodeQRMask is EncodeQR with a fixed mask pattern 0–7; -1 chooses the mask with the lowest penalty.
func EncodeQRMask(data []byte, mask int) (*QRCode, error) {
	if len(data) == 0 {
		return nil, errors.New("QR payload is empty")
	}
	if len(data) > QRMaxBytes {
		return nil, fmt.Errorf("QR payload is %d bytes; the limit is %d", len(data), QRMaxBytes)
	}
	if mask < -1 || mask > 7 {
		return nil, errors.New("QR mask must be 0 to 7")
	}
	ver := 1
	for qrCapacity(ver) < len(data) {
		ver++
	}
	cw := qrInterleave(qrDataCodewords(data, ver), ver)
	base := newQRGrid(ver)
	base.place(cw)
	best := mask
	if best < 0 {
		bestScore := -1
		for m := 0; m < 8; m++ {
			base.applyMask(m)
			base.drawFormat(m)
			if s := base.penalty(); bestScore < 0 || s < bestScore {
				best, bestScore = m, s
			}
			base.applyMask(m) // undo
		}
	}
	base.applyMask(best)
	base.drawFormat(best)
	return &QRCode{Version: ver, Size: base.size, Mask: best, Modules: base.mod}, nil
}

// SVG draws the symbol with a four-module quiet zone, scaled to size pixels square.
func (q *QRCode) SVG(size int) string {
	const quiet = 4
	n := q.Size + 2*quiet
	var path strings.Builder
	for y := 0; y < q.Size; y++ {
		for x := 0; x < q.Size; {
			if !q.Modules[y][x] {
				x++
				continue
			}
			x2 := x
			for x2 < q.Size && q.Modules[y][x2] {
				x2++
			}
			fmt.Fprintf(&path, "M%d %dh%dv1h-%dz", x+quiet, y+quiet, x2-x, x2-x)
			x = x2
		}
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" class="qr" width="%d" height="%d" viewBox="0 0 %d %d" shape-rendering="crispEdges" role="img" aria-label="QR code"><rect width="%d" height="%d" fill="#fff"/><path d="%s" fill="#000"/></svg>`,
		size, size, n, n, n, n, path.String())
}

// QRSVG encodes text and draws it as inline SVG, size pixels square.
func QRSVG(text string, size int) (string, error) {
	q, err := EncodeQR([]byte(text))
	if err != nil {
		return "", err
	}
	return q.SVG(size), nil
}
