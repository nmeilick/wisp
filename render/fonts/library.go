package fonts

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Font sizes, in pixels, for TrueType faces.
const (
	MinSize     = 6
	MaxSize     = 64
	DefaultSize = 14
)

// Limits of a Library.
const (
	// MaxFaces is the most fonts one Settings may name, after "default" is expanded.
	MaxFaces = 16
	// maxFileSize bounds font files and what they unpack to.
	maxFileSize = 64 << 20
	// defaultGlyphCache is the default bound of rasterized glyphs kept.
	defaultGlyphCache = 16 << 20
	// defaultFileCache is the default bound of the bytes loaded font files hold; the fonts of one Chain must fit alone.
	defaultFileCache = 256 << 20
	// maxCachedFiles is the most font files kept loaded.
	maxCachedFiles = 32
)

// Pack returns the font pack this binary was built with: "small" (Unifont and the emoji atlas), "medium" (also
// JetBrains Mono; build tag wisp_fonts_medium), or "full" (also JuliaMono, Symbols Nerd Font Mono, and Noto Sans Mono
// CJK SC; build tag wisp_fonts_full).
func Pack() string { return packName }

// Builtins returns the names of the built-in fonts of this build, in the order "default" lists them.
func Builtins() []string {
	var names []string
	for _, f := range packFamilies() {
		names = append(names, f.name)
	}
	return append(names, "unifont")
}

// builtinFamily is a built-in TrueType font: its faces in ttStyle order, deflated unless stored.
type builtinFamily struct {
	name   string
	blobs  [4][]byte
	stored bool
}

// Config configures a Library. The zero value is ready to use.
type Config struct {
	// AllowFiles lets Settings name font files by absolute path. Leave it off where the settings come from someone
	// who may not read this machine's files.
	AllowFiles bool
	// GlyphCacheBytes bounds the rasterized glyphs kept between renders; 0 means 16 MiB. When the bound is passed, the
	// cache starts over.
	GlyphCacheBytes int64
	// FileCacheBytes bounds what loaded font files hold; 0 means 256 MiB. The least recently used files are dropped
	// first; the fonts of one Settings must fit alone.
	FileCacheBytes int64
}

// Settings name the fonts of a render.
type Settings struct {
	// Fonts lists, in order of preference, built-in names (see Builtins), "default" (every built-in font of this
	// build), "bitmap" (the same as setting Bitmap), and absolute paths of font files: .hex and .psf bitmap fonts;
	// .bdf, .pcf, and .otb bitmap fonts of fixed sizes, of which the size nearest Size is drawn, if it is within four
	// times Size either way; and .ttf, .otf, and .ttc TrueType and OpenType fonts (file.ttc#N picks face N of a
	// collection). Files may be gzip-compressed (.psf.gz, .pcf.gz, and so on). Empty means "default".
	Fonts []string
	// Bitmap leaves out every TrueType and OpenType outline face; bitmap fonts of every format stay.
	Bitmap bool
	// Size is the size of TrueType faces in pixels, MinSize to MaxSize; 0 means DefaultSize. Bitmap fonts keep their
	// size.
	Size int
}

// Library loads fonts and keeps loaded faces and rasterized glyphs between renders. It reads its built-in fonts on
// first use. A Library is safe for concurrent use; the Chains it makes are not.
type Library struct {
	cfg Config

	mu         sync.Mutex
	unifont    *bitmapFace
	atlas      *emojiAtlas
	atlasErr   error
	marks      markTables
	marksRead  bool
	families   map[string]*ttFamily
	files      map[string]*loadedFile
	fileBytes  int64
	nextID     uint32
	generation uint64
	glyphs     map[glyphKey]*Glyph
	glyphBytes int64
}

// loadedFile is a font file kept loaded.
type loadedFile struct {
	bitmap     *bitmapFace
	tt         *ttFamily
	strike     *strikeFont
	id         uint32
	modTime    time.Time
	size       int64
	bytes      int64  // what it holds in memory, unpacked
	generation uint64 // the resolve that used it last
}

// Sources of glyphs in cache keys.
const (
	drawnID       = 0
	emojiID       = 1
	unifontID     = 2
	firstBuiltin  = 3 // built-in TrueType families take firstBuiltin + their index
	firstFileID   = 16
	replacementCP = 0xFFFD
)

