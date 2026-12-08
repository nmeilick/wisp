package fonts

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// Limits of bitmap fonts: wide glyphs are twice as wide as maxBitmapWidth allows for narrow ones.
const (
	maxBitmapWidth  = 64
	maxBitmapHeight = 128
	maxCP           = 0x10FFFF
)

// bitmapFace is a bitmap font: 1-bit glyphs width (narrow) or 2 * width (wide) pixels wide and height tall.
type bitmapFace struct {
	width, height int
	cps           []rune // ascending and unique
	entries       []bitmapEntry
	data          []byte // glyph rows, MSB first, each row ceil(glyph width / 8) bytes
}

type bitmapEntry struct {
	offset uint32
	wide   bool
}

// bitmapGlyph is one glyph of a bitmapFace.
type bitmapGlyph struct {
	width, height, stride int
	bits                  []byte
}

// size returns the bytes the face holds.
func (f *bitmapFace) size() int64 {
	return int64(len(f.cps)*4 + len(f.entries)*8 + len(f.data))
}

// glyph returns the glyph of cp.
func (f *bitmapFace) glyph(cp rune) (bitmapGlyph, bool) {
	i, ok := slices.BinarySearch(f.cps, cp)
	if !ok {
		return bitmapGlyph{}, false
	}
	e := f.entries[i]
	w := f.width
	if e.wide {
		w *= 2
	}
	stride := (w + 7) / 8
	return bitmapGlyph{width: w, height: f.height, stride: stride, bits: f.data[e.offset : int(e.offset)+stride*f.height]}, true
}

func (g bitmapGlyph) bit(x, y int) bool {
	return g.bits[y*g.stride+x/8]&(0x80>>(x%8)) != 0
}

// bitmapBuilder collects the glyphs of a parse.
type bitmapBuilder struct {
	seen    map[rune]bool
	cps     []rune
	entries []bitmapEntry
	data    []byte
}

func newBitmapBuilder() *bitmapBuilder { return &bitmapBuilder{seen: map[rune]bool{}} }

// claim marks cp as mapped; false when it already was.
func (b *bitmapBuilder) claim(cp rune) bool {
	if b.seen[cp] {
		return false
	}
	b.seen[cp] = true
	return true
}

func (b *bitmapBuilder) put(cp rune, offset int, wide bool) {
	b.cps = append(b.cps, cp)
	b.entries = append(b.entries, bitmapEntry{offset: uint32(offset), wide: wide})
}

func (b *bitmapBuilder) finish(width, height int) *bitmapFace {
	idx := make([]int, len(b.cps))
	for i := range idx {
		idx[i] = i
	}
	slices.SortFunc(idx, func(x, y int) int { return int(b.cps[x] - b.cps[y]) })
	f := &bitmapFace{width: width, height: height, cps: make([]rune, len(idx)), entries: make([]bitmapEntry, len(idx)), data: b.data}
	for i, j := range idx {
		f.cps[i] = b.cps[j]
		f.entries[i] = b.entries[j]
	}
	return f
}

func isSurrogate(cp rune) bool { return cp >= 0xD800 && cp <= 0xDFFF }

func hexValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// parseHex parses GNU Unifont .hex: "XXXX:" and 32 hex digits (8x16) or 64 (16x16) per line.
func parseHex(text []byte) (*bitmapFace, error) {
	if len(text) > maxFileSize {
		return nil, errors.New("the font is larger than 64 MiB")
	}
	b := newBitmapBuilder()
	number := 0
	for len(text) > 0 {
		number++
		var line []byte
		if i := bytes.IndexByte(text, '\n'); i >= 0 {
			line, text = text[:i], text[i+1:]
		} else {
			line, text = text, nil
		}
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			continue
		}
		i, cp := 0, rune(0)
		for ; i < len(line) && i < 7; i++ {
			d := hexValue(line[i])
			if d < 0 {
				break
			}
			cp = cp<<4 | rune(d)
		}
		if i < 4 || i > 6 {
			return nil, fmt.Errorf("line %d: expected a code point of 4 to 6 hex digits", number)
		}
		if i == len(line) || line[i] != ':' {
			return nil, fmt.Errorf("line %d: expected ':' after the code point", number)
		}
		if cp > maxCP {
			return nil, fmt.Errorf("line %d: code point U+%04X is above U+10FFFF", number, cp)
		}
		if isSurrogate(cp) {
			return nil, fmt.Errorf("line %d: code point U+%04X is a surrogate", number, cp)
		}
		digits := line[i+1:]
		for k, c := range digits {
			if hexValue(c) < 0 {
				return nil, fmt.Errorf("line %d: column %d is not a hex digit", number, i+2+k)
			}
		}
		if len(digits) != 32 && len(digits) != 64 {
			return nil, fmt.Errorf("line %d: glyph has %d hex digits, expected 32 or 64", number, len(digits))
		}
		if !b.claim(cp) {
			return nil, fmt.Errorf("line %d: code point U+%04X is given twice", number, cp)
		}
		offset := len(b.data)
		for k := 0; k < len(digits); k += 2 {
			b.data = append(b.data, byte(hexValue(digits[k])<<4|hexValue(digits[k+1])))
		}
		b.put(cp, offset, len(digits) == 64)
	}
	if len(b.cps) == 0 {
		return nil, errors.New("the font has no glyphs")
	}
	return b.finish(8, 16), nil
}

