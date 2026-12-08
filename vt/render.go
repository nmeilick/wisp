package vt

import (
	"errors"
	"unicode/utf8"

	"github.com/nmeilick/wisp/vt/internal/engine"
)

// ErrStale reports use of a row iterator after its render state was updated
// or a newer iterator was made, since both rewind the engine's iterator.
var ErrStale = errors.New("vt: row iterator is stale")

// RenderState is a copy of everything needed to draw one frame: rows,
// cells, cursor, and colors. Update copies the terminal's current state;
// reading it afterwards does not touch the terminal. It also tracks which
// rows changed since the last frame. A RenderState belongs to its terminal
// and dies with it.
type RenderState struct {
	t   *Terminal
	h   int32 // GhosttyRenderState
	gen uint64

	// Handles are stored in engine memory because the engine fills them
	// through out-pointers: [row iterator, row cells, image iterator].
	slots int32
}

const (
	slotRowIter = 0
	slotCells   = 4
	slotImages  = 8
	slotsSize   = 12
)

// NewRenderState creates an empty render state; call Update before reading.
func (t *Terminal) NewRenderState() (*RenderState, error) {
	rs := &RenderState{t: t}
	err := t.in.Do(func(m *engine.Module) error {
		var err error
		if rs.slots, err = t.in.Malloc(slotsSize); err != nil {
			return err
		}
		clear(t.in.View(rs.slots, slotsSize))
		p, err := t.in.Alloc(4)
		if err != nil {
			return err
		}
		if err := check("ghostty_render_state_new", m.Xghostty_render_state_new(0, p)); err != nil {
			return err
		}
		rs.h = int32(t.in.U32(p))
		if err := check("ghostty_render_state_row_iterator_new", m.Xghostty_render_state_row_iterator_new(0, rs.slots+slotRowIter)); err != nil {
			return err
		}
		if err := check("ghostty_render_state_row_cells_new", m.Xghostty_render_state_row_cells_new(0, rs.slots+slotCells)); err != nil {
			return err
		}
		return check("ghostty_render_state_image_iterator_new", m.Xghostty_render_state_image_iterator_new(0, rs.slots+slotImages))
	})
	if err != nil {
		rs.Close()
		return nil, err
	}
	return rs, nil
}

// Close releases the render state. It is idempotent and safe after the
// terminal closed.
func (rs *RenderState) Close() error {
	if rs.slots == 0 || rs.t.in.Closed() {
		rs.h, rs.slots = 0, 0
		return nil
	}
	h, slots := rs.h, rs.slots
	rs.h, rs.slots = 0, 0
	in := rs.t.in
	return in.Do(func(m *engine.Module) error {
		m.Xghostty_render_state_image_iterator_free(int32(in.U32(slots + slotImages)))
		m.Xghostty_render_state_row_cells_free(int32(in.U32(slots + slotCells)))
		m.Xghostty_render_state_row_iterator_free(int32(in.U32(slots + slotRowIter)))
		if h != 0 {
			m.Xghostty_render_state_free(h)
		}
		in.Free(slots, slotsSize)
		return nil
	})
}

func (rs *RenderState) do(fn func(m *engine.Module) error) error {
	if rs.h == 0 {
		return ErrClosed
	}
	return rs.t.in.Do(fn)
}

// get reads one render state value into size bytes of scratch memory.
func (rs *RenderState) get(key, size int32, read func(p int32)) error {
	return rs.do(func(m *engine.Module) error {
		p, err := rs.t.in.Alloc(size)
		if err != nil {
			return err
		}
		if err := check("ghostty_render_state_get", m.Xghostty_render_state_get(rs.h, key, p)); err != nil {
			return err
		}
		read(p)
		return nil
	})
}

// Update copies the terminal's current state and consumes its change
// tracking. Rows and cells read before are invalid afterwards.
func (rs *RenderState) Update() error {
	return rs.do(func(m *engine.Module) error {
		rs.gen++
		return check("ghostty_render_state_update", m.Xghostty_render_state_update(rs.h, rs.t.h))
	})
}

// Dirty returns how much changed since the last Clean: nothing, some rows,
// or everything.
func (rs *RenderState) Dirty() Dirty {
	var d Dirty
	_ = rs.get(renderStateDataDirty, 4, func(p int32) { d = Dirty(rs.t.in.I32(p)) })
	return d
}

// SetDirty overrides the global dirty state, for consumers that handle only
// part of a frame.
func (rs *RenderState) SetDirty(d Dirty) error {
	return rs.do(func(m *engine.Module) error {
		p, err := rs.t.in.Alloc(4)
		if err != nil {
			return err
		}
		rs.t.in.PutI32(p, int32(d))
		return check("ghostty_render_state_set", m.Xghostty_render_state_set(rs.h, renderStateOptionDirty, p))
	})
}

