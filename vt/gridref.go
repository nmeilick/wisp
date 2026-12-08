package vt

import (
	"unicode/utf8"

	"github.com/nmeilick/wisp/vt/internal/abi"
	"github.com/nmeilick/wisp/vt/internal/engine"
)

// Cell is the content and look of one grid cell.
type Cell struct {
	Text      string // the grapheme cluster; empty for a blank cell
	Wide      Wide
	Style     Style
	Semantic  SemanticContent
	Protected bool
	Hyperlink string // OSC 8 URI, if any
	// BG is the background of a cell that holds only a color (after an
	// erase with a background color set); Kind is ColorNone otherwise.
	BG Color
}

// Row describes one grid row.
type Row struct {
	Wrapped       bool // soft-wrapped into the next row
	Continuation  bool // continues a soft-wrapped previous row
	Semantic      RowSemantic
	KittyVirtual  bool // holds Kitty virtual placement placeholders
	HasGraphemes  bool
	HasStyles     bool
	HasHyperlinks bool
	// Dirty reports that the row's content changed since a render state last consumed the terminal's dirty
	// state (RenderState.Update). Moving rows (a scroll) does not set it; writing into a row does.
	Dirty bool
}

func bits(raw uint64, shift, width uint) uint64 { return raw >> shift & (1<<width - 1) }

// decodeCell fills the fields of c that the packed cell value holds.
func decodeCell(raw uint64, c *Cell) {
	c.Wide = Wide(bits(raw, bitCellWideShift, bitCellWideWidth))
	c.Protected = bits(raw, bitCellProtectedShift, bitCellProtectedWidth) != 0
	c.Semantic = SemanticContent(bits(raw, bitCellSemanticContentShift, bitCellSemanticContentWidth))
	switch bits(raw, bitCellContentTagShift, bitCellContentTagWidth) {
	case cellContentTagBgColorPalette:
		c.BG = Color{Kind: ColorPalette, Index: uint8(bits(raw, bitCellBgColorPaletteIndexShift, bitCellBgColorPaletteIndexWidth))}
	case cellContentTagBgColorRGB:
		c.BG = Color{Kind: ColorRGB, RGB: RGB{
			uint8(bits(raw, bitCellBgColorRGBRShift, bitCellBgColorRGBRWidth)),
			uint8(bits(raw, bitCellBgColorRGBGShift, bitCellBgColorRGBGWidth)),
			uint8(bits(raw, bitCellBgColorRGBBShift, bitCellBgColorRGBBWidth)),
		}}
	}
}

func cellHasHyperlink(raw uint64) bool {
	return bits(raw, bitCellHyperlinkShift, bitCellHyperlinkWidth) != 0
}

// readCellAt reads the cell a GhosttyGridRef at gr points to.
func readCellAt(in *abi.Instance, m *engine.Module, gr int32) (Cell, error) {
	var c Cell
	p, err := in.Alloc(8 + szStyle + 4 + 32*4)
	if err != nil {
		return c, err
	}
	style, nOut, cps := p+8, p+8+szStyle, p+8+szStyle+4
	if err := check("ghostty_grid_ref_cell", m.Xghostty_grid_ref_cell(gr, p)); err != nil {
		return c, err
	}
	raw := in.U64(p)
	decodeCell(raw, &c)
	if err := check("ghostty_grid_ref_style", m.Xghostty_grid_ref_style(gr, style)); err != nil {
		return c, err
	}
	c.Style = readStyle(in, style)
	r := m.Xghostty_grid_ref_graphemes(gr, cps, 32, nOut)
	if r == resultOutOfSpace {
		n := int32(in.U32(nOut))
		if cps, err = in.Alloc(n * 4); err != nil {
			return c, err
		}
		r = m.Xghostty_grid_ref_graphemes(gr, cps, n, nOut)
	}
	if err := check("ghostty_grid_ref_graphemes", r); err != nil {
		return c, err
	}
	c.Text = codepointsText(in, cps, int32(in.U32(nOut)))
	if cellHasHyperlink(raw) {
		r := m.Xghostty_grid_ref_hyperlink_uri(gr, 0, 0, nOut)
		if r == resultOutOfSpace {
			n := int32(in.U32(nOut))
			buf, err := in.Alloc(n)
			if err != nil {
				return c, err
			}
			if r = m.Xghostty_grid_ref_hyperlink_uri(gr, buf, n, nOut); r == resultSuccess {
				c.Hyperlink = in.String(buf, int32(in.U32(nOut)))
			}
		}
	}
	return c, nil
}

