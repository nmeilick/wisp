package vt

import "github.com/nmeilick/wisp/vt/internal/engine"

// Selection is a range of cells from Start to End, both included. Start may
// come after End (a selection made backwards). A rectangle selection covers
// the columns between the two points on every row between them.
//
// The engine stores selections as references into its grid that are only
// valid until the terminal changes, so a Selection holds points instead and
// is converted when used. Selections read from the terminal use SpaceScreen.
type Selection struct {
	Start, End Point
	Rectangle  bool
}

// putSelection resolves sel into a GhosttySelection at p.
func (t *Terminal) putSelection(m *engine.Module, p int32, sel Selection) error {
	for _, e := range []struct {
		pt  Point
		off int32
	}{{sel.Start, offSelectionStart}, {sel.End, offSelectionEnd}} {
		gr, err := t.gridRef(m, e.pt)
		if err != nil {
			return err
		}
		copy(t.in.View(p+e.off, szGridRef), t.in.View(gr, szGridRef))
	}
	t.in.PutBool(p+offSelectionRectangle, sel.Rectangle)
	return nil
}

// readSelection converts the GhosttySelection at p into screen points.
func (t *Terminal) readSelection(m *engine.Module, p int32) (Selection, error) {
	sel := Selection{Rectangle: t.in.Bool(p + offSelectionRectangle)}
	c, err := t.in.Alloc(szPointCoordinate)
	if err != nil {
		return sel, err
	}
	for _, e := range []struct {
		pt  *Point
		off int32
	}{{&sel.Start, offSelectionStart}, {&sel.End, offSelectionEnd}} {
		r := m.Xghostty_terminal_point_from_grid_ref(t.h, p+e.off, int32(SpaceScreen), c)
		if err := check("ghostty_terminal_point_from_grid_ref", r); err != nil {
			return sel, err
		}
		*e.pt = readCoord(t.in, c, SpaceScreen)
	}
	return sel, nil
}

// Selection returns the active screen's selection, if there is one.
func (t *Terminal) Selection() (Selection, bool) {
	var sel Selection
	ok := false
	_ = t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(szSelection)
		if err != nil {
			return err
		}
		if m.Xghostty_terminal_get(t.h, terminalDataSelection, p) != resultSuccess {
			return nil
		}
		sel, err = t.readSelection(m, p)
		ok = err == nil
		return err
	})
	return sel, ok
}

// SetSelection sets the active screen's selection; nil clears it. The
// terminal tracks it from then on as its content moves.
func (t *Terminal) SetSelection(sel *Selection) error {
	return t.in.Do(func(m *engine.Module) error {
		if sel == nil {
			return check("ghostty_terminal_set", m.Xghostty_terminal_set(t.h, terminalOptionSelection, 0))
		}
		p, err := t.in.Alloc(szSelection)
		if err != nil {
			return err
		}
		if err := t.putSelection(m, p, *sel); err != nil {
			return err
		}
		return check("ghostty_terminal_set", m.Xghostty_terminal_set(t.h, terminalOptionSelection, p))
	})
}

// putCodepoints copies cps into scratch memory; nil yields address 0.
func (t *Terminal) putCodepoints(cps []rune) (int32, error) {
	if len(cps) == 0 {
		return 0, nil
	}
	p, err := t.in.AllocN(len(cps), 4)
	if err != nil {
		return 0, err
	}
	for i, c := range cps {
		t.in.PutU32(p+int32(4*i), uint32(c))
	}
	return p, nil
}

// selectWith runs a select_* call that writes a GhosttySelection. ok is
// false when the engine reports there is nothing to select.
func (t *Terminal) selectWith(op string, call func(m *engine.Module, out int32) (int32, error)) (Selection, bool, error) {
	var sel Selection
	ok := false
	err := t.in.Do(func(m *engine.Module) error {
		out, err := t.in.Alloc(szSelection)
		if err != nil {
			return err
		}
		r, err := call(m, out)
		if err != nil {
			return err
		}
		if r == resultNoValue {
			return nil
		}
		if err := check(op, r); err != nil {
			return err
		}
		sel, err = t.readSelection(m, out)
		ok = err == nil
		return err
	})
	return sel, ok, err
}

