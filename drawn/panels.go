package drawn

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/internal/sessionstate"
)

// Panels are what the view draws over the sessions on its own: the help card, the session list ('l'), which switches
// to another session in place, and the session's command records ('C'). One shows at a time, framed, on the theme's
// panel background.

// overlay is the panel open besides the help card.
type overlay uint8

const (
	overlayNone    overlay = iota
	overlayList            // the session list
	overlayRecords         // the command records
)

// other is a session the view does not show in front, as the watch of all sessions last saw it.
type other struct {
	info     api.SessionInfo
	boxWaits bool
	state    sessionstate.State
}

// needing returns the other sessions that need the person, most urgent first.
func (v *view) needing() []other {
	var out []other
	for _, o := range v.others {
		if o.state.Needs && !v.isMember(o.info.ID) {
			out = append(out, o)
		}
	}
	return out
}

// isMember reports whether a session is one the view shows.
func (v *view) isMember(id api.ID) bool {
	for _, in := range v.members {
		if in.ID == id {
			return true
		}
	}
	return false
}

// sortOthers orders sessions by urgency, then by number, newest first.
func sortOthers(list []other) {
	slices.SortStableFunc(list, func(a, b other) int {
		if a.state.Rank != b.state.Rank {
			return int(a.state.Rank) - int(b.state.Rank)
		}
		return b.info.Number - a.info.Number
	})
}

// jumpToAttention switches in place to the most urgent other session that needs the person.
func (v *view) jumpToAttention() {
	need := v.needing()
	if len(need) == 0 {
		v.setNotice("no other session needs you")
		return
	}
	v.switchTo(need[0].info)
}

// switchTo shows another session: a member of the group in front, or any other session in place of this view's,
// without leaving the screen the view draws on (see Attach).
func (v *view) switchTo(in api.SessionInfo) {
	for m, mi := range v.members {
		if mi.ID == in.ID {
			v.switchFront(m)
			return
		}
	}
	v.end(HowSwitch, "", nil)
	v.result.Target, v.result.inPlace = in.ID, true
}

// openList opens the session list.
func (v *view) openList() {
	v.overlay, v.listSel = overlayList, 0
	v.wakeUp()
}

// listed returns the sessions the list shows: the others by urgency, after the one in front.
func (v *view) listed() []other {
	now := time.Now()
	list := make([]other, 0, len(v.others))
	for _, o := range v.others {
		if !v.isMember(o.info.ID) {
			o.state = sessionstate.Of(o.info, o.boxWaits, now, v.o.Glyphs == "ascii")
			list = append(list, o)
		}
	}
	sortOthers(list)
	return list
}

// openRecords opens the command records of the session in front, which come from the server in the background.
func (v *view) openRecords() {
	p := v.frontPane()
	if p == nil {
		return
	}
	v.overlay, v.recs, v.recsErr, v.recsFor = overlayRecords, nil, "", p.id
	sess, id := p.sess, p.id
	go func() {
		ctx, cancel := context.WithTimeout(v.ctx, inputTimeout)
		defer cancel()
		recs, err := sess.Commands(ctx, api.CommandsQuery{Last: maxRecords})
		select {
		case v.later <- func(v *view) {
			if v.overlay != overlayRecords || v.recsFor != id {
				return
			}
			v.recs = recs
			if err != nil {
				v.recsErr = "no records: " + errText(err)
			} else if len(recs) == 0 {
				v.recsErr = "no commands recorded yet"
			}
			v.wakeUp()
		}:
		case <-v.ctx.Done():
		}
	}()
	v.wakeUp()
}

// maxRecords is how many command records the panel asks for.
const maxRecords = 200

// overlayKey handles input while the list or the records are open.
func (v *view) overlayKey(ev event) {
	if ev.kind == evMouse {
		m := ev.mouse
		if m.release || m.motion {
			return
		}
		if v.overlay == overlayList && m.button == 0 {
			r := v.cardLayer.Rect
			if i := m.y - r.Y - 1; r.Contains(compose.Point{X: m.x, Y: m.y}) && i >= 0 && i < len(v.listHits) {
				v.switchTo(v.listHits[i].info)
				v.overlay = overlayNone
				return
			}
		}
		if m.button == 64 || m.button == 65 {
			v.moveSel(map[int]int{64: -1, 65: 1}[m.button])
			return
		}
		v.overlay = overlayNone
		v.wakeUp()
		return
	}
	if ev.kind != evKey || ev.release {
		return
	}
	switch ev.key {
	case "Esc", "q", v.detach:
		v.overlay = overlayNone
	case "Up", "k":
		v.moveSel(-1)
	case "Down", "j":
		v.moveSel(1)
	case "Enter":
		// The row the person sees highlighted, even if the order changed since.
		if v.overlay == overlayList && v.listSel >= v.listTop && v.listSel-v.listTop < len(v.listHits) {
			v.overlay = overlayNone
			v.switchTo(v.listHits[v.listSel-v.listTop].info)
		}
	}
	v.wakeUp()
}

