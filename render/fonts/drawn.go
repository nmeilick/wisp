package fonts

import "math"

// Drawn glyphs come from geometry rather than from a font: box drawing, block elements, braille, Powerline separators,
// and sextants. Every position comes from the box size alone, so strokes and blocks join across cells.
//
// The float arithmetic converts every product explicitly, which keeps compilers from fusing multiply-adds on some
// architectures: drawn glyphs come out the same, pixel for pixel, everywhere.

// drawnCovers reports whether cp is drawn.
func drawnCovers(cp rune) bool {
	switch {
	case cp >= 0x2500 && cp <= 0x259F, cp >= 0x2800 && cp <= 0x28FF, cp >= 0xE0B0 && cp <= 0xE0BF,
		cp >= 0x1FB00 && cp <= 0x1FB3B:
		return true
	}
	return false
}

// drawGlyph draws cp into out: coverage, w * h bytes, row-major, which the caller zeroed; 255 is fully covered.
func drawGlyph(cp rune, w, h int, out []byte) bool {
	if !drawnCovers(cp) {
		return false
	}
	c := drawCanvas{w: w, h: h, t: max(1, h/18), out: out}
	switch {
	case cp >= 0x2504 && cp <= 0x250B, cp >= 0x254C && cp <= 0x254F:
		c.dashes(cp)
	case cp >= 0x256D && cp <= 0x2570:
		c.arc(cp)
	case cp >= 0x2571 && cp <= 0x2573:
		c.diagonal(cp)
	case cp >= 0x2500 && cp <= 0x257F:
		c.box(boxArms(cp))
	case cp >= 0x2580 && cp <= 0x259F:
		c.block(cp)
	case cp >= 0x2800 && cp <= 0x28FF:
		c.braille(byte(cp))
	case cp >= 0xE0B0 && cp <= 0xE0BF:
		c.powerline(cp)
	default:
		v := int(cp-0x1FB00) + 1
		if v >= 21 {
			v++
		}
		if v >= 42 {
			v++
		}
		c.mosaic(v, 3)
	}
	return true
}

type weight uint8

const (
	wNone weight = iota
	wLight
	wHeavy
	wDouble
)

// armTable lists the arms up, right, down, left of each box drawing character made of arms: a start code point, then
// one entry per code point from it.
const armTable = `2500 0l0l 0h0h l0l0 h0h0
250C 0ll0 0hl0 0lh0 0hh0 00ll 00lh 00hl 00hh ll00 lh00 hl00 hh00 l00l l00h h00l h00h
251C lll0 lhl0 hll0 llh0 hlh0 hhl0 lhh0 hhh0 l0ll l0lh h0ll l0hl h0hl h0lh l0hh h0hh
252C 0lll 0llh 0hll 0hlh 0lhl 0lhh 0hhl 0hhh ll0l ll0h lh0l lh0h hl0l hl0h hh0l hh0h
253C llll lllh lhll lhlh hlll llhl hlhl hllh hhll llhh lhhl hhlh lhhh hlhh hhhl hhhh
2550 0d0d d0d0 0dl0 0ld0 0dd0 00ld 00dl 00dd ld00 dl00 dd00 l00d d00l d00d ldl0 dld0
2560 ddd0 l0ld d0dl d0dd 0dld 0ldl 0ddd ld0d dl0l dd0d ldld dldl dddd
2574 000l l000 0l00 00l0 000h h000 0h00 00h0 0h0l l0h0 0l0h h0l0`

// boxArms returns the arms of a box drawing character from armTable.
func boxArms(cp rune) [4]weight {
	var arms [4]weight
	line := armTable
	for line != "" {
		var cur string
		if i := indexByte(line, '\n'); i >= 0 {
			cur, line = line[:i], line[i+1:]
		} else {
			cur, line = line, ""
		}
		start := rune(0)
		for _, c := range cur[:4] {
			start = start<<4 | rune(hexValue(byte(c)))
		}
		k := int(cp - start)
		n := (len(cur) - 4) / 5
		if k < 0 || k >= n {
			continue
		}
		code := cur[5+5*k : 9+5*k]
		for i := range 4 {
			switch code[i] {
			case 'l':
				arms[i] = wLight
			case 'h':
				arms[i] = wHeavy
			case 'd':
				arms[i] = wDouble
			}
		}
		return arms
	}
	return arms
}

