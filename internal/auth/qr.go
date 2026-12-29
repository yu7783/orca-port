package auth

// QRコード(ISO/IEC 18004)の生成。バイトモード、誤り訂正M、型番1〜10だけを扱う。

import (
	"errors"
	"fmt"
	"strings"
)

var errQRTooLong = errors.New("auth: QRに入りきらない長さです")

// blocks は型番ごとの {ブロックあたりの訂正語数, 短いブロック数, そのデータ語数, 長いブロック数}。
// 長いブロックのデータ語数は1多い。
var qrBlocks = [11][4]int{
	{}, {10, 1, 16, 0}, {16, 1, 28, 0}, {26, 1, 44, 0}, {18, 2, 32, 0}, {24, 2, 43, 0},
	{16, 4, 27, 0}, {18, 4, 31, 0}, {22, 2, 38, 2}, {22, 3, 36, 2}, {26, 4, 43, 1},
}

var qrAlign = [11][]int{
	nil, nil, {6, 18}, {6, 22}, {6, 26}, {6, 30}, {6, 34},
	{6, 22, 38}, {6, 24, 42}, {6, 26, 46}, {6, 28, 50},
}

// gfMul は GF(256)、原始多項式 0x11D の積。
func gfMul(a, b byte) byte {
	var r int
	for i := 7; i >= 0; i-- {
		r = r<<1 ^ (r>>7)*0x11D
		r ^= int(b>>i&1) * int(a)
	}
	return byte(r)
}

// reedSolomon は data の訂正語を n 個返す。
func reedSolomon(data []byte, n int) []byte {
	// 生成多項式 (x-1)(x-2)...(x-2^(n-1)) の最高次を除く係数
	gen := make([]byte, n)
	gen[n-1] = 1
	root := byte(1)
	for range n {
		for j := range gen {
			gen[j] = gfMul(gen[j], root)
			if j+1 < n {
				gen[j] ^= gen[j+1]
			}
		}
		root = gfMul(root, 2)
	}
	rem := make([]byte, n)
	for _, d := range data {
		f := d ^ rem[0]
		copy(rem, rem[1:])
		rem[n-1] = 0
		for i := range rem {
			rem[i] ^= gfMul(gen[i], f)
		}
	}
	return rem
}

func qrCapacity(v int) int {
	b := qrBlocks[v]
	return b[1]*b[2] + b[3]*(b[2]+1)
}

// qrCodewords はデータを語に詰め、ブロックに分けて訂正語を付け、交互に並べる。
func qrCodewords(text []byte, v int) []byte {
	var bits []byte
	put := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, byte(val>>i&1))
		}
	}
	countBits := 8
	if v >= 10 {
		countBits = 16
	}
	put(4, 4)
	put(len(text), countBits)
	for _, c := range text {
		put(int(c), 8)
	}
	capacity := qrCapacity(v)
	put(0, min(4, capacity*8-len(bits)))
	for len(bits)%8 != 0 {
		bits = append(bits, 0)
	}
	data := make([]byte, len(bits)/8, capacity)
	for i, b := range bits {
		data[i/8] |= b << (7 - i%8)
	}
	for pad := byte(0xEC); len(data) < capacity; pad ^= 0xEC ^ 0x11 {
		data = append(data, pad)
	}

	b := qrBlocks[v]
	var blocks, ecs [][]byte
	for i := range b[1] + b[3] {
		n := b[2]
		if i >= b[1] {
			n++
		}
		blocks = append(blocks, data[:n])
		ecs = append(ecs, reedSolomon(data[:n], b[0]))
		data = data[n:]
	}
	var out []byte
	for _, set := range [][][]byte{blocks, ecs} {
		for i := 0; i <= max(b[0], b[2]+1); i++ {
			for _, blk := range set {
				if i < len(blk) {
					out = append(out, blk[i])
				}
			}
		}
	}
	return out
}

type qrMatrix struct {
	n     int
	dark  []bool
	fixed []bool // データやマスクの対象外
}

func (m *qrMatrix) set(x, y int, dark bool) {
	m.dark[y*m.n+x], m.fixed[y*m.n+x] = dark, true
}

// bchRemainder は poly(次数 deg)で割った余り。
func bchRemainder(v, poly, deg int) int {
	r := v
	for range deg {
		r = r<<1 ^ (r>>(deg-1))*poly
	}
	return r & (1<<deg - 1)
}

func (m *qrMatrix) format(mask int) {
	data := mask // 誤り訂正Mの識別子は00
	bits := (data<<10 | bchRemainder(data, 0x537, 10)) ^ 0x5412
	bit := func(i int) bool { return bits>>i&1 == 1 }
	for i := range 6 {
		m.set(8, i, bit(i))
	}
	m.set(8, 7, bit(6))
	m.set(8, 8, bit(7))
	m.set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		m.set(14-i, 8, bit(i))
	}
	for i := range 8 {
		m.set(m.n-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		m.set(8, m.n-15+i, bit(i))
	}
	m.set(8, m.n-8, true)
}

