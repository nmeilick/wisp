package drawn

import (
	"slices"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
)

// Box hand-over timing.
const (
	// boxPause is how long the person pauses typing before a box with grab pause opens.
	boxPause = time.Second
	// settlePause is how long keys pause after the box is shown before they go to it, and after a box closed before
	// they go anywhere again.
	settlePause = 500 * time.Millisecond
	// answerWait is how long the view waits for the cursor report that shows the box is on the screen.
	answerWait = 2 * time.Second
	// boxSleep is how long a box with the keys waits for one before it sleeps; the key that wakes it is dropped.
	boxSleep = time.Minute
	// quietPress is how soon the detach key does nothing again after it opened or set aside a box.
	quietPress = time.Second
	// receiptFor is how long the line tells that a box closed, once a key went to it.
	receiptFor = 2 * time.Second
)

// boxPhase is where the open box is in its hand-over.
type boxPhase uint8

const (
	phaseArrived boxPhase = iota // known; opens once the person pauses (grab pause) or at once (grab now)
	phaseOpening                 // painted; the view asks for a cursor report on the box's first cell
	phaseSettle                  // the report came; keys wait for a pause
	phaseKeys                    // keys go to the box
	phaseAsleep                  // no key for a minute; the next key wakes it and is dropped
	phaseAside                   // the person set it aside; only the detach key opens it again
)

func (p boxPhase) String() string {
	return [...]string{"arrived", "opening", "settle", "keys", "asleep", "aside"}[p]
}

// clientBox is a box over the session in front, as this view shows it.
type clientBox struct {
	id       api.ID
	title    string
	grab     api.Grab
	backdrop api.Backdrop
	pane     *pane
	phase    boxPhase
	shown    bool // this view attached to it as a viewer, which marks it shown
	writer   bool // this view holds its writer role, which marks it held
	asked    compose.Point
	askedAt  time.Time
	reportAt time.Time
	keysAt   time.Time
	frozen   *compose.Canvas // the frozen backdrop, taken when it opened
	frozenAt time.Time
	rect     compose.Rect // the frame's rectangle in the window, set by the layout
	keyed    bool         // a key went to it
	// elsewhere: another client holds its writer role; noAnswer: the terminal never answered its cursor report.
	elsewhere, noAnswer bool
	shadow              *compose.Layer // the one-cell shadow the open box throws
	unfold              anim           // the box unfolding as it opens
	unfoldFrom          compose.Rect   // where the note that announced it showed, which it unfolds from
}

// receipt is the line that tells a box closed.
type receipt struct {
	title string
	// until is when it goes; zero: at the first key that goes on (byKey), or, for a box that ended while set
	// aside, only by the detach key.
	until time.Time
	byKey bool
}

// keyRoute is where a unit of input goes while boxes are over the session.
type keyRoute uint8

const (
	routeUnder keyRoute = iota // the session underneath
	routeBox                   // the open box
	routeDrop                  // nowhere: the box is not shown yet, or keys have not paused since one closed
)

// boxSet is the boxes over the session in front and the hand-over of the keyboard between them and the session. It
// does no IO: the view feeds it boxes, keys with their times, and cursor reports, and acts on what it says.
type boxSet struct {
	list      []*clientBox // oldest first
	open      *clientBox   // the box being handed the keyboard or holding it; nil when none
	lastKey   time.Time
	dropping  time.Time // a box closed then: keys are dropped until they pause
	lastPress time.Time
	lastEsc   time.Time // Esc set a box aside then, or was dropped after that
	receipt   *receipt
}

func (b *boxSet) get(id api.ID) *clientBox {
	for _, x := range b.list {
		if x.id == id {
			return x
		}
	}
	return nil
}

// add records a box that appeared over the session.
func (b *boxSet) add(x *clientBox) {
	if x.grab == "" {
		x.grab = api.GrabPause
	}
	b.list = append(b.list, x)
}

// remove forgets a box that ended; it reports whether it was the open one.
func (b *boxSet) remove(id api.ID, now time.Time) bool {
	i := slices.IndexFunc(b.list, func(x *clientBox) bool { return x.id == id })
	if i < 0 {
		return false
	}
	x := b.list[i]
	b.list = slices.Delete(b.list, i, i+1)
	switch {
	case b.open == x:
		b.open = nil
		b.dropping = now
		if x.grab == api.GrabPause {
			r := &receipt{title: x.title, byKey: !x.keyed}
			if x.keyed {
				r.until = now.Add(receiptFor)
			}
			b.receipt = r
		}
		return true
	case x.phase == phaseAside:
		b.receipt = &receipt{title: x.title}
	}
	return false
}