// SelectWord returns the word under p. boundary lists the codepoints that
// end a word; nil uses the engine's defaults. ok is false when there is no
// word at p.
func (t *Terminal) SelectWord(p Point, boundary []rune) (Selection, bool, error) {
	return t.selectWith("ghostty_terminal_select_word", func(m *engine.Module, out int32) (int32, error) {
		o, err := t.in.Alloc(szTerminalSelectWordOptions)
		if err != nil {
			return 0, err
		}
		gr, err := t.gridRef(m, p)
		if err != nil {
			return 0, err
		}
		cps, err := t.putCodepoints(boundary)
		if err != nil {
			return 0, err
		}
		t.in.PutU32(o+offTerminalSelectWordOptionsSize, szTerminalSelectWordOptions)
		copy(t.in.View(o+offTerminalSelectWordOptionsRef, szGridRef), t.in.View(gr, szGridRef))
		t.in.PutU32(o+offTerminalSelectWordOptionsBoundaryCodepoints, uint32(cps))
		t.in.PutU32(o+offTerminalSelectWordOptionsBoundaryCodepointsLen, uint32(len(boundary)))
		return m.Xghostty_terminal_select_word(t.h, o, out), nil
	})
}

// SelectWordBetween returns the first word found searching from start
// toward end, both included. It suits double-click-and-drag selection.
func (t *Terminal) SelectWordBetween(start, end Point, boundary []rune) (Selection, bool, error) {
	return t.selectWith("ghostty_terminal_select_word_between", func(m *engine.Module, out int32) (int32, error) {
		o, err := t.in.Alloc(szTerminalSelectWordBetweenOptions)
		if err != nil {
			return 0, err
		}
		for _, e := range []struct {
			pt  Point
			off int32
		}{{start, offTerminalSelectWordBetweenOptionsStart}, {end, offTerminalSelectWordBetweenOptionsEnd}} {
			gr, err := t.gridRef(m, e.pt)
			if err != nil {
				return 0, err
			}
			copy(t.in.View(o+e.off, szGridRef), t.in.View(gr, szGridRef))
		}
		cps, err := t.putCodepoints(boundary)
		if err != nil {
			return 0, err
		}
		t.in.PutU32(o+offTerminalSelectWordBetweenOptionsSize, szTerminalSelectWordBetweenOptions)
		t.in.PutU32(o+offTerminalSelectWordBetweenOptionsBoundaryCodepoints, uint32(cps))
		t.in.PutU32(o+offTerminalSelectWordBetweenOptionsBoundaryCodepointsLen, uint32(len(boundary)))
		return m.Xghostty_terminal_select_word_between(t.h, o, out), nil
	})
}

// LineOptions refine SelectLine.
type LineOptions struct {
	// Whitespace lists the codepoints trimmed from both ends of the line;
	// nil uses the engine's defaults.
	Whitespace []rune
	// PromptBoundary stops the selection where shell integration marks a
	// change between prompt, input, and output.
	PromptBoundary bool
}

// SelectLine returns the line (following soft wraps) that holds p.
func (t *Terminal) SelectLine(p Point, opts LineOptions) (Selection, bool, error) {
	return t.selectWith("ghostty_terminal_select_line", func(m *engine.Module, out int32) (int32, error) {
		o, err := t.in.Alloc(szTerminalSelectLineOptions)
		if err != nil {
			return 0, err
		}
		gr, err := t.gridRef(m, p)
		if err != nil {
			return 0, err
		}
		cps, err := t.putCodepoints(opts.Whitespace)
		if err != nil {
			return 0, err
		}
		t.in.PutU32(o+offTerminalSelectLineOptionsSize, szTerminalSelectLineOptions)
		copy(t.in.View(o+offTerminalSelectLineOptionsRef, szGridRef), t.in.View(gr, szGridRef))
		t.in.PutU32(o+offTerminalSelectLineOptionsWhitespace, uint32(cps))
		t.in.PutU32(o+offTerminalSelectLineOptionsWhitespaceLen, uint32(len(opts.Whitespace)))
		t.in.PutBool(o+offTerminalSelectLineOptionsSemanticPromptBoundary, opts.PromptBoundary)
		return m.Xghostty_terminal_select_line(t.h, o, out), nil
	})
}

// SelectAll returns a selection of all content, scrollback included.
func (t *Terminal) SelectAll() (Selection, bool, error) {
	return t.selectWith("ghostty_terminal_select_all", func(m *engine.Module, out int32) (int32, error) {
		return m.Xghostty_terminal_select_all(t.h, out), nil
	})
}