// NewLibrary returns a Library. It reads nothing until it is first used.
func NewLibrary(c Config) *Library {
	if c.GlyphCacheBytes <= 0 {
		c.GlyphCacheBytes = defaultGlyphCache
	}
	if c.FileCacheBytes <= 0 {
		c.FileCacheBytes = defaultFileCache
	}
	return &Library{cfg: c, families: map[string]*ttFamily{}, files: map[string]*loadedFile{},
		glyphs: map[glyphKey]*Glyph{}, nextID: firstFileID}
}

func (l *Library) unifontFace() (*bitmapFace, error) {
	if l.unifont == nil {
		f, err := decodeUnifont(unifontBlob)
		if err != nil {
			return nil, err
		}
		l.unifont = f
	}
	return l.unifont, nil
}

func (l *Library) emojiAtlas() *emojiAtlas {
	if l.atlas == nil && l.atlasErr == nil {
		l.atlas, l.atlasErr = openEmojiAtlas(emojiBlob)
	}
	return l.atlas
}

func (l *Library) markTables() markTables {
	if !l.marksRead {
		l.marks = newMarkTables(marksBlob)
		l.marksRead = true
	}
	return l.marks
}

// builtinFamily opens a built-in TrueType family on first use.
func (l *Library) builtinFamily(name string) (*ttFamily, error) {
	if f := l.families[name]; f != nil {
		return f, nil
	}
	for _, b := range packFamilies() {
		if b.name == name {
			f, err := openBuiltinFamily(b.blobs, b.stored)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			l.families[name] = f
			return f, nil
		}
	}
	return nil, fmt.Errorf("%s: not a built-in font of this build", name)
}

func builtinIndex(name string) int {
	return slices.IndexFunc(packFamilies(), func(b builtinFamily) bool { return b.name == name })
}

// IsPath reports whether a font list entry names a file rather than a built-in font: it holds a path separator or a
// dot, or starts with "~".
func IsPath(entry string) bool {
	return strings.ContainsAny(entry, `/\.`) || strings.HasPrefix(entry, "~")
}

type fileKind int

const (
	kindUnknown fileKind = iota
	kindBitmap
	kindTrueType
	kindStrike
)

// kindOf returns the kind of font a file is, by its name.
func kindOf(path string) fileKind {
	name := strings.ToLower(filepath.Base(path))
	for _, ext := range []string{".hex", ".psf", ".psf.gz"} {
		if strings.HasSuffix(name, ext) {
			return kindBitmap
		}
	}
	for _, ext := range []string{".ttf", ".otf", ".ttc", ".ttf.gz", ".otf.gz"} {
		if strings.HasSuffix(name, ext) {
			return kindTrueType
		}
	}
	for _, ext := range []string{".bdf", ".pcf", ".otb", ".bdf.gz", ".pcf.gz", ".otb.gz"} {
		if strings.HasSuffix(name, ext) {
			return kindStrike
		}
	}
	return kindUnknown
}

// splitIndex splits "file.ttc#N" into the file and the face number.
func splitIndex(entry string) (string, int, error) {
	i := strings.LastIndexByte(entry, '#')
	if i < 0 || !strings.HasSuffix(strings.ToLower(entry[:i]), ".ttc") {
		return entry, 0, nil
	}
	n, err := strconv.ParseUint(entry[i+1:], 10, 16)
	if err != nil {
		return "", 0, fmt.Errorf("%s: the face number after # is not a number below 65536", entry)
	}
	return entry[:i], int(n), nil
}