// takesKeys reports whether a box takes the keyboard at all.
func (x *clientBox) takesKeys() bool { return x.grab != api.GrabNever }

// tick advances the hand-over to now: a waiting box opens when its grab allows, a report that never came counts as
// come, a settled box gets the keys, and a box without keys falls asleep.
func (b *boxSet) tick(now time.Time) {
	if r := b.receipt; r != nil {
		// A receipt that stays until a key gives way to a box that waits.
		if r.byKey && r.until.IsZero() && b.waiting() > 0 {
			r.until = now.Add(receiptFor)
		}
		if !r.until.IsZero() && !now.Before(r.until) {
			b.receipt = nil
		}
	}
	if b.open == nil && b.receipt == nil {
		for _, x := range b.list {
			if x.takesKeys() && x.phase == phaseArrived &&
				(x.grab == api.GrabNow || now.Sub(b.lastKey) >= boxPause) {
				b.open = x
				x.phase = phaseOpening
				x.askedAt = time.Time{}
				break
			}
		}
	}
	x := b.open
	if x == nil {
		return
	}
	switch x.phase {
	case phaseOpening:
		if !x.askedAt.IsZero() && now.Sub(x.askedAt) >= answerWait {
			x.noAnswer = true
			b.reported(now)
		}
	case phaseSettle:
		if now.Sub(laterOf(x.reportAt, b.lastKey)) >= settlePause {
			x.phase, x.keysAt = phaseKeys, now
		}
	case phaseKeys:
		if x.grab == api.GrabPause && now.Sub(laterOf(x.keysAt, b.lastKey)) >= boxSleep {
			x.phase = phaseAsleep
		}
	}
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// deadline returns when tick has something to do next; zero when nothing waits.
func (b *boxSet) deadline() time.Time {
	var d time.Time
	soonest := func(t time.Time) {
		if d.IsZero() || t.Before(d) {
			d = t
		}
	}
	if r := b.receipt; r != nil && !r.until.IsZero() {
		soonest(r.until)
	}
	if b.open == nil && b.receipt == nil {
		for _, x := range b.list {
			if x.takesKeys() && x.phase == phaseArrived {
				if x.grab == api.GrabNow {
					soonest(time.Unix(0, 1))
				} else {
					soonest(b.lastKey.Add(boxPause))
				}
			}
		}
	} else if x := b.open; x != nil {
		switch x.phase {
		case phaseOpening:
			if !x.askedAt.IsZero() {
				soonest(x.askedAt.Add(answerWait))
			}
		case phaseSettle:
			soonest(laterOf(x.reportAt, b.lastKey).Add(settlePause))
		case phaseKeys:
			if x.grab == api.GrabPause {
				soonest(laterOf(x.keysAt, b.lastKey).Add(boxSleep))
			}
		}
	}
	if !b.dropping.IsZero() {
		soonest(laterOf(b.dropping, b.lastKey).Add(settlePause))
	}
	return d
}

// ask returns the window cell to ask a cursor report on, when the open box waits to be confirmed on the screen.
func (b *boxSet) ask() (compose.Point, bool) {
	x := b.open
	if x == nil || x.phase != phaseOpening || !x.askedAt.IsZero() || x.rect.Empty() {
		return compose.Point{}, false
	}
	return compose.Point{X: x.rect.X + 1, Y: x.rect.Y + 1}, true
}

// asked records that the report was asked for.
func (b *boxSet) asked(p compose.Point, now time.Time) {
	if x := b.open; x != nil && x.phase == phaseOpening {
		x.asked, x.askedAt = p, now
	}
}

// report takes a cursor report (row and col from 1); it reports whether it confirmed the open box.
func (b *boxSet) report(row, col int, now time.Time) bool {
	x := b.open
	if x == nil || x.phase != phaseOpening || x.askedAt.IsZero() {
		return false
	}
	if row != x.asked.Y+1 || col != x.asked.X+1 {
		// The terminal moved the cursor elsewhere, as when the window changed meanwhile: ask again.
		x.askedAt = time.Time{}
		return false
	}
	b.reported(now)
	return true
}

func (b *boxSet) reported(now time.Time) {
	x := b.open
	x.reportAt = now
	if x.grab == api.GrabNow {
		x.phase, x.keysAt = phaseKeys, now
		return
	}
	x.phase = phaseSettle
}

// reopen asks for the open box's place on the screen to be confirmed again, after its size or place changed.
func (b *boxSet) reopen() {
	if x := b.open; x != nil && x.phase == phaseOpening {
		x.askedAt = time.Time{}
	}
}

// route says where a key read at now goes, and notes it as typing.
func (b *boxSet) route(now time.Time) keyRoute {
	defer func() { b.lastKey = laterOf(b.lastKey, now) }()
	if b.inDrop(now) {
		return routeDrop
	}
	x := b.open
	if x == nil {
		// A receipt of a box that got no key goes with this key, which goes on.
		if r := b.receipt; r != nil && r.byKey {
			b.receipt = nil
		}
		return routeUnder
	}
	switch x.phase {
	case phaseKeys:
		if x.grab == api.GrabPause && now.Sub(laterOf(x.keysAt, b.lastKey)) >= boxSleep {
			x.phase = phaseAsleep
			x.keysAt = now
			return routeDrop
		}
		x.keyed = true
		return routeBox
	case phaseAsleep:
		x.phase, x.keysAt = phaseKeys, now
		return routeDrop
	case phaseSettle:
		// The pause starts over.
		return routeDrop
	}
	return routeDrop
}

// quietRoute says where input that is no key (mouse motion, focus) goes; it does not count as typing.
func (b *boxSet) quietRoute(now time.Time) keyRoute {
	if b.inDrop(now) {
		return routeDrop
	}
	if x := b.open; x != nil {
		if x.phase == phaseKeys {
			return routeBox
		}
		return routeDrop
	}
	return routeUnder
}

func (b *boxSet) inDrop(now time.Time) bool {
	if b.dropping.IsZero() {
		return false
	}
	if now.Sub(laterOf(b.dropping, b.lastKey)) < settlePause {
		return true
	}
	b.dropping = time.Time{}
	return false
}

// pressAction is what the detach key did with boxes.
type pressAction uint8

const (
	pressNone   pressAction = iota // boxes took no part: the key does its usual thing
	pressQuiet                     // pressed again too soon: nothing happens
	pressAside                     // the open box was set aside
	pressOpened                    // a waiting box opened
)

// press handles the detach key: it sets the open box aside, or opens a box that waits, before it may detach.
func (b *boxSet) press(now time.Time) pressAction {
	if now.Sub(b.lastPress) < quietPress {
		b.lastPress = now
		if b.open != nil || b.waiting() > 0 {
			return pressQuiet
		}
	}
	if x := b.open; x != nil {
		if x.phase == phaseAsleep {
			x.phase, x.keysAt = phaseKeys, now
			return pressQuiet
		}
		b.setAside(now)
		b.lastPress = now
		return pressAside
	}
	if b.receipt != nil {
		b.receipt = nil
		b.lastPress = now
		return pressQuiet
	}
	for _, x := range b.list {
		if x.takesKeys() && (x.phase == phaseAside || x.phase == phaseArrived) {
			b.open = x
			x.phase, x.askedAt = phaseOpening, time.Time{}
			b.lastPress = now
			return pressOpened
		}
	}
	return pressNone
}

func (b *boxSet) setAside(now time.Time) {
	b.open.phase = phaseAside
	b.open = nil
	b.dropping = now
}

// escape takes Esc read at now: it sets the open box aside once the box has the keys, and is dropped within
// quietPress of an Esc that did. It reports whether it took the key.
func (b *boxSet) escape(now time.Time) bool {
	if x := b.open; x != nil {
		if x.phase != phaseKeys || x.grab == api.GrabPause && now.Sub(laterOf(x.keysAt, b.lastKey)) >= boxSleep {
			return false
		}
		b.lastKey = laterOf(b.lastKey, now)
		b.setAside(now)
		b.lastEsc = now
		return true
	}
	if !b.lastEsc.IsZero() && now.Sub(b.lastEsc) < quietPress {
		b.lastEsc = now
		return true
	}
	return false
}

// waiting counts the boxes that wait to be opened.
func (b *boxSet) waiting() int {
	n := 0
	for _, x := range b.list {
		if x != b.open && x.takesKeys() {
			n++
		}
	}
	return n
}

// keyboard reports whether a box holds the keyboard or is being handed it, so extensions may not move the focus.
func (b *boxSet) keyboard() bool { return b.open != nil }

// line returns the box the view's line tells about: the oldest box that waits, when none is open.
func (b *boxSet) line() *clientBox {
	if b.open != nil || b.receipt != nil {
		return nil
	}
	for _, x := range b.list {
		if x.takesKeys() {
			return x
		}
	}
	return nil
}

// position returns the open box's place among the boxes that take keys, from 1, and their count.
func (b *boxSet) position() (int, int) {
	at, of := 0, 0
	for _, x := range b.list {
		if !x.takesKeys() {
			continue
		}
		of++
		if x == b.open {
			at = of
		}
	}
	return at, of
}
