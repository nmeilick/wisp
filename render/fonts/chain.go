package fonts

// Format is how a Glyph stores its pixels.
type Format uint8

// Glyph formats.
const (
	// Mono holds one bit per pixel, most significant bit first.
	Mono Format = iota
	// Alpha holds one byte of coverage per pixel, 255 fully covered.
	Alpha
	// RGBA holds four bytes of premultiplied color per pixel.
	RGBA
)

// Glyph is a rasterized glyph placed at (X, Y) within its box. Glyphs are shared and must not be modified.
type Glyph struct {
	Format        Format
	X, Y          int
	Width, Height int
	// Stride is the bytes per row: (Width + 7) / 8 for Mono, Width for Alpha, 4 * Width for RGBA.
	Stride int
	Data   []byte
}

// Style is the style a cell asks for.
type Style struct {
	Bold, Italic bool
}

// chainEntry is one requested face: a bitmap face, a TrueType family, or a built-in TrueType family not opened yet.
type chainEntry struct {
	bitmap  *bitmapFace
	tt      *ttFamily
	strike  *strikeFont
	si      int       // the strike of strike for this chain's size
	m       ttMetrics // its metrics
	builtin string
	id      uint32
	name    string // a built-in name or the file's path
}

const memoSize = 512

type memo struct {
	cp    rune
	span  int
	style Style
	set   bool
	glyph *Glyph
}

// Chain picks and rasterizes the glyph of every cell, trying in order:
//
//  1. drawn glyphs (box drawing, blocks, braille, Powerline, sextants);
//  2. color emoji, for a wide cell with emoji presentation;
//  3. the requested faces, in order;
//  4. color emoji for whatever else the atlas has;
//  5. Unifont, when the settings did not name it;
//  6. Unifont's U+FFFD.
//
// Combining marks after a base are composed with it where Unicode has a precomposed form that a face has; the others
// come from the first face of 3 and 5 that has them, drawn over the base.
//
// A Chain is not safe for concurrent use; make one per render (they are cheap).
type Chain struct {
	lib       *Library
	entries   [MaxFaces]chainEntry
	n         int
	closing   *bitmapFace // Unifont after the emoji, when the settings did not name it
	cellW     int
	cellH     int
	size      int
	baseline  int // of TrueType glyphs from the top of the cell when a TrueType face sets the cell, else -1
	used      [MaxFaces]bool
	usedDrawn bool
	usedEmoji bool
	usedClose bool
	memo      [memoSize]memo
	stack     [maxRest + 1]*Glyph
	buf       [maxRest]rune
}

func (c *Chain) add(e chainEntry) {
	for _, x := range c.entries[:c.n] {
		if x.id == e.id {
			return
		}
	}
	c.entries[c.n] = e
	c.n++
}

// Cell returns the size of one cell in pixels, set by the first face.
func (c *Chain) Cell() (width, height int) { return c.cellW, c.cellH }

// Faces returns the names of the faces that drew something so far: "drawn", built-in names and file paths, "emoji",
// and "unifont".
func (c *Chain) Faces() []string {
	var out []string
	if c.usedDrawn {
		out = append(out, "drawn")
	}
	for i, e := range c.entries[:c.n] {
		if c.used[i] {
			out = append(out, e.name)
		}
	}
	if c.usedEmoji {
		out = append(out, "emoji")
	}
	if c.usedClose {
		out = append(out, "unifont")
	}
	return out
}

