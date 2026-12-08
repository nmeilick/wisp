package fonts

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// fixedSource holds the glyphs of a single-strike font, decoded when it is parsed.
type fixedSource struct {
	cmap   map[rune]uint32
	glyphs []strikeGlyph
}

func (f *fixedSource) index(cp rune) (uint32, bool) {
	g, ok := f.cmap[cp]
	return g, ok
}

func (f *fixedSource) glyph(_ int, gid uint32) *strikeGlyph {
	if int(gid) >= len(f.glyphs) {
		return nil
	}
	return &f.glyphs[gid]
}

// glyphCost is what one decoded glyph holds besides its pixels: its record and its cmap entry.
const glyphCost = 128

// glyphBudget tracks the bytes a parse has decoded.
type glyphBudget struct{ n int64 }

func (b *glyphBudget) take(n int) error {
	b.n += int64(n)
	if b.n > maxFileSize {
		return errors.New("the glyphs unpack to more than 64 MiB")
	}
	return nil
}

// parseBDF parses a Glyph Bitmap Distribution Format font (version 2.1 and older).
func parseBDF(data []byte) (*strikeFont, error) {
	if len(data) > maxFileSize {
		return nil, errors.New("the font is larger than 64 MiB")
	}
	if !bytes.HasPrefix(data, []byte("STARTFONT")) {
		return nil, errors.New("not a BDF font (no STARTFONT)")
	}
	src := &fixedSource{cmap: map[rune]uint32{}}
	var (
		budget                     glyphBudget
		bbox                       [4]int
		haveBBox                   bool
		pixelSize, ascent, descent int
		haveAscent, haveDescent    bool
		pointSize, yres            int
		registry, encoding         string
		fontDWidth                 int
		inProps, inChar            bool
		cur                        strikeGlyph
		curCode                    int
		curDWidth                  int
		haveBBX                    bool
		rows, row                  int
		number                     int
	)
	for len(data) > 0 {
		number++
		var line []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			line, data = data, nil
		}
		text := strings.TrimSpace(string(line))
		if rows > 0 {
			// A bitmap row: hex digits, at least enough for the glyph's width.
			if len(text) < cur.stride*2 {
				return nil, fmt.Errorf("line %d: a bitmap row is shorter than the glyph", number)
			}
			for k := range cur.stride {
				hi, lo := hexValue(text[2*k]), hexValue(text[2*k+1])
				if hi < 0 || lo < 0 {
					return nil, fmt.Errorf("line %d: a bitmap row is not hex", number)
				}
				cur.data[row*cur.stride+k] = byte(hi<<4 | lo)
			}
			row++
			rows--
			continue
		}
		key, rest, _ := strings.Cut(text, " ")
		rest = strings.TrimSpace(rest)
		ints := func(n int) ([]int, error) {
			f := strings.Fields(rest)
			if len(f) < n {
				return nil, fmt.Errorf("line %d: %s needs %d numbers", number, key, n)
			}
			out := make([]int, n)
			for i := range n {
				v, err := strconv.Atoi(f[i])
				if err != nil || v < -1<<20 || v > 1<<20 {
					return nil, fmt.Errorf("line %d: %s: bad number %q", number, key, f[i])
				}
				out[i] = v
			}
			return out, nil
		}
		str := func() string { return strings.Trim(rest, `"`) }
		if inProps {
			switch key {
			case "ENDPROPERTIES":
				inProps = false
			case "PIXEL_SIZE":
				v, err := ints(1)
				if err != nil {
					return nil, err
				}
				pixelSize = v[0]
			case "POINT_SIZE":
				v, err := ints(1)
				if err != nil {
					return nil, err
				}
				pointSize = v[0]
			case "RESOLUTION_Y":
				v, err := ints(1)
				if err != nil {
					return nil, err
				}
				yres = v[0]
			case "FONT_ASCENT":
				v, err := ints(1)
				if err != nil {
					return nil, err
				}
				ascent, haveAscent = v[0], true
			case "FONT_DESCENT":
				v, err := ints(1)
				if err != nil {
					return nil, err
				}
				descent, haveDescent = v[0], true
			case "CHARSET_REGISTRY":
				registry = str()
			case "CHARSET_ENCODING":
				encoding = str()
			}
			continue
		}
		switch key {
		case "FONTBOUNDINGBOX":
			v, err := ints(4)
			if err != nil {
				return nil, err
			}
			copy(bbox[:], v)
			haveBBox = true
		case "SIZE":
			v, err := ints(1)
			if err != nil {
				return nil, err
			}
			if pointSize == 0 {
				pointSize = v[0] * 10
			}
			if f, err := ints(3); err == nil && yres == 0 {
				yres = f[2]
			}
		case "DWIDTH":
			v, err := ints(1)
			if err != nil {
				return nil, err
			}
			if inChar {
				curDWidth = v[0]
			} else {
				fontDWidth = v[0]
			}
		case "STARTPROPERTIES":
			inProps = true
		case "STARTCHAR":
			if inChar {
				return nil, fmt.Errorf("line %d: STARTCHAR inside a glyph", number)
			}
			inChar, haveBBX, curCode, curDWidth = true, false, -1, fontDWidth
			cur = strikeGlyph{pix: pixMono}
		case "ENCODING":
			f := strings.Fields(rest)
			v, err := ints(1)
			if err != nil {
				return nil, err
			}
			curCode = v[0]
			if curCode == -1 && len(f) > 1 {
				if alt, err := strconv.Atoi(f[1]); err == nil {
					curCode = alt
				}
			}
		case "BBX":
			v, err := ints(4)
			if err != nil {
				return nil, err
			}
			if !inChar || cur.data != nil {
				return nil, fmt.Errorf("line %d: BBX outside a glyph or after its bitmap", number)
			}
			if v[0] < 0 || v[1] < 0 || v[0] > maxStrikeGlyph || v[1] > maxStrikeGlyph {
				return nil, fmt.Errorf("line %d: glyph size %dx%d is outside 0..%d", number, v[0], v[1], maxStrikeGlyph)
			}
			cur.width, cur.height, cur.left, cur.top = v[0], v[1], v[2], v[3]+v[1]
			haveBBX = true
		case "BITMAP":
			if !inChar || !haveBBX || cur.data != nil {
				return nil, fmt.Errorf("line %d: BITMAP without a glyph and its BBX, or twice", number)
			}
			cur.stride = (cur.width + 7) / 8
			if err := budget.take(glyphCost + cur.stride*cur.height); err != nil {
				return nil, err
			}
			cur.data = make([]byte, cur.stride*cur.height)
			rows, row = cur.height, 0
		case "ENDCHAR":
			if !inChar {
				return nil, fmt.Errorf("line %d: ENDCHAR outside a glyph", number)
			}
			inChar = false
			if cur.data == nil || curCode < 0 || curCode > maxCP || isSurrogate(rune(curCode)) {
				continue
			}
			if len(cur.data) != cur.stride*cur.height {
				return nil, fmt.Errorf("line %d: the glyph's bitmap does not match its BBX", number)
			}
			if len(src.glyphs) >= maxStrikeGlyphs {
				return nil, errors.New("too many glyphs")
			}
			cur.advance = curDWidth
			if _, dup := src.cmap[rune(curCode)]; !dup {
				src.cmap[rune(curCode)] = uint32(len(src.glyphs))
			}
			src.glyphs = append(src.glyphs, cur)
		case "ENDFONT":
			data = nil
		}
	}
	if rows > 0 || inChar {
		return nil, errors.New("the font ends inside a glyph")
	}
	if len(src.glyphs) == 0 {
		return nil, errors.New("the font has no glyphs")
	}
	if !unicodeCharset(registry, encoding) {
		return nil, errors.New("the font has no Unicode character map (its charset is not ISO10646 or ISO8859-1)")
	}
	if !haveBBox {
		return nil, errors.New("the font has no FONTBOUNDINGBOX")
	}
	if !haveAscent {
		ascent = bbox[1] + bbox[3]
	}
	if !haveDescent {
		descent = -bbox[3]
	}
	ppem := pixelSize
	if ppem <= 0 && pointSize > 0 && yres > 0 {
		ppem = int((int64(pointSize)*int64(yres) + 361) / 722)
	}
	if ppem <= 0 {
		ppem = ascent + descent
	}
	if ppem <= 0 || ppem > maxStrikeGlyph {
		return nil, fmt.Errorf("the font's pixel size %d is outside 1..%d", ppem, maxStrikeGlyph)
	}
	return &strikeFont{
		strikes: []strike{{ppem: ppem, ascent: ascent, descent: descent, maxAdvance: bbox[0]}},
		src:     src,
		bytes:   budget.n,
	}, nil
}
