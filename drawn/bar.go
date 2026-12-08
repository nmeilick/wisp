package drawn

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/internal/sessionstate"
)

// The bar says which session the keys go to and what is hidden from the picture: the session's environment and
// host (a production session with a colored edge and badge), read-only, a recording, hidden input, another client
// typing, and the other sessions that need the person. It always takes one row, so what it says never resizes the
// session: segments drop from the right as the window narrows, and a note that does not fit is cut. It changes only
// when what it says changes: nothing in it ticks.

// typingFor is how long after another client's last input the bar says it types.
const typingFor = 2 * time.Second

// span is a run of text in one style.
type span struct {
	text string
	st   api.Style
}

// segment is a part of the bar, its spans written one after another.
type segment []span

func (s segment) width() int {
	n := 0
	for _, p := range s {
		n += compose.TextWidth(p.text)
	}
	return n
}

// put writes the segment at x on row y of c, cut at limit; it returns the column after it.
func (s segment) put(c *compose.Canvas, x, y, limit int) int {
	for _, p := range s {
		if x >= limit {
			break
		}
		x = c.TextFit(x, y, limit-x, p.text, p.st)
	}
	return x
}

// barBandLocked reports an extension's band at the edge the bar takes, which takes the bar's place. The caller holds
// v.mu.
func (v *view) barBandLocked() bool {
	edge := "bottom"
	if v.o.BarPosition == BarTop {
		edge = "top"
	}
	return slices.ContainsFunc(v.surfaces, func(s *surface) bool { return s.band && s.bspec.Edge == edge })
}

// pillLine is the bar as a pill at the bottom right, which takes no row: the session's name and the menu key, grown
// to what the bar says while it has more to say (the environment, read-only, a recording, a note, sessions that need
// the person).
func (v *view) pillLine(now time.Time) segment {
	th := v.theme
	bar := th.Style(compose.TokBar)
	left, mid, right := v.barSegments(now)
	sep := span{" " + th.Icon("sep") + " ", th.Add(bar, compose.TokBorder)}
	line := segment{{" ", bar}}
	for i, s := range left {
		if i > 0 {
			line = append(line, sep)
		}
		line = append(line, s...)
	}
	if len(mid) > 0 {
		line = append(append(line, span{"  ", bar}), mid...)
	}
	return append(append(append(line, span{"  ", bar}), right[0]), span{" ", bar})
}

// putKeepingTail writes a segment of a cuttable lead and a tail at x on row y of c, cut at limit: when both do not
// fit, the lead is cut first, so a note's key hint stays whole while there is room for it. Other segments are put as
// they are.
func (s segment) putKeepingTail(c *compose.Canvas, x, y, limit int) int {
	if len(s) != 2 || s.width() <= limit-x {
		return s.put(c, x, y, limit)
	}
	tail := s[1].text
	if limit-x-compose.TextWidth(tail) < min(compose.TextWidth(s[0].text), 12) {
		// Short of room, the hint keeps the keys and drops its words.
		tail = strings.TrimSuffix(strings.TrimSuffix(tail, " opens it"), " now")
	}
	tw := compose.TextWidth(tail)
	if limit-x <= tw+1 {
		return c.TextFit(x, y, limit-x, strings.TrimPrefix(tail, " · "), s[1].st)
	}
	x = c.TextFit(x, y, limit-x-tw, s[0].text, s[0].st)
	return c.TextFit(x, y, limit-x, tail, s[1].st)
}

// noteParts splits a note of the bar into what may be cut and the key hint at its end ("· Ctrl-q o opens it"),
// which stays longest; tail is empty for a note without one.
func (v *view) noteParts(note string) (lead, tail string) {
	i := strings.LastIndex(note, " · ")
	if i < 0 || !strings.Contains(note[i:], v.o.DetachKeyName()) {
		return note, ""
	}
	return note[:i], note[i:]
}

// barRows is how many rows the bar takes now: 0 or 1. It never grows for what it says, which would resize the
// session; a note that does not fit is cut.
func (v *view) barRows(now time.Time) int {
	if v.o.launcher != nil || v.rows < 2 || v.o.BarPosition == BarPill {
		return 0
	}
	switch v.barMode {
	case BarOff:
		return 0
	case BarAuto:
		if !v.barHasNews(now) {
			return 0
		}
	}
	return 1
}