// Glyphs returns the glyphs to draw, in order, for a cell's code points (the base, then the rest of its grapheme) in a
// box span cells wide (1 or 2; more counts as 2): the base, precomposed with its combining marks where Unicode and a
// face have that form, then the other marks over it. The slice is valid until the next call.
func (c *Chain) Glyphs(cps []rune, span int, st Style) []*Glyph {
	if len(cps) == 0 || cps[0] < 0 || cps[0] > maxCP || span < 1 {
		return nil
	}
	// Cells hold one or two columns.
	span = min(span, 2)
	if len(cps) == 1 {
		m := &c.memo[cps[0]%memoSize]
		if !m.set || m.cp != cps[0] || m.span != span || m.style != st {
			c.lib.mu.Lock()
			*m = memo{cp: cps[0], span: span, style: st, set: true, glyph: c.glyph(cps, span, st)}
			c.lib.mu.Unlock()
		}
		return c.one(m.glyph)
	}
	c.lib.mu.Lock()
	defer c.lib.mu.Unlock()
	marks := c.lib.markTables()
	base, rest := marks.cluster(cps, &c.buf, true)
	// A precomposed form no face has would draw as U+FFFD.
	if base != cps[0] && !c.covers(base) {
		base, rest = marks.cluster(cps, &c.buf, false)
	}
	if base == cps[0] && len(rest) == 0 {
		return c.one(c.glyph(cps, span, st))
	}
	bw, bh := c.cellW*span, c.cellH
	// An emoji sequence the atlas has, such as a keycap, stays whole.
	if span >= 2 && cps[1] != 0xFE0E {
		if g := c.emojiGlyph(cps, bw, bh); g != nil {
			return c.one(g)
		}
	}
	n := 0
	if g := c.glyph([]rune{base}, span, st); g != nil {
		c.stack[0] = g
		n = 1
	}
	for _, m := range rest {
		if g := c.markGlyph(m, bw, bh, st); g != nil {
			c.stack[n] = g
			n++
		}
	}
	return c.stack[:n]
}

func (c *Chain) one(g *Glyph) []*Glyph {
	if g == nil {
		return nil
	}
	c.stack[0] = g
	return c.stack[:1]
}

// glyph returns the glyph for a cell's code points in a box span cells wide, or nil when nothing shows. Callers hold
// the library's lock.
func (c *Chain) glyph(cps []rune, span int, st Style) *Glyph {
	cp := cps[0]
	if cp == 0 || cp == ' ' {
		return nil
	}
	bw, bh := c.cellW*span, c.cellH
	if drawnCovers(cp) {
		c.usedDrawn = true
		return c.lib.cached(glyphKey{source: drawnID, code: uint32(cp), width: uint16(bw), height: uint16(bh)}, func() *Glyph {
			data := make([]byte, bw*bh)
			drawGlyph(cp, bw, bh, data)
			return &Glyph{Format: Alpha, Width: bw, Height: bh, Stride: bw, Data: data}
		})
	}
	text := len(cps) > 1 && cps[1] == 0xFE0E
	if span >= 2 && !text {
		if g := c.emojiGlyph(cps, bw, bh); g != nil {
			return g
		}
	}
	if g := c.faceGlyph(cp, bw, bh, st, false); g != nil {
		return g
	}
	if !text {
		if g := c.emojiGlyph(cps, bw, bh); g != nil {
			return g
		}
	}
	if g := c.closingGlyph(cp, bw, bh, st.Bold); g != nil {
		return g
	}
	last := c.closing
	if last == nil {
		last = c.lib.unifont
		for i, e := range c.entries[:c.n] {
			if e.id == unifontID {
				c.used[i] = true
			}
		}
	} else {
		c.usedClose = true
	}
	r, ok := last.glyph(replacementCP)
	if !ok {
		return nil
	}
	return c.bitmapGlyph(unifontID, replacementCP, r, last.width, bw, bh, st.Bold)
}

// open opens the built-in family of e and sizes it for this chain; false when it cannot be used.
func (c *Chain) open(e *chainEntry) bool {
	if e.builtin == "" {
		return e.bitmap != nil || e.tt != nil || e.strike != nil
	}
	fam, err := c.lib.builtinFamily(e.builtin)
	e.builtin = ""
	if err != nil || fam.regular().setSize(c.size) != nil {
		return false
	}
	e.tt = fam
	return true
}

