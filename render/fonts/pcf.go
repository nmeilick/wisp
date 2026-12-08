package fonts

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// PCF table types.
const (
	pcfProperties      = 1 << 0
	pcfAccelerators    = 1 << 1
	pcfMetrics         = 1 << 2
	pcfBitmaps         = 1 << 3
	pcfBDFEncodings    = 1 << 5
	pcfBDFAccelerators = 1 << 8

	pcfCompressedMetrics = 0x100
	pcfFormatMask        = 0xffffff00
	pcfByteMSB           = 1 << 2
	pcfBitMSB            = 1 << 3
)

// pcfTable reads one table of a PCF file: a format word (always little-endian), then data in the table's byte order.
type pcfTable struct {
	b      []byte
	format uint32
	order  binary.ByteOrder
	bad    bool
}

func (t *pcfTable) u8(off int) int {
	if off < 0 || off+1 > len(t.b) {
		t.bad = true
		return 0
	}
	return int(t.b[off])
}

func (t *pcfTable) i16(off int) int {
	if off < 0 || off+2 > len(t.b) {
		t.bad = true
		return 0
	}
	return int(int16(t.order.Uint16(t.b[off:])))
}

func (t *pcfTable) u16(off int) int {
	if off < 0 || off+2 > len(t.b) {
		t.bad = true
		return 0
	}
	return int(t.order.Uint16(t.b[off:]))
}

// u32 reads an offset, size, or count: values past maxFileSize, which no font file holds, mark the table bad, so that
// they never overflow an int of 32 bits.
func (t *pcfTable) u32(off int) int {
	if off < 0 || off+4 > len(t.b) {
		t.bad = true
		return 0
	}
	v := t.order.Uint32(t.b[off:])
	if v > maxFileSize {
		t.bad = true
		return 0
	}
	return int(v)
}

func (t *pcfTable) i32(off int) int {
	if off < 0 || off+4 > len(t.b) {
		t.bad = true
		return 0
	}
	return int(int32(t.order.Uint32(t.b[off:])))
}