// parsePSF parses a PC Screen Font, version 1 or 2, with its Unicode table if it has one.
func parsePSF(data []byte) (*bitmapFace, error) {
	if len(data) > maxFileSize {
		return nil, errors.New("the font is larger than 64 MiB")
	}
	switch {
	case bytes.HasPrefix(data, []byte{0x36, 0x04}):
		return parsePSF1(data)
	case bytes.HasPrefix(data, []byte{0x72, 0xb5, 0x4a, 0x86}):
		return parsePSF2(data)
	}
	return nil, errors.New("not a PSF font (bad magic)")
}

func parsePSF1(data []byte) (*bitmapFace, error) {
	if len(data) < 4 {
		return nil, errors.New("PSF1 header is truncated")
	}
	mode, charsize := data[2], int(data[3])
	if charsize == 0 || charsize > maxBitmapHeight {
		return nil, fmt.Errorf("PSF1 charsize %d is outside 1..%d", charsize, maxBitmapHeight)
	}
	count := 256
	if mode&0x01 != 0 {
		count = 512
	}
	glyphsLen := count * charsize
	if len(data)-4 < glyphsLen {
		return nil, fmt.Errorf("PSF1 glyphs run past the end of the file (need %d bytes, have %d)", 4+glyphsLen, len(data))
	}
	b := newBitmapBuilder()
	b.data = append(b.data, data[4:4+glyphsLen]...)
	if mode&0x06 == 0 {
		for g := range count {
			identity(b, g, charsize)
		}
		return b.finish(8, charsize), nil
	}
	p := 4 + glyphsLen
	for g := range count {
		sequences := false
		for {
			if len(data)-p < 2 {
				return nil, fmt.Errorf("PSF1 Unicode table: glyph %d runs past the end of the file", g)
			}
			v := rune(binary.LittleEndian.Uint16(data[p:]))
			p += 2
			if v == 0xFFFF {
				break
			}
			if v == 0xFFFE {
				sequences = true
			}
			if sequences {
				continue
			}
			if isSurrogate(v) {
				return nil, fmt.Errorf("PSF1 Unicode table: glyph %d maps surrogate U+%04X", g, v)
			}
			if b.claim(v) {
				b.put(v, g*charsize, false)
			}
		}
	}
	if len(b.cps) == 0 {
		return nil, errors.New("PSF1 Unicode table maps no code points")
	}
	return b.finish(8, charsize), nil
}

func parsePSF2(data []byte) (*bitmapFace, error) {
	if len(data) < 32 {
		return nil, errors.New("PSF2 header is truncated")
	}
	field := func(i int) uint64 { return uint64(binary.LittleEndian.Uint32(data[4*i:])) }
	version, headersize, flags, length := field(1), field(2), field(3), field(4)
	charsize, height, width := field(5), field(6), field(7)
	switch {
	case version != 0:
		return nil, fmt.Errorf("PSF2 version %d is not 0", version)
	case headersize < 32:
		return nil, fmt.Errorf("PSF2 headersize %d is below 32", headersize)
	case headersize > uint64(len(data)):
		return nil, fmt.Errorf("PSF2 headersize %d runs past the end of the file", headersize)
	case width < 1 || width > maxBitmapWidth:
		return nil, fmt.Errorf("PSF2 width %d is not in 1..%d", width, maxBitmapWidth)
	case height < 1 || height > maxBitmapHeight:
		return nil, fmt.Errorf("PSF2 height %d is not in 1..%d", height, maxBitmapHeight)
	}
	stride := (width + 7) / 8
	if charsize != height*stride {
		return nil, fmt.Errorf("PSF2 charsize %d does not match height %d and width %d (want %d)", charsize, height, width, height*stride)
	}
	if length < 1 || length > 65536 {
		return nil, fmt.Errorf("PSF2 length %d is not in 1..65536", length)
	}
	end := headersize + length*charsize
	if end > uint64(len(data)) {
		return nil, fmt.Errorf("PSF2 glyphs run past the end of the file (need %d bytes, have %d)", end, len(data))
	}
	b := newBitmapBuilder()
	b.data = append(b.data, data[headersize:end]...)
	cs := int(charsize)
	if flags&0x01 == 0 {
		for g := range int(length) {
			identity(b, g, cs)
		}
		return b.finish(int(width), int(height)), nil
	}
	p := int(end)
	for g := range int(length) {
		for {
			if p == len(data) {
				return nil, fmt.Errorf("PSF2 Unicode table: glyph %d runs past the end of the file", g)
			}
			lead := data[p]
			if lead == 0xFF {
				p++
				break
			}
			if lead == 0xFE {
				stop := bytes.IndexByte(data[p:], 0xFF)
				if stop < 0 {
					return nil, fmt.Errorf("PSF2 Unicode table: glyph %d runs past the end of the file", g)
				}
				p += stop + 1
				break
			}
			cp, n := utf8.DecodeRune(data[p:])
			if cp == utf8.RuneError && n <= 1 {
				return nil, fmt.Errorf("PSF2 Unicode table: glyph %d has invalid UTF-8", g)
			}
			p += n
			if b.claim(cp) {
				b.put(cp, g*cs, false)
			}
		}
	}
	if len(b.cps) == 0 {
		return nil, errors.New("PSF2 Unicode table maps no code points")
	}
	return b.finish(int(width), int(height)), nil
}