// covers reports whether a requested face or the closing Unifont has cp.
func (c *Chain) covers(cp rune) bool {
	for i := range c.entries[:c.n] {
		e := &c.entries[i]
		if !c.open(e) {
			continue
		}
		switch {
		case e.bitmap != nil:
			if _, ok := e.bitmap.glyph(cp); ok {
				return true
			}
		case e.strike != nil:
			if _, ok := e.strike.src.index(cp); ok {
				return true
			}
		case e.tt.regular().index(cp) != 0:
			return true
		}
	}
	if c.closing != nil {
		_, ok := c.closing.glyph(cp)
		return ok
	}
	return false
}

// markGlyph returns a combining mark from the first face that has it.
func (c *Chain) markGlyph(cp rune, bw, bh int, st Style) *Glyph {
	if g := c.faceGlyph(cp, bw, bh, st, true); g != nil {
		return g
	}
	return c.closingGlyph(cp, bw, bh, st.Bold)
}

// faceGlyph returns the glyph of cp from the first requested face that has it.
func (c *Chain) faceGlyph(cp rune, bw, bh int, st Style, mark bool) *Glyph {
	for i := range c.entries[:c.n] {
		e := &c.entries[i]
		if !c.open(e) {
			continue
		}
		if e.bitmap != nil {
			if g, ok := e.bitmap.glyph(cp); ok {
				c.used[i] = true
				return c.bitmapGlyph(e.id, cp, g, e.bitmap.width, bw, bh, st.Bold)
			}
			continue
		}
		if e.strike != nil {
			if gid, ok := e.strike.src.index(cp); ok {
				if g := c.strikeGlyph(e, cp, gid, bw, bh, st, mark); g != nil {
					c.used[i] = true
					return g
				}
			}
			continue
		}
		if e.tt.regular().index(cp) == 0 {
			continue
		}
		if g := c.trueTypeGlyph(e, cp, bw, bh, st, mark); g != nil {
			c.used[i] = true
			return g
		}
	}
	return nil
}

// closingGlyph returns the glyph of cp from Unifont after the emoji, when the settings did not name it.
func (c *Chain) closingGlyph(cp rune, bw, bh int, bold bool) *Glyph {
	if c.closing == nil {
		return nil
	}
	g, ok := c.closing.glyph(cp)
	if !ok {
		return nil
	}
	c.usedClose = true
	return c.bitmapGlyph(unifontID, cp, g, c.closing.width, bw, bh, bold)
}

func (c *Chain) bitmapGlyph(id uint32, cp rune, g bitmapGlyph, narrow, bw, bh int, bold bool) *Glyph {
	squeeze := g.width > narrow && g.width > bw && bw == c.cellW
	k := glyphKey{source: id, code: uint32(cp), width: uint16(bw), height: uint16(bh), bold: bold, squeeze: squeeze}
	return c.lib.cached(k, func() *Glyph { return fitBitmap(g, squeeze, bw, bh, bold) })
}

func (c *Chain) trueTypeGlyph(e *chainEntry, cp rune, bw, bh int, st Style, mark bool) *Glyph {
	// Faces are shared by chains of other sizes.
	face := e.tt.regular()
	if face.setSize(c.size) != nil {
		return nil
	}
	m := face.m
	baseline := c.baseline
	if baseline < 0 {
		baseline = m.baseline + floorDiv(c.cellH-m.height, 2)
	}
	k := glyphKey{source: e.id, code: uint32(cp), width: uint16(bw), height: uint16(bh), bold: st.Bold, italic: st.Italic,
		size: uint16(c.size), baseline: int32(baseline), mark: mark}
	return c.lib.cached(k, func() *Glyph {
		g, _ := e.tt.render(cp, styleOf(st.Bold, st.Italic), ttBox{width: bw, height: bh, baseline: baseline, size: c.size,
			centre: mark})
		return g
	})
}

