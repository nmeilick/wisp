package fonts

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image/color"
	"image/png"
)

// sfntReader reads big-endian values from a font file; a read out of bounds returns zero and marks the reader bad.
type sfntReader struct {
	b   []byte
	bad bool
}

func (r *sfntReader) u8(off int) int {
	if off < 0 || off+1 > len(r.b) {
		r.bad = true
		return 0
	}
	return int(r.b[off])
}

func (r *sfntReader) i8(off int) int { return int(int8(r.u8(off))) }

func (r *sfntReader) u16(off int) int {
	if off < 0 || off+2 > len(r.b) {
		r.bad = true
		return 0
	}
	return int(binary.BigEndian.Uint16(r.b[off:]))
}

// u32 reads an offset, size, count, or code point: values past maxFileSize, which no font file holds, mark the reader
// bad, so that they never overflow an int of 32 bits.
func (r *sfntReader) u32(off int) int {
	if off < 0 || off+4 > len(r.b) {
		r.bad = true
		return 0
	}
	v := binary.BigEndian.Uint32(r.b[off:])
	if v > maxFileSize {
		r.bad = true
		return 0
	}
	return int(v)
}

// table returns the offset and length of a table, or false.
func (r *sfntReader) table(tag string) (int, int, bool) {
	n := r.u16(4)
	for i := range min(n, 256) {
		rec := 12 + 16*i
		if rec+16 > len(r.b) {
			r.bad = true
			return 0, 0, false
		}
		if string(r.b[rec:rec+4]) == tag {
			off, size := r.u32(rec+8), r.u32(rec+12)
			if off < 0 || size < 0 || off+size > len(r.b) {
				r.bad = true
				return 0, 0, false
			}
			return off, size, true
		}
	}
	return 0, 0, false
}

// hasStrikesOnly reports whether an sfnt font has bitmap strikes and no outlines (no glyf or CFF table, or an empty
// glyf table, as fonttosfnt writes).
func hasStrikesOnly(data []byte) bool {
	r := &sfntReader{b: data}
	_, _, eblc := r.table("EBLC")
	_, _, cblc := r.table("CBLC")
	_, glyfLen, glyf := r.table("glyf")
	_, _, cff := r.table("CFF ")
	return (eblc || cblc) && !cff && (!glyf || glyfLen == 0) && !r.bad
}

// otbStrike is one strike of an OpenType bitmap font: its BitmapSize record.
type otbStrike struct {
	record   int // offset of the BitmapSize record in the file
	bitDepth int
}

// otbSource reads the glyphs of an OpenType bitmap font from its bytes when they are drawn.
type otbSource struct {
	r        *sfntReader
	loc, dat int // offsets of EBLC/CBLC and EBDT/CBDT
	color    bool
	strikes  []otbStrike
	cmap     int // offset of the Unicode cmap subtable
	cmapFmt  int
}

