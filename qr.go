package main

import (
	"errors"
	"fmt"
	"strings"
)

// QR codes for the addresses of the printer's page, so that nobody has to type them into a phone.
// Bytes only, correction level M, up to version 10: 213 letters.

type qrCode struct {
	size  int
	black []bool // row by row
	fixed []bool // not for data: the marks and the format
}

// per version from 1: bytes of correction in each block, then blocks and data bytes of the two groups
var qrBlocks = [][5]int{
	{10, 1, 16, 0, 0}, {16, 1, 28, 0, 0}, {26, 1, 44, 0, 0}, {18, 2, 32, 0, 0}, {24, 2, 43, 0, 0},
	{16, 4, 27, 0, 0}, {18, 4, 31, 0, 0}, {22, 2, 38, 2, 39}, {22, 3, 36, 2, 37}, {26, 4, 43, 1, 44},
}

var qrAlign = [][]int{nil, {6, 18}, {6, 22}, {6, 26}, {6, 30}, {6, 34}, {6, 22, 38}, {6, 24, 42}, {6, 26, 46}, {6, 28, 50}}

var qrExp, qrLog = func() (exp [512]byte, lg [256]int) {
	x := 1
	for i := 0; i < 255; i++ {
		exp[i], exp[i+255] = byte(x), byte(x)
		lg[x] = i
		if x <<= 1; x > 255 {
			x ^= 0x11d
		}
	}
	return exp, lg
}()

func qrMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return qrExp[qrLog[a]+qrLog[b]]
}

// qrCorrection is the rest of a division, the bytes that repair a damaged code.
func qrCorrection(data []byte, n int) []byte {
	gen := []byte{1}
	for i := 0; i < n; i++ {
		next := make([]byte, len(gen)+1)
		for j, g := range gen {
			next[j] ^= g
			next[j+1] ^= qrMul(g, qrExp[i])
		}
		gen = next
	}
	rest := append(append([]byte(nil), data...), make([]byte, n)...)
	for i := range data {
		if f := rest[i]; f != 0 {
			for j, g := range gen {
				rest[i+j] ^= qrMul(g, f)
			}
		}
	}
	return rest[len(data):]
}

func makeQR(text string) (*qrCode, error) {
	version, room := 0, 0
	for v, b := range qrBlocks {
		room = b[1]*b[2] + b[3]*b[4]
		head := 12 // bits: the kind and the length
		if v+1 >= 10 {
			head = 20
		}
		if head+8*len(text) <= 8*room {
			version = v + 1
			break
		}
	}
	if version == 0 {
		return nil, errors.New("this text is too long for a QR code")
	}
	var bits []bool
	put := func(v, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, v>>i&1 == 1)
		}
	}
	put(4, 4)
	if version >= 10 {
		put(len(text), 16)
	} else {
		put(len(text), 8)
	}
	for i := 0; i < len(text); i++ {
		put(int(text[i]), 8)
	}
	put(0, min(4, 8*room-len(bits)))
	put(0, (8-len(bits)%8)%8)
	for pad := 0; len(bits) < 8*room; pad++ {
		put([]int{0xec, 0x11}[pad%2], 8)
	}
	data := make([]byte, room)
	for i, on := range bits {
		if on {
			data[i/8] |= 0x80 >> (i % 8)
		}
	}

	b := qrBlocks[version-1]
	var blocks, fixes [][]byte
	for g := 0; g < 2; g++ {
		for i := 0; i < b[1+2*g]; i++ {
			n := b[2+2*g]
			blocks, fixes = append(blocks, data[:n]), append(fixes, qrCorrection(data[:n], b[0]))
			data = data[n:]
		}
	}
	var stream []byte
	for i := 0; i < max(b[2], b[4]); i++ {
		for _, bl := range blocks {
			if i < len(bl) {
				stream = append(stream, bl[i])
			}
		}
	}
	for i := 0; i < b[0]; i++ {
		for _, f := range fixes {
			stream = append(stream, f[i])
		}
	}

	size := 17 + 4*version
	base := &qrCode{size: size, black: make([]bool, size*size), fixed: make([]bool, size*size)}
	base.marks(version)
	base.fill(stream)
	var best *qrCode
	least := 0
	for mask := 0; mask < 8; mask++ {
		c := &qrCode{size: size, black: append([]bool(nil), base.black...), fixed: base.fixed}
		c.mask(mask)
		c.format(mask)
		if p := c.penalty(); best == nil || p < least {
			best, least = c, p
		}
	}
	return best, nil
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func (q *qrCode) at(x, y int) bool { return q.black[y*q.size+x] }

func (q *qrCode) set(x, y int, on bool) {
	if x < 0 || y < 0 || x >= q.size || y >= q.size {
		return
	}
	q.black[y*q.size+x], q.fixed[y*q.size+x] = on, true
}