// moveSel moves the selection of the list, or scrolls the records.
func (v *view) moveSel(d int) {
	n := len(v.listed())
	if v.overlay == overlayRecords {
		n = len(v.recs)
	}
	v.listSel = min(max(v.listSel+d, 0), max(n-1, 0))
	v.wakeUp()
}

// panelCanvas returns a canvas of w by h painted as a panel: its background, a rounded frame in the edge's style,
// the title in the top edge and the footer at the right of the bottom edge.
func (v *view) panelCanvas(w, h int, title, footer string) *compose.Canvas {
	th := v.theme
	panel := th.Style(compose.TokPanel)
	c := compose.NewCanvas(w, h)
	c.Fill(compose.Rect{Cols: w, Rows: h}, " ", panel)
	c.Border(compose.Rect{Cols: w, Rows: h}, th.Frame(false), th.Add(panel, compose.TokPanelEdge))
	bold := panel
	bold.Bold = true
	if title != "" && w > 6 {
		c.TextFit(2, 0, w-4, " "+title+" ", bold)
	}
	if footer != "" && w > compose.TextWidth(footer)+6 {
		c.Text(w-compose.TextWidth(footer)-4, h-1, " "+footer+" ", th.Add(panel, compose.TokMuted))
	}
	return c
}

// drawPanels paints the open panel, if any, into the card layer.
func (v *view) drawPanels() {
	var c *compose.Canvas
	switch {
	case v.menu == menuHelp:
		c = v.helpPanel()
	case v.overlay == overlayList:
		c = v.listPanel()
	case v.overlay == overlayRecords:
		c = v.recordsPanel()
	}
	v.cardLayer.Hidden = c == nil
	if c == nil {
		return
	}
	w, h := c.Size()
	v.cardLayer.Source = c
	v.cardLayer.Rect = compose.Rect{X: (v.cols - w) / 2, Y: max((v.rows-2-h)/2, 0), Cols: w, Rows: h}
}

// helpPanel is the help card: the keys in one or two columns.
func (v *view) helpPanel() *compose.Canvas {
	if v.cols < 20 || v.rows < 6 {
		return nil
	}
	head, entries := v.helpCard()
	kw, ww := 0, 0
	for _, e := range entries {
		kw, ww = max(kw, compose.TextWidth(e.keys)), max(ww, compose.TextWidth(e.what))
	}
	colW := kw + 2 + ww
	cols := 1
	if 2*colW+3+4 <= v.cols-2 && len(entries) > 6 {
		cols = 2
	}
	per := (len(entries) + cols - 1) / cols
	w := min(v.cols, max(cols*colW+(cols-1)*3+4, compose.TextWidth(head)+6))
	h := min(v.rows-2, per+2)
	c := v.panelCanvas(w, h, head, "Esc close")
	th := v.theme
	panel := th.Style(compose.TokPanel)
	keySt := th.Add(panel, compose.TokAccent)
	keySt.Bold = true
	for i, e := range entries {
		col, row := i/per, i%per
		if row >= h-2 {
			continue
		}
		x := 2 + col*(colW+3)
		c.TextFit(x, 1+row, kw, e.keys, keySt)
		c.TextFit(x+kw+2, 1+row, max(w-2-(x+kw+2), 0), e.what, panel)
	}
	return c
}

// listPanel is the session list: every other session by urgency, the selected one tinted with an accent edge.
func (v *view) listPanel() *compose.Canvas {
	if v.cols < 24 || v.rows < 6 {
		return nil
	}
	list := v.listed()
	v.listHits = v.listHits[:0]
	th := v.theme
	panel := th.Style(compose.TokPanel)
	need := 0
	for _, o := range list {
		if o.state.Needs {
			need++
		}
	}
	title := "sessions"
	if need > 0 {
		title = fmt.Sprintf("sessions · %d need you", need)
	}
	w := min(v.cols, 64)
	rows := min(max(len(list), 1), v.rows-4)
	c := v.panelCanvas(w, rows+2, title, "Enter switch · Esc close")
	if len(list) == 0 {
		c.TextFit(2, 1, w-4, "no other sessions", th.Add(panel, compose.TokMuted))
		return c
	}
	v.listSel = min(v.listSel, len(list)-1)
	top := max(v.listSel-rows+1, 0)
	v.listTop = top
	nameW := max(w-28, 8)
	for i := top; i < len(list) && i-top < rows; i++ {
		o := list[i]
		y := 1 + i - top
		st := panel
		if i == v.listSel {
			st = th.Add(panel, compose.TokSelection)
			c.Fill(compose.Rect{X: 1, Y: y, Cols: w - 2, Rows: 1}, " ", st)
			c.Text(1, y, th.Icon("edge"), th.Add(st, compose.TokAccent))
		}
		name := o.info.Name
		if name == "" {
			name = "-"
		}
		x := c.TextFit(3, y, 6, "#"+strconv.Itoa(o.info.Number), th.Add(st, compose.TokMuted))
		x = max(x, 9)
		c.TextFit(x, y, nameW, name, st)
		ws := st
		switch o.state.Tone {
		case sessionstate.ToneError:
			ws = th.Add(st, compose.TokError)
		case sessionstate.ToneAttention:
			ws = th.Add(st, compose.TokAttention)
		case sessionstate.ToneMuted:
			ws = th.Add(st, compose.TokMuted)
		}
		wx := 9 + nameW + 1
		c.TextFit(wx, y, w-1-wx, o.state.Word, ws)
		if v.prod(o.info) {
			badge := " " + strings.ToUpper(strings.TrimSpace(o.info.Meta["env"])) + " "
			if bx := w - 2 - compose.TextWidth(badge); bx > wx+compose.TextWidth(o.state.Word) {
				c.Text(bx, y, badge, th.Style(compose.TokPillErr))
			}
		}
		v.listHits = append(v.listHits, o)
	}
	return c
}