// barHasNews reports whether the bar takes a row in BarAuto: always for a group or a production session, and while
// a recording runs, input is hidden, or another client took the writer role. Passing news (a note, another client
// typing, other sessions that need the person) shows in the view's line instead, so it never resizes the session.
func (v *view) barHasNews(now time.Time) bool {
	in := v.members[v.front]
	switch {
	case v.o.Group != "", v.prod(in), v.recordingOn(in), maskedInput(in):
		return true
	}
	p := v.frontPane()
	return p != nil && p.wasTaken()
}

// recordingOn reports whether any recording runs for the session, this view's or one the server started.
func (v *view) recordingOn(in api.SessionInfo) bool {
	return v.recording || in.Recording != nil && in.Recording.Active
}

// maskedInput reports a program reading input without echo, such as a password.
func maskedInput(in api.SessionInfo) bool {
	return running(in) && in.Terminal != nil && in.Terminal.HiddenInput != nil && *in.Terminal.HiddenInput
}

// typing returns the label of another client that holds the session's writer role and typed in the last moment.
func (v *view) typing(now time.Time) string {
	in := v.members[v.front]
	p := v.frontPane()
	if p == nil || p.isWriter() || in.Clients == nil || in.Clients.Writer == nil || in.Activity == nil ||
		now.Sub(in.Activity.LastInput) >= typingFor {
		return ""
	}
	if l := in.Clients.Writer.Label; l != "" {
		return l
	}
	return "a client"
}

// typingUntil is when the bar stops saying another client types; zero when it does not.
func (v *view) typingUntil(now time.Time) time.Time {
	if v.typing(now) == "" {
		return time.Time{}
	}
	return v.members[v.front].Activity.LastInput.Add(typingFor)
}

// barSegments returns what the bar says: the segments on the left, most important first, the middle (a note or
// the attention line), and the right end.
func (v *view) barSegments(now time.Time) ([]segment, segment, segment) {
	th := v.theme
	bar := th.Style(compose.TokBar)
	on := func(tok compose.Token) api.Style { return th.Add(bar, tok) }
	bold := bar
	bold.Bold = true
	in := v.members[v.front]
	var left []segment

	env, host := strings.TrimSpace(in.Meta["env"]), strings.TrimSpace(in.Meta["host"])
	if env != "" || host != "" {
		var id segment
		if v.prod(in) {
			id = append(id, span{th.Icon("edge"), on(compose.TokError)}, span{" " + strings.ToUpper(env) + " ", th.Style(compose.TokPillErr)})
		} else if env != "" {
			id = append(id, span{" " + env + " ", th.Style(compose.TokKey)})
		}
		if host != "" {
			id = append(id, span{" " + host, bold})
		}
		left = append(left, id)
	}
	name := "#" + strconv.Itoa(in.Number)
	if in.Name != "" {
		name += " " + in.Name
	}
	v.barTabs, v.barTabSeg = nil, -1
	if tabs, members := v.memberTabs(bar); len(tabs) > 0 {
		v.barTabs, v.barTabSeg = members, len(left)
		left = append(left, tabs)
	} else {
		left = append(left, segment{{name, bold}})
	}
	if end := sessionstate.EndWord(in); end != "" {
		tone := compose.TokMuted
		if strings.HasPrefix(end, "failed") || end == "lost" {
			tone = compose.TokError
		}
		left = append(left, segment{{end, th.Add(bold, tone)}})
	} else if p := v.frontPane(); p != nil {
		switch {
		case p.wasTaken():
			left = append(left, segment{{"RO", th.Add(bold, compose.TokAttention)}, {" taken over", on(compose.TokAttention)}})
		case !p.isWriter():
			left = append(left, segment{{"RO", th.Add(bold, compose.TokAttention)}})
		}
	}
	if v.recordingOn(in) {
		left = append(left, segment{{th.Icon("rec") + " REC", th.Add(bold, compose.TokError)}})
	}
	if maskedInput(in) {
		left = append(left, segment{{th.Icon("masked") + " input masked", on(compose.TokAttention)}})
	}
	if who := v.typing(now); who != "" {
		left = append(left, segment{{th.Icon("agent") + " " + who + " typing", on(compose.TokAccent)}})
	}
	if v.altWhy != "" {
		left = append(left, segment{{v.altWhy, on(compose.TokMuted)}})
	}

	var mid segment
	if note := v.barNote(now); note != "" {
		lead, tail := v.noteParts(note)
		mid = segment{{lead, on(compose.TokAttention)}}
		if tail != "" {
			mid = append(mid, span{tail, on(compose.TokAttention)})
		}
	} else {
		mid = v.attentionLine(bar)
	}

	key := v.o.DetachKeyName()
	word := " menu"
	if v.o.NoMenu {
		word = " detach"
	}
	right := segment{{key, th.Style(compose.TokKey)}, {word, on(compose.TokMuted)}}
	return left, mid, right
}

