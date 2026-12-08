package compose

import "slices"

// PointerAction is what a mouse report does.
type PointerAction uint8

// Pointer actions.
const (
	Press   PointerAction = iota // a button went down
	Release                      // a button went up
	Drag                         // the pointer moved with a button down
	Move                         // the pointer moved with no button down
	Wheel                        // the wheel turned
)

// PointerEvent is a mouse report in screen cells, counted from 0.
type PointerEvent struct {
	Action PointerAction
	// Button is the button that went down or up, 0 to 15. A release with a negative Button releases every button, for
	// the legacy mouse encodings that do not say which one went up.
	Button int
	X, Y   int
}

// Pointer routes mouse reports to layers. A press goes to the layer under the pointer, and that layer keeps the drag
// and the release, clamped to its edges, until every button is up; a press that went to no layer takes its drag and
// release with it. The zero value is ready to use.
type Pointer struct {
	down uint16 // buttons held, one bit each
	to   *Layer // where the first press went; nil when nowhere
}

// Route returns where ev goes: the layer and its source cell. accept, when not nil, says which layers take mouse
// reports (such as only the one that has the keys); a report over a layer it refuses, or over no layer, goes nowhere
// and Route returns false.
func (p *Pointer) Route(c *Compositor, ev PointerEvent, accept func(*Layer) bool) (Hit, bool) {
	bit := uint16(1) << min(max(ev.Button, 0), 15)
	if ev.Action == Move {
		*p = Pointer{}
	}
	held := false
	if p.down != 0 {
		switch ev.Action {
		case Press:
			// A press of a button already down follows a release that never came, and starts a drag of its own, as
			// does a press while the drag goes nowhere.
			held = p.to != nil && p.down&bit == 0
		case Release, Drag:
			held = true
		}
	}
	if held {
		switch {
		case ev.Action == Press:
			p.down |= bit
		case ev.Action == Release && ev.Button < 0:
			p.down = 0
		case ev.Action == Release:
			p.down &^= bit
		}
		l := p.to
		if l == nil {
			return Hit{}, false
		}
		area := c.visible(l)
		if area.Empty() || !slices.Contains(c.layers, l) || accept != nil && !accept(l) {
			p.to = nil
			return Hit{}, false
		}
		x := min(max(ev.X, area.X), area.X+area.Cols-1)
		y := min(max(ev.Y, area.Y), area.Y+area.Rows-1)
		return Hit{Layer: l, X: x - l.Rect.X + l.Offset.X, Y: y - l.Rect.Y + l.Offset.Y}, true
	}
	h, ok := c.HitTest(ev.X, ev.Y)
	ok = ok && (accept == nil || accept(h.Layer))
	if ev.Action == Press {
		p.down, p.to = bit, nil
		if ok {
			p.to = h.Layer
		}
	}
	if !ok {
		return Hit{}, false
	}
	return h, true
}