// parseOTB parses an OpenType font with bitmap strikes: EBLC/EBDT (1, 2, 4, or 8 bits per pixel) or CBLC/CBDT (PNG).
func parseOTB(data []byte) (*strikeFont, error) {
	if len(data) > maxFileSize {
		return nil, errors.New("the font is larger than 64 MiB")
	}
	r := &sfntReader{b: data}
	src := &otbSource{r: r}
	var ok bool
	if src.loc, _, ok = r.table("EBLC"); ok {
		if src.dat, _, ok = r.table("EBDT"); !ok {
			return nil, errors.New("the font has EBLC but no EBDT")
		}
	} else if src.loc, _, ok = r.table("CBLC"); ok {
		src.color = true
		if src.dat, _, ok = r.table("CBDT"); !ok {
			return nil, errors.New("the font has CBLC but no CBDT")
		}
	} else {
		return nil, errors.New("the font has no bitmap strikes (EBLC or CBLC)")
	}
	cmap, _, ok := r.table("cmap")
	if !ok {
		return nil, errors.New("the font has no cmap")
	}
	best := -1
	for i := range min(r.u16(cmap+2), 64) {
		pid, eid := r.u16(cmap+4+8*i), r.u16(cmap+4+8*i+2)
		sub := cmap + r.u32(cmap+4+8*i+4)
		f := r.u16(sub)
		rank := -1
		switch {
		case f == 12 && (pid == 0 || (pid == 3 && eid == 10)):
			rank = 2
		case f == 4 && (pid == 0 || (pid == 3 && eid == 1)):
			rank = 1
		}
		if rank > best {
			best, src.cmap, src.cmapFmt = rank, sub, f
		}
	}
	if best < 0 || r.bad {
		return nil, errors.New("the font has no Unicode character map")
	}

	f := &strikeFont{src: src}
	n := r.u32(src.loc + 4)
	if n < 0 || n > maxStrikes {
		return nil, errors.New("the font's strike count is broken")
	}
	for i := range n {
		rec := src.loc + 8 + 48*i
		ppem, depth := r.u8(rec+45), r.u8(rec+46)
		if src.color && depth != 32 || !src.color && depth != 1 && depth != 2 && depth != 4 && depth != 8 || ppem == 0 {
			continue
		}
		f.strikes = append(f.strikes, strike{ppem: ppem, ascent: r.i8(rec + 16), descent: -r.i8(rec + 17),
			maxAdvance: r.u8(rec + 18)})
		src.strikes = append(src.strikes, otbStrike{record: rec, bitDepth: depth})
	}
	if r.bad {
		return nil, errors.New("the font's strikes are truncated")
	}
	if len(f.strikes) == 0 {
		return nil, errors.New("the font has no usable bitmap strikes")
	}
	return f, nil
}

func (s *otbSource) index(cp rune) (uint32, bool) {
	r := &sfntReader{b: s.r.b}
	t := s.cmap
	if s.cmapFmt == 12 {
		lo, hi := 0, min(r.u32(t+12), (len(r.b)-t-16)/12)
		for lo < hi {
			m := (lo + hi) / 2
			g := t + 16 + 12*m
			start, end := rune(r.u32(g)), rune(r.u32(g+4))
			switch {
			case cp < start:
				hi = m
			case cp > end:
				lo = m + 1
			default:
				gid := r.u32(g+8) + int(cp-start)
				return uint32(gid), gid != 0 && !r.bad
			}
		}
		return 0, false
	}
	if cp > 0xFFFF {
		return 0, false
	}
	segs := r.u16(t+6) / 2
	ends, starts := t+14, t+16+2*segs
	deltas, ranges := starts+2*segs, starts+4*segs
	lo, hi := 0, segs
	for lo < hi {
		m := (lo + hi) / 2
		if int(cp) > r.u16(ends+2*m) {
			lo = m + 1
		} else {
			hi = m
		}
	}
	if lo >= segs || int(cp) < r.u16(starts+2*lo) {
		return 0, false
	}
	gid := 0
	if ro := r.u16(ranges + 2*lo); ro == 0 {
		gid = (int(cp) + r.u16(deltas+2*lo)) & 0xFFFF
	} else {
		at := ranges + 2*lo + ro + 2*(int(cp)-r.u16(starts+2*lo))
		if gid = r.u16(at); gid != 0 {
			gid = (gid + r.u16(deltas+2*lo)) & 0xFFFF
		}
	}
	return uint32(gid), gid != 0 && !r.bad
}

// otbMetrics are a glyph's metrics in the sbit tables.
type otbMetrics struct{ height, width, left, top, advance int }