// parsePCF parses a Portable Compiled Format font, as bdftopcf writes them.
func parsePCF(data []byte) (*strikeFont, error) {
	if len(data) > maxFileSize {
		return nil, errors.New("the font is larger than 64 MiB")
	}
	if len(data) < 8 || string(data[:4]) != "\x01fcp" {
		return nil, errors.New("not a PCF font (bad magic)")
	}
	le := binary.LittleEndian
	count := int64(le.Uint32(data[4:]))
	if count > 64 || 8+count*16 > int64(len(data)) {
		return nil, errors.New("PCF table directory is truncated")
	}
	tables := map[uint32]*pcfTable{}
	for i := range int(count) {
		e := data[8+16*i:]
		typ, size, off := le.Uint32(e), int64(le.Uint32(e[8:])), int64(le.Uint32(e[12:]))
		// Some writers count padding after the last table, as FreeType tolerates.
		size = min(size, int64(len(data))-off)
		if off > int64(len(data)) || size < 4 {
			return nil, fmt.Errorf("PCF table %d runs past the end of the file", i)
		}
		b := data[off : off+size]
		t := &pcfTable{b: b, format: le.Uint32(b), order: binary.LittleEndian}
		if t.format&pcfByteMSB != 0 {
			t.order = binary.BigEndian
		}
		tables[typ] = t
	}
	need := func(typ uint32, name string) (*pcfTable, error) {
		if t := tables[typ]; t != nil {
			return t, nil
		}
		return nil, fmt.Errorf("PCF font has no %s table", name)
	}

	props := map[string]any{}
	if t := tables[pcfProperties]; t != nil {
		n := t.u32(4)
		if n < 0 || n > 4096 {
			return nil, errors.New("PCF properties are broken")
		}
		strOff := 8 + n*9
		if n&3 != 0 {
			strOff += 4 - n&3
		}
		strSize := t.u32(strOff)
		strs := strOff + 4
		if t.bad || strs+strSize > len(t.b) {
			return nil, errors.New("PCF properties are truncated")
		}
		str := func(o int) (string, bool) {
			if o < 0 || o >= strSize {
				return "", false
			}
			s := t.b[strs+o : strs+strSize]
			for i, c := range s {
				if c == 0 {
					return string(s[:i]), true
				}
			}
			return "", false
		}
		for i := range n {
			p := 8 + i*9
			name, ok := str(t.i32(p))
			if !ok {
				continue
			}
			if t.u8(p+4) != 0 {
				if v, ok := str(t.i32(p + 5)); ok {
					props[name] = v
				}
			} else {
				props[name] = t.i32(p + 5)
			}
		}
	}
	registry, _ := props["CHARSET_REGISTRY"].(string)
	encoding, _ := props["CHARSET_ENCODING"].(string)
	if !unicodeCharset(registry, encoding) {
		return nil, errors.New("the font has no Unicode character map (its charset is not ISO10646 or ISO8859-1)")
	}

	acc := tables[pcfBDFAccelerators]
	if acc == nil {
		acc = tables[pcfAccelerators]
	}
	if acc == nil {
		return nil, errors.New("PCF font has no accelerators table")
	}
	ascent, descent := acc.i32(12), acc.i32(16)
	// The maximum bounds follow the minimum bounds; characterWidth is their third field.
	maxAdvance := acc.i16(24 + 12 + 4)
	if acc.bad {
		return nil, errors.New("PCF accelerators are truncated")
	}

	mt, err := need(pcfMetrics, "metrics")
	if err != nil {
		return nil, err
	}
	type metric struct{ left, right, width, ascent, descent int }
	var metrics []metric
	if mt.format&pcfFormatMask == pcfCompressedMetrics {
		n := mt.u16(4)
		if 6+5*n > len(mt.b) {
			return nil, errors.New("PCF metrics are truncated")
		}
		for i := range n {
			p := 6 + 5*i
			metrics = append(metrics, metric{mt.u8(p) - 0x80, mt.u8(p+1) - 0x80, mt.u8(p+2) - 0x80, mt.u8(p+3) - 0x80,
				mt.u8(p+4) - 0x80})
		}
	} else {
		n := mt.u32(4)
		if mt.bad || n > maxStrikeGlyphs || 8+n*12 > len(mt.b) {
			return nil, errors.New("PCF metrics are truncated")
		}
		for i := range n {
			p := 8 + 12*i
			metrics = append(metrics, metric{mt.i16(p), mt.i16(p + 2), mt.i16(p + 4), mt.i16(p + 6), mt.i16(p + 8)})
		}
	}
	if mt.bad {
		return nil, errors.New("PCF metrics are truncated")
	}
	var budget glyphBudget
	if err := budget.take(len(metrics) * glyphCost); err != nil {
		return nil, err
	}

	bt, err := need(pcfBitmaps, "bitmaps")
	if err != nil {
		return nil, err
	}
	n := bt.u32(4)
	if bt.bad || n != len(metrics) {
		return nil, fmt.Errorf("PCF font has %d bitmaps for %d metrics", n, len(metrics))
	}
	pad := 1 << (bt.format & 3)
	sizeOff := 8 + 4*n
	bitsOff := sizeOff + 16
	bitsSize := bt.u32(sizeOff + 4*int(bt.format&3))
	if bt.bad || bitsOff+bitsSize > len(bt.b) {
		return nil, errors.New("PCF bitmaps are truncated")
	}
	if err := budget.take(bitsSize); err != nil {
		return nil, err
	}
	bits := make([]byte, bitsSize)
	copy(bits, bt.b[bitsOff:])
	if bt.format&pcfBitMSB == 0 {
		for i, c := range bits {
			bits[i] = reverseBits(c)
		}
	}
	if (bt.format&pcfByteMSB != 0) != (bt.format&pcfBitMSB != 0) {
		switch unit := 1 << ((bt.format >> 4) & 3); unit {
		case 2:
			for i := 0; i+1 < len(bits); i += 2 {
				bits[i], bits[i+1] = bits[i+1], bits[i]
			}
		case 4:
			for i := 0; i+3 < len(bits); i += 4 {
				bits[i], bits[i+1], bits[i+2], bits[i+3] = bits[i+3], bits[i+2], bits[i+1], bits[i]
			}
		}
	}
	src := &pcfSource{glyphs: make([]strikeGlyph, n)}
	for i, m := range metrics {
		w, h := m.right-m.left, m.ascent+m.descent
		off := bt.u32(8 + 4*i)
		if bt.bad {
			return nil, errors.New("PCF bitmaps are truncated")
		}
		g := &src.glyphs[i]
		g.left, g.top, g.advance, g.pix = m.left, m.ascent, m.width, pixMono
		if w <= 0 || h <= 0 {
			continue
		}
		if w > maxStrikeGlyph || h > maxStrikeGlyph {
			return nil, fmt.Errorf("PCF glyph %d is %dx%d, larger than %d", i, w, h, maxStrikeGlyph)
		}
		stride := ((w+7)/8 + pad - 1) / pad * pad
		if off < 0 || off+stride*h > len(bits) {
			return nil, fmt.Errorf("PCF glyph %d runs past the bitmaps", i)
		}
		g.width, g.height, g.stride, g.data = w, h, stride, bits[off:off+stride*h]
	}

	et, err := need(pcfBDFEncodings, "encodings")
	if err != nil {
		return nil, err
	}
	firstCol, lastCol, firstRow, lastRow := et.i16(4), et.i16(6), et.i16(8), et.i16(10)
	if et.bad || firstCol < 0 || lastCol > 255 || firstCol > lastCol || firstRow < 0 || lastRow > 255 || firstRow > lastRow {
		return nil, errors.New("PCF encodings are broken")
	}
	cols := lastCol - firstCol + 1
	if 14+2*cols*(lastRow-firstRow+1) > len(et.b) {
		return nil, errors.New("PCF encodings are truncated")
	}
	src.enc, src.firstCol, src.lastCol, src.firstRow, src.lastRow = et, firstCol, lastCol, firstRow, lastRow
	mapped := false
	for c := 0; c <= 0xFFFF && !mapped; c++ {
		_, mapped = src.index(rune(c))
	}
	if !mapped {
		return nil, errors.New("the font maps no characters")
	}

	ppem, _ := props["PIXEL_SIZE"].(int)
	if ppem <= 0 {
		pt, _ := props["POINT_SIZE"].(int)
		res, _ := props["RESOLUTION_Y"].(int)
		if pt > 0 && res > 0 && pt < 1<<20 && res < 1<<20 {
			ppem = int((int64(pt)*int64(res) + 361) / 722)
		}
	}
	if ppem <= 0 {
		ppem = ascent + descent
	}
	if ppem <= 0 || ppem > maxStrikeGlyph {
		return nil, fmt.Errorf("the font's pixel size %d is outside 1..%d", ppem, maxStrikeGlyph)
	}
	return &strikeFont{
		strikes: []strike{{ppem: ppem, ascent: ascent, descent: descent, maxAdvance: maxAdvance}},
		src:     src,
		bytes:   budget.n,
	}, nil
}

// pcfSource holds the glyphs of a PCF font and reads its encodings table in place.
type pcfSource struct {
	glyphs                               []strikeGlyph
	enc                                  *pcfTable
	firstCol, lastCol, firstRow, lastRow int
}

func (s *pcfSource) index(cp rune) (uint32, bool) {
	row, col := int(cp>>8), int(cp&0xFF)
	if cp < 0 || cp > 0xFFFF || row < s.firstRow || row > s.lastRow || col < s.firstCol || col > s.lastCol {
		return 0, false
	}
	gi := s.enc.u16(14 + 2*((row-s.firstRow)*(s.lastCol-s.firstCol+1)+col-s.firstCol))
	return uint32(gi), gi != 0xFFFF && gi < len(s.glyphs)
}

func (s *pcfSource) glyph(_ int, gid uint32) *strikeGlyph {
	if int(gid) >= len(s.glyphs) {
		return nil
	}
	return &s.glyphs[gid]
}

func reverseBits(b byte) byte {
	b = b>>4 | b<<4
	b = (b&0xcc)>>2 | (b&0x33)<<2
	return (b&0xaa)>>1 | (b&0x55)<<1
}