// Chain returns the fonts of s, ready to pick and rasterize glyphs.
func (l *Library) Chain(s Settings) (*Chain, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.generation++
	if s.Size != 0 && (s.Size < MinSize || s.Size > MaxSize) {
		return nil, fmt.Errorf("font size %d is outside %d..%d", s.Size, MinSize, MaxSize)
	}
	c := &Chain{lib: l, size: DefaultSize, cellW: 8, cellH: 16, baseline: -1}
	if s.Size != 0 {
		c.size = s.Size
	}
	requested := s.Fonts
	if len(requested) == 0 {
		requested = []string{"default"}
	}
	bitmapOnly := s.Bitmap
	count := 0
	for _, e := range requested {
		switch e {
		case "bitmap":
			bitmapOnly = true
		case "default":
			count += len(Builtins())
		default:
			count++
		}
	}
	if count > MaxFaces {
		return nil, fmt.Errorf("%d fonts given; at most %d", count, MaxFaces)
	}
	unifont, err := l.unifontFace()
	if err != nil {
		return nil, err
	}
	withUnifont := false
	addBuiltin := func(name string) error {
		if name == "unifont" {
			withUnifont = true
			c.add(chainEntry{bitmap: unifont, id: unifontID, name: name})
			return nil
		}
		if bitmapOnly {
			return nil
		}
		e := chainEntry{builtin: name, id: uint32(firstBuiltin + builtinIndex(name)), name: name}
		// The first face sets the cell, so it is opened now.
		if c.n == 0 {
			fam, err := l.builtinFamily(name)
			if err != nil {
				return err
			}
			e.tt, e.builtin = fam, ""
		}
		c.add(e)
		return nil
	}
	for i, entry := range requested {
		switch {
		case entry == "default":
			for _, b := range Builtins() {
				if err := addBuiltin(b); err != nil {
					return nil, err
				}
			}
		case entry == "bitmap":
		case slices.Contains(Builtins(), entry):
			if err := addBuiltin(entry); err != nil {
				return nil, err
			}
		case slices.Contains([]string{"jetbrains", "julia", "nerd", "cjk"}, entry):
			if bitmapOnly {
				continue
			}
			tags := "wisp_fonts_full"
			if entry == "jetbrains" {
				tags = "wisp_fonts_medium or wisp_fonts_full"
			}
			return nil, fmt.Errorf("this build (font pack %s) does not include %s; build with -tags %s", packName, entry, tags)
		default:
			if !filepath.IsAbs(entry) {
				return nil, fmt.Errorf("font %d, %q: not a built-in name (%s, default, bitmap) or an absolute path", i+1,
					entry, strings.Join(Builtins(), ", "))
			}
			path, _, err := splitIndex(entry)
			if err != nil {
				return nil, err
			}
			kind := kindOf(path)
			switch kind {
			case kindUnknown:
				return nil, fmt.Errorf("%s: unsupported font format (want .hex, .psf, .psf.gz, .bdf, .pcf, .otb, .ttf, .otf, or .ttc)", entry)
			case kindTrueType, kindStrike:
				if bitmapOnly && kind == kindTrueType {
					continue
				}
			}
			f, err := l.loadFile(entry, kind)
			if err != nil {
				return nil, err
			}
			c.add(chainEntry{bitmap: f.bitmap, tt: f.tt, strike: f.strike, id: f.id, name: entry})
		}
	}
	if !withUnifont {
		c.closing = unifont
	}
	for i := range c.entries[:c.n] {
		e := &c.entries[i]
		if e.tt != nil {
			if err := e.tt.regular().setSize(c.size); err != nil {
				return nil, fmt.Errorf("%s: unusable at %d pixels (no size, or broken metrics)", e.name, c.size)
			}
		}
		if e.strike != nil {
			si, err := e.strike.pick(c.size)
			if err != nil {
				return nil, farSizeError(e.name, e.strike, c.size)
			}
			if e.m, err = e.strike.metrics(si); err != nil {
				return nil, fmt.Errorf("%s: unusable at %d pixels (broken metrics)", e.name, e.strike.strikes[si].ppem)
			}
			e.si = si
		}
	}
	// The first face sets the cell.
	if c.n > 0 {
		switch e := c.entries[0]; {
		case e.bitmap != nil:
			c.cellW, c.cellH = e.bitmap.width, e.bitmap.height
		case e.tt != nil:
			m := e.tt.regular().m
			c.cellW, c.cellH, c.baseline = m.width, m.height, m.baseline
		case e.strike != nil:
			c.cellW, c.cellH, c.baseline = e.m.width, e.m.height, e.m.baseline
		}
	}
	return c, nil
}

