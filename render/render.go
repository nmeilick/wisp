package render

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/render/fonts"
)

// MaxImageBytes bounds the RGBA pixels of one render, after scaling: 128 MiB.
const MaxImageBytes = 128 << 20

// pngLevel is the zlib level of PNGs: the fastest, and on terminal screens within a few percent of level 3.
const pngLevel = 1

// MaxScale is the largest Options.Scale.
const MaxScale = 4

// ErrTooLarge reports a render whose pixels would pass MaxImageBytes.
var ErrTooLarge = errors.New("render: the image would be larger than 128 MiB")

// Options control a render. The zero value renders the whole grid with the default fonts and the grid's own colors.
type Options struct {
	// Fonts is the library that loads fonts and keeps glyphs between renders. Share one across renders: nil means a new
	// library for this render alone, which reads the built-in fonts again.
	Fonts *fonts.Library
	// Font names the fonts and their size.
	Font fonts.Settings
	// Cols and Rows are the terminal size in cells (api.Screen.Cols and Rows). Zero means the extent of the grid's
	// content, at least one cell.
	Cols, Rows int
	// Region crops the render to a rectangle of the rendered rows, counting from 1. The rendered rows are the visible
	// screen, preceded by the history rows (row 0 and below) the grid holds, so with history Region is not the
	// visible-screen rectangle that api.ViewSpec.Region describes: offset its row by the history rows.
	Region *api.Region
	// Cursor, when not nil, is drawn at its row and column of the visible screen in its style.
	Cursor *api.Cursor
	// Theme, when not nil, replaces the grid's colors entirely.
	Theme *Theme
	// Scale enlarges the image by a whole factor, 1 to MaxScale, each pixel a square; 0 means 1.
	Scale int
	// Padding is a border of background color around the cells, in pixels before scaling.
	Padding int
}

// PNG renders g as a PNG to w.
func PNG(w io.Writer, g api.Grid, o Options) error {
	img, err := Image(g, o)
	if err != nil {
		return err
	}
	return encodePNG(w, img, pngLevel)
}

// Screen renders a screen taken with format grid as a PNG to w, at the screen's size. The cursor is drawn only when
// o.Cursor is set; pass &s.Cursor to draw the screen's own.
func Screen(w io.Writer, s *api.Screen, o Options) error {
	if s.Grid == nil {
		return errors.New("render: the screen has no grid (take it with format grid)")
	}
	o.Cols, o.Rows = s.Cols, s.Rows
	return PNG(w, *s.Grid, o)
}

// cell is one cell of the rendered area.
type cell struct {
	r     rune   // the code point, when text is empty
	text  string // a grapheme of several code points
	style int
	wide  uint8 // cellNarrow, cellHead, or cellTail
}

const (
	cellNarrow uint8 = iota
	cellHead
	cellTail
)

// area is the grid laid out as cells: rows top to bottom from row top of the grid.
type area struct {
	cols, rows int
	top        int64 // the grid row of the first area row
	cells      []cell
}

// Bounds of the area a grid lays out to.
const (
	maxCols  = 1 << 16
	maxRows  = 1 << 20
	maxCells = 1 << 22
)

// extent returns the columns and rows of the area g lays out to, and the grid row of its first row: the given size
// (or the extent of the content when zero), preceded by the history rows g holds.
func extent(g *api.Grid, cols, rows int) (int, int, int64, error) {
	top := int64(1)
	maxRow, maxCol := int64(0), 0
	for _, l := range g.Lines {
		if l.Row < -maxRows || l.Row > maxRows {
			return 0, 0, 0, ErrTooLarge
		}
		top = min(top, l.Row)
		maxRow = max(maxRow, l.Row)
		for _, r := range l.Runs {
			n := r.Cells
			if n <= 0 {
				n = utf8.RuneCountInString(r.Text)
			}
			if r.Col >= 1 && r.Col <= maxCols {
				maxCol = max(maxCol, r.Col+min(n, maxCols)-1)
			}
		}
	}
	if cols <= 0 {
		cols = max(1, maxCol)
	}
	if rows <= 0 {
		rows = int(max(1, maxRow))
	}
	if cols > maxCols || rows > maxRows {
		return 0, 0, 0, ErrTooLarge
	}
	n := int64(rows) - top + 1
	if n > maxRows || int64(cols)*n > maxCells {
		return 0, 0, 0, ErrTooLarge
	}
	return cols, int(n), top, nil
}