// identity maps glyph g to code point g for printable ASCII, in fonts without a Unicode table; their other glyphs follow
// some code page, often 437.
func identity(b *bitmapBuilder, g, charsize int) {
	if g < 0x20 || g > 0x7E {
		return
	}
	b.put(rune(g), g*charsize, false)
}

// parseBitmap parses a bitmap font file by its name: .hex, .psf, or gzip-compressed .psf.gz (also recognised by the
// gzip magic).
func parseBitmap(name string, data []byte) (*bitmapFace, error) {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".psf.gz") || bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		raw, err := gunzip(data, maxFileSize)
		if err != nil {
			return nil, err
		}
		return parsePSF(raw)
	}
	if strings.HasSuffix(lower, ".hex") {
		return parseHex(data)
	}
	if strings.HasSuffix(lower, ".psf") {
		return parsePSF(data)
	}
	return nil, errors.New("unsupported font format (want .hex, .psf, or .psf.gz)")
}

// gunzip returns the data of the gzip members in data, up to limit bytes.
func gunzip(data []byte, limit int) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("gzip: %w", err)
	}
	out, err := io.ReadAll(io.LimitReader(zr, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("gzip: corrupt data (%w)", err)
	}
	if len(out) > limit {
		return nil, fmt.Errorf("gzip: unpacks to more than %d MiB", limit>>20)
	}
	return out, nil
}

// inflate unpacks a blob of the generator: the unpacked length as a little-endian uint32, then raw deflate.
func inflate(blob []byte) ([]byte, error) {
	if len(blob) < 4 {
		return nil, errors.New("truncated font data")
	}
	out := make([]byte, binary.LittleEndian.Uint32(blob))
	zr := flate.NewReader(bytes.NewReader(blob[4:]))
	defer zr.Close()
	if _, err := io.ReadFull(zr, out); err != nil {
		return nil, fmt.Errorf("corrupt font data: %w", err)
	}
	return out, nil
}

// decodeUnifont unpacks the embedded Unifont (format in render/internal/fontgen/unifont.go).
func decodeUnifont(blob []byte) (*bitmapFace, error) {
	raw, err := inflate(blob)
	if err != nil {
		return nil, err
	}
	bad := errors.New("corrupt Unifont data")
	if len(raw) < 4 {
		return nil, bad
	}
	count := int(binary.LittleEndian.Uint32(raw))
	bitsLen := (count + 7) / 8
	fixed := 4 + count*3 + bitsLen + count*16
	if count > maxCP || len(raw) < fixed {
		return nil, bad
	}
	deltas := raw[4 : 4+count*3]
	wideBits := raw[4+count*3 : 4+count*3+bitsLen]
	left := raw[4+count*3+bitsLen : fixed]
	right := raw[fixed:]
	wide := func(i int) bool { return wideBits[i/8]>>(i%8)&1 == 1 }
	wideCount := 0
	for i := range count {
		if wide(i) {
			wideCount++
		}
	}
	if len(right) != wideCount*16 {
		return nil, bad
	}
	f := &bitmapFace{width: 8, height: 16, cps: make([]rune, count), entries: make([]bitmapEntry, count),
		data: make([]byte, (count+wideCount)*16)}
	cp, offset, r := rune(0), 0, 0
	for i := range count {
		cp += rune(deltas[i*3]) | rune(deltas[i*3+1])<<8 | rune(deltas[i*3+2])<<16
		if cp > maxCP || (i > 0 && cp <= f.cps[i-1]) {
			return nil, bad
		}
		f.cps[i] = cp
		w := wide(i)
		f.entries[i] = bitmapEntry{offset: uint32(offset), wide: w}
		l := left[i*16 : i*16+16]
		if w {
			for row := range 16 {
				f.data[offset+row*2] = l[row]
				f.data[offset+row*2+1] = right[r*16+row]
			}
			r++
			offset += 32
		} else {
			copy(f.data[offset:], l)
			offset += 16
		}
	}
	return f, nil
}