// Clean marks everything drawn: the global and every row's dirty state are
// cleared. Call it after a complete frame.
func (rs *RenderState) Clean() error {
	return rs.do(func(m *engine.Module) error {
		return check("ghostty_render_state_clean", m.Xghostty_render_state_clean(rs.h))
	})
}

// Size returns the viewport size in cells, without overscan rows.
func (rs *RenderState) Size() (cols, rows uint16) {
	_ = rs.do(func(m *engine.Module) error {
		p, err := rs.t.in.Alloc(4)
		if err != nil {
			return err
		}
		if m.Xghostty_render_state_get(rs.h, renderStateDataCols, p) == resultSuccess {
			cols = rs.t.in.U16(p)
		}
		if m.Xghostty_render_state_get(rs.h, renderStateDataRows, p) == resultSuccess {
			rows = rs.t.in.U16(p)
		}
		return nil
	})
	return cols, rows
}

// RenderColors are the colors a frame is drawn with. The engine reports the
// terminal's default foreground and background only when both are set;
// otherwise it reports its built-in pair (white on black).
type RenderColors struct {
	Background, Foreground RGB
	Cursor                 RGB
	CursorSet              bool // Cursor holds an explicit cursor color
	Palette                [256]RGB
}

// Colors returns the frame's colors.
func (rs *RenderState) Colors() RenderColors {
	var c RenderColors
	in := rs.t.in
	_ = rs.do(func(m *engine.Module) error {
		p, err := in.Alloc(szRenderStateColors)
		if err != nil {
			return err
		}
		in.PutU32(p+offRenderStateColorsSize, szRenderStateColors)
		if err := check("ghostty_render_state_get", m.Xghostty_render_state_get(rs.h, renderStateDataColors, p)); err != nil {
			return err
		}
		c.Background = readRGB(in, p+offRenderStateColorsBackground)
		c.Foreground = readRGB(in, p+offRenderStateColorsForeground)
		c.CursorSet = in.Bool(p + offRenderStateColorsCursorHasValue)
		if c.CursorSet {
			c.Cursor = readRGB(in, p+offRenderStateColorsCursor)
		}
		for i := range c.Palette {
			c.Palette[i] = readRGB(in, p+offRenderStateColorsPalette+int32(i)*szColorRgb)
		}
		return nil
	})
	return c
}

// RenderCursor is the cursor as a frame draws it.
type RenderCursor struct {
	Style         CursorStyle
	Visible       bool // per terminal modes
	Blinking      bool
	PasswordInput bool // at a password prompt
	InViewport    bool // X, Y, and WideTail are valid
	X, Y          uint16
	WideTail      bool // on the right half of a wide character
}

// Cursor returns the cursor's drawing state.
func (rs *RenderState) Cursor() RenderCursor {
	var c RenderCursor
	in := rs.t.in
	_ = rs.do(func(m *engine.Module) error {
		p, err := in.Alloc(szRenderStateCursor)
		if err != nil {
			return err
		}
		in.PutU32(p+offRenderStateCursorSize, szRenderStateCursor)
		if err := check("ghostty_render_state_get", m.Xghostty_render_state_get(rs.h, renderStateDataCursor, p)); err != nil {
			return err
		}
		c = RenderCursor{
			Style:         CursorStyle(in.I32(p + offRenderStateCursorVisualStyle)),
			Visible:       in.Bool(p + offRenderStateCursorVisible),
			Blinking:      in.Bool(p + offRenderStateCursorBlinking),
			PasswordInput: in.Bool(p + offRenderStateCursorPasswordInput),
			InViewport:    in.Bool(p + offRenderStateCursorViewportHasValue),
		}
		if c.InViewport {
			c.X = in.U16(p + offRenderStateCursorViewportX)
			c.Y = in.U16(p + offRenderStateCursorViewportY)
			c.WideTail = in.Bool(p + offRenderStateCursorWideTail)
		}
		return nil
	})
	return c
}

// SetOverscan asks the next updates to also capture rows above and below
// the viewport, for smooth scrolling. Expect a full redraw after a change.
func (rs *RenderState) SetOverscan(above, below uint16) error {
	return rs.do(func(m *engine.Module) error {
		p, err := rs.t.in.Alloc(szRenderStateOverscan)
		if err != nil {
			return err
		}
		rs.t.in.PutU16(p+offRenderStateOverscanAbove, above)
		rs.t.in.PutU16(p+offRenderStateOverscanBelow, below)
		return check("ghostty_render_state_set", m.Xghostty_render_state_set(rs.h, renderStateOptionOverscan, p))
	})
}

