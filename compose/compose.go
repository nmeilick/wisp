package compose

import (
	"cmp"
	"slices"

	"github.com/nmeilick/wisp/api"
)

// Layer is a source shown in a rectangle of the screen. Its fields may change between frames.
type Layer struct {
	// Source is what the layer shows; nil shows blanks.
	Source Source
	// Rect is where the layer shows on the screen. Parts outside the screen are clipped.
	Rect Rect
	// Z orders layers: a higher Z paints over a lower one, and among equal Z the layer added later paints on top.
	Z int
	// Hidden leaves the layer out of frames, hit tests, and the cursor.
	Hidden bool
	// Offset is the source cell shown at the layer's top left: a scroll position, or the crop of a source larger than
	// the layer. Cells of the layer that the source does not cover are blanks.
	Offset Point
	// Own marks the layer as drawn by the view itself (a bar, a menu, a box's frame) rather than a session's screen;
	// its cells are marked Own.
	Own bool
	// Faded shows the layer as a backdrop: every cell in the compositor's Dim color, or faint without one, and without
	// links.
	Faded bool
	// Tint, when not the default color, becomes the background of every cell with the default background.
	Tint api.Color
	// Transparency dissolves cells in a stable pattern, from opaque (0) to hidden (255).
	// A partly visible layer keeps its entire hit rectangle so clicks cannot fall through its gaps.
	Transparency uint8

	seq uint64
}

// Compositor stacks layers into frames of a fixed size.
type Compositor struct {
	// Focus is the layer whose source's cursor the frame shows, while no layer above covers it; nil shows none.
	Focus *Layer
	// Dim is the foreground of faded layers; the default color fades them with the faint attribute instead.
	Dim api.Color

	layers  []*Layer
	seq     uint64
	frame   *Canvas
	scratch []Cell
}

// New returns a compositor for frames of cols by rows cells.
func New(cols, rows int) *Compositor {
	return &Compositor{frame: NewCanvas(cols, rows)}
}

// Size returns the size of the frames.
func (c *Compositor) Size() (cols, rows int) { return c.frame.Size() }

// Resize changes the size of the frames from the next Compose on.
func (c *Compositor) Resize(cols, rows int) { c.frame.Resize(cols, rows) }

// Add puts l on top of the layers of its Z and returns it. Adding a layer again moves it on top of its Z.
func (c *Compositor) Add(l *Layer) *Layer {
	c.Remove(l)
	c.seq++
	l.seq = c.seq
	c.layers = append(c.layers, l)
	return l
}

// Remove takes l out; the focus goes with it.
func (c *Compositor) Remove(l *Layer) {
	c.layers = slices.DeleteFunc(c.layers, func(x *Layer) bool { return x == l })
	if c.Focus == l {
		c.Focus = nil
	}
}

// Layers returns the layers from the bottom up.
func (c *Compositor) Layers() []*Layer {
	c.sort()
	return slices.Clone(c.layers)
}

func (c *Compositor) sort() {
	slices.SortStableFunc(c.layers, func(a, b *Layer) int {
		if a.Z != b.Z {
			return cmp.Compare(a.Z, b.Z)
		}
		return cmp.Compare(a.seq, b.seq)
	})
}

// visible returns the part of l on the screen; empty when l is hidden.
func (c *Compositor) visible(l *Layer) Rect {
	if l.Hidden || l.Transparency == 255 {
		return Rect{}
	}
	cols, rows := c.frame.Size()
	return l.Rect.Intersect(Rect{Cols: cols, Rows: rows})
}