// attentionLine says which other sessions need the person, most urgent first: "! #7 approve?  #12 cmd ✗ 1".
func (v *view) attentionLine(bar api.Style) segment {
	need := v.needing()
	if len(need) == 0 {
		return nil
	}
	th := v.theme
	s := segment{{th.Icon("attention") + " ", th.Add(th.Add(bar, compose.TokGlow), compose.TokAttention)}}
	for i, o := range need {
		if i > 0 {
			s = append(s, span{"  ", bar})
		}
		st := bar
		switch o.state.Tone {
		case sessionstate.ToneError:
			st = th.Add(bar, compose.TokError)
		case sessionstate.ToneAttention:
			st = th.Add(bar, compose.TokAttention)
		}
		s = append(s, span{"#" + strconv.Itoa(o.info.Number) + " " + o.state.Word, st})
	}
	return s
}

// minMid is the fewest cells the middle keeps, cut with an ellipsis, before it is left out.
const minMid = 16

// drawBar paints the bar on one row: the left segments with separators, the middle after them, and the right end.
// What does not fit goes from the right: the key hint, why the view is on the alternate screen, then the middle is
// cut to the room left (down to minMid cells) and then left out, and last the segments after the session's name,
// which say what is hidden (REC, input masked) and so stay longest.
func (v *view) drawBar(c *compose.Canvas, now time.Time) {
	th := v.theme
	bar := th.Style(compose.TokBar)
	c.Fill(compose.Rect{Cols: v.cols, Rows: 1}, " ", bar)
	left, mid, right := v.barSegments(now)
	sep := segment{{" " + th.Icon("sep") + " ", th.Add(bar, compose.TokBorder)}}
	width := func(segs []segment) int {
		n := 0
		for i, s := range segs {
			if i > 0 {
				n += sep.width()
			}
			n += s.width()
		}
		return n
	}
	keep := 1
	if in := v.members[v.front]; strings.TrimSpace(in.Meta["env"]) != "" || strings.TrimSpace(in.Meta["host"]) != "" {
		keep = 2
	}
	rightW := right.width() + 1
	midNeed := 0 // the cells the middle takes at least, with the gap before it
	if len(mid) > 0 {
		least := minMid
		if len(mid) == 2 && mid[1].text != "" {
			// A note's key hint stays whole longer than the label before it.
			least = max(least, mid[1:].width()+2)
		}
		midNeed = 3 + min(mid.width(), least)
	}
	gap := func() int { // the cell between the middle and the key hint
		if rightW > 0 && midNeed > 0 {
			return 1
		}
		return 0
	}
	alt := v.altWhy != "" && len(left) > keep // the last segment says why the view is on the alternate screen
fit:
	for 1+width(left)+midNeed+gap()+rightW > v.cols {
		switch {
		case rightW > 0:
			rightW = 0
		case alt:
			left, alt = left[:len(left)-1], false
		case midNeed > 0:
			midNeed = 0
		case len(left) > keep:
			left = left[:len(left)-1]
		default:
			break fit
		}
	}
	x := 1
	clear(v.tabAt)
	for i, s := range left {
		if i > 0 {
			x = sep.put(c, x, 0, v.cols)
		}
		if i == v.barTabSeg {
			v.placeTabs(s, x)
		}
		x = s.put(c, x, 0, v.cols)
	}
	v.midAt = [2]int{}
	if midNeed > 0 {
		end := mid.putKeepingTail(c, x+3, 0, v.cols-rightW-gap())
		v.midAt = [2]int{x + 3, end}
	}
	v.underlineTab(c, now)
	if rightW > 0 {
		right.put(c, v.cols-rightW, 0, v.cols)
	}
}