// Overscan returns how many overscan rows the last update captured; fewer
// than requested near the top of scrollback or at the bottom.
func (rs *RenderState) Overscan() (above, below uint16) {
	_ = rs.get(renderStateDataOverscan, szRenderStateOverscan, func(p int32) {
		above = rs.t.in.U16(p + offRenderStateOverscanAbove)
		below = rs.t.in.U16(p + offRenderStateOverscanBelow)
	})
	return above, below
}

// RowID identifies a row across updates; equal IDs are the same row. The
// zero value is never a valid ID.
type RowID [2]uint64

// RenderRow describes one captured row.
type RenderRow struct {
	Y        int   // relative to the top of the viewport; negative for overscan above
	ID       RowID // the row's identity across updates
	Dirty    bool  // changed since the last Clean
	Wrapped  bool  // soft-wrapped into the next row
	Semantic RowSemantic
	// Selected is true when the selection covers columns SelStart to
	// SelEnd (both included) of this row.
	Selected         bool
	SelStart, SelEnd uint16
}

// RenderCell is one cell as a frame draws it.
type RenderCell struct {
	Rune     rune   // base codepoint; 0 for a blank cell
	Text     string // the whole grapheme cluster
	Wide     Wide
	Style    Style
	FG, BG   RGB  // resolved colors, when HasFG and HasBG
	HasFG    bool // false: draw with the default foreground
	HasBG    bool // false: draw with the default background
	Selected bool
}

// RowIterator walks the rows of a render state. It is valid until the next
// Update of that state.
type RowIterator struct {
	rs        *RenderState
	gen       uint64
	dirtyOnly bool
	row       RenderRow
	err       error
}

// Rows starts an iteration over the captured rows from top to bottom; with
// dirtyOnly it skips rows that need no redraw (and every row when nothing
// is dirty).
func (rs *RenderState) Rows(dirtyOnly bool) (*RowIterator, error) {
	rs.gen++ // the engine has one row iterator per state, so a new one rewinds the old
	it := &RowIterator{rs: rs, gen: rs.gen, dirtyOnly: dirtyOnly}
	err := rs.do(func(m *engine.Module) error {
		return check("ghostty_render_state_get", m.Xghostty_render_state_get(rs.h, renderStateDataRowIterator, rs.slots+slotRowIter))
	})
	if err != nil {
		return nil, err
	}
	return it, nil
}

func (it *RowIterator) live() error {
	if it.err != nil {
		return it.err
	}
	if it.gen != it.rs.gen {
		return ErrStale
	}
	return nil
}

// Next moves to the next row and reports whether there is one.
func (it *RowIterator) Next() bool {
	if it.live() != nil {
		return false
	}
	rs, in := it.rs, it.rs.t.in
	ok := false
	it.err = rs.do(func(m *engine.Module) error {
		h := int32(in.U32(rs.slots + slotRowIter))
		p, err := in.Alloc(32)
		if err != nil {
			return err
		}
		if it.dirtyOnly {
			ok = m.Xghostty_render_state_row_iterator_next_dirty(h, p)&1 != 0
		} else {
			ok = m.Xghostty_render_state_row_iterator_next(h)&1 != 0
		}
		if !ok {
			return nil
		}
		var row RenderRow
		get := func(key int32) bool {
			clear(in.View(p, 32))
			return m.Xghostty_render_state_row_get(h, key, p) == resultSuccess
		}
		if get(renderStateRowDataViewportY) {
			row.Y = int(in.I32(p))
		}
		if get(renderStateRowDataDirty) {
			row.Dirty = in.Bool(p)
		}
		if get(renderStateRowDataID) {
			row.ID = RowID{in.U64(p + offRenderStateRowIdBits), in.U64(p + offRenderStateRowIdBits + 8)}
		}
		clear(in.View(p, 32))
		in.PutU32(p+offRenderStateRowSelectionSize, szRenderStateRowSelection)
		if m.Xghostty_render_state_row_get(h, renderStateRowDataSelection, p) == resultSuccess {
			row.Selected = true
			row.SelStart = in.U16(p + offRenderStateRowSelectionStartX)
			row.SelEnd = in.U16(p + offRenderStateRowSelectionEndX)
		}
		if get(renderStateRowDataRaw) {
			raw, out := int64(in.U64(p)), p+8
			in.PutU32(out, 0)
			if m.Xghostty_row_get(raw, rowDataWrap, out) == resultSuccess {
				row.Wrapped = in.Bool(out)
			}
			in.PutU32(out, 0)
			if m.Xghostty_row_get(raw, rowDataSemanticPrompt, out) == resultSuccess {
				row.Semantic = RowSemantic(in.I32(out))
			}
		}
		it.row = row
		return nil
	})
	return ok && it.err == nil
}