func (c *Chain) strikeGlyph(e *chainEntry, cp rune, gid uint32, bw, bh int, st Style, mark bool) *Glyph {
	baseline := c.baseline
	if baseline < 0 {
		baseline = e.m.baseline + floorDiv(c.cellH-e.m.height, 2)
	}
	k := glyphKey{source: e.id, code: uint32(cp), width: uint16(bw), height: uint16(bh), bold: st.Bold,
		size: uint16(c.size), baseline: int32(baseline), mark: mark}
	return c.lib.cached(k, func() *Glyph {
		return e.strike.render(e.si, gid, st.Bold, ttBox{width: bw, height: bh, baseline: baseline, centre: mark})
	})
}

func (c *Chain) emojiGlyph(cps []rune, bw, bh int) *Glyph {
	a := c.lib.emojiAtlas()
	if a == nil {
		return nil
	}
	slot, ok := a.lookup(cps, true)
	if !ok {
		return nil
	}
	c.usedEmoji = true
	return c.lib.cached(glyphKey{source: emojiID, code: uint32(slot), width: uint16(bw), height: uint16(bh)}, func() *Glyph {
		px, err := a.pixels(slot)
		if err != nil {
			return nil
		}
		return scaleEmoji(px, a.size, bw, bh)
	})
}

// fitBitmap fits a bitmap glyph to its box: a wide glyph in a narrow box is squeezed by joining column pairs; a glyph
// that fits twice or more is scaled up by a whole factor and centred. One larger than the box keeps its pixels when its
// ink fits, centred as far as the ink allows, and is otherwise scaled down to the coverage of its pixels, centred. Bold
// smears each row one pixel to the right. There is no synthetic italic: slanting rows of a 16-pixel bitmap only makes
// it ragged.
func fitBitmap(g bitmapGlyph, squeeze bool, bw, bh int, bold bool) *Glyph {
	w, h := g.width, g.height
	if squeeze {
		w /= 2
	}
	on := func(x, y int) bool {
		if squeeze {
			return g.bit(2*x, y) || g.bit(2*x+1, y)
		}
		return g.bit(x, y)
	}
	// The glyph after squeezing and bold, 0 or 255 per pixel.
	src := make([]byte, w*h)
	for y := range h {
		for x := range w {
			v := on(x, y)
			if bold && x > 0 && !v {
				if squeeze {
					v = g.bit(2*x-1, y)
				} else {
					v = g.bit(x-1, y)
				}
			}
			if v {
				src[y*w+x] = 255
			}
		}
	}
	if k := min(bw/w, bh/h); k >= 1 {
		return monoGlyph(src, w, rect{0, 0, w, h}, k, (bw-w*k)/2, (bh-h*k)/2)
	}
	ink := rect{x: w, y: h}
	x1, y1 := 0, 0
	for y := range h {
		for x := range w {
			if src[y*w+x] != 0 {
				ink.x, ink.y = min(ink.x, x), min(ink.y, y)
				x1, y1 = max(x1, x+1), max(y1, y+1)
			}
		}
	}
	if x1 == 0 {
		return &Glyph{Format: Mono}
	}
	ink.w, ink.h = x1-ink.x, y1-ink.y
	if ink.w <= bw && ink.h <= bh {
		return monoGlyph(src, w, ink, 1, place(ink.x, ink.w, w, bw), place(ink.y, ink.h, h, bh))
	}
	fw, fh := max(1, w*bh/h), bh
	if w*bh > h*bw {
		fw, fh = bw, max(1, h*bw/w)
	}
	data := make([]byte, fw*fh)
	areaAverage(1, src, w, h, data, fw, fh)
	return &Glyph{Format: Alpha, X: (bw - fw) / 2, Y: (bh - fh) / 2, Width: fw, Height: fh, Stride: fw, Data: data}
}

type rect struct{ x, y, w, h int }

