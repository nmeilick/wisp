package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"slices"
	"strings"
)

const (
	emojiSize     = 48
	emojiPerChunk = 64
	maxSequence   = 16
)

// emoji writes assets/emoji.bin, the color emoji atlas, from Noto Color Emoji and the Unicode emoji sequence files.
//
// It reads the font's color bitmaps (CBDT/CBLC), its cmap, and the ligatures of its GSUB, and keeps exactly the RGI
// emoji the two sequence files list, keyed by their code points with FE0E and FE0F left out. A ligature whose components
// come in another order than the Unicode sequence is matched by its set of code points. Each glyph is scaled to fit a
// 48x48 square by area averaging, premultiplied, and centred. The format, all integers little-endian:
//
//	"WISPEMJ1", uint16 size, uint16 glyphs, uint16 glyphs per chunk, uint16 chunks, uint32 keys, uint32 key bytes,
//	uint32 chunk offsets[chunks + 1], the key table (raw deflate), the chunks (raw deflate each).
//
// A key is a uint8 (its code point count; bit 7 marks a single code point whose default presentation is text), its
// code points as uint24, and its uint16 glyph. Keys are sorted by code points. A chunk holds `glyphs per chunk` glyphs
// (the last one fewer), each size * size premultiplied RGBA pixels. (PNG-style row filters and planar layouts both
// made the atlas larger.)
func (g *gen) emoji() error {
	fontData, err := g.fetch("NotoColorEmoji.ttf")
	if err != nil {
		return err
	}
	seqs, err := g.fetch("emoji-sequences.txt")
	if err != nil {
		return err
	}
	zwj, err := g.fetch("emoji-zwj-sequences.txt")
	if err != nil {
		return err
	}
	f, err := parseColorFont(fontData)
	if err != nil {
		return err
	}
	rgi := map[string]*rgiKey{}
	for _, text := range [][]byte{seqs, zwj} {
		if err := readRGI(rgi, string(text)); err != nil {
			return err
		}
	}

	type candidate struct {
		glyph     uint16
		sequence  string
		ambiguous bool
	}
	bySeq := map[string]uint16{}
	bySet := map[string]*candidate{}
	for _, lig := range f.ligatures {
		seq, err := f.sequenceOf(lig.components, 0)
		if err != nil {
			continue
		}
		stripped := strip(seq)
		if len(stripped) < 2 {
			continue
		}
		key := encodeKey(stripped)
		if _, ok := bySeq[key]; !ok {
			bySeq[key] = lig.glyph
		}
		set := encodeKey(sortedCopy(stripped))
		c, ok := bySet[set]
		if !ok {
			c = &candidate{glyph: lig.glyph, sequence: key}
			bySet[set] = c
		}
		if c.glyph != lig.glyph {
			c.ambiguous = true
		}
	}

	type key struct {
		cps   []rune
		glyph uint16 // the font's
		text  bool
		slot  uint16
	}
	var keys []key
	missing, reordered := 0, 0
	for k, r := range rgi {
		var glyph uint16
		ok := false
		if len(r.cps) == 1 {
			glyph, ok = f.cmap[r.cps[0]]
		} else if glyph, ok = bySeq[k]; !ok {
			if c := bySet[encodeKey(sortedCopy(r.cps))]; c != nil && !c.ambiguous {
				// A ligature that is another RGI sequence's glyph is not this one's.
				if _, other := rgi[c.sequence]; !other {
					glyph, ok = c.glyph, true
					reordered++
				}
			}
		}
		if !ok || f.bitmaps[glyph] == nil {
			missing++
			continue
		}
		keys = append(keys, key{cps: r.cps, glyph: glyph, text: r.text})
	}
	slices.SortFunc(keys, func(a, b key) int { return slices.Compare(a.cps, b.cps) })

	// Atlas slots in key order, so a base emoji and its skin tones share a chunk.
	slots := map[uint16]uint16{}
	var order []uint16
	for i := range keys {
		s, ok := slots[keys[i].glyph]
		if !ok {
			s = uint16(len(order))
			slots[keys[i].glyph] = s
			order = append(order, keys[i].glyph)
		}
		keys[i].slot = s
	}

	var chunks [][]byte
	var raw bytes.Buffer
	px := make([]byte, emojiSize*emojiSize*4)
	for i, gl := range order {
		img, err := png.Decode(bytes.NewReader(f.bitmaps[gl]))
		if err != nil {
			return fmt.Errorf("glyph %d: %w", gl, err)
		}
		clear(px)
		fit(img, emojiSize, px)
		raw.Write(px)
		if (i+1)%emojiPerChunk == 0 || i+1 == len(order) {
			chunks = append(chunks, rawDeflate(raw.Bytes()))
			raw.Reset()
		}
	}

	var table bytes.Buffer
	for _, k := range keys {
		if len(k.cps) > maxSequence {
			return fmt.Errorf("key %X is longer than %d code points", k.cps, maxSequence)
		}
		n := byte(len(k.cps))
		if k.text && len(k.cps) == 1 {
			n |= 0x80
		}
		table.WriteByte(n)
		for _, cp := range k.cps {
			put24(&table, cp)
		}
		binary.Write(&table, binary.LittleEndian, k.slot)
	}
	packedKeys := rawDeflate(table.Bytes())

	var out bytes.Buffer
	out.WriteString("WISPEMJ1")
	for _, v := range []uint16{emojiSize, uint16(len(order)), emojiPerChunk, uint16(len(chunks))} {
		binary.Write(&out, binary.LittleEndian, v)
	}
	binary.Write(&out, binary.LittleEndian, uint32(len(keys)))
	binary.Write(&out, binary.LittleEndian, uint32(len(packedKeys)))
	offset := uint32(0)
	binary.Write(&out, binary.LittleEndian, offset)
	for _, c := range chunks {
		offset += uint32(len(c))
		binary.Write(&out, binary.LittleEndian, offset)
	}
	out.Write(packedKeys)
	for _, c := range chunks {
		out.Write(c)
	}
	fmt.Printf("fontgen: emoji: %d keys (%d matched by reordering, %d missing), %d glyphs, %d chunks\n",
		len(keys), reordered, missing, len(order), len(chunks))
	if err := g.write("assets/emoji.bin", out.Bytes()); err != nil {
		return err
	}
	lic, err := g.fetch("noto-emoji-LICENSE")
	if err != nil {
		return err
	}
	return g.license("noto-emoji-LICENSE.txt", lic)
}

