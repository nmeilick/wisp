package drawn

import (
	"fmt"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
)

// The view draws on the terminal's normal screen when it can, so rows that leave the session's screen go into the
// terminal's own scrollback, once and in order, where its search and copy find them; see Options.AltScreen for when
// it draws on the alternate screen instead.

// Terminal modes the view sets, and the reset when it ends: clear the keyboard protocol's stack, leave the alternate
// screen (when on it), then put back every mode a view touches. 1049 saves the cursor on the way to the alternate
// screen and restores it on the way back; it is sent only in pairs, since a 1049 reset on the normal screen restores
// a cursor nobody saved, which puts it in the top left corner.
const (
	enterAlt  = "\x1b[?1049h"
	leaveAlt  = "\x1b[?1049l"
	resetKeys = "\x1b[<99u\x1b[=0;1u"
	resetRest = "\x1b[?2026l\x1b[0m\x1b[4l\x1b[?1l\x1b>\x1b[?7h\x1b[8h\x1b[?5l\x1b[?25h" +
		"\x1b[0 q\x1b[?9l\x1b[?1000l\x1b[?1001l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l" +
		"\x1b[?1004l\x1b[?2004l\x1b]8;;\x1b\\"
)

// maxPushRows bounds the rows one look takes from a session for the scrollback; more are noted as left out.
const maxPushRows = 10000

// wantAlt reports whether the view draws on the alternate screen now, and why, for the bar.
func (v *view) wantAlt() (bool, string) {
	if v.o.AltScreen || v.o.launcher != nil {
		return true, ""
	}
	v.mu.Lock()
	placed := len(v.places) > 0
	v.mu.Unlock()
	p := v.frontPane()
	switch {
	case placed || p == nil || p.info.Terminal.Cols == 0:
		return true, ""
	case p.info.Terminal.AltScreen:
		return true, ""
	case v.boxes.open != nil && v.boxes.open.phase != phaseArrived:
		return true, ""
	}
	// A session the view resizes fits the window soon; one it does not is shown cut.
	if c, r := p.size(); (c > v.area.Cols || r > v.area.Rows) && (v.o.NoResize || !p.isWriter()) {
		return true, "window smaller than the session"
	}
	return false, ""
}

// setScreen switches to the screen the view draws on, returning the bytes that do it. The drawing modes come after
// 1049, which saves the cursor: their scroll region reset moves the cursor to the top left corner.
func (v *view) setScreen(alt bool) []byte {
	if v.screenSet && alt == !v.normal {
		return nil
	}
	var out []byte
	out = append(out, v.popKeys()...)
	switch {
	case alt:
		v.altSaved = v.screenSet && v.normal
		if v.screenSet {
			// What the view drew on the normal screen of its own stays out of the scrollback.
			out = append(out, v.scr.EraseOwn()...)
		}
		if !v.screenSet && !v.handedOver && (v.o.onAlt || v.o.contAlt) {
			out = append(out, compose.Enter...)
		} else {
			out = append(out, enterAlt+compose.Enter...)
		}
		v.scr.SetNormal(false, true)
		v.scr.Invalidate()
	case !v.screenSet && v.o.contAlt && !v.handedOver:
		out = append(out, leaveAlt+compose.EnterModes...)
		v.scr.Invalidate()
		v.scr.SetNormal(true, false)
	case !v.screenSet && v.handedOver:
		// Back from a program the view handed the terminal to: what it left is not worth keeping.
		out = append(out, compose.EnterModes+"\x1b[H\x1b[2J"...)
		v.scr.Invalidate()
		v.scr.SetNormal(true, true)
	case !v.screenSet:
		// What the window showed before, down to the cursor, goes into the scrollback, above the session. The rows
		// below the cursor may keep marks the view does not know.
		out = append(out, v.scr.PushUp(v.rows)...)
		out = append(out, compose.EnterModes...)
		v.scr.SetNormal(true, false)
	default:
		out = append(out, leaveAlt+compose.EnterModes...)
		v.scr.Invalidate()
		v.scr.SetNormal(true, false)
	}
	v.normal, v.screenSet = !alt, true
	return out
}

