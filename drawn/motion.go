package drawn

import (
	"slices"
	"strconv"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
)

// The view's movements, one-shot and on its own layers only, each within 150 ms on the clock nextDeadline drives
// (see motion in look.go): a box unfolds out of the bar's note that announced it, a toast slides in at the top right
// when another session comes to need the person and later shrinks into the bar's attention counter, and the
// underline of a group's member tabs glides to the member switched to. Nothing waits for them: keys go where they
// go at once, and the movements catch up. With motion off, each shows its end state.

const (
	// glideFor is how long the tab underline glides.
	glideFor = 90 * time.Millisecond
	// toastIn and toastOut are how long a toast slides in and shrinks away; toastHold how long it stays between.
	toastIn   = 120 * time.Millisecond
	toastHold = 4 * time.Second
	toastOut  = 150 * time.Millisecond
	// zToast is the toast's place in the stack: over boxes, the bar, and the overview, under the menu.
	zToast = 1260
)

// motionView is the view's state of its movements, and where the bar's parts showed in the last frame.
type motionView struct {
	noteAt, attnAt compose.Rect      // the bar's note and attention counter, in window cells
	midAt          [2]int            // the columns of the bar's middle while it is drawn
	barTabs        []string          // the members the bar shows as tabs, in order; nil without tabs
	barTabSeg      int               // the index of the tabs among the bar's segments, -1 without
	tabAt          map[string][2]int // each tab's columns on the bar
	glide          glide
	toast          *toast
	toastLayer     *compose.Layer
}

// glide is the tab underline moving from where it was to the member in front.
type glide struct {
	from    [2]int
	pending bool // set by a switch; the movement starts at the next frame
	a       anim
}

// toast is a short message at the top right about another session that came to need the person.
type toast struct {
	text  string
	start time.Time // when it first showed; zero until then
	in    anim
	out   anim
}

// memberTabs returns a group's running members (with KeepEnded also the ended ones) as tabs for the bar, the one in
// front in the accent, while they take at most half the window; nil otherwise.
func (v *view) memberTabs(bar api.Style) (segment, []string) {
	if v.o.Group == "" || v.o.launcher != nil || len(v.members) < 2 {
		return nil, nil
	}
	var names []string
	for m, in := range v.members {
		if running(in) || m == v.front || v.o.KeepEnded {
			names = append(names, m)
		}
	}
	slices.SortFunc(names, func(a, b string) int { return v.members[a].Number - v.members[b].Number })
	th := v.theme
	var seg segment
	w := 0
	for i, m := range names {
		if i > 0 {
			seg = append(seg, span{"  ", bar})
			w += 2
		}
		st := th.Add(bar, compose.TokMuted)
		if m == v.front {
			st = th.Add(bar, compose.TokAccent)
			st.Bold = true
		}
		seg = append(seg, span{m, st})
		w += compose.TextWidth(m)
	}
	if w > v.cols/2 {
		return nil, nil
	}
	return seg, names
}

// placeTabs records where each tab of seg shows when it is put at x.
func (v *view) placeTabs(seg segment, x int) {
	if v.tabAt == nil {
		v.tabAt = map[string][2]int{}
	}
	for i, sp := range seg {
		w := compose.TextWidth(sp.text)
		if i%2 == 0 && i/2 < len(v.barTabs) {
			v.tabAt[v.barTabs[i/2]] = [2]int{x, x + w}
		}
		x += w
	}
}

// glideFrom starts the underline's glide away from member's tab, as the view switches away from it.
func (v *view) glideFrom(member string) {
	if at, ok := v.tabAt[member]; ok {
		v.glide = glide{from: at, pending: true}
	}
}

// underlineTab underlines the tab of the member in front on the bar's canvas, or, while it glides, the columns
// between where it was and where it goes.
func (v *view) underlineTab(c *compose.Canvas, now time.Time) {
	to, ok := v.tabAt[v.front]
	if !ok {
		v.glide = glide{}
		return
	}
	at := to
	g := &v.glide
	if g.pending {
		g.pending = false
		if v.motion.on() && g.from != to {
			g.a = anim{start: now, dur: glideFor, steps: v.motion.steps()}
		}
	}
	if p, next := g.a.at(now); !next.IsZero() {
		at = [2]int{lerp(g.from[0], to[0], p), lerp(g.from[1], to[1], p)}
		v.lineNext = soonest(v.lineNext, next)
	} else {
		g.a = anim{}
	}
	for x := at[0]; x < at[1]; x++ {
		cell := c.At(x, 0)
		cell.Style.Underline = api.UnderlineSingle
		c.Set(x, 0, cell)
	}
}