func indexByte(s string, c byte) int {
	for i := range len(s) {
		if s[i] == c {
			return i
		}
	}
	return -1
}

type span struct{ lo, hi int }

// part returns n * k / d, rounded half up, so fractions of a cell tile.
func part(n, k, d int) int { return floorDiv(2*n*k+d, 2*d) }

func floorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

type drawCanvas struct {
	w, h, t int
	out     []byte
}

func (c drawCanvas) size() (float32, float32) { return float32(c.w), float32(c.h) }

func (c drawCanvas) radius() float32 { return float32(c.t) / 2 }

func (c drawCanvas) rect(x0, y0, x1, y1 int) {
	xa, xb := clampInt(x0, 0, c.w), clampInt(x1, 0, c.w)
	ya, yb := clampInt(y0, 0, c.h), clampInt(y1, 0, c.h)
	if xa >= xb || ya >= yb {
		return
	}
	for y := ya; y < yb; y++ {
		row := c.out[y*c.w+xa : y*c.w+xb]
		for i := range row {
			row[i] = 255
		}
	}
}

func clampInt(v, lo, hi int) int { return min(max(v, lo), hi) }

// shape is an area to shade by 4x4 supersampling.
type shape interface{ in(x, y float32) bool }

func (c drawCanvas) shade(s shape) {
	for y := range c.h {
		for x := range c.w {
			n := 0
			for j := range 4 {
				for i := range 4 {
					px := float32(x) + (float32(i)+0.5)/4
					py := float32(y) + (float32(j)+0.5)/4
					if s.in(px, py) {
						n++
					}
				}
			}
			p := &c.out[y*c.w+x]
			*p = max(*p, byte((n*255+8)/16))
		}
	}
}

// bands returns the strokes of a line of weight wt across an axis of length n; both are the same unless double.
func (c drawCanvas) bands(wt weight, n int) [2]span {
	k := 1
	switch wt {
	case wHeavy:
		k = 2
	case wDouble:
		k = 3
	}
	lo := floorDiv(n-k*c.t, 2)
	if wt == wDouble {
		return [2]span{{lo, lo + c.t}, {lo + 2*c.t, lo + 3*c.t}}
	}
	return [2]span{{lo, lo + k*c.t}, {lo, lo + k*c.t}}
}

func (c drawCanvas) mid(n int) float32 { return float32(c.bands(wLight, n)[0].lo) + c.radius() }

func (c drawCanvas) box(a [4]weight) {
	u, r, d, l := a[0], a[1], a[2], a[3]
	c.arm(false, false, l, r, u, d)
	c.arm(false, true, r, l, u, d)
	c.arm(true, false, u, d, l, r)
	c.arm(true, true, d, u, l, r)
}

// arm draws one arm of weight wt, from the low edge (or to the high edge when pos) of its axis, given the opposite arm
// opp and the perpendicular arms on the low (pn) and high (pp) side.
func (c drawCanvas) arm(vertical, pos bool, wt, opp, pn, pp weight) {
	if wt == wNone {
		return
	}
	length := c.w
	if vertical {
		length = c.h
	}
	ends := [2]int{floorDiv(length, 2), floorDiv(length, 2)}
	if pn == wDouble || pp == wDouble {
		d := c.bands(wDouble, length)
		inner, outer := d[0].hi, d[1].hi
		if pos {
			inner, outer = d[1].lo, d[0].lo
		}
		if wt == wDouble {
			ends = [2]int{outer, outer}
			if pn != wNone {
				ends[0] = inner
			}
			if pp != wNone {
				ends[1] = inner
			}
		} else {
			e := outer
			if opp == wNone && pn != wNone && pp != wNone {
				e = inner
			}
			ends = [2]int{e, e}
		}
	} else if pn != wNone || pp != wNone {
		u := span{length, 0}
		for _, p := range [2]weight{pn, pp} {
			if p == wNone {
				continue
			}
			b := c.bands(p, length)
			u = span{min(u.lo, b[0].lo), max(u.hi, b[1].hi)}
		}
		e := u.hi
		if pos {
			e = u.lo
		}
		ends = [2]int{e, e}
	}
	across := c.h
	if vertical {
		across = c.w
	}
	for i, b := range c.bands(wt, across) {
		s := span{0, ends[i]}
		if pos {
			s = span{ends[i], length}
		}
		if vertical {
			c.rect(b.lo, s.lo, b.hi, s.hi)
		} else {
			c.rect(s.lo, b.lo, s.hi, b.hi)
		}
	}
}