// layout lays g out as cols x n cells from grid row top (see extent).
func layout(g *api.Grid, cols, n int, top int64) (*area, error) {
	a := &area{cols: cols, rows: n, top: top, cells: make([]cell, cols*n)}
	for _, l := range g.Lines {
		y := l.Row - top
		if y < 0 || y >= int64(n) {
			continue
		}
		row := a.cells[int(y)*cols : int(y+1)*cols]
		for _, r := range l.Runs {
			if r.Style < 0 || r.Style >= len(g.Styles) {
				return nil, fmt.Errorf("render: line %d refers to style %d of %d", l.Row, r.Style, len(g.Styles))
			}
			x := r.Col - 1
			if r.Cells > 0 {
				if x < 0 || x >= cols {
					continue
				}
				c := cell{style: r.Style}
				if first, size := utf8.DecodeRuneInString(r.Text); size == len(r.Text) && size > 0 {
					c.r = first
				} else {
					c.text = r.Text
				}
				if r.Cells >= 2 {
					// A head without room for its tail shows only its background.
					c.wide = cellHead
					if x+1 < cols {
						row[x+1] = cell{style: r.Style, wide: cellTail}
					}
				}
				row[x] = c
				continue
			}
			for _, cp := range r.Text {
				if x >= 0 && x < cols {
					row[x] = cell{r: cp, style: r.Style}
				}
				x++
			}
		}
	}
	return a, nil
}

// Image renders g as an opaque RGBA image.
func Image(g api.Grid, o Options) (*image.RGBA, error) {
	scale := o.Scale
	if scale == 0 {
		scale = 1
	}
	if scale < 1 || scale > MaxScale {
		return nil, fmt.Errorf("render: scale %d is outside 1..%d", o.Scale, MaxScale)
	}
	if o.Padding < 0 || o.Padding > 1024 {
		return nil, fmt.Errorf("render: padding %d is outside 0..1024", o.Padding)
	}
	lib := o.Fonts
	if lib == nil {
		lib = fonts.NewLibrary(fonts.Config{})
	}
	chain, err := lib.Chain(o.Font)
	if err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}
	if len(g.Styles) == 0 {
		g.Styles = []api.Style{{}}
	}
	acols, arows, top, err := extent(&g, o.Cols, o.Rows)
	if err != nil {
		return nil, err
	}
	x0, y0, cols, rows := 0, 0, acols, arows
	if r := o.Region; r != nil {
		if r.Row < 1 || r.Col < 1 || r.Rows < 1 || r.Cols < 1 || r.Row > arows || r.Col > acols {
			return nil, fmt.Errorf("render: region %d:%d:%d:%d is outside the %dx%d screen", r.Row, r.Col, r.Rows, r.Cols,
				acols, arows)
		}
		x0, y0 = r.Col-1, r.Row-1
		cols, rows = min(r.Cols, acols-x0), min(r.Rows, arows-y0)
	}
	cw, ch := chain.Cell()
	pad := o.Padding
	width, height := int64(cols*cw+2*pad), int64(rows*ch+2*pad)
	if width*height*4*int64(scale*scale) > MaxImageBytes {
		return nil, ErrTooLarge
	}
	a, err := layout(&g, acols, arows, top)
	if err != nil {
		return nil, err
	}
	theme := gridTheme(g.Colors)
	if o.Theme != nil {
		theme = *o.Theme
	}
	if g.Reverse {
		theme.Fg, theme.Bg = theme.Bg, theme.Fg
	}
	p := &painter{
		img:   image.NewRGBA(image.Rect(0, 0, int(width), int(height))),
		theme: &theme,
		chain: chain,
		g:     &g,
		a:     a,
		cw:    cw,
		ch:    ch,
		line:  max(1, ch/16),
	}
	p.rect(0, 0, int(width), int(height), theme.Bg)
	for ry := range rows {
		for rx := range cols {
			p.cell(x0, y0, cols, rx, ry, pad)
		}
	}
	if c := o.Cursor; c != nil {
		p.cursor(c, x0, y0, cols, rows, pad)
	}
	if scale == 1 {
		return p.img, nil
	}
	return scaleNearest(p.img, scale), nil
}

// painter draws an area into an image.
type painter struct {
	img    *image.RGBA
	theme  *Theme
	chain  *fonts.Chain
	g      *api.Grid
	a      *area
	cw, ch int
	line   int // the thickness of underlines and strokes
	cps    []rune
}

// colors returns the foreground and background of a cell's style, after bold brightening, inverse, and faint.
func (p *painter) colors(st *api.Style) (fg, bg color.RGBA) {
	t := p.theme
	fg = t.Fg
	if i, ok := st.Fg.Palette(); ok {
		if st.Bold && i < 8 {
			i += 8
		}
		fg = t.Palette[i]
	} else {
		fg = t.resolve(st.Fg, fg)
	}
	bg = t.resolve(st.Bg, t.Bg)
	if st.Inverse {
		fg, bg = bg, fg
	}
	if st.Faint {
		fg = midpoint(fg, bg)
	}
	return fg, bg
}