// loadFile returns a font file, from the cache unless the file changed.
func (l *Library) loadFile(entry string, kind fileKind) (*loadedFile, error) {
	if !l.cfg.AllowFiles {
		return nil, fmt.Errorf("%s: font files are not allowed here", entry)
	}
	path, index, err := splitIndex(entry)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%s: cannot read it: %w", entry, err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", entry)
	}
	if hit := l.files[entry]; hit != nil {
		// A chain of this resolve may hold the face already: keep it.
		if hit.generation == l.generation || (hit.modTime.Equal(st.ModTime()) && hit.size == st.Size()) {
			hit.generation = l.generation
			return hit, nil
		}
		l.dropFile(entry)
	}
	if st.Size() > maxFileSize {
		return nil, fmt.Errorf("%s: larger than 64 MiB", entry)
	}
	if !l.makeRoom(st.Size()) {
		return nil, fmt.Errorf("%s: with the other fonts of these settings it would hold more than %d MiB", entry,
			l.cfg.FileCacheBytes>>20)
	}
	data, modTime, err := readFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: cannot read it: %w", entry, err)
	}
	f := &loadedFile{id: l.nextID, modTime: modTime, size: int64(len(data)), generation: l.generation}
	switch kind {
	case kindBitmap:
		face, err := parseBitmap(path, data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry, err)
		}
		f.bitmap, f.bytes = face, face.size()
	case kindTrueType, kindStrike:
		if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
			if data, err = gunzip(data, maxFileSize); err != nil {
				return nil, fmt.Errorf("%s: %w", entry, err)
			}
		}
		if kind == kindStrike || hasStrikesOnly(data) {
			sf, err := parseStrikeFont(data)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", entry, err)
			}
			f.strike, f.bytes = sf, int64(len(data))+sf.bytes
			break
		}
		face, err := openTTFace(data, index)
		if err != nil {
			return nil, fmt.Errorf("%s: cannot read the font: %w", entry, err)
		}
		f.tt, f.bytes = &ttFamily{faces: [4]*ttFace{face}}, int64(len(data))
	}
	if !l.makeRoom(f.bytes) {
		return nil, fmt.Errorf("%s: with the other fonts of these settings it would hold more than %d MiB", entry,
			l.cfg.FileCacheBytes>>20)
	}
	l.nextID++
	l.files[entry] = f
	l.fileBytes += f.bytes
	return f, nil
}

func readFile(path string) ([]byte, time.Time, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	if !st.Mode().IsRegular() {
		return nil, time.Time{}, errors.New("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxFileSize+1))
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(data) > maxFileSize {
		return nil, time.Time{}, errors.New("larger than 64 MiB")
	}
	return data, st.ModTime(), nil
}

func (l *Library) dropFile(entry string) {
	if f := l.files[entry]; f != nil {
		l.fileBytes -= f.bytes
		delete(l.files, entry)
	}
}

// makeRoom drops the least recently used files that no chain of this resolve holds until one more file and need more
// bytes fit; false when the files of this resolve leave no room. Chains made earlier keep the faces they hold.
func (l *Library) makeRoom(need int64) bool {
	for len(l.files) >= maxCachedFiles || l.fileBytes+need > l.cfg.FileCacheBytes {
		oldest, gen := "", l.generation
		for k, f := range l.files {
			if f.generation < gen {
				oldest, gen = k, f.generation
			}
		}
		if oldest == "" {
			return false
		}
		l.dropFile(oldest)
	}
	return true
}

// glyphKey identifies a rasterized glyph.
type glyphKey struct {
	source        uint32
	code          uint32
	width, height uint16
	bold, italic  bool
	// squeeze: bitmap glyphs, whether a wide glyph is squeezed into one cell.
	squeeze bool
	// TrueType glyphs: the font size and the baseline in the box, and whether the glyph is a mark centred over its
	// base.
	size     uint16
	baseline int32
	mark     bool
}

// cached returns the cached glyph for k, rasterized by raster on a miss. Callers hold l.mu.
func (l *Library) cached(k glyphKey, raster func() *Glyph) *Glyph {
	if g, ok := l.glyphs[k]; ok {
		return g
	}
	if l.glyphBytes > l.cfg.GlyphCacheBytes {
		clear(l.glyphs)
		l.glyphBytes = 0
	}
	g := raster()
	if g == nil {
		return nil
	}
	l.glyphBytes += int64(len(g.Data)) + 64
	l.glyphs[k] = g
	return g
}

// parseStrikeFont parses a BDF, PCF, or OpenType bitmap font, told apart by their contents.
func parseStrikeFont(data []byte) (*strikeFont, error) {
	switch {
	case bytes.HasPrefix(data, []byte("STARTFONT")):
		return parseBDF(data)
	case bytes.HasPrefix(data, []byte("\x01fcp")):
		return parsePCF(data)
	}
	return parseOTB(data)
}
