package drawn

import (
	"strconv"
	"time"

	"github.com/nmeilick/wisp/compose"
)

// The focus gate: after the keys moved to another session or layer, keys typed before the terminal confirmed the new
// picture with a cursor report are dropped, so nothing typed for one place lands in another. A move the person did
// not make (a session ended, an extension moved the keys on its own), and keys going back from a layer to a session,
// first wait for keys to pause. Releases of keys pressed before the move never cross it.

const (
	// gatePause is how long keys pause before the gate asks for its cursor report.
	gatePause = 500 * time.Millisecond
	// gateHold is how long the gate waits for the report before it opens anyway.
	gateHold = 2 * time.Second
	// personWindow is how soon after the person's key or click a move counts as theirs.
	personWindow = 250 * time.Millisecond
	// droppedFor is how long the view says how many keys it dropped.
	droppedFor = 2 * time.Second
	// prodHold is how long the gate holds keys at least after they moved into a production session, so typing
	// meant for the session before never lands there.
	prodHold = 300 * time.Millisecond
)

// focusGate holds the keys after a move until the terminal shows where they go.
type focusGate struct {
	on           bool
	since        time.Time
	quiet        time.Time // non-zero: keys must pause from then before the report is asked
	asked        bool
	cell         compose.Point
	dropReleases bool
	dropped      int
	droppedUntil time.Time
	holdUntil    time.Time // the gate stays closed until then even after its report came
	confirmed    bool      // the report came while the hold lasted
}

// hold keeps the gate closed until at least now+d, as after keys moved into a production session; a gate that is
// open closes as after a move by the person.
func (g *focusGate) hold(d time.Duration, now time.Time) {
	if !g.on {
		g.move(true, false, false, now)
	}
	g.holdUntil = now.Add(d)
}

// move closes the gate after the keys moved: from or to an extension's layer (fromLayer, toLayer), by the person or
// not.
func (g *focusGate) move(person, fromLayer, toLayer bool, now time.Time) {
	*g = focusGate{on: true, since: now, dropReleases: true, dropped: g.dropped, droppedUntil: g.droppedUntil,
		holdUntil: g.holdUntil}
	if !person || fromLayer && !toLayer {
		g.quiet = now
	}
}

// tick moves the gate on: a pause ends the wait for one, and a report that never came opens it.
func (g *focusGate) tick(now time.Time) {
	if !g.on {
		return
	}
	if g.confirmed && !now.Before(g.holdUntil) {
		g.on, g.confirmed = false, false
		return
	}
	if !g.quiet.IsZero() {
		if now.Sub(g.quiet) >= gatePause {
			g.quiet, g.since = time.Time{}, now
		}
		return
	}
	if now.Sub(g.since) >= gateHold && !now.Before(g.holdUntil) {
		g.on = false
	}
}

// deadline returns when tick has something to do.
func (g *focusGate) deadline() time.Time {
	switch {
	case !g.on:
		return time.Time{}
	case g.confirmed:
		return g.holdUntil
	case !g.quiet.IsZero():
		return g.quiet.Add(gatePause)
	}
	return laterOf(g.since.Add(gateHold), g.holdUntil)
}

// ask returns where to ask the cursor report, when it is due; rows is the window's height.
func (g *focusGate) ask(cols, rows int) (compose.Point, bool) {
	if !g.on || !g.quiet.IsZero() || g.asked {
		return compose.Point{}, false
	}
	if rows < 2 {
		// A report on row 1 reads as a key; with one row the gate opens after its pause.
		g.on = false
		return compose.Point{}, false
	}
	g.asked, g.cell = true, compose.Point{X: max(cols-1, 0), Y: rows - 1}
	return g.cell, true
}

// report takes a cursor report; it reports whether it was the gate's.
func (g *focusGate) report(row, col int, now time.Time) bool {
	if !g.on || !g.asked || row != g.cell.Y+1 || col != g.cell.X+1 {
		return false
	}
	if now.Before(g.holdUntil) {
		g.confirmed = true
		return true
	}
	g.on = false
	return true
}

// drops reports whether the gate drops an event: everything but reports while it is closed (keys counted, and the
// pause starting over), and releases after a move until a key is pressed.
func (g *focusGate) drops(ev event, now time.Time) bool {
	if g.on {
		if ev.kind == evKey || ev.kind == evPaste || ev.kind == evMouse && !ev.mouse.motion {
			if now.After(g.droppedUntil) {
				g.dropped = 0
			}
			g.dropped++
			g.droppedUntil = now.Add(droppedFor)
			if !g.quiet.IsZero() {
				g.quiet = now
			}
		}
		return true
	}
	if g.dropReleases && ev.kind == evKey {
		if ev.release {
			return true
		}
		g.dropReleases = false
	}
	return false
}

// droppedNote says how many keys the gate dropped lately; empty when none.
func (g *focusGate) droppedNote(now time.Time) string {
	if g.dropped == 0 || now.After(g.droppedUntil) {
		return ""
	}
	if g.dropped == 1 {
		return "1 key dropped"
	}
	return strconv.Itoa(g.dropped) + " keys dropped"
}