func midpoint(a, b color.RGBA) color.RGBA {
	return color.RGBA{R: uint8((int(a.R) + int(b.R)) / 2), G: uint8((int(a.G) + int(b.G)) / 2),
		B: uint8((int(a.B) + int(b.B)) / 2), A: 255}
}

// span returns the width in cells of the cell at area column x, within the rendered columns x0 to x0+cols.
func (p *painter) span(row []cell, x, x0, cols int) int {
	if row[x].wide == cellHead && x+1 < x0+cols && row[x+1].wide == cellTail {
		return 2
	}
	return 1
}

// codePoints returns the code points of a cell.
func (p *painter) codePoints(c *cell) []rune {
	p.cps = p.cps[:0]
	if c.text == "" {
		if c.r != 0 && c.r != ' ' {
			p.cps = append(p.cps, c.r)
		}
		return p.cps
	}
	for _, cp := range c.text {
		if cp != 0 {
			p.cps = append(p.cps, cp)
		}
	}
	return p.cps
}

// cell draws the cell at column rx and row ry of the rendered region, which starts at area column x0 and row y0.
func (p *painter) cell(x0, y0, cols, rx, ry, pad int) {
	row := p.a.cells[(y0+ry)*p.a.cols : (y0+ry+1)*p.a.cols]
	x := x0 + rx
	c := &row[x]
	// A tail whose head is drawn belongs to the head.
	if c.wide == cellTail && rx > 0 && row[x-1].wide == cellHead {
		return
	}
	st := &p.g.Styles[c.style]
	fg, bg := p.colors(st)
	n := p.span(row, x, x0, cols)
	w := n * p.cw
	px, py := pad+rx*p.cw, pad+ry*p.ch
	p.rect(px, py, w, p.ch, bg)
	// Halves of wide characters cut off by the region, and invisible cells, show only their background.
	if c.wide == cellTail || (c.wide == cellHead && n == 1) || st.Invisible {
		return
	}
	if cps := p.codePoints(c); len(cps) > 0 {
		for _, g := range p.chain.Glyphs(cps, n, fonts.Style{Bold: st.Bold, Italic: st.Italic}) {
			p.glyph(px, py, g, fg)
		}
	}
	lineColor := p.theme.resolve(st.UnderlineColor, fg)
	p.underline(px, py, w, st.Underline, lineColor)
	if st.Strikethrough {
		p.rect(px, py+p.ch/2, w, p.line, fg)
	}
	if st.Overline {
		p.rect(px, py+min(p.line, max(0, p.ch-p.line)), w, p.line, fg)
	}
}

func (p *painter) underline(x0, y0, w int, kind api.Underline, c color.RGBA) {
	line, ch := p.line, p.ch
	low := y0 + max(0, ch-2*line)
	switch kind {
	case api.UnderlineSingle:
		p.rect(x0, low, w, line, c)
	case api.UnderlineDouble:
		p.rect(x0, y0+max(0, ch-3*line), w, line, c)
		p.rect(x0, y0+max(0, ch-line), w, line, c)
	case api.UnderlineCurly:
		for x := range w {
			y := low + ((x/line)&1)*line
			p.rect(x0+x, y, 1, line, c)
		}
	case api.UnderlineDotted:
		for x := range w {
			if (x/line)&1 == 0 {
				p.rect(x0+x, low, 1, line, c)
			}
		}
	case api.UnderlineDashed:
		for x := range w {
			if (x/line)%4 < 3 {
				p.rect(x0+x, low, 1, line, c)
			}
		}
	}
}