func (c drawCanvas) dashes(cp rune) {
	i := int(cp - 0x2504)
	n := 4
	if cp >= 0x254C {
		i = int(cp - 0x254C)
		n = 2
	} else if i < 4 {
		n = 3
	}
	vertical := i&2 != 0
	length, across := c.w, c.h
	if vertical {
		length, across = c.h, c.w
	}
	wt := wLight
	if i&1 != 0 {
		wt = wHeavy
	}
	b := c.bands(wt, across)[0]
	gap := max(1, floorDiv(length, 3*n))
	for k := range n {
		lo := part(length, k, n) + floorDiv(gap, 2)
		hi := part(length, k+1, n) - (gap - floorDiv(gap, 2))
		if vertical {
			c.rect(b.lo, lo, b.hi, hi)
		} else {
			c.rect(lo, b.lo, hi, b.hi)
		}
	}
}

func (c drawCanvas) arc(cp rune) {
	w, h := c.size()
	cx, cy := c.mid(c.w), c.mid(c.h)
	a := arcShape{cx: cx, cy: cy, dx: -1, dy: -1, half: c.radius()}
	// One pixel short of the edges, which the straight strokes reach.
	a.r = max(0.5, min(min(cx, w-cx), min(cy, h-cy))-1)
	if cp == 0x256D || cp == 0x2570 {
		a.dx = 1
	}
	if cp <= 0x256E {
		a.dy = 1
	}
	c.shade(a)
}

func (c drawCanvas) diagonal(cp rune) {
	w, h := c.size()
	back := [4]float32{-w, -h, 2 * w, 2 * h}
	fwd := [4]float32{2 * w, -h, -w, 2 * h}
	l := lineShape{seg: [2][4]float32{fwd, back}, n: 1, half: c.radius()}
	if cp == 0x2572 {
		l.seg[0] = back
	}
	if cp == 0x2573 {
		l.n = 2
	}
	c.shade(l)
}

func (c drawCanvas) block(cp rune) {
	w, h := c.w, c.h
	switch {
	case cp == 0x2580:
		c.rect(0, 0, w, part(h, 4, 8))
	case cp >= 0x2581 && cp <= 0x2588:
		c.rect(0, part(h, 0x2588-int(cp), 8), w, h)
	case cp >= 0x2589 && cp <= 0x258F:
		c.rect(0, 0, part(w, 0x2590-int(cp), 8), h)
	case cp == 0x2590:
		c.rect(part(w, 4, 8), 0, w, h)
	case cp >= 0x2591 && cp <= 0x2593:
		v := byte((cp - 0x2590) * 64)
		for i := range c.out[:w*h] {
			c.out[i] = v
		}
	case cp == 0x2594:
		c.rect(0, 0, w, part(h, 1, 8))
	case cp == 0x2595:
		c.rect(part(w, 7, 8), 0, w, h)
	default:
		c.mosaic(int([10]byte{4, 8, 1, 13, 9, 7, 11, 2, 6, 14}[cp-0x2596]), 2)
	}
}

// mosaic fills the cells of a two-column mosaic with rows rows; bit i is row i / 2, column i % 2.
func (c drawCanvas) mosaic(bits, rows int) {
	xs := [3]int{0, part(c.w, 1, 2), c.w}
	for i := range 2 * rows {
		if bits>>i&1 == 0 {
			continue
		}
		row := i / 2
		c.rect(xs[i%2], part(c.h, row, rows), xs[i%2+1], part(c.h, row+1, rows))
	}
}

func (c drawCanvas) braille(bits byte) {
	dots := [8][2]int{{0, 0}, {0, 1}, {0, 2}, {1, 0}, {1, 1}, {1, 2}, {0, 3}, {1, 3}}
	s := max(1, min(floorDiv(c.w, 4), floorDiv(c.h, 8)))
	for i, d := range dots {
		if bits>>i&1 == 0 {
			continue
		}
		x := floorDiv(c.w*(2*d[0]+1), 4) - floorDiv(s, 2)
		y := floorDiv(c.h*(2*d[1]+1), 8) - floorDiv(s, 2)
		c.rect(x, y, x+s, y+s)
	}
}