// fit scales img to fit a size x size square, keeping its aspect, by area averaging in premultiplied alpha, and
// centres it in out.
func fit(img image.Image, size int, out []byte) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	src := make([]byte, w*h*4)
	for y := range h {
		for x := range w {
			c := color.NRGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			copy(src[(y*w+x)*4:], []byte{c.R, c.G, c.B, c.A})
		}
	}
	scale := float64(size) / float64(max(w, h))
	dw := max(1, int(math.Round(float64(w)*scale)))
	dh := max(1, int(math.Round(float64(h)*scale)))
	ox, oy := (size-dw)/2, (size-dh)/2
	sx, sy := float64(w)/float64(dw), float64(h)/float64(dh)
	for y := range dh {
		y0 := float64(y) * sy
		y1 := y0 + sy
		for x := range dw {
			x0 := float64(x) * sx
			x1 := x0 + sx
			var acc [4]float64
			for iy := int(math.Floor(y0)); float64(iy) < y1 && iy < h; iy++ {
				fy := math.Min(y1, float64(iy+1)) - math.Max(y0, float64(iy))
				for ix := int(math.Floor(x0)); float64(ix) < x1 && ix < w; ix++ {
					fx := math.Min(x1, float64(ix+1)) - math.Max(x0, float64(ix))
					wt := fx * fy
					p := src[(iy*w+ix)*4:]
					alpha := float64(p[3]) / 255
					acc[0] += wt * float64(p[0]) * alpha
					acc[1] += wt * float64(p[1]) * alpha
					acc[2] += wt * float64(p[2]) * alpha
					acc[3] += wt * float64(p[3])
				}
			}
			area := sx * sy
			d := out[((oy+y)*size+ox+x)*4:]
			for c := range 4 {
				d[c] = byte(math.Min(255, math.Round(acc[c]/area)))
			}
		}
	}
}

type rgiKey struct {
	cps  []rune
	text bool
}

// readRGI adds the RGI emoji of a Unicode sequence file, keyed by encodeKey of their code points without FE0E and
// FE0F.
func readRGI(keys map[string]*rgiKey, text string) error {
	add := func(cps []rune, textDefault bool) {
		k := encodeKey(cps)
		if r, ok := keys[k]; ok {
			r.text = r.text && textDefault
			return
		}
		keys[k] = &rgiKey{cps: slices.Clone(cps), text: textDefault}
	}
	for n, line := range strings.Split(text, "\n") {
		body, _, _ := strings.Cut(line, "#")
		body = strings.TrimSpace(body)
		if body == "" {
			continue
		}
		fields := strings.Split(body, ";")
		if len(fields) < 2 {
			return fmt.Errorf("line %d: no type field", n+1)
		}
		points := strings.TrimSpace(fields[0])
		kind := strings.TrimSpace(fields[1])
		if lo, hi, ok := strings.Cut(points, ".."); ok {
			first, err1 := parseCP(lo)
			last, err2 := parseCP(hi)
			if err1 != nil || err2 != nil || last < first {
				return fmt.Errorf("line %d: bad range", n+1)
			}
			for cp := first; cp <= last; cp++ {
				add([]rune{cp}, false)
			}
			continue
		}
		var cps []rune
		for _, w := range strings.Fields(points) {
			cp, err := parseCP(w)
			if err != nil {
				return fmt.Errorf("line %d: %w", n+1, err)
			}
			cps = append(cps, cp)
		}
		if len(cps) == 0 {
			return fmt.Errorf("line %d: no code points", n+1)
		}
		// A Basic_Emoji listed as "X FE0F" has text presentation by default.
		textDefault := kind == "Basic_Emoji" && len(cps) == 2 && cps[1] == 0xFE0F
		add(strip(cps), textDefault)
	}
	return nil
}

