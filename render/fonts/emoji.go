package fonts

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"io"
	"slices"
)

// emojiAtlas holds the color emoji of emoji.bin (format in render/internal/fontgen/emoji.go). The key table is read
// when the atlas is opened; the glyph pixels are inflated a chunk at a time, when a glyph of the chunk is first drawn.
// Callers serialize access.
type emojiAtlas struct {
	size       int // side of the square glyphs, in pixels
	glyphs     int
	perChunk   int
	offsets    []uint32 // chunk i spans offsets[i]..offsets[i+1] of chunkData
	chunkData  []byte
	keys       [][]rune // sorted
	keyGlyphs  []uint16
	keyText    []bool // keys of one code point whose default presentation is text
	chunks     [][]byte
	chunkBytes int
}

const (
	maxEmojiSequence = 16
	maxEmojiKeys     = 1 << 16
	// emojiChunkBudget bounds the inflated chunks kept; beyond it, all are dropped.
	emojiChunkBudget = 8 << 20
)

var errBadAtlas = errors.New("corrupt emoji atlas")

func openEmojiAtlas(b []byte) (*emojiAtlas, error) {
	if len(b) < 24 || string(b[:8]) != "WISPEMJ1" {
		return nil, errBadAtlas
	}
	le := binary.LittleEndian
	a := &emojiAtlas{size: int(le.Uint16(b[8:])), glyphs: int(le.Uint16(b[10:])), perChunk: int(le.Uint16(b[12:]))}
	chunkCount := int(le.Uint16(b[14:]))
	keyCount := int(le.Uint32(b[16:]))
	keysLen := int(le.Uint32(b[20:]))
	tableEnd := 24 + (chunkCount+1)*4
	if a.size == 0 || a.perChunk == 0 || chunkCount != (a.glyphs+a.perChunk-1)/a.perChunk || keyCount > maxEmojiKeys ||
		len(b) < tableEnd+keysLen {
		return nil, errBadAtlas
	}
	a.chunkData = b[tableEnd+keysLen:]
	a.offsets = make([]uint32, chunkCount+1)
	prev := uint32(0)
	for i := range a.offsets {
		o := le.Uint32(b[24+4*i:])
		if o < prev || int(o) > len(a.chunkData) {
			return nil, errBadAtlas
		}
		a.offsets[i], prev = o, o
	}
	zr := flate.NewReader(bytes.NewReader(b[tableEnd : tableEnd+keysLen]))
	t, err := io.ReadAll(io.LimitReader(zr, int64(keyCount*(1+maxEmojiSequence*3+2))+1))
	zr.Close()
	if err != nil || len(t) > keyCount*(1+maxEmojiSequence*3+2) {
		return nil, errBadAtlas
	}
	a.keys = make([][]rune, keyCount)
	a.keyGlyphs = make([]uint16, keyCount)
	a.keyText = make([]bool, keyCount)
	a.chunks = make([][]byte, chunkCount)
	cps := make([]rune, 0, keyCount*2)
	pos := 0
	for k := range keyCount {
		if pos >= len(t) {
			return nil, errBadAtlas
		}
		n := int(t[pos] & 0x7f)
		a.keyText[k] = t[pos]&0x80 != 0
		pos++
		if n == 0 || n > maxEmojiSequence || pos+n*3+2 > len(t) {
			return nil, errBadAtlas
		}
		start := len(cps)
		for range n {
			cp := u24(t[pos:])
			if cp > maxCP {
				return nil, errBadAtlas
			}
			cps = append(cps, cp)
			pos += 3
		}
		a.keys[k] = cps[start:len(cps):len(cps)]
		a.keyGlyphs[k] = le.Uint16(t[pos:])
		if int(a.keyGlyphs[k]) >= a.glyphs {
			return nil, errBadAtlas
		}
		pos += 2
	}
	return a, nil
}

func (a *emojiAtlas) find(cps []rune) (int, bool) {
	return slices.BinarySearchFunc(a.keys, cps, slices.Compare[[]rune])
}

// longest returns the glyph of the longest prefix of cps, of two code points or more, that is a key.
func (a *emojiAtlas) longest(cps []rune) (uint16, bool) {
	for n := len(cps); n >= 2; n-- {
		if k, ok := a.find(cps[:n]); ok {
			return a.keyGlyphs[k], true
		}
	}
	return 0, false
}

func isTone(cp rune) bool { return cp >= 0x1F3FB && cp <= 0x1F3FF }

// lookup returns the glyph for a grapheme's code points, ignoring FE0E and FE0F: the whole sequence, then the same
// without skin tones, then the longest prefix that matches, with tones and without, then the first code point alone.
// With presentation, a lone code point whose default presentation is text only matches when FE0F follows it.
func (a *emojiAtlas) lookup(cps []rune, presentation bool) (uint16, bool) {
	var buf, toneless [maxEmojiSequence]rune
	n := 0
	for _, cp := range cps {
		if cp == 0xFE0E || cp == 0xFE0F {
			continue
		}
		if n == len(buf) {
			break
		}
		buf[n] = cp
		n++
	}
	if n == 0 {
		return 0, false
	}
	m := 0
	for _, cp := range buf[:n] {
		if !isTone(cp) {
			toneless[m] = cp
			m++
		}
	}
	if n >= 2 {
		if k, ok := a.find(buf[:n]); ok {
			return a.keyGlyphs[k], true
		}
	}
	if m >= 2 && m < n {
		if k, ok := a.find(toneless[:m]); ok {
			return a.keyGlyphs[k], true
		}
	}
	if g, ok := a.longest(buf[:n]); ok {
		return g, true
	}
	if m < n {
		if g, ok := a.longest(toneless[:m]); ok {
			return g, true
		}
	}
	k, ok := a.find(buf[:1])
	if !ok {
		return 0, false
	}
	if presentation && a.keyText[k] && !(len(cps) > 1 && cps[1] == 0xFE0F) {
		return 0, false
	}
	return a.keyGlyphs[k], true
}

// pixels returns the premultiplied RGBA pixels of a glyph, size * size of them. Glyphs stay valid after later calls.
func (a *emojiAtlas) pixels(glyph uint16) ([]byte, error) {
	glyphBytes := a.size * a.size * 4
	c := int(glyph) / a.perChunk
	chunk := a.chunks[c]
	if chunk == nil {
		if a.chunkBytes > emojiChunkBudget {
			clear(a.chunks)
			a.chunkBytes = 0
		}
		count := min(a.perChunk, a.glyphs-c*a.perChunk)
		chunk = make([]byte, glyphBytes*count)
		zr := flate.NewReader(bytes.NewReader(a.chunkData[a.offsets[c]:a.offsets[c+1]]))
		_, err := io.ReadFull(zr, chunk)
		zr.Close()
		if err != nil {
			return nil, errBadAtlas
		}
		a.chunks[c] = chunk
		a.chunkBytes += len(chunk)
	}
	i := int(glyph) % a.perChunk
	return chunk[i*glyphBytes : (i+1)*glyphBytes], nil
}