// Row returns the current row.
func (it *RowIterator) Row() RenderRow { return it.row }

// Err returns the error that ended the iteration, if any.
func (it *RowIterator) Err() error {
	if it.err != nil {
		return it.err
	}
	if it.gen != it.rs.gen {
		return ErrStale
	}
	return nil
}

// SetDirty sets or clears the current row's dirty flag.
func (it *RowIterator) SetDirty(dirty bool) error {
	if err := it.live(); err != nil {
		return err
	}
	rs, in := it.rs, it.rs.t.in
	return rs.do(func(m *engine.Module) error {
		p, err := in.Alloc(1)
		if err != nil {
			return err
		}
		in.PutBool(p, dirty)
		h := int32(in.U32(rs.slots + slotRowIter))
		return check("ghostty_render_state_row_set", m.Xghostty_render_state_row_set(h, renderStateRowOptionDirty, p))
	})
}

// Cells appends the current row's cells to dst[:0] and returns it, reading
// the whole row in one call into the engine.
func (it *RowIterator) Cells(dst []RenderCell) ([]RenderCell, error) {
	dst = dst[:0]
	if err := it.live(); err != nil {
		return dst, err
	}
	rs, in := it.rs, it.rs.t.in
	row := it.row
	err := rs.do(func(m *engine.Module) error {
		rowIt := int32(in.U32(rs.slots + slotRowIter))
		cellsSlot := rs.slots + slotCells
		if err := check("ghostty_render_state_row_get", m.Xghostty_render_state_row_get(rowIt, renderStateRowDataCells, cellsSlot)); err != nil {
			return err
		}
		cells := int32(in.U32(cellsSlot))
		const cpCap = 16
		p, err := in.Alloc(8 + szStyle + szCodepointBuffer + 4*cpCap + 4)
		if err != nil {
			return err
		}
		rawP, styleP, bufP, cpsP, colorP := p, p+8, p+8+szStyle, p+8+szStyle+szCodepointBuffer, p+8+szStyle+szCodepointBuffer+4*cpCap
		var tmp [utf8.UTFMax * cpCap]byte
		for x := uint16(0); m.Xghostty_render_state_row_cells_next(cells)&1 != 0; x++ {
			if err := check("ghostty_render_state_row_cells_get", m.Xghostty_render_state_row_cells_get(cells, renderStateRowCellsDataRaw, rawP)); err != nil {
				return err
			}
			raw := in.U64(rawP)
			var c Cell
			decodeCell(raw, &c)
			rc := RenderCell{Wide: c.Wide, Selected: row.Selected && x >= row.SelStart && x <= row.SelEnd}
			tag := bits(raw, bitCellContentTagShift, bitCellContentTagWidth)
			switch tag {
			case cellContentTagCodepoint:
				rc.Rune = rune(bits(raw, bitCellCodepointCodepointShift, bitCellCodepointCodepointWidth))
				if rc.Rune != 0 {
					rc.Text = string(utf8.AppendRune(tmp[:0], rc.Rune))
				}
			case cellContentTagCodepointGrapheme:
				in.PutU32(bufP+offCodepointBufferPtr, uint32(cpsP))
				in.PutU32(bufP+offCodepointBufferCap, cpCap)
				in.PutU32(bufP+offCodepointBufferLen, 0)
				r := m.Xghostty_render_state_row_cells_get(cells, renderStateRowCellsDataGraphemesBuf, bufP)
				n := int32(in.U32(bufP + offCodepointBufferLen))
				if r == resultOutOfSpace {
					more, err := in.Alloc(4 * n)
					if err != nil {
						return err
					}
					in.PutU32(bufP+offCodepointBufferPtr, uint32(more))
					in.PutU32(bufP+offCodepointBufferCap, uint32(n))
					r = m.Xghostty_render_state_row_cells_get(cells, renderStateRowCellsDataGraphemesBuf, bufP)
					cpsP = more
				}
				if err := check("ghostty_render_state_row_cells_get", r); err != nil {
					return err
				}
				rc.Text = codepointsText(in, cpsP, n)
				rc.Rune, _ = utf8.DecodeRuneInString(rc.Text)
				cpsP = p + 8 + szStyle + szCodepointBuffer
			}
			styled := bits(raw, bitCellStyleIDShift, bitCellStyleIDWidth) != 0
			if styled {
				if m.Xghostty_render_state_row_cells_get(cells, renderStateRowCellsDataStyle, styleP) == resultSuccess {
					rc.Style = readStyle(in, styleP)
				}
				if m.Xghostty_render_state_row_cells_get(cells, renderStateRowCellsDataFgColor, colorP) == resultSuccess {
					rc.FG, rc.HasFG = readRGB(in, colorP), true
				}
			}
			if styled || tag == cellContentTagBgColorPalette || tag == cellContentTagBgColorRGB {
				if m.Xghostty_render_state_row_cells_get(cells, renderStateRowCellsDataBgColor, colorP) == resultSuccess {
					rc.BG, rc.HasBG = readRGB(in, colorP), true
				}
			}
			dst = append(dst, rc)
		}
		return nil
	})
	return dst, err
}