// place returns where ink n long, starting at lo of a glyph size long, starts in a box room long that it fits: as with
// the glyph centred, moved as little as keeps the ink inside.
func place(lo, n, size, room int) int {
	return clampInt(floorDiv(room-size, 2)+lo, 0, room-n)
}

// monoGlyph returns a Mono glyph of part of src, whose rows are stride pixels long, scaled up k times, at (x, y) of its
// box.
func monoGlyph(src []byte, stride int, part rect, k, x, y int) *Glyph {
	fw, fh := part.w*k, part.h*k
	row := (fw + 7) / 8
	data := make([]byte, row*fh)
	for dy := range fh {
		for dx := range fw {
			if src[(part.y+dy/k)*stride+part.x+dx/k] != 0 {
				data[dy*row+dx/8] |= 0x80 >> (dx % 8)
			}
		}
	}
	return &Glyph{Format: Mono, X: x, Y: y, Width: fw, Height: fh, Stride: row, Data: data}
}

// scaleEmoji scales an atlas glyph to the largest square that fits its box, by area averaging when smaller than the
// atlas and bilinearly when larger.
func scaleEmoji(px []byte, s, bw, bh int) *Glyph {
	d := max(1, min(bw, bh))
	data := make([]byte, d*d*4)
	switch {
	case d == s:
		copy(data, px)
	case d < s:
		areaAverage(4, px, s, s, data, d, d)
	default:
		bilinear(px, s, data, d)
	}
	return &Glyph{Format: RGBA, X: (bw - d) / 2, Y: (bh - d) / 2, Width: d, Height: d, Stride: d * 4, Data: data}
}

// areaAverage scales src, sw by sh pixels of n channels, down to dw by dh in dst, each pixel the average of the source
// area it covers.
func areaAverage(n int, src []byte, sw, sh int, dst []byte, dw, dh int) {
	// Destination pixel edges in units of 1 / (sw * dw) and 1 / (sh * dh) of the source; source pixel edges are
	// multiples of dw and dh.
	area := uint64(sw * sh)
	var acc [4]uint64
	for y := range dh {
		y0 := y * sh
		y1 := y0 + sh
		for x := range dw {
			x0 := x * sw
			x1 := x0 + sw
			acc = [4]uint64{}
			for sy := y0 / dh; sy*dh < y1; sy++ {
				wy := uint64(min(y1, (sy+1)*dh) - max(y0, sy*dh))
				for sx := x0 / dw; sx*dw < x1; sx++ {
					wx := uint64(min(x1, (sx+1)*dw) - max(x0, sx*dw))
					p := src[(sy*sw+sx)*n:]
					for ch := range n {
						acc[ch] += uint64(p[ch]) * wx * wy
					}
				}
			}
			for ch := range n {
				dst[(y*dw+x)*n+ch] = byte((acc[ch] + area/2) / area)
			}
		}
	}
}

func bilinear(src []byte, s int, dst []byte, d int) {
	dd := uint64(2 * d)
	for y := range d {
		// Sample centres, in units of 1 / (2 * d) source pixels.
		fy := max(0, (2*y+1)*s-d)
		y0 := min(s-1, fy/(2*d))
		y1 := min(s-1, y0+1)
		ty := uint64(fy % (2 * d))
		for x := range d {
			fx := max(0, (2*x+1)*s-d)
			x0 := min(s-1, fx/(2*d))
			x1 := min(s-1, x0+1)
			tx := uint64(fx % (2 * d))
			for ch := range 4 {
				p00 := uint64(src[(y0*s+x0)*4+ch])
				p01 := uint64(src[(y0*s+x1)*4+ch])
				p10 := uint64(src[(y1*s+x0)*4+ch])
				p11 := uint64(src[(y1*s+x1)*4+ch])
				top := p00*(dd-tx) + p01*tx
				bottom := p10*(dd-tx) + p11*tx
				dst[(y*d+x)*4+ch] = byte((top*(dd-ty) + bottom*ty + dd*dd/2) / (dd * dd))
			}
		}
	}
}