// Compose paints the layers bottom to top into a frame and returns it; the frame stays valid until the next Compose.
// Cells no layer covers are blanks. An error from a source stops the frame.
func (c *Compositor) Compose() (*Canvas, error) {
	c.sort()
	f := c.frame
	f.Clear()
	for _, l := range c.layers {
		area := c.visible(l)
		if area.Empty() {
			continue
		}
		var src Source = blankSource{}
		if l.Source != nil {
			src = l.Source
		}
		from := Point{X: l.Offset.X + area.X - l.Rect.X, Y: l.Offset.Y + area.Y - l.Rect.Y}
		if err := f.place(src, area, from, &c.scratch, c.adjuster(l), l.Transparency); err != nil {
			return nil, err
		}
		c.wraps(l, src, area, from)
	}
	f.cursor = c.cursor()
	return f, nil
}

// wrapSource is a source that knows its soft wraps, as a Canvas does.
type wrapSource interface {
	Wrapped(y int) bool
	TopContinues() bool
}

// wraps sets the soft wraps of the frame's rows in area: a layer as wide as the frame showing a source of that width
// from its first column, as a session's screen fills a drawn view, keeps its source's wraps; any other layer ends
// the wrap of every row it covers.
func (c *Compositor) wraps(l *Layer, src Source, area Rect, from Point) {
	f := c.frame
	ws, ok := src.(wrapSource)
	scols, _ := src.Size()
	keep := ok && !l.Faded && area.X == 0 && from.X == 0 && area.Cols == f.cols && scols == f.cols
	for i := range area.Rows {
		f.wraps[area.Y+i] = keep && ws.Wrapped(from.Y+i)
	}
	if area.Y == 0 {
		f.topContinues = keep && from.Y == 0 && ws.TopContinues()
	}
}

// adjuster returns what a layer changes in each of its cells, or nil for nothing.
func (c *Compositor) adjuster(l *Layer) func(Cell) Cell {
	if !l.Own && !l.Faded && l.Tint.IsZero() {
		return nil
	}
	faded := api.Style{Fg: c.Dim, Faint: c.Dim.IsZero()}
	own, fade, tint := l.Own, l.Faded, l.Tint
	return func(cell Cell) Cell {
		if fade {
			cell.Style = faded
		}
		if !tint.IsZero() && cell.Style.Bg.IsZero() {
			cell.Style.Bg = tint
		}
		cell.Own = own
		return cell
	}
}

// cursor returns the focused layer's cursor on the screen: placed while it lies in the visible part of the layer,
// and visible only while no layer above covers it.
func (c *Compositor) cursor() Cursor {
	l := c.Focus
	if l == nil || l.Source == nil || !slices.Contains(c.layers, l) {
		return Cursor{}
	}
	cur := l.Source.Cursor()
	out := Cursor{Shape: cur.Shape, Blinking: cur.Blinking}
	if !cur.Placed && !cur.Visible {
		return out
	}
	p := Point{X: cur.X - l.Offset.X + l.Rect.X, Y: cur.Y - l.Offset.Y + l.Rect.Y}
	if !c.visible(l).Contains(p) {
		return out
	}
	out.X, out.Y, out.Placed = p.X, p.Y, true
	if h, ok := c.HitTest(p.X, p.Y); ok && h.Layer == l {
		out.Visible = cur.Visible
	}
	return out
}

// Hit is a cell of a layer under a screen position.
type Hit struct {
	Layer *Layer
	// X and Y are the cell in the layer's source, the offset included.
	X, Y int
}

// HitTest returns the topmost visible layer at screen cell x, y and the source cell there; false when no layer covers
// it.
func (c *Compositor) HitTest(x, y int) (Hit, bool) {
	c.sort()
	p := Point{X: x, Y: y}
	for _, l := range slices.Backward(c.layers) {
		if c.visible(l).Contains(p) {
			return Hit{Layer: l, X: x - l.Rect.X + l.Offset.X, Y: y - l.Rect.Y + l.Offset.Y}, true
		}
	}
	return Hit{}, false
}

// blankSource shows blanks for a layer without a source.
type blankSource struct{}

func (blankSource) Size() (int, int)         { return 0, 0 }
func (blankSource) Cells(Rect, []Cell) error { return nil }
func (blankSource) Cursor() Cursor           { return Cursor{} }