// SelectOutput returns the output of the command that p is in, as marked by
// shell integration (OSC 133).
func (t *Terminal) SelectOutput(p Point) (Selection, bool, error) {
	return t.selectWith("ghostty_terminal_select_output", func(m *engine.Module, out int32) (int32, error) {
		gr, err := t.gridRef(m, p)
		if err != nil {
			return 0, err
		}
		return m.Xghostty_terminal_select_output(t.h, gr, out), nil
	})
}

// AdjustSelection moves the End of sel the way keyboard selection does and
// returns the result.
func (t *Terminal) AdjustSelection(sel Selection, adj SelectionAdjust) (Selection, error) {
	out, _, err := t.selectWith("ghostty_terminal_selection_adjust", func(m *engine.Module, out int32) (int32, error) {
		if err := t.putSelection(m, out, sel); err != nil {
			return 0, err
		}
		return m.Xghostty_terminal_selection_adjust(t.h, out, int32(adj)), nil
	})
	return out, err
}

// SelectionOrder reports the direction of sel.
func (t *Terminal) SelectionOrder(sel Selection) (SelectionOrder, error) {
	var order SelectionOrder
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(szSelection + 4)
		if err != nil {
			return err
		}
		if err := t.putSelection(m, p, sel); err != nil {
			return err
		}
		if err := check("ghostty_terminal_selection_order", m.Xghostty_terminal_selection_order(t.h, p, p+szSelection)); err != nil {
			return err
		}
		order = SelectionOrder(t.in.I32(p + szSelection))
		return nil
	})
	return order, err
}

// OrderedSelection returns sel with its ends swapped as needed:
// OrderForward puts Start at the top left, OrderReverse at the bottom right.
func (t *Terminal) OrderedSelection(sel Selection, want SelectionOrder) (Selection, error) {
	out, _, err := t.selectWith("ghostty_terminal_selection_ordered", func(m *engine.Module, out int32) (int32, error) {
		in, err := t.in.Alloc(szSelection)
		if err != nil {
			return 0, err
		}
		if err := t.putSelection(m, in, sel); err != nil {
			return 0, err
		}
		return m.Xghostty_terminal_selection_ordered(t.h, in, int32(want), out), nil
	})
	return out, err
}

// SelectionContains reports whether p lies inside sel, with the terminal's
// rules for linear and rectangle selections.
func (t *Terminal) SelectionContains(sel Selection, p Point) (bool, error) {
	var ok bool
	err := t.in.Do(func(m *engine.Module) error {
		s, err := t.in.Alloc(szSelection + szPoint + 4)
		if err != nil {
			return err
		}
		if err := t.putSelection(m, s, sel); err != nil {
			return err
		}
		pt := s + szSelection
		putPoint(t.in, pt, p)
		if err := check("ghostty_terminal_selection_contains", m.Xghostty_terminal_selection_contains(t.h, s, pt, pt+szPoint)); err != nil {
			return err
		}
		ok = t.in.Bool(pt + szPoint)
		return nil
	})
	return ok, err
}

// SelectionEqual reports whether a and b select the same cells the same way,
// even when their points use different coordinate spaces.
func (t *Terminal) SelectionEqual(a, b Selection) (bool, error) {
	var eq bool
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(2*szSelection + 4)
		if err != nil {
			return err
		}
		if err := t.putSelection(m, p, a); err != nil {
			return err
		}
		if err := t.putSelection(m, p+szSelection, b); err != nil {
			return err
		}
		if err := check("ghostty_terminal_selection_equal", m.Xghostty_terminal_selection_equal(t.h, p, p+szSelection, p+2*szSelection)); err != nil {
			return err
		}
		eq = t.in.Bool(p + 2*szSelection)
		return nil
	})
	return eq, err
}

// Gesture turns pointer events into selections the way a terminal window
// does: single, double, and triple clicks, drags, and autoscroll. It belongs
// to its terminal.
type Gesture struct {
	t *Terminal
	h int32 // GhosttySelectionGesture
}

// GestureGeometry is the drawn grid's geometry in surface pixels.
type GestureGeometry struct {
	Columns      uint32
	CellWidth    uint32
	PaddingLeft  uint32
	ScreenHeight uint32
}