func (s *otbSource) glyph(si int, gid uint32) *strikeGlyph {
	r := &sfntReader{b: s.r.b}
	st := s.strikes[si]
	rec := st.record
	if int(gid) < r.u16(rec+40) || int(gid) > r.u16(rec+42) {
		return nil
	}
	array := s.loc + r.u32(rec)
	var off, length int
	var m otbMetrics
	haveMetrics := false
	for i := range min(r.u32(rec+8), 1<<16) {
		e := array + 8*i
		first, last := r.u16(e), r.u16(e+2)
		if int(gid) < first || int(gid) > last || r.bad {
			continue
		}
		sub := array + r.u32(e+4)
		indexFmt, imageFmt, base := r.u16(sub), r.u16(sub+2), s.dat+r.u32(sub+4)
		k := int(gid) - first
		switch indexFmt {
		case 1:
			a, b := r.u32(sub+8+4*k), r.u32(sub+8+4*(k+1))
			off, length = base+a, b-a
		case 3:
			a, b := r.u16(sub+8+2*k), r.u16(sub+8+2*(k+1))
			off, length = base+a, b-a
		case 2:
			size := r.u32(sub + 8)
			if size > 0 && k > maxFileSize/size {
				return nil
			}
			off, length = base+k*size, size
			m, haveMetrics = bigMetrics(r, sub+12), true
		case 4:
			n := min(r.u32(sub+8), 1<<16)
			for j := range n {
				p := sub + 12 + 4*j
				if r.u16(p) == int(gid) {
					a, b := r.u16(p+2), r.u16(p+6)
					off, length = base+a, b-a
					break
				}
			}
		case 5:
			size := r.u32(sub + 8)
			m, haveMetrics = bigMetrics(r, sub+12), true
			n := min(r.u32(sub+20), 1<<16)
			for j := range n {
				if r.u16(sub+24+2*j) == int(gid) {
					if size > 0 && j > maxFileSize/size {
						return nil
					}
					off, length = base+j*size, size
					break
				}
			}
		default:
			return nil
		}
		if length <= 0 || off < 0 || off > len(r.b) || r.bad {
			return nil
		}
		data := r.b[min(off, len(r.b)):min(off+length, len(r.b))]
		if len(data) != length {
			return nil
		}
		return decodeSbit(data, imageFmt, st.bitDepth, m, haveMetrics)
	}
	return nil
}

func bigMetrics(r *sfntReader, p int) otbMetrics {
	return otbMetrics{height: r.u8(p), width: r.u8(p + 1), left: r.i8(p + 2), top: r.i8(p + 3), advance: r.u8(p + 4)}
}

func smallMetrics(r *sfntReader, p int) otbMetrics { return bigMetrics(r, p) }

// decodeSbit decodes one glyph image of EBDT or CBDT.
func decodeSbit(data []byte, format, depth int, m otbMetrics, haveMetrics bool) *strikeGlyph {
	r := &sfntReader{b: data}
	p := 0
	switch format {
	case 1, 2, 17:
		m, p = smallMetrics(r, 0), 5
	case 6, 7, 18:
		m, p = bigMetrics(r, 0), 8
	case 5, 19:
		if !haveMetrics {
			return nil
		}
	default:
		return nil
	}
	if r.bad || m.width > maxStrikeGlyph || m.height > maxStrikeGlyph {
		return nil
	}
	// PNG images belong to color strikes (bit depth 32) and grey ones to the others.
	if (format >= 17) != (depth == 32) || depth != 1 && depth != 2 && depth != 4 && depth != 8 && depth != 32 {
		return nil
	}
	g := &strikeGlyph{width: m.width, height: m.height, left: m.left, top: m.top, advance: m.advance}
	if format >= 17 {
		n := r.u32(p)
		if r.bad || n < 0 || p+4+n > len(data) {
			return nil
		}
		return decodePNGGlyph(g, data[p+4:p+4+n])
	}
	g.pix, g.stride = pixGray, g.width
	g.data = make([]byte, g.width*g.height)
	maxV := 1<<depth - 1
	rowBits := g.width * depth
	if format == 1 || format == 6 {
		rowBits = (rowBits + 7) / 8 * 8
	}
	if (rowBits*g.height+7)/8 > len(data)-p {
		return nil
	}
	bits := data[p:]
	for y := range g.height {
		for x := range g.width {
			at := y*rowBits + x*depth
			v := int(bits[at/8]>>(8-depth-at%8)) & maxV
			g.data[y*g.width+x] = byte(v * 255 / maxV)
		}
	}
	return g
}

// decodePNGGlyph decodes a CBDT glyph into premultiplied RGBA.
func decodePNGGlyph(g *strikeGlyph, data []byte) *strikeGlyph {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width > maxStrikeGlyph || cfg.Height > maxStrikeGlyph {
		return nil
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	b := img.Bounds()
	g.width, g.height, g.pix, g.stride = b.Dx(), b.Dy(), pixColor, b.Dx()*4
	g.data = make([]byte, g.width*g.height*4)
	for y := range g.height {
		for x := range g.width {
			c := color.RGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.RGBA)
			copy(g.data[(y*g.width+x)*4:], []byte{c.R, c.G, c.B, c.A})
		}
	}
	return g
}