// recordsPanel lists the command records of the session in front, newest last: exit, duration, who, and the line.
func (v *view) recordsPanel() *compose.Canvas {
	if v.cols < 30 || v.rows < 6 {
		return nil
	}
	th := v.theme
	panel := th.Style(compose.TokPanel)
	in := v.members[v.front]
	title := "commands · #" + strconv.Itoa(in.Number)
	if in.Name != "" {
		title += " " + in.Name
	}
	w := min(v.cols, 100)
	rows := min(max(len(v.recs), 1), v.rows-4)
	c := v.panelCanvas(w, rows+2, title, "Esc close")
	switch {
	case v.recsErr != "":
		c.TextFit(2, 1, w-4, v.recsErr, th.Add(panel, compose.TokMuted))
		return c
	case v.recs == nil:
		c.TextFit(2, 1, w-4, "loading…", th.Add(panel, compose.TokMuted))
		return c
	}
	// Newest at the bottom; the selection scrolls back from there.
	end := len(v.recs) - min(v.listSel, len(v.recs)-1)
	start := max(end-rows, 0)
	whoW := 12
	for i, r := range v.recs[start:end] {
		y := 1 + i
		mark, st := th.Icon("ok")+" 0", th.Add(panel, compose.TokOK)
		switch {
		case r.Exit == nil:
			mark, st = th.Icon("dot")+" -", th.Add(panel, compose.TokMuted)
		case *r.Exit != 0:
			mark, st = th.Icon("fail")+" "+strconv.Itoa(*r.Exit), th.Add(panel, compose.TokError)
		}
		x := c.TextFit(2, y, 6, mark, st)
		d := time.Duration(r.Duration)
		x = c.TextFit(max(x, 8)+1, y, 5, sessionstate.Age(d), th.Add(panel, compose.TokMuted))
		who := r.By
		if who == "" {
			who = "?"
		}
		ws := th.Add(panel, compose.TokMuted)
		if r.Assistant {
			who = th.Icon("agent") + " " + who
			ws = th.Add(panel, compose.TokAccent)
		}
		c.TextFit(15, y, whoW, who, ws)
		line := r.Line
		if r.Guessed {
			line += " (guessed)"
		}
		c.TextFit(15+whoW+1, y, w-2-(15+whoW+1), line, panel)
		_ = x
	}
	return c
}

// lookSummary says what other clients ran in the session since it was last seen, once the view shows it: "agent ran
// 4 commands, 1 failed".
func (v *view) lookSummary(p *pane, seen uint64) {
	sess, label := p.sess, v.label
	go func() {
		ctx, cancel := context.WithTimeout(v.ctx, inputTimeout)
		defer cancel()
		recs, err := sess.Commands(ctx, api.CommandsQuery{Last: maxRecords})
		if err != nil {
			return
		}
		text := summary(recs, seen, label)
		if text == "" {
			return
		}
		select {
		case v.later <- func(v *view) { v.setNotice(text) }:
		case <-v.ctx.Done():
		}
	}()
}

// summary counts the commands others than label ran after seq seen: "agent ran 4 commands, 1 failed", or "" when
// none.
func summary(recs []api.Command, seen uint64, label string) string {
	if seen == 0 {
		return "" // never seen: everything would count
	}
	type tally struct{ n, failed int }
	by := map[string]*tally{}
	var order []string
	for _, r := range recs {
		if r.EndSeq <= seen || r.By == label && !r.Assistant {
			continue
		}
		who := r.By
		if r.Assistant {
			who = "agent"
		}
		if who == "" {
			who = "someone"
		}
		t := by[who]
		if t == nil {
			t = &tally{}
			by[who] = t
			order = append(order, who)
		}
		t.n++
		if r.Exit != nil && *r.Exit != 0 {
			t.failed++
		}
	}
	var parts []string
	for _, who := range order {
		t := by[who]
		s := fmt.Sprintf("%s ran %d command", who, t.n)
		if t.n != 1 {
			s += "s"
		}
		if t.failed > 0 {
			s += fmt.Sprintf(", %d failed", t.failed)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}