func strip(cps []rune) []rune {
	var out []rune
	for _, cp := range cps {
		if cp != 0xFE0E && cp != 0xFE0F {
			out = append(out, cp)
		}
	}
	return out
}

func sortedCopy(cps []rune) []rune {
	out := slices.Clone(cps)
	slices.Sort(out)
	return out
}

func encodeKey(cps []rune) string {
	var b bytes.Buffer
	for _, cp := range cps {
		put24(&b, cp)
	}
	return b.String()
}

type ligature struct {
	glyph      uint16
	components []uint16
}

// colorFont holds the parts of an OpenType color bitmap font that the atlas needs.
type colorFont struct {
	data      []byte
	cmap      map[rune]uint16
	reverse   map[uint16]rune // the lowest code point of each glyph in the cmap
	ligatures []ligature
	bitmaps   map[uint16][]byte // glyph to the PNG of the largest strike
	resolved  map[uint16][]rune
}

var errBounds = errors.New("font offset out of bounds")

func parseColorFont(data []byte) (f *colorFont, err error) {
	f = &colorFont{data: data, cmap: map[rune]uint16{}, reverse: map[uint16]rune{}, bitmaps: map[uint16][]byte{},
		resolved: map[uint16][]rune{}}
	defer func() {
		if r := recover(); r != nil {
			if r != errBounds {
				panic(r)
			}
			err = errBounds
		}
	}()
	tables := map[string]int{}
	for _, tag := range []string{"cmap", "GSUB", "CBLC", "CBDT"} {
		off, ok := f.table(tag)
		if !ok {
			return nil, fmt.Errorf("the font has no %s table", tag)
		}
		tables[tag] = off
	}
	if err := f.readCmap(tables["cmap"]); err != nil {
		return nil, err
	}
	if err := f.readGSUB(tables["GSUB"]); err != nil {
		return nil, err
	}
	if err := f.readStrike(tables["CBLC"], tables["CBDT"]); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *colorFont) u16(off int) int {
	if off < 0 || off+2 > len(f.data) {
		panic(errBounds)
	}
	return int(binary.BigEndian.Uint16(f.data[off:]))
}

func (f *colorFont) u32(off int) int {
	if off < 0 || off+4 > len(f.data) {
		panic(errBounds)
	}
	return int(binary.BigEndian.Uint32(f.data[off:]))
}

func (f *colorFont) table(tag string) (int, bool) {
	for i := range f.u16(4) {
		rec := 12 + 16*i
		if rec+16 > len(f.data) {
			panic(errBounds)
		}
		if string(f.data[rec:rec+4]) == tag {
			return f.u32(rec + 8), true
		}
	}
	return 0, false
}

func (f *colorFont) readCmap(off int) error {
	sub := -1
	for i := range f.u16(off + 2) {
		s := off + f.u32(off+4+8*i+4)
		if f.u16(s) == 12 {
			sub = s
		}
	}
	if sub < 0 {
		return errors.New("the cmap has no format 12 subtable")
	}
	for g := range f.u32(sub + 12) {
		rec := sub + 16 + 12*g
		start, end, first := f.u32(rec), f.u32(rec+4), f.u32(rec+8)
		if end < start || end > maxCP {
			return errors.New("bad cmap group")
		}
		for cp := start; cp <= end; cp++ {
			gid := uint16(first + cp - start)
			f.cmap[rune(cp)] = gid
			if r, ok := f.reverse[gid]; !ok || rune(cp) < r {
				f.reverse[gid] = rune(cp)
			}
		}
	}
	return nil
}