// drawLines paints the bar, the view's line, the menu strip, and the help card.
func (v *view) drawLines(now time.Time) {
	v.lineNext = time.Time{}
	v.noteAt, v.attnAt = compose.Rect{}, compose.Rect{}
	note := v.barNote(now)
	rows := v.barRows(now)
	v.mu.Lock()
	if v.barBandLocked() {
		rows = 0 // an extension's band at the bar's edge takes the bar's place
	}
	v.mu.Unlock()
	v.barLayer.Hidden = rows == 0
	if rows > 0 {
		c := compose.NewCanvas(v.cols, rows)
		v.drawBar(c, now)
		v.barLayer.Source = c
		y := v.rows - rows
		if v.o.BarPosition == BarTop {
			y = 0
		}
		v.barLayer.Rect = compose.Rect{Y: y, Cols: v.cols, Rows: rows}
		if v.midAt[1] > v.midAt[0] {
			r := compose.Rect{X: v.midAt[0], Y: y, Cols: v.midAt[1] - v.midAt[0], Rows: 1}
			if note != "" {
				v.noteAt = r
			} else {
				v.attnAt = r
			}
		}
	}
	// Without the bar, the line shows at the bottom right of the sessions' area, and in BarAuto a short note for
	// a moment.
	var line segment
	switch {
	case v.o.BarPosition == BarPill && v.barMode != BarOff && v.o.launcher == nil:
		line = v.pillLine(now)
	case rows == 0:
		th := v.theme
		bar := th.Style(compose.TokBar)
		switch {
		case note != "":
			lead, tail := v.noteParts(note)
			pill := th.Style(compose.TokPillWarn)
			line = segment{{" " + lead, pill}, {tail + " ", pill}}
		case v.barMode != BarAuto:
		case v.typing(now) != "":
			line = segment{{" " + th.Icon("agent") + " " + v.typing(now) + " typing ", th.Add(bar, compose.TokAccent)}}
		case len(v.needing()) > 0:
			line = append(append(segment{{" ", bar}}, v.attentionLine(bar)...), span{" ", bar})
		case now.Before(v.barUntil):
			in := v.members[v.front]
			name := " #" + strconv.Itoa(in.Number)
			if in.Name != "" {
				name += " " + in.Name
			}
			bar := th.Style(compose.TokBar)
			line = segment{{name + " ", th.Add(bar, compose.TokAccent)}, {v.o.DetachKeyName(), th.Style(compose.TokKey)},
				{" menu ", th.Add(bar, compose.TokMuted)}}
		}
	}
	v.lineLayer.Hidden = len(line) == 0 || v.area.Empty()
	if !v.lineLayer.Hidden {
		w := min(line.width(), v.area.Cols)
		c := compose.NewCanvas(w, 1)
		line.putKeepingTail(c, 0, 0, w)
		v.lineLayer.Source = c
		v.lineLayer.Rect = compose.Rect{X: v.area.X + v.area.Cols - w, Y: v.area.Y + v.area.Rows - 1, Cols: w, Rows: 1}
		if note != "" {
			v.noteAt = v.lineLayer.Rect
		} else {
			v.attnAt = v.lineLayer.Rect
		}
	}
	v.drawToast(now)
	v.drawMenu(now)
	v.drawPanels()
}