// GestureInput is one pointer event for a Gesture.
type GestureInput struct {
	Type GestureEventType
	// At is the cell under the pointer: required for press and drag,
	// optional for release (nil means the pointer is off the grid).
	At *Point
	// X and Y are the pointer's surface position in pixels, used for
	// press, drag, and autoscroll ticks when HasPosition is set.
	X, Y        float64
	HasPosition bool
	// TimeNs is a monotonic event time; zero leaves the press untimed, which
	// allows only single clicks.
	TimeNs uint64
	// RepeatDistance (pixels) and RepeatIntervalNs bound what counts as a
	// repeated click. Set both on presses to allow double and triple
	// clicks; zero leaves the engine's initial value.
	RepeatDistance   float64
	RepeatIntervalNs uint64
	// WordBoundary lists the codepoints that end a word; nil uses defaults.
	WordBoundary []rune
	// Behaviors chooses what single, double, and triple clicks select; nil
	// means cell, word, line.
	Behaviors *[3]GestureBehavior
	// Rectangle makes drags select a rectangle.
	Rectangle bool
	// Geometry is required for drags and autoscroll ticks.
	Geometry *GestureGeometry
	// Viewport is the pointer's viewport cell, required for autoscroll
	// ticks.
	Viewport *Point
}

// GestureState is a Gesture's current state.
type GestureState struct {
	Clicks     int // 0 when no gesture is active
	Dragged    bool
	Autoscroll Autoscroll
	Behavior   GestureBehavior
}

// NewGesture creates a selection gesture for the terminal.
func (t *Terminal) NewGesture() (*Gesture, error) {
	var g *Gesture
	err := t.in.Do(func(m *engine.Module) error {
		p, err := t.in.Alloc(4)
		if err != nil {
			return err
		}
		if err := check("ghostty_selection_gesture_new", m.Xghostty_selection_gesture_new(0, p)); err != nil {
			return err
		}
		g = &Gesture{t: t, h: int32(t.in.U32(p))}
		return nil
	})
	return g, err
}

// Event applies a pointer event and returns the selection it produces. ok is
// false when the event produces none (a release, or an idle autoscroll
// tick). The selection is not installed; use SetSelection for that.
func (g *Gesture) Event(e GestureInput) (Selection, bool, error) {
	if g.h == 0 {
		return Selection{}, false, ErrClosed
	}
	t := g.t
	return t.selectWith("ghostty_selection_gesture_event", func(m *engine.Module, out int32) (int32, error) {
		ev, err := t.in.Alloc(4)
		if err != nil {
			return 0, err
		}
		if err := check("ghostty_selection_gesture_event_new", m.Xghostty_selection_gesture_event_new(0, ev, int32(e.Type))); err != nil {
			return 0, err
		}
		h := int32(t.in.U32(ev))
		defer m.Xghostty_selection_gesture_event_free(h)
		if err := g.fill(m, h, e); err != nil {
			return 0, err
		}
		return m.Xghostty_selection_gesture_event(g.h, t.h, h, out), nil
	})
}