func (f *colorFont) coverage(off int) ([]uint16, error) {
	var out []uint16
	switch f.u16(off) {
	case 1:
		for i := range f.u16(off + 2) {
			out = append(out, uint16(f.u16(off+4+2*i)))
		}
	case 2:
		for i := range f.u16(off + 2) {
			rec := off + 4 + 6*i
			start, end, index := f.u16(rec), f.u16(rec+2), f.u16(rec+4)
			if end < start {
				return nil, errors.New("bad coverage range")
			}
			if need := index + end - start + 1; len(out) < need {
				out = append(out, make([]uint16, need-len(out))...)
			}
			for gl := start; gl <= end; gl++ {
				out[index+gl-start] = uint16(gl)
			}
		}
	default:
		return nil, errors.New("unknown coverage format")
	}
	return out, nil
}

func (f *colorFont) readGSUB(off int) error {
	list := off + f.u16(off+8)
	for i := range f.u16(list) {
		lookup := list + f.u16(list+2+2*i)
		kind := f.u16(lookup)
		for j := range f.u16(lookup + 4) {
			sub := lookup + f.u16(lookup+6+2*j)
			t := kind
			if t == 7 {
				t = f.u16(sub + 2)
				sub += f.u32(sub + 4)
			}
			if t != 4 {
				continue
			}
			cov, err := f.coverage(sub + f.u16(sub+2))
			if err != nil {
				return err
			}
			sets := f.u16(sub + 4)
			if sets > len(cov) {
				return errors.New("ligature sets exceed the coverage")
			}
			for k := range sets {
				set := sub + f.u16(sub+6+2*k)
				for l := range f.u16(set) {
					lig := set + f.u16(set+2+2*l)
					count := f.u16(lig + 2)
					if count == 0 {
						return errors.New("empty ligature")
					}
					comps := make([]uint16, count)
					comps[0] = cov[k]
					for m := 1; m < count; m++ {
						comps[m] = uint16(f.u16(lig + 4 + 2*(m-1)))
					}
					f.ligatures = append(f.ligatures, ligature{glyph: uint16(f.u16(lig)), components: comps})
				}
			}
		}
	}
	return nil
}

// sequenceOf returns the code points a ligature's components stand for; components that are ligatures themselves
// expand to theirs.
func (f *colorFont) sequenceOf(components []uint16, depth int) ([]rune, error) {
	if depth > 8 {
		return nil, errors.New("ligatures nest too deeply")
	}
	var out []rune
	for _, gl := range components {
		if cp, ok := f.reverse[gl]; ok {
			out = append(out, cp)
			continue
		}
		if seq, ok := f.resolved[gl]; ok {
			out = append(out, seq...)
			continue
		}
		i := slices.IndexFunc(f.ligatures, func(l ligature) bool { return l.glyph == gl })
		if i < 0 {
			return nil, errors.New("unmapped component")
		}
		seq, err := f.sequenceOf(f.ligatures[i].components, depth+1)
		if err != nil {
			return nil, err
		}
		f.resolved[gl] = seq
		out = append(out, seq...)
	}
	return out, nil
}

func (f *colorFont) readStrike(cblc, cbdt int) error {
	sizes := f.u32(cblc + 4)
	if sizes == 0 {
		return errors.New("the CBLC has no strikes")
	}
	best, bestPPEM := 0, -1
	for s := range sizes {
		rec := cblc + 8 + 48*s
		if rec+48 > len(f.data) {
			return errors.New("truncated CBLC")
		}
		if ppem := int(f.data[rec+44]); ppem > bestPPEM {
			best, bestPPEM = rec, ppem
		}
	}
	array := cblc + f.u32(best)
	for i := range f.u32(best + 8) {
		first, last := f.u16(array+8*i), f.u16(array+8*i+2)
		sub := array + f.u32(array+8*i+4)
		indexFormat, imageFormat := f.u16(sub), f.u16(sub+2)
		imageBase := cbdt + f.u32(sub+4)
		if last < first {
			return errors.New("bad CBLC glyph range")
		}
		for gl := first; gl <= last; gl++ {
			k := gl - first
			var start, end int
			switch indexFormat {
			case 1:
				start, end = f.u32(sub+8+4*k), f.u32(sub+8+4*(k+1))
			case 3:
				start, end = f.u16(sub+8+2*k), f.u16(sub+8+2*(k+1))
			default:
				return fmt.Errorf("CBLC index format %d is not supported", indexFormat)
			}
			if end <= start {
				continue
			}
			at := imageBase + start
			var header int
			switch imageFormat {
			case 17:
				header = 5
			case 18:
				header = 8
			default:
				return fmt.Errorf("CBDT image format %d is not supported", imageFormat)
			}
			n := f.u32(at + header)
			pngStart := at + header + 4
			if pngStart+n > imageBase+end || pngStart+n > len(f.data) {
				return fmt.Errorf("CBDT image of glyph %d overruns", gl)
			}
			f.bitmaps[uint16(gl)] = f.data[pngStart : pngStart+n]
		}
	}
	return nil
}