// takeLines takes the rows that left the screen of the session in front since the last look, for the scrollback.
func (v *view) takeLines() {
	p := v.frontPane()
	if p == nil {
		v.sbID = ""
		return
	}
	in, err := p.rep.Info()
	if err != nil {
		return
	}
	if p.id != v.sbID {
		first := v.sbID == "" && !v.sbStarted
		v.sbID, v.sbSeq, v.sbEntered, v.sbStarted = p.id, in.Seq, in.Entered, true
		v.sbShape = [4]int{in.Terminal.Cols, in.Terminal.Rows, in.Resyncs, in.Reconnects}
		if first && v.o.History > 0 && !in.Terminal.AltScreen {
			scr, err := p.rep.Screen(api.ViewSpec{Format: api.FormatGrid, Scrollback: true})
			if err == nil {
				n := int(min(int64(v.o.History), in.Terminal.History))
				v.pushRows(scr.Grid, n, in.Terminal.Cols)
				v.sbSeq = scr.Seq
			}
		}
		return
	}
	if in.Seq == v.sbSeq {
		return
	}
	shape := [4]int{in.Terminal.Cols, in.Terminal.Rows, in.Resyncs, in.Reconnects}
	if in.Terminal.AltScreen || shape != v.sbShape {
		// A resize reflows the history and a rebuilt picture brings it anew: neither moved rows off the screen, so
		// the count starts over from here.
		v.sbSeq, v.sbEntered, v.sbShape = in.Seq, in.Entered, shape
		return
	}
	n := int(in.Entered - v.sbEntered)
	if held := int(in.Terminal.History); n > held {
		// The history dropped some of them before this look.
		v.lines.LeftOut(uint64(n - held))
		n = held
	}
	if n > 0 {
		scr, err := p.rep.Screen(api.ViewSpec{Format: api.FormatGrid, Scrollback: true,
			Tail: min(n, maxPushRows) + in.Terminal.Rows})
		if err != nil || scr.Seq != in.Seq {
			return // more came meanwhile: the next look, which that change brings, takes it
		}
		v.pushRows(scr.Grid, n, in.Terminal.Cols)
	}
	v.sbSeq, v.sbEntered = in.Seq, in.Entered
}

// pushRows holds the last n history rows of g (rows 0 and above it) for the scrollback.
func (v *view) pushRows(g *api.Grid, n, cols int) {
	if g == nil || n <= 0 || cols <= 0 {
		return
	}
	if n > maxPushRows {
		v.lines.LeftOut(uint64(n - maxPushRows))
		n = maxPushRows
	}
	part := &api.Grid{Styles: g.Styles, Colors: g.Colors, Reverse: g.Reverse}
	for _, l := range g.Lines {
		if l.Row <= 0 && l.Row > int64(-n) {
			l.Row += int64(n)
			part.Lines = append(part.Lines, l)
		}
	}
	c := compose.FromGrid(part, cols, n)
	for y := range n {
		v.lines.Push(c.Row(y), c.Wrapped(y), v.sbWrapped)
		v.sbWrapped = c.Wrapped(y)
	}
}

// leaveBytes returns what gives the terminal back as the view ends. On the normal screen the last picture stays,
// without the view's own rows, with the cursor on the row below its last row with text or colour, or below the
// session's cursor, whichever is lower; on the alternate screen see resetBytes.
func (v *view) leaveBytes() []byte {
	switch {
	case !v.screenSet || !v.normal:
		return v.resetBytes()
	}
	out := append([]byte(nil), v.scr.EraseOwn()...)
	last := -1
	if f := v.lastFrame; f != nil {
		_, rows := f.Size()
		for y := range rows {
			for _, c := range f.Row(y) {
				if !c.Own && (c.Text != "" || c.Style != (api.Style{})) {
					last = y
					break
				}
			}
		}
		if cur := f.Cursor(); cur.Placed {
			last = max(last, cur.Y)
		}
	}
	out = fmt.Appendf(out, "\x1b[0m\x1b[%d;1H", max(last, 0)+1)
	if last >= 0 {
		out = append(out, "\r\n"...)
	}
	return append(out, resetKeys+resetRest...)
}

// resetBytes puts back every mode the view touches as it ends, leaving the alternate screen only when the view is on
// it and the terminal was not on it before the view (Options.onAlt).
func (v *view) resetBytes() []byte {
	if v.o.contAlt && !v.screenSet {
		return []byte(resetKeys + leaveAlt + resetRest)
	}
	if !v.screenSet || v.normal || v.o.onAlt {
		return []byte(resetKeys + resetRest)
	}
	return v.leaveAltBytes()
}

// leaveAltBytes puts back every mode the view touches and leaves the alternate screen. 1049 puts the cursor back
// where it was when the view went there; when that was on the picture the view drew on the normal screen, the cursor
// moves to the next row, so that nothing written after the view lands in the middle of the picture.
func (v *view) leaveAltBytes() []byte {
	out := []byte(resetKeys + leaveAlt + resetRest)
	if v.altSaved {
		out = append(out, "\r\n"...)
	}
	return out
}

// enterBytes takes the terminal (again): the input modes a view needs, without moving the cursor or erasing what the
// terminal shows, since 1049 may still have to save the cursor (see setScreen); first also pushes the window title
// the view will set.
func (v *view) enterBytes(first bool) []byte {
	out := []byte(pasteOn)
	if first && v.o.Title && v.o.launcher == nil && !v.o.titleKept {
		out = append(out, titlePush...)
	}
	return out
}
