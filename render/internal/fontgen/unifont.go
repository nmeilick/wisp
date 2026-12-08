package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
)

// unifont writes assets/unifont.bin: deflate (see deflate) of a uint32 glyph count; each code point as a uint24 delta
// from the one before; a bitset of the wide (16x16) glyphs, LSB first; the left byte of every glyph's 16 rows; the
// right byte of every wide glyph's rows. Keeping the byte columns apart makes the data compress better. All integers
// are little-endian.
func (g *gen) unifont() error {
	type glyph struct {
		cp   rune
		rows []byte // 16 or 32 bytes
	}
	var glyphs []glyph
	parts := []struct {
		member   string
		min, max rune
	}{
		{"font/precompiled/unifont-18.0.01.hex", 0, 0xFFFF},
		{"font/precompiled/unifont_upper-18.0.01.hex", 0x1F000, 0x1FBFF},
	}
	for _, p := range parts {
		text, err := g.member("unifont-18.0.01.tar.gz", p.member)
		if err != nil {
			return err
		}
		for n, line := range strings.Split(string(text), "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line == "" {
				continue
			}
			cpText, digits, ok := strings.Cut(line, ":")
			cp, err := strconv.ParseUint(cpText, 16, 32)
			if !ok || err != nil || (len(digits) != 32 && len(digits) != 64) {
				return fmt.Errorf("%s line %d: bad glyph", p.member, n+1)
			}
			if rune(cp) < p.min || rune(cp) > p.max {
				continue
			}
			rows := make([]byte, len(digits)/2)
			if _, err := hexDecode(rows, digits); err != nil {
				return fmt.Errorf("%s line %d: %w", p.member, n+1, err)
			}
			if len(glyphs) > 0 && rune(cp) <= glyphs[len(glyphs)-1].cp {
				return fmt.Errorf("%s line %d: code points out of order", p.member, n+1)
			}
			glyphs = append(glyphs, glyph{rune(cp), rows})
		}
	}
	var raw bytes.Buffer
	binary.Write(&raw, binary.LittleEndian, uint32(len(glyphs)))
	prev := rune(0)
	for _, gl := range glyphs {
		d := uint32(gl.cp - prev)
		raw.Write([]byte{byte(d), byte(d >> 8), byte(d >> 16)})
		prev = gl.cp
	}
	bits := make([]byte, (len(glyphs)+7)/8)
	for i, gl := range glyphs {
		if len(gl.rows) == 32 {
			bits[i/8] |= 1 << (i % 8)
		}
	}
	raw.Write(bits)
	for _, gl := range glyphs {
		stride := len(gl.rows) / 16
		for row := range 16 {
			raw.WriteByte(gl.rows[row*stride])
		}
	}
	for _, gl := range glyphs {
		if len(gl.rows) == 32 {
			for row := range 16 {
				raw.WriteByte(gl.rows[row*2+1])
			}
		}
	}
	if err := g.write("assets/unifont.bin", deflate(raw.Bytes())); err != nil {
		return err
	}
	lic, err := g.member("unifont-18.0.01.tar.gz", "OFL-1.1.txt")
	if err != nil {
		return err
	}
	return g.license("unifont-OFL-1.1.txt", lic)
}

func hexDecode(dst []byte, s string) (int, error) {
	for i := range dst {
		v, err := strconv.ParseUint(s[2*i:2*i+2], 16, 8)
		if err != nil {
			return i, err
		}
		dst[i] = byte(v)
	}
	return len(dst), nil
}
