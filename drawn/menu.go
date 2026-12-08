package drawn

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
)

// The menu is a strip on the bottom row that the detach key opens, with a help card above it that '?' opens. It is
// always on top: over extensions' layers and boxes.

const (
	// noticeFor is how long the view's own notices show.
	noticeFor = 5 * time.Second
	// barAutoFor is how long the bar in BarAuto shows after the view starts.
	barAutoFor = 2500 * time.Millisecond
)

type menuState uint8

const (
	menuClosed menuState = iota
	menuStrip
	menuHelp
)

// menuItem is an entry of the menu: its key, the strip's label, its tier (higher tiers go first when the window is
// narrow), the card's column, and what the card and the palette say it does. noCard keeps it off the card, which
// shows it with another key (N with n).
type menuItem struct {
	key, label string
	tier       int
	group      string
	what       string
	noCard     bool
}

// menuHit is where an entry of the strip or the card shows, for clicks: a menu key, or a hit of the palette's search.
type menuHit struct {
	x0, x1, y int
	key       string
	hit       int // the index in palette.hits plus one; 0 for a key
}

// The card's columns.
const (
	grpSession = "Session"
	grpBoxes   = "Boxes"
	grpGroup   = "Group"
	grpOthers  = "Sessions"
	grpView    = "View"
)

// menuItems are the menu's entries now.
func (v *view) menuItems() []menuItem {
	var items []menuItem
	add := func(key, label string, tier int, group, what string) {
		items = append(items, menuItem{key: key, label: label, tier: tier, group: group, what: what})
	}
	if v.boxes.receipt != nil || v.boxes.line() != nil {
		add("o", "o box", 0, grpBoxes, "open the box")
	}
	if v.boxes.open != nil {
		add("a", "a aside", 0, grpBoxes, "set the box aside")
	}
	v.mu.Lock()
	modal := v.topModalLocked()
	v.mu.Unlock()
	if modal != nil {
		add("c", "c close", 0, grpBoxes, "close the layer")
	}
	add("d", "d detach", 0, grpSession, "detach")
	if !v.o.ReadOnly {
		if p := v.frontPane(); p != nil && p.isWriter() {
			add("r", "r ro", 1, grpSession, "read-only")
		} else {
			add("w", "w take", 1, grpSession, "take control")
		}
	}
	others := grpOthers
	if v.o.Group != "" {
		others = grpGroup
		add("n", "n/N member", 1, grpGroup, "next member")
		items = append(items, menuItem{key: "N", label: "N", tier: 99, group: grpGroup, what: "previous member", noCard: true})
		add("|", "| split", 3, grpGroup, "side by side")
		add("-", "-", 99, grpGroup, "stacked")
		add("t", "t", 99, grpGroup, "tiles")
		add("z", "z", 99, grpGroup, "zoom")
	}
	add("!", "! next", 1, others, "next that needs you")
	add("l", "l list", 1, others, "list sessions")
	if v.o.Menu == MenuFull {
		add("L", "L launcher", 3, others, "open the launcher")
	}
	if v.o.Pager != nil {
		add("p", "p pager", 2, grpSession, "scrollback in pager")
	}
	rec, recWhat := "R rec", "start recording"
	if v.recording {
		rec, recWhat = "R stop", "stop recording"
	}
	add("C", "C cmds", 3, grpSession, "commands run here")
	add("y", "y copy", 2, grpSession, "copy the screen")
	add("R", rec, 3, grpSession, recWhat)
	add("m", "m mark", 3, grpSession, "drop a mark")
	add("/", "/ search", 2, grpView, "search the scrollback")
	add("Tab", "Tab overview", 2, grpView, "overview of sessions")
	add("b", "b bar", 2, grpView, "show or hide the bar")
	if v.o.Group != "" {
		add("g", "g rail", 3, grpView, "side rail")
	}
	add("s", "s send", 3, grpSession, "send "+v.o.DetachKeyName())
	add("?", "? help", 0, grpView, "all keys")
	add("Esc", "Esc", 0, grpView, "close")
	return items
}

// menuKey0 reports whether key is one of the menu's keys even while the card does not list it, as w while the view
// writes already: it acts as it always did (a notice, or closing the menu) instead of starting a search.
func (v *view) menuKey0(key string) bool {
	switch key {
	case "Esc", "o", "a", "c", "d", "r", "w", "p", "y", "R", "m", "b", "s", "!", "l", "C":
		return true
	case "n", "N":
		return v.o.Group != ""
	case "L":
		return v.o.Menu == MenuFull
	}
	return false
}