// cursor draws the cursor, if it is within the rendered region.
func (p *painter) cursor(cur *api.Cursor, x0, y0, cols, rows, pad int) {
	ay := int(int64(cur.Row) - p.a.top)
	ax := cur.Col - 1
	if ax < x0 || ax >= x0+cols || ay < y0 || ay >= y0+rows {
		return
	}
	row := p.a.cells[ay*p.a.cols : (ay+1)*p.a.cols]
	if row[ax].wide == cellTail && ax > x0 {
		ax--
	}
	c := &row[ax]
	n := p.span(row, ax, x0, cols)
	w := n * p.cw
	px, py := pad+(ax-x0)*p.cw, pad+(ay-y0)*p.ch
	color := p.theme.Cursor
	if color.A == 0 {
		color = p.theme.Fg
	}
	switch cur.Style {
	case api.CursorBar:
		p.rect(px, py, max(1, min(p.cw, p.ch/8)), p.ch, color)
	case api.CursorUnderline:
		h := max(1, min(p.ch, p.ch/8))
		p.rect(px, py+p.ch-h, w, h, color)
	default:
		p.rect(px, py, w, p.ch, color)
		st := &p.g.Styles[c.style]
		if c.wide == cellTail || st.Invisible {
			return
		}
		text := p.theme.Bg
		if color == p.theme.Bg {
			text = p.theme.Fg
		}
		if cps := p.codePoints(c); len(cps) > 0 {
			for _, g := range p.chain.Glyphs(cps, n, fonts.Style{Bold: st.Bold, Italic: st.Italic}) {
				p.glyph(px, py, g, text)
			}
		}
	}
}

// rect fills a rectangle, clipped to the image.
func (p *painter) rect(x0, y0, w, h int, c color.RGBA) {
	b := p.img.Rect
	x1, y1 := min(x0+w, b.Max.X), min(y0+h, b.Max.Y)
	x0, y0 = max(x0, 0), max(y0, 0)
	if x0 >= x1 || y0 >= y1 {
		return
	}
	pix, stride := p.img.Pix, p.img.Stride
	first := pix[y0*stride+x0*4 : y0*stride+x1*4]
	for i := 0; i < len(first); i += 4 {
		first[i], first[i+1], first[i+2], first[i+3] = c.R, c.G, c.B, 255
	}
	for y := y0 + 1; y < y1; y++ {
		copy(pix[y*stride+x0*4:y*stride+x1*4], first)
	}
}

// glyph draws g in color fg into the box at (x0, y0).
func (p *painter) glyph(x0, y0 int, g *fonts.Glyph, fg color.RGBA) {
	gx, gy := x0+g.X, y0+g.Y
	b := p.img.Rect
	if gx >= b.Max.X || gy >= b.Max.Y || gx < 0 || gy < 0 {
		return
	}
	w, h := min(g.Width, b.Max.X-gx), min(g.Height, b.Max.Y-gy)
	pix, stride := p.img.Pix, p.img.Stride
	for dy := range h {
		src := g.Data[dy*g.Stride:]
		out := pix[(gy+dy)*stride+gx*4:]
		switch g.Format {
		case fonts.Mono:
			for x := range w {
				if src[x/8]&(0x80>>(x%8)) != 0 {
					o := out[x*4 : x*4+4]
					o[0], o[1], o[2] = fg.R, fg.G, fg.B
				}
			}
		case fonts.Alpha:
			for x, a := range src[:w] {
				if a == 0 {
					continue
				}
				o := out[x*4 : x*4+4]
				if a == 255 {
					o[0], o[1], o[2] = fg.R, fg.G, fg.B
					continue
				}
				inv := 255 - uint32(a)
				o[0] = uint8((uint32(fg.R)*uint32(a) + uint32(o[0])*inv + 127) / 255)
				o[1] = uint8((uint32(fg.G)*uint32(a) + uint32(o[1])*inv + 127) / 255)
				o[2] = uint8((uint32(fg.B)*uint32(a) + uint32(o[2])*inv + 127) / 255)
			}
		case fonts.RGBA:
			for x := range w {
				s := src[x*4 : x*4+4]
				if s[3] == 0 {
					continue
				}
				o := out[x*4 : x*4+4]
				if s[3] == 255 {
					o[0], o[1], o[2] = s[0], s[1], s[2]
					continue
				}
				inv := 255 - uint32(s[3])
				o[0] = uint8(min(255, uint32(s[0])+(uint32(o[0])*inv+127)/255))
				o[1] = uint8(min(255, uint32(s[1])+(uint32(o[1])*inv+127)/255))
				o[2] = uint8(min(255, uint32(s[2])+(uint32(o[2])*inv+127)/255))
			}
		}
	}
}

// scaleNearest enlarges img by a whole factor, each pixel a square.
func scaleNearest(img *image.RGBA, s int) *image.RGBA {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	out := image.NewRGBA(image.Rect(0, 0, w*s, h*s))
	for y := range h {
		src := img.Pix[y*img.Stride : y*img.Stride+w*4]
		first := out.Pix[y*s*out.Stride : y*s*out.Stride+w*s*4]
		for x := range w {
			px := src[x*4 : x*4+4]
			for k := range s {
				copy(first[(x*s+k)*4:], px)
			}
		}
		for k := 1; k < s; k++ {
			copy(out.Pix[(y*s+k)*out.Stride:], first)
		}
	}
	return out
}