func (q *qrCode) marks(version int) {
	n := q.size
	for i := 0; i < n; i++ {
		q.set(6, i, i%2 == 0)
		q.set(i, 6, i%2 == 0)
	}
	for _, c := range [][2]int{{3, 3}, {n - 4, 3}, {3, n - 4}} {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				ring := max(absInt(dx), absInt(dy))
				q.set(c[0]+dx, c[1]+dy, ring != 2 && ring != 4)
			}
		}
	}
	places := qrAlign[version-1]
	for i, y := range places {
		for j, x := range places {
			last := len(places) - 1
			if i == 0 && j == 0 || i == 0 && j == last || i == last && j == 0 {
				continue // the corners are taken
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					q.set(x+dx, y+dy, max(absInt(dx), absInt(dy)) != 1)
				}
			}
		}
	}
	q.format(0) // keeps the room free
	if version >= 7 {
		rest := version
		for i := 0; i < 12; i++ {
			rest = rest<<1 ^ (rest>>11)*0x1f25
		}
		word := version<<12 | rest
		for i := 0; i < 18; i++ {
			on := word>>i&1 == 1
			q.set(n-11+i%3, i/3, on)
			q.set(i/3, n-11+i%3, on)
		}
	}
}

func (q *qrCode) format(mask int) {
	data := 0<<3 | mask // level M
	rest := data
	for i := 0; i < 10; i++ {
		rest = rest<<1 ^ (rest>>9)*0x537
	}
	word := (data<<10 | rest) ^ 0x5412
	bit := func(i int) bool { return word>>i&1 == 1 }
	n := q.size
	for i := 0; i <= 5; i++ {
		q.set(8, i, bit(i))
	}
	q.set(8, 7, bit(6))
	q.set(8, 8, bit(7))
	q.set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		q.set(14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		q.set(n-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		q.set(8, n-15+i, bit(i))
	}
	q.set(8, n-8, true)
}

// fill lays the bits in pairs of columns, up and down, from the right.
func (q *qrCode) fill(stream []byte) {
	i := 0
	for right := q.size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for v := 0; v < q.size; v++ {
			for j := 0; j < 2; j++ {
				x, y := right-j, v
				if (right+1)&2 == 0 {
					y = q.size - 1 - v
				}
				if !q.fixed[y*q.size+x] && i < 8*len(stream) {
					q.black[y*q.size+x] = stream[i/8]>>(7-i%8)&1 == 1
					i++
				}
			}
		}
	}
}

func (q *qrCode) mask(m int) {
	for y := 0; y < q.size; y++ {
		for x := 0; x < q.size; x++ {
			var flip bool
			switch m {
			case 0:
				flip = (x+y)%2 == 0
			case 1:
				flip = y%2 == 0
			case 2:
				flip = x%3 == 0
			case 3:
				flip = (x+y)%3 == 0
			case 4:
				flip = (x/3+y/2)%2 == 0
			case 5:
				flip = x*y%2+x*y%3 == 0
			case 6:
				flip = (x*y%2+x*y%3)%2 == 0
			case 7:
				flip = ((x+y)%2+x*y%3)%2 == 0
			}
			if i := y*q.size + x; flip && !q.fixed[i] {
				q.black[i] = !q.black[i]
			}
		}
	}
}

// penalty is how hard a code is to read: long runs, blocks, and what looks like one of the corners.
func (q *qrCode) penalty() int {
	p, dark := 0, 0
	line := func(at func(int) bool) {
		run := 0
		for i := 0; i < q.size; i++ {
			if i > 0 && at(i) == at(i-1) {
				run++
			} else {
				run = 1
			}
			if run == 5 {
				p += 3
			} else if run > 5 {
				p++
			}
			if i+7 <= q.size && at(i) && !at(i+1) && at(i+2) && at(i+3) && at(i+4) && !at(i+5) && at(i+6) {
				quiet := func(from int) bool {
					for k := from; k < from+4; k++ {
						if k >= 0 && k < q.size && at(k) {
							return false
						}
					}
					return true
				}
				if quiet(i-4) || quiet(i+7) {
					p += 40
				}
			}
		}
	}
	for y := 0; y < q.size; y++ {
		line(func(i int) bool { return q.at(i, y) })
		line(func(i int) bool { return q.at(y, i) })
		for x := 0; x < q.size; x++ {
			if q.at(x, y) {
				dark++
			}
			if x > 0 && y > 0 && q.at(x, y) == q.at(x-1, y) && q.at(x, y) == q.at(x, y-1) && q.at(x, y) == q.at(x-1, y-1) {
				p += 3
			}
		}
	}
	share := dark * 100 / (q.size * q.size)
	return p + absInt(share-50)/5*10
}

func (q *qrCode) svg() string {
	var b strings.Builder
	n := q.size + 8
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges"><path fill="#fff" d="M0 0h%dv%dH0z"/><path d="`, n, n, n, n)
	for y := 0; y < q.size; y++ {
		for x := 0; x < q.size; x++ {
			if q.at(x, y) {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x+4, y+4)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return b.String()
}