func codepointsText(in *abi.Instance, p, n int32) string {
	if n == 0 {
		return ""
	}
	b := make([]byte, 0, n*2)
	for i := range n {
		b = utf8.AppendRune(b, rune(in.U32(p+4*i)))
	}
	return string(b)
}

func readRowAt(in *abi.Instance, m *engine.Module, gr int32) (Row, error) {
	var row Row
	p, err := in.Alloc(16)
	if err != nil {
		return row, err
	}
	if err := check("ghostty_grid_ref_row", m.Xghostty_grid_ref_row(gr, p)); err != nil {
		return row, err
	}
	raw, out := int64(in.U64(p)), p+8
	get := func(key int32) uint32 {
		in.PutU32(out, 0)
		m.Xghostty_row_get(raw, key, out)
		return in.U32(out)
	}
	row.Wrapped = get(rowDataWrap)&0xff != 0
	row.Continuation = get(rowDataWrapContinuation)&0xff != 0
	row.HasGraphemes = get(rowDataGrapheme)&0xff != 0
	row.HasStyles = get(rowDataStyled)&0xff != 0
	row.HasHyperlinks = get(rowDataHyperlink)&0xff != 0
	row.Semantic = RowSemantic(get(rowDataSemanticPrompt))
	row.KittyVirtual = get(rowDataKittyVirtualPlaceholder)&0xff != 0
	row.Dirty = get(rowDataDirty)&0xff != 0
	return row, nil
}

// gridRef resolves p to a GhosttyGridRef in scratch memory.
func (t *Terminal) gridRef(m *engine.Module, p Point) (int32, error) {
	pt, err := t.in.Alloc(szPoint + szGridRef)
	if err != nil {
		return 0, err
	}
	putPoint(t.in, pt, p)
	gr := pt + szPoint
	return gr, check("ghostty_terminal_grid_ref", m.Xghostty_terminal_grid_ref(t.h, pt, gr))
}

// CellAt returns the cell at p. It is meant for occasional reads; use a
// RenderState to read a whole screen.
func (t *Terminal) CellAt(p Point) (Cell, error) {
	var c Cell
	err := t.in.Do(func(m *engine.Module) error {
		gr, err := t.gridRef(m, p)
		if err != nil {
			return err
		}
		c, err = readCellAt(t.in, m, gr)
		return err
	})
	return c, err
}

// RowAt returns the row that holds p.
func (t *Terminal) RowAt(p Point) (Row, error) {
	var row Row
	err := t.in.Do(func(m *engine.Module) error {
		gr, err := t.gridRef(m, p)
		if err != nil {
			return err
		}
		row, err = readRowAt(t.in, m, gr)
		return err
	})
	return row, err
}

// DirtyRows appends to dst[:0] one flag per row of the active area, top to bottom, saying whether the row's content
// changed since a render state last consumed the terminal's dirty state (RenderState.Update), and returns it. Unlike
// RenderRow.Dirty, it is not set for rows that only moved (a scroll) or that a whole-frame redraw would repaint, so
// a caller that follows rows by RowID can skip unchanged rows. Read it before RenderState.Update, which clears it.
func (t *Terminal) DirtyRows(dst []bool) ([]bool, error) {
	dst = dst[:0]
	_, rows := t.Size()
	err := t.in.Do(func(m *engine.Module) error {
		pt, err := t.in.Alloc(szPoint + szGridRef + 16)
		if err != nil {
			return err
		}
		gr, out := pt+szPoint, pt+szPoint+szGridRef
		for y := range rows {
			putPoint(t.in, pt, Point{Space: SpaceActive, Y: uint32(y)})
			if err := check("ghostty_terminal_grid_ref", m.Xghostty_terminal_grid_ref(t.h, pt, gr)); err != nil {
				return err
			}
			if err := check("ghostty_grid_ref_row", m.Xghostty_grid_ref_row(gr, out)); err != nil {
				return err
			}
			raw := int64(t.in.U64(out))
			t.in.PutU32(out+8, 0)
			m.Xghostty_row_get(raw, rowDataDirty, out+8)
			dst = append(dst, t.in.U32(out+8)&0xff != 0)
		}
		return nil
	})
	return dst, err
}