// menuKnows reports whether key is one of the menu's keys now.
func (v *view) menuKnows(key string) bool {
	return slices.ContainsFunc(v.menuItems(), func(it menuItem) bool { return it.key == key })
}

// openMenu opens the strip.
func (v *view) openMenu() {
	v.menu = menuStrip
	v.wakeUp()
}

func (v *view) closeMenu() {
	v.menu = menuClosed
	v.pal = palette{}
	v.wakeUp()
}

// menuKey handles input while the menu is open.
func (v *view) menuKey(ev event, now time.Time) {
	if v.pal.searching() {
		v.palKey(ev, now)
		return
	}
	switch ev.kind {
	case evMouse:
		m := ev.mouse
		if m.release || m.motion || m.button != 0 {
			return
		}
		for _, h := range v.menuHits {
			if m.y == h.y && m.x >= h.x0 && m.x < h.x1 {
				v.menuAction(h.key, now)
				return
			}
		}
		if r := v.menuLayer.Rect; !v.menuLayer.Hidden && r.Contains(compose.Point{X: m.x, Y: m.y}) {
			return // a click inside the card, not on a key
		}
		v.closeMenu()
		return
	case evKey:
	case evPaste:
		if v.menu == menuStrip {
			v.startSearch(ev.paste)
		}
		return
	default:
		return
	}
	if ev.release {
		return
	}
	switch {
	case ev.key == v.detach:
		if v.menu == menuHelp {
			v.menu = menuStrip
			v.wakeUp()
			return
		}
		switch v.o.DoubleTap {
		case DoubleTapDetach:
			v.menuAction("d", now)
		case DoubleTapClose:
			v.closeMenu()
		default:
			v.menuAction("s", now)
		}
		return
	case ev.key == "Esc":
		if v.menu == menuHelp {
			v.menu = menuStrip
			v.wakeUp()
			return
		}
		v.closeMenu()
		return
	case v.menu == menuHelp:
		if ev.key == "?" || ev.key == "q" {
			v.menu = menuStrip
			v.wakeUp()
		}
		return
	case ev.key == "Space":
		v.startSearch("")
		return
	case !v.menuKnows(ev.key) && !v.menuKey0(ev.key) && searchStarts(ev.key):
		// A character the card does not list starts a search with it.
		v.startSearch(ev.key)
		return
	}
	v.menuAction(ev.key, now)
}

// menuAction runs the menu's entry for key.
func (v *view) menuAction(key string, now time.Time) {
	if key == "?" {
		if v.menu == menuHelp {
			v.menu = menuStrip
		} else {
			v.menu = menuHelp
		}
		v.wakeUp()
		return
	}
	if !v.menuKey0(key) && !v.menuKnows(key) {
		return
	}
	v.closeMenu()
	p := v.frontPane()
	switch key {
	case "o":
		if v.boxes.receipt != nil || v.boxes.line() != nil {
			v.pressBoxes(now.Add(quietPress))
		}
	case "a":
		if v.boxes.open != nil {
			v.pressBoxes(now.Add(quietPress))
		}
	case "c":
		v.mu.Lock()
		modal := v.topModalLocked()
		v.mu.Unlock()
		if modal != nil {
			if err := modal.ext.rt.LayerClosed(v.ctx, modal.id); err != nil {
				v.log.Debug("closing a layer failed", "err", err)
			}
		}
	case "d":
		if v.o.NoDetach && p != nil && p.isWriter() {
			v.setNotice("detach is disabled here")
			return
		}
		v.end(HowDetached, "", nil)
	case "r", "w":
		v.toggleWriter(key)
	case "p":
		if v.o.Pager == nil || p == nil {
			return
		}
		id := p.id
		v.handOver(func() error { return v.o.Pager(v.ctx, id) })
	case "y":
		v.copyScreen()
	case "R":
		v.toggleRecording()
	case "m":
		if p == nil {
			return
		}
		sess := p.sess
		v.async(func(ctx context.Context) string {
			if err := sess.MarkRecording(ctx, api.MarkRequest{Label: "mark"}); err != nil {
				return "no mark: " + errText(err)
			}
			return "dropped mark"
		})
	case "b":
		if v.barMode == BarAlways {
			v.barMode = BarOff
		} else {
			v.barMode = BarAlways
		}
		v.mu.Lock()
		v.layoutDirty = true
		v.mu.Unlock()
	case "s":
		if p != nil {
			p.send(v.ctx, v.detachRaw)
		}
	case "n", "N":
		v.switchFront(v.cycleMember(key == "n"))
	case "L":
		v.end(HowSwitch, "", nil)
	case "l":
		v.openList()
	case "C":
		v.openRecords()
	case "/":
		v.openCopy()
	case "!":
		v.jumpToAttention()
	case "Tab":
		v.openOverview()
	case "|", "-", "t", "z":
		v.runExtensionAction("layout", layoutAction(key))
	case "g":
		v.runExtensionAction("rail", "rail_toggle")
	}
}