func (g *Gesture) fill(m *engine.Module, ev int32, e GestureInput) error {
	t := g.t
	set := func(opt, size int32, put func(p int32) error) error {
		p, err := t.in.Alloc(size)
		if err != nil {
			return err
		}
		if err := put(p); err != nil {
			return err
		}
		return check("ghostty_selection_gesture_event_set", m.Xghostty_selection_gesture_event_set(ev, opt, p))
	}
	if e.At != nil {
		if err := set(selectionGestureEventOptionRef, szGridRef, func(p int32) error {
			gr, err := t.gridRef(m, *e.At)
			if err == nil {
				copy(t.in.View(p, szGridRef), t.in.View(gr, szGridRef))
			}
			return err
		}); err != nil {
			return err
		}
	}
	if e.HasPosition {
		if err := set(selectionGestureEventOptionPosition, szSurfacePosition, func(p int32) error {
			t.in.PutF64(p+offSurfacePositionX, e.X)
			t.in.PutF64(p+offSurfacePositionY, e.Y)
			return nil
		}); err != nil {
			return err
		}
	}
	u64 := func(opt int32, v uint64) error {
		if v == 0 {
			return nil
		}
		return set(opt, 8, func(p int32) error { t.in.PutU64(p, v); return nil })
	}
	if err := u64(selectionGestureEventOptionTimeNs, e.TimeNs); err != nil {
		return err
	}
	if err := u64(selectionGestureEventOptionRepeatIntervalNs, e.RepeatIntervalNs); err != nil {
		return err
	}
	if e.RepeatDistance != 0 {
		if err := set(selectionGestureEventOptionRepeatDistance, 8, func(p int32) error { t.in.PutF64(p, e.RepeatDistance); return nil }); err != nil {
			return err
		}
	}
	if len(e.WordBoundary) > 0 {
		if err := set(selectionGestureEventOptionWordBoundaryCodepoints, szCodepoints, func(p int32) error {
			cps, err := t.putCodepoints(e.WordBoundary)
			t.in.PutU32(p+offCodepointsPtr, uint32(cps))
			t.in.PutU32(p+offCodepointsLen, uint32(len(e.WordBoundary)))
			return err
		}); err != nil {
			return err
		}
	}
	if b := e.Behaviors; b != nil {
		if err := set(selectionGestureEventOptionBehaviors, szSelectionGestureBehaviors, func(p int32) error {
			t.in.PutI32(p+offSelectionGestureBehaviorsSingleClick, int32(b[0]))
			t.in.PutI32(p+offSelectionGestureBehaviorsDoubleClick, int32(b[1]))
			t.in.PutI32(p+offSelectionGestureBehaviorsTripleClick, int32(b[2]))
			return nil
		}); err != nil {
			return err
		}
	}
	if e.Rectangle {
		if err := set(selectionGestureEventOptionRectangle, 1, func(p int32) error { t.in.PutBool(p, true); return nil }); err != nil {
			return err
		}
	}
	if gm := e.Geometry; gm != nil {
		if err := set(selectionGestureEventOptionGeometry, szSelectionGestureGeometry, func(p int32) error {
			t.in.PutU32(p+offSelectionGestureGeometryColumns, gm.Columns)
			t.in.PutU32(p+offSelectionGestureGeometryCellWidth, gm.CellWidth)
			t.in.PutU32(p+offSelectionGestureGeometryPaddingLeft, gm.PaddingLeft)
			t.in.PutU32(p+offSelectionGestureGeometryScreenHeight, gm.ScreenHeight)
			return nil
		}); err != nil {
			return err
		}
	}
	if v := e.Viewport; v != nil {
		if err := set(selectionGestureEventOptionViewport, szPointCoordinate, func(p int32) error {
			t.in.PutU16(p+offPointCoordinateX, v.X)
			t.in.PutU32(p+offPointCoordinateY, v.Y)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// State returns the gesture's current state.
func (g *Gesture) State() GestureState {
	var st GestureState
	if g.h == 0 {
		return st
	}
	_ = g.t.in.Do(func(m *engine.Module) error {
		p, err := g.t.in.Alloc(4)
		if err != nil {
			return err
		}
		get := func(key int32) bool {
			g.t.in.PutU32(p, 0)
			return m.Xghostty_selection_gesture_get(g.h, g.t.h, key, p) == resultSuccess
		}
		if get(selectionGestureDataClickCount) {
			st.Clicks = int(g.t.in.U8(p))
		}
		if get(selectionGestureDataDragged) {
			st.Dragged = g.t.in.Bool(p)
		}
		if get(selectionGestureDataAutoscroll) {
			st.Autoscroll = Autoscroll(g.t.in.I32(p))
		}
		if get(selectionGestureDataBehavior) {
			st.Behavior = GestureBehavior(g.t.in.I32(p))
		}
		return nil
	})
	return st
}

// Reset cancels the active click sequence.
func (g *Gesture) Reset() {
	if g.h == 0 {
		return
	}
	_ = g.t.in.Do(func(m *engine.Module) error {
		m.Xghostty_selection_gesture_reset(g.h, g.t.h)
		return nil
	})
}

// Close releases the gesture. It is idempotent and safe after the terminal
// closed.
func (g *Gesture) Close() error {
	if g.h == 0 || g.t.in.Closed() {
		g.h = 0
		return nil
	}
	h := g.h
	g.h = 0
	return g.t.in.Do(func(m *engine.Module) error {
		m.Xghostty_selection_gesture_free(h, g.t.h)
		return nil
	})
}