// showToast shows a toast about another session that came to need the person.
func (v *view) showToast(in api.SessionInfo, word string) {
	who := "#" + strconv.Itoa(in.Number)
	if in.Name != "" {
		who += " " + in.Name
	}
	v.toast = &toast{text: who + " · " + word}
	v.wakeUp()
}

// drawToast paints the toast in its layer: sliding in from the right edge, staying, then shrinking into the bar's
// attention counter (or the bottom right corner without one), as a frame without its text.
func (v *view) drawToast(now time.Time) {
	if v.toastLayer == nil {
		v.toastLayer = &compose.Layer{Own: true, Z: zToast, Hidden: true}
		v.comp.Add(v.toastLayer)
	}
	t := v.toast
	l := v.toastLayer
	l.Hidden = true
	if t == nil || v.area.Empty() {
		return
	}
	th := v.theme
	key := v.o.DetachKeyName() + " !"
	text := " " + th.Icon("attention") + " " + t.text + "   "
	w := min(compose.TextWidth(text)+compose.TextWidth(key)+3, v.area.Cols)
	if w < 12 || v.area.Rows < 4 {
		v.toast = nil
		return
	}
	final := compose.Rect{X: v.area.X + v.area.Cols - w, Y: v.area.Y, Cols: w, Rows: 3}
	if t.start.IsZero() {
		t.start = now
		if v.motion.on() {
			t.in = anim{start: now, dur: toastIn, steps: v.motion.steps()}
		}
	}
	r := final
	whole := true
	switch held := t.start.Add(toastIn + toastHold); {
	case now.Before(held):
		if p, next := t.in.at(now); !next.IsZero() {
			r.X = lerp(v.area.X+v.area.Cols, final.X, p)
			r.Cols = v.area.X + v.area.Cols - r.X
			v.lineNext = soonest(v.lineNext, next)
		} else {
			v.lineNext = soonest(v.lineNext, held)
		}
	default:
		if t.out.start.IsZero() {
			if !v.motion.on() {
				v.toast = nil
				return
			}
			t.out = anim{start: now, dur: toastOut, steps: v.motion.steps()}
		}
		p, next := t.out.at(now)
		if next.IsZero() {
			v.toast = nil
			return
		}
		to := v.attnAt
		if to.Empty() {
			to = compose.Rect{X: v.area.X + v.area.Cols - 4, Y: v.area.Y + v.area.Rows - 2, Cols: 4, Rows: 2}
		}
		r = lerpRect(final, to, p)
		whole = false
		v.lineNext = soonest(v.lineNext, next)
	}
	r = r.Intersect(compose.Rect{Cols: v.cols, Rows: v.rows})
	if r.Cols < 2 || r.Rows < 1 {
		return
	}
	panel := th.Style(compose.TokPanel)
	edge := th.Add(panel, compose.TokAttention)
	c := compose.NewCanvas(r.Cols, r.Rows)
	c.Fill(compose.Rect{Cols: r.Cols, Rows: r.Rows}, " ", panel)
	if r.Rows >= 2 {
		c.Border(compose.Rect{Cols: r.Cols, Rows: r.Rows}, th.Frame(false), edge)
	}
	if whole {
		// The text slides in with the frame: it is cut at the frame's left edge while the toast enters.
		full := compose.NewCanvas(w, 3)
		full.Fill(compose.Rect{Cols: w, Rows: 3}, " ", panel)
		full.Border(compose.Rect{Cols: w, Rows: 3}, th.Frame(false), edge)
		x := full.TextFit(1, 1, w-2, text, th.Add(panel, compose.TokAttention))
		keySt := th.Add(panel, compose.TokAccent)
		keySt.Bold = true
		full.TextFit(max(x, w-1-compose.TextWidth(key)-1), 1, w-2-x+1, key, keySt)
		_ = c.Blit(full, compose.Rect{Cols: r.Cols, Rows: 3}, compose.Point{})
	}
	l.Source, l.Rect, l.Hidden = c, r, false
}

// lerp returns the integer a share p of the way from a to b.
func lerp(a, b int, p float64) int { return a + int(float64(b-a)*p+0.5*sign(b-a)) }

func sign(n int) float64 {
	if n < 0 {
		return -1
	}
	return 1
}

// lerpRect returns the rectangle a share p of the way from a to b.
func lerpRect(a, b compose.Rect, p float64) compose.Rect {
	return compose.Rect{X: lerp(a.X, b.X, p), Y: lerp(a.Y, b.Y, p), Cols: lerp(a.Cols, b.Cols, p),
		Rows: lerp(a.Rows, b.Rows, p)}
}

// soonest returns the earlier of two times, a zero one counting as none.
func soonest(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}