// ImagePlacement is one image to draw, as the last update captured it. Draw
// placements sorted by Layer, then Z.
type ImagePlacement struct {
	Protocol   ImageProtocol
	ImageID    uint32 // look the image up in its protocol's storage
	Generation uint64 // changes whenever the image's pixels change
	Layer      ImageLayer
	Z          int32
	// Col and Row are the top-left cell relative to the viewport; fixed
	// placements may start outside it and need clipping.
	Col, Row int32
	// GridCols and GridRows are the cells the placement covers.
	GridCols, GridRows uint32
	// OffsetX and OffsetY are where the image starts inside its top-left
	// cell, in pixels.
	OffsetX, OffsetY uint32
	// Width and Height are the drawn size in pixels.
	Width, Height uint32
	// SourceX, SourceY, SourceWidth, and SourceHeight select the part of
	// the image to draw, in image pixels.
	SourceX, SourceY, SourceWidth, SourceHeight uint32
	KittyPlacementID                            uint32
	KittyKind                                   KittyPlacementKind
}

// ImagesGeneration returns a value that changes whenever an update changes
// the image placements; if it matches the last read, Images is unchanged.
func (rs *RenderState) ImagesGeneration() uint64 {
	var g uint64
	_ = rs.get(renderStateDataImagePlacementsGeneration, 8, func(p int32) { g = rs.t.in.U64(p) })
	return g
}

// Images returns the image placements the last update captured.
func (rs *RenderState) Images() ([]ImagePlacement, error) {
	var out []ImagePlacement
	in := rs.t.in
	err := rs.do(func(m *engine.Module) error {
		slot := rs.slots + slotImages
		if err := check("ghostty_render_state_get", m.Xghostty_render_state_get(rs.h, renderStateDataImageIterator, slot)); err != nil {
			return err
		}
		it := int32(in.U32(slot))
		p, err := in.Alloc(8)
		if err != nil {
			return err
		}
		u32 := func(key int32) uint32 {
			in.PutU64(p, 0)
			m.Xghostty_render_state_image_get(it, key, p)
			return in.U32(p)
		}
		for m.Xghostty_render_state_image_iterator_next(it)&1 != 0 {
			var ip ImagePlacement
			ip.Protocol = ImageProtocol(u32(renderStateImageDataProtocol))
			ip.ImageID = u32(renderStateImageDataImageID)
			u32(renderStateImageDataImageGeneration)
			ip.Generation = in.U64(p)
			ip.Layer = ImageLayer(u32(renderStateImageDataLayer))
			ip.Z = int32(u32(renderStateImageDataZ))
			ip.Col = int32(u32(renderStateImageDataViewportCol))
			ip.Row = int32(u32(renderStateImageDataViewportRow))
			ip.GridCols = u32(renderStateImageDataGridCols)
			ip.GridRows = u32(renderStateImageDataGridRows)
			ip.OffsetX = u32(renderStateImageDataCellOffsetX)
			ip.OffsetY = u32(renderStateImageDataCellOffsetY)
			ip.Width = u32(renderStateImageDataPixelWidth)
			ip.Height = u32(renderStateImageDataPixelHeight)
			ip.SourceX = u32(renderStateImageDataSourceX)
			ip.SourceY = u32(renderStateImageDataSourceY)
			ip.SourceWidth = u32(renderStateImageDataSourceWidth)
			ip.SourceHeight = u32(renderStateImageDataSourceHeight)
			ip.KittyPlacementID = u32(renderStateImageDataKittyPlacementID)
			ip.KittyKind = KittyPlacementKind(u32(renderStateImageDataKittyKind))
			out = append(out, ip)
		}
		return nil
	})
	return out, err
}