// drawStrip paints the menu as a strip on the bottom row, where the card does not fit: the detach key and each
// entry's key as key caps.
func (v *view) drawStrip() {
	v.menuLayer.Hidden = false
	v.menuHits = v.menuHits[:0]
	th := v.theme
	c := compose.NewCanvas(v.cols, 1)
	strip := th.Style(compose.TokBar)
	keyCap := th.Style(compose.TokKey)
	c.Fill(compose.Rect{Cols: v.cols, Rows: 1}, " ", strip)
	x := 1
	if v.cols >= 48 {
		x = c.TextFit(1, 0, v.cols, v.o.DetachKeyName(), keyCap) + 1
	}
	items := v.menuItems()
	room := v.cols - x - 1
	tier := 3
	for ; tier > 0; tier-- {
		w := 0
		for _, it := range items {
			if it.tier <= tier {
				w += compose.TextWidth(it.label) + 2
			}
		}
		if w-2 <= room {
			break
		}
	}
	// An item that does not fit whole is left out, with those after it, so the strip never shows a cut label.
	for _, it := range items {
		if it.tier > tier {
			continue
		}
		gap := 0
		if len(v.menuHits) > 0 {
			gap = 2
		}
		if x+gap+compose.TextWidth(it.label) > v.cols-1 {
			break
		}
		x += gap
		key, word, _ := strings.Cut(it.label, " ")
		end := c.TextFit(x, 0, v.cols-x, key, keyCap)
		if word != "" {
			end = c.TextFit(end, 0, v.cols-end, " "+word, strip)
		}
		v.menuHits = append(v.menuHits, menuHit{x0: x, x1: end, y: v.rows - 1, key: it.key})
		x = end
	}
	v.menuLayer.Source, v.menuLayer.Rect = c, compose.Rect{Y: v.rows - 1, Cols: v.cols, Rows: 1}
}

// helpEntry is one line of the help card: the keys and what they do.
type helpEntry struct{ keys, what string }

// helpCard returns the help card's heading and entries.
func (v *view) helpCard() (string, []helpEntry) {
	in := v.members[v.front]
	head := "wisp #" + strconv.Itoa(in.Number)
	if in.Name != "" {
		head += " " + in.Name
	}
	if p := v.frontPane(); p != nil && p.isWriter() {
		head += " · writer"
	} else {
		head += " · read-only"
	}
	key := v.o.DetachKeyName()
	e := []helpEntry{{"d", "detach (session runs on)"}, {"r/w", "read-only / take control"}}
	if v.o.Pager != nil {
		e = append(e, helpEntry{"p", "scrollback in the pager"})
	}
	e = append(e, helpEntry{"/", "search the scrollback, copy"}, helpEntry{"y", "copy the screen (OSC 52)"}, helpEntry{"R", "start or stop recording"},
		helpEntry{"m", "drop a mark"}, helpEntry{"b", "show or hide the bar"},
		helpEntry{"s", "send " + key + " to the session"})
	if v.o.Group != "" {
		e = append(e, helpEntry{"n/N", "next / previous member"})
	}
	e = append(e, helpEntry{"!", "next session that needs you"}, helpEntry{"l", "switch to another session"},
		helpEntry{"Tab", "overview of all sessions"},
		helpEntry{"C", "commands that ran here"})
	if v.o.Menu == MenuFull {
		e = append(e, helpEntry{"L", "open the launcher"})
	}
	return head, append(e, helpEntry{"o/a/c", "box: open / aside / close"}, helpEntry{"Esc ?", "close this card"})
}

// barNote is what the view's line says now: a notice, the keys the gate dropped, or a box that waits or closed.
func (v *view) barNote(now time.Time) string {
	if v.notice != "" && now.Before(v.noticeUntil) {
		return v.notice
	}
	if n := v.gate.droppedNote(now); n != "" {
		return n
	}
	return v.boxLine()
}

// boxLine is the line about a box that waits, or one that closed.
func (v *view) boxLine() string {
	key := v.o.DetachKeyName()
	open := key
	if !v.o.NoMenu {
		open = key + " o"
	}
	if r := v.boxes.receipt; r != nil {
		if more := v.boxes.waiting(); more > 0 {
			return fmt.Sprintf("%s closed · %d more wait", r.title, more)
		}
		in := v.members[v.front]
		under := in.Name
		if under == "" {
			under = "#" + strconv.Itoa(in.Number)
		}
		return r.title + " closed · keys go to " + under
	}
	x := v.boxes.line()
	if x == nil {
		return ""
	}
	more := ""
	if n := v.boxes.waiting() - 1; n > 0 {
		more = fmt.Sprintf(" · %d more", n)
	}
	switch {
	case x.elsewhere:
		return x.title + " waits · controlled elsewhere"
	case x.noAnswer:
		return x.title + " waits · terminal did not answer · " + open + " opens it"
	case x.phase == phaseAside || x.grab == api.GrabNow:
		return x.title + " waits" + more + " · " + open + " opens it"
	}
	return x.title + " waits · opens when you pause · " + open + " now"
}