// cycleMember returns the running member after (or before) the one in front, by number.
func (v *view) cycleMember(next bool) string {
	var list []api.SessionInfo
	for _, in := range v.members {
		if running(in) {
			list = append(list, in)
		}
	}
	if len(list) == 0 {
		return v.front
	}
	slices.SortFunc(list, func(a, b api.SessionInfo) int { return a.Number - b.Number })
	i := slices.IndexFunc(list, func(in api.SessionInfo) bool { return in.Member == v.front })
	if next {
		i = (i + 1) % len(list)
	} else {
		i = (i - 1 + len(list)) % len(list)
	}
	return list[i].Member
}

// toggleWriter gives the writer role back (r) or takes it (w).
func (v *view) toggleWriter(key string) {
	p := v.frontPane()
	if p == nil {
		return
	}
	writer := p.isWriter()
	switch {
	case key == "r" && !writer:
		v.setNotice("already in read-only mode")
	case key == "w" && writer:
		v.setNotice("already in control")
	case key == "r":
		p.release(v.ctx)
		v.setNotice("read-only mode (press " + v.o.DetachKeyName() + " w to take control)")
	case v.o.ReadOnly:
		v.setNotice("this view only watches")
	default:
		cols, rows := v.fitFor(v.front)
		if err := p.acquire(v.ctx, v.label, true, cols, rows, v.termColors()); err != nil {
			v.setNotice("taking control failed: " + errText(err))
			return
		}
		v.setNotice("in control")
	}
}

// copyScreen puts the text of the session in front on the clipboard with OSC 52.
func (v *view) copyScreen() {
	p := v.frontPane()
	if p == nil {
		return
	}
	scr, err := p.rep.Screen(api.ViewSpec{Format: api.FormatPlain})
	if err != nil {
		v.setNotice("copying failed: " + errText(err))
		return
	}
	text := strings.TrimRight(scr.Text, "\n") + "\n"
	v.pending = append(v.pending, "\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(text))+"\x1b\\"...)
	v.setNotice("copied screen to clipboard")
}

// toggleRecording starts or stops the recording of the session in front.
func (v *view) toggleRecording() {
	p := v.frontPane()
	if p == nil {
		return
	}
	sess, on := p.sess, v.recording
	v.recording = !on
	v.async(func(ctx context.Context) string {
		if on {
			if _, err := sess.StopRecording(ctx); err != nil {
				return "stopping the recording failed: " + errText(err)
			}
			return "recording stopped"
		}
		if _, err := sess.StartRecording(ctx, api.RecordingSpec{}); err != nil {
			return "recording failed: " + errText(err)
		}
		return "recording started"
	})
}

func errText(err error) string {
	if e := api.AsError(err); e != nil && e.Message != "" {
		return e.Message
	}
	return err.Error()
}

// async runs a request off the view's goroutine and shows what it says as a notice.
func (v *view) async(fn func(ctx context.Context) string) {
	go func() {
		ctx, cancel := context.WithTimeout(v.ctx, inputTimeout)
		defer cancel()
		text := fn(ctx)
		select {
		case v.later <- func(v *view) { v.setNotice(text) }:
		case <-v.ctx.Done():
		}
	}()
}

// setNotice shows the view's own line for a while.
func (v *view) setNotice(text string) {
	v.notice, v.noticeUntil = "wisp: "+text, time.Now().Add(noticeFor)
	v.wakeUp()
}

// handOver runs fn with the terminal given back, then takes it again and draws everything anew.
func (v *view) handOver(fn func() error) {
	if v.screenSet && !v.normal {
		_, _ = v.con.Write(v.leaveAltBytes())
	} else {
		_, _ = v.con.Write(v.leaveBytes())
	}
	err := fn()
	_, _ = v.con.Write(v.enterBytes(false))
	if cols, rows, serr := v.con.Size(); serr == nil {
		v.setSize(cols, rows)
	}
	v.screenSet, v.handedOver, v.firstFrame = false, true, true
	v.scr.Invalidate()
	v.mu.Lock()
	for _, s := range v.surfaces {
		s.dirty = true
	}
	v.mu.Unlock()
	if err != nil {
		v.setNotice(errText(err))
	}
}