// ConvertPoint converts p into another coordinate space. ok is false when
// the cell has no position there, such as a scrollback cell in SpaceActive.
func (t *Terminal) ConvertPoint(p Point, to Space) (Point, bool, error) {
	var out Point
	var ok bool
	err := t.in.Do(func(m *engine.Module) error {
		gr, err := t.gridRef(m, p)
		if err != nil {
			return err
		}
		c, err := t.in.Alloc(szPointCoordinate)
		if err != nil {
			return err
		}
		r := m.Xghostty_terminal_point_from_grid_ref(t.h, gr, int32(to), c)
		if r == resultNoValue {
			return nil
		}
		if err := check("ghostty_terminal_point_from_grid_ref", r); err != nil {
			return err
		}
		out, ok = readCoord(t.in, c, to), true
		return nil
	})
	return out, ok, err
}

// Ref is a tracked position: it follows its cell as the terminal scrolls,
// prunes scrollback, and reflows. A Ref belongs to its terminal and dies
// with it.
type Ref struct {
	t *Terminal
	h int32 // GhosttyTrackedGridRef
}

// Track starts tracking the cell at p on the active screen.
func (t *Terminal) Track(p Point) (*Ref, error) {
	var ref *Ref
	err := t.in.Do(func(m *engine.Module) error {
		pt, err := t.in.Alloc(szPoint + 4)
		if err != nil {
			return err
		}
		putPoint(t.in, pt, p)
		if err := check("ghostty_terminal_grid_ref_track", m.Xghostty_terminal_grid_ref_track(t.h, pt, pt+szPoint)); err != nil {
			return err
		}
		ref = &Ref{t: t, h: int32(t.in.U32(pt + szPoint))}
		return nil
	})
	return ref, err
}

// Valid reports whether the tracked cell still exists. It turns false when
// the cell is pruned from scrollback or erased by a reset.
func (r *Ref) Valid() bool {
	var ok bool
	_ = r.do(func(m *engine.Module) error {
		ok = m.Xghostty_tracked_grid_ref_has_value(r.h)&1 != 0
		return nil
	})
	return ok
}

// Point returns the tracked cell's position in space. ok is false when the
// cell is gone or has no position in that space.
func (r *Ref) Point(space Space) (Point, bool) {
	var out Point
	var ok bool
	_ = r.do(func(m *engine.Module) error {
		c, err := r.t.in.Alloc(szPointCoordinate)
		if err != nil {
			return err
		}
		if m.Xghostty_tracked_grid_ref_point(r.h, int32(space), c) == resultSuccess {
			out, ok = readCoord(r.t.in, c, space), true
		}
		return nil
	})
	return out, ok
}

// Move makes the Ref track the cell at p instead.
func (r *Ref) Move(p Point) error {
	return r.do(func(m *engine.Module) error {
		pt, err := r.t.in.Alloc(szPoint)
		if err != nil {
			return err
		}
		putPoint(r.t.in, pt, p)
		return check("ghostty_tracked_grid_ref_set", m.Xghostty_tracked_grid_ref_set(r.h, r.t.h, pt))
	})
}

// Cell returns the tracked cell; ErrNoValue if it is gone.
func (r *Ref) Cell() (Cell, error) {
	var c Cell
	err := r.do(func(m *engine.Module) error {
		gr, err := r.t.in.Alloc(szGridRef)
		if err != nil {
			return err
		}
		if err := check("ghostty_tracked_grid_ref_snapshot", m.Xghostty_tracked_grid_ref_snapshot(r.h, gr)); err != nil {
			return err
		}
		c, err = readCellAt(r.t.in, m, gr)
		return err
	})
	return c, err
}

// Close stops tracking. It is idempotent and safe after the terminal closed.
func (r *Ref) Close() error {
	if r.h == 0 || r.t.in.Closed() {
		r.h = 0
		return nil
	}
	h := r.h
	r.h = 0
	return r.t.in.Do(func(m *engine.Module) error {
		m.Xghostty_tracked_grid_ref_free(h)
		return nil
	})
}

func (r *Ref) do(f func(m *engine.Module) error) error {
	if r.h == 0 {
		return ErrClosed
	}
	return r.t.in.Do(f)
}