func newQRMatrix(v int) *qrMatrix {
	n := 17 + 4*v
	m := &qrMatrix{n: n, dark: make([]bool, n*n), fixed: make([]bool, n*n)}
	for i := range n {
		m.set(6, i, i%2 == 0)
		m.set(i, 6, i%2 == 0)
	}
	// 位置検出パターンと余白
	for _, c := range [][2]int{{3, 3}, {n - 4, 3}, {3, n - 4}} {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				x, y := c[0]+dx, c[1]+dy
				d := max(dx, -dx, dy, -dy)
				if x >= 0 && x < n && y >= 0 && y < n {
					m.set(x, y, d != 2 && d != 4)
				}
			}
		}
	}
	pos := qrAlign[v]
	for i, cx := range pos {
		for j, cy := range pos {
			last := len(pos) - 1
			if i == 0 && j == 0 || i == 0 && j == last || i == last && j == 0 {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					m.set(cx+dx, cy+dy, max(dx, -dx, dy, -dy) != 1)
				}
			}
		}
	}
	m.format(0) // 場所の確保。後で上書きする
	if v >= 7 {
		bits := v<<12 | bchRemainder(v, 0x1F25, 12)
		for i := range 18 {
			a, b := n-11+i%3, i/3
			m.set(a, b, bits>>i&1 == 1)
			m.set(b, a, bits>>i&1 == 1)
		}
	}
	return m
}

func (m *qrMatrix) place(data []byte) {
	i := 0
	for right := m.n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for k := range m.n {
			y := k
			if (right+1)&2 == 0 {
				y = m.n - 1 - k
			}
			for _, x := range [2]int{right, right - 1} {
				if p := y*m.n + x; !m.fixed[p] && i < len(data)*8 {
					m.dark[p] = data[i/8]>>(7-i%8)&1 == 1
					i++
				}
			}
		}
	}
}

func (m *qrMatrix) applyMask(mask int) {
	for y := range m.n {
		for x := range m.n {
			var inv bool
			switch mask {
			case 0:
				inv = (x+y)%2 == 0
			case 1:
				inv = y%2 == 0
			case 2:
				inv = x%3 == 0
			case 3:
				inv = (x+y)%3 == 0
			case 4:
				inv = (x/3+y/2)%2 == 0
			case 5:
				inv = x*y%2+x*y%3 == 0
			case 6:
				inv = (x*y%2+x*y%3)%2 == 0
			case 7:
				inv = ((x+y)%2+x*y%3)%2 == 0
			}
			if p := y*m.n + x; inv && !m.fixed[p] {
				m.dark[p] = !m.dark[p]
			}
		}
	}
}

// penalty は読みにくさの点数。小さいマスクを選ぶ。
func (m *qrMatrix) penalty() int {
	n, score, darks := m.n, 0, 0
	for _, vertical := range []bool{false, true} {
		for i := range n {
			var line strings.Builder
			line.WriteString("0000") // 外側の余白
			run, prev := 0, false
			for j := range n {
				x, y := j, i
				if vertical {
					x, y = i, j
				}
				d := m.dark[y*n+x]
				if j > 0 && d == prev {
					run++
				} else {
					run, prev = 1, d
				}
				if run == 5 {
					score += 3
				} else if run > 5 {
					score++
				}
				if d {
					line.WriteByte('1')
				} else {
					line.WriteByte('0')
				}
			}
			line.WriteString("0000")
			s := line.String()
			for k := 0; k+11 <= len(s); k++ {
				if w := s[k : k+11]; w == "10111010000" || w == "00001011101" {
					score += 40
				}
			}
		}
	}
	for y := range n {
		for x := range n {
			d := m.dark[y*n+x]
			if d {
				darks++
			}
			if x+1 < n && y+1 < n && d == m.dark[y*n+x+1] && d == m.dark[(y+1)*n+x] && d == m.dark[(y+1)*n+x+1] {
				score += 3
			}
		}
	}
	diff := darks*20 - n*n*10
	return score + max(diff, -diff)/(n*n)*10
}

func qrBuild(text []byte, v, mask int) *qrMatrix {
	m := newQRMatrix(v)
	m.place(qrCodewords(text, v))
	m.applyMask(mask)
	m.format(mask)
	return m
}

func qrEncode(text []byte) (*qrMatrix, error) {
	for v := 1; v <= 10; v++ {
		header := 2
		if v >= 10 {
			header = 3
		}
		if len(text)+header > qrCapacity(v) {
			continue
		}
		var best *qrMatrix
		bestScore := 0
		for mask := range 8 {
			m := qrBuild(text, v, mask)
			if s := m.penalty(); best == nil || s < bestScore {
				best, bestScore = m, s
			}
		}
		return best, nil
	}
	return nil, errQRTooLong
}

// QRSVG は text(213バイトまで)のQRコードを SVG で返す。白地と4モジュールの余白を含む。
func QRSVG(text string) (string, error) {
	m, err := qrEncode([]byte(text))
	if err != nil {
		return "", err
	}
	var path strings.Builder
	for y := range m.n {
		for x := range m.n {
			if m.dark[y*m.n+x] {
				fmt.Fprintf(&path, "M%d %dh1v1h-1z", x+4, y+4)
			}
		}
	}
	size := m.n + 8
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges">`+
		`<path fill="#fff" d="M0 0h%dv%dH0z"/><path fill="#000" d="%s"/></svg>`, size, size, size, size, path.String()), nil
}