func (c drawCanvas) powerline(cp rune) {
	w, h := c.size()
	half := c.radius()
	back := [4]float32{-w, -h, 2 * w, 2 * h}
	fwd := [4]float32{2 * w, -h, -w, 2 * h}
	switch cp {
	case 0xE0B1, 0xE0B3:
		tx, ex := w-half, float32(0)
		if cp == 0xE0B3 {
			tx, ex = half, 2*w
		}
		c.shade(lineShape{seg: [2][4]float32{{ex - tx, -h / 2, tx, h / 2}, {tx, h / 2, ex - tx, float32(3*h) / 2}}, n: 2, half: half})
	case 0xE0B5, 0xE0B7:
		r := ringShape{cx: 0, cy: h / 2, rx: max(half, w-half), ry: h / 2, half: half}
		if cp == 0xE0B7 {
			r.cx = w
		}
		c.shade(r)
	case 0xE0B9, 0xE0BF:
		c.shade(lineShape{seg: [2][4]float32{back, back}, n: 1, half: half})
	case 0xE0BB, 0xE0BD:
		c.shade(lineShape{seg: [2][4]float32{fwd, fwd}, n: 1, half: half})
	default:
		c.shade(solidShape{cp: cp, w: w, h: h})
	}
}

// arcShape is a rounded corner: straight light strokes from two edges joined by a quarter circle of radius r, the arms
// pointing along dx and dy from the stroke centres cx, cy.
type arcShape struct{ cx, cy, r, dx, dy, half float32 }

func (a arcShape) in(x, y float32) bool {
	ox := a.cx + float32(a.dx*a.r)
	oy := a.cy + float32(a.dy*a.r)
	if float32((x-ox)*a.dx) >= 0 && abs32(y-a.cy) <= a.half {
		return true
	}
	if float32((y-oy)*a.dy) >= 0 && abs32(x-a.cx) <= a.half {
		return true
	}
	if float32((x-ox)*a.dx) > 0 || float32((y-oy)*a.dy) > 0 {
		return false
	}
	d := float32(math.Sqrt(float64(float32((x-ox)*(x-ox)) + float32((y-oy)*(y-oy)))))
	return abs32(d-a.r) <= a.half
}

// lineShape is up to two segments, each x0, y0, x1, y1, stroked 2 * half wide.
type lineShape struct {
	seg  [2][4]float32
	n    int
	half float32
}

func (s lineShape) in(x, y float32) bool {
	for _, g := range s.seg[:s.n] {
		vx, vy := g[2]-g[0], g[3]-g[1]
		px, py := x-g[0], y-g[1]
		len2 := float32(vx*vx) + float32(vy*vy)
		var k float32
		if len2 != 0 {
			k = min(max((float32(px*vx)+float32(py*vy))/len2, 0), 1)
		}
		ex := px - float32(k*vx)
		ey := py - float32(k*vy)
		if float32(ex*ex)+float32(ey*ey) <= float32(s.half*s.half) {
			return true
		}
	}
	return false
}

type ringShape struct{ cx, cy, rx, ry, half float32 }

func (e ringShape) in(x, y float32) bool {
	qx, qy := (x-e.cx)/e.rx, (y-e.cy)/e.ry
	k := float32(math.Sqrt(float64(float32(qx*qx) + float32(qy*qy))))
	gx, gy := qx/e.rx, qy/e.ry
	g := float32(math.Sqrt(float64(float32(gx*gx) + float32(gy*gy))))
	return g > 0 && float32(abs32(k-1)*k)/g <= e.half
}

type solidShape struct {
	cp   rune
	w, h float32
}

func (s solidShape) in(x, y float32) bool {
	u, v := x/s.w, y/s.h
	m := float32(2*v) - 1
	switch s.cp {
	case 0xE0B0:
		return u <= 1-abs32(m)
	case 0xE0B2:
		return u >= abs32(m)
	case 0xE0B4:
		return float32(u*u)+float32(m*m) <= 1
	case 0xE0B6:
		return float32((1-u)*(1-u))+float32(m*m) <= 1
	case 0xE0B8:
		return u <= v
	case 0xE0BA:
		return u >= 1-v
	case 0xE0BC:
		return u <= 1-v
	case 0xE0BE:
		return u >= v
	}
	return false
}

func abs32(v float32) float32 {
	if v < 0 {
		return -v
	}
	return v
}
