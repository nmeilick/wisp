package drawn

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/internal/sessionstate"
)

// The overview (the menu's Tab) shows every session the view may see, or in a group's view its members, as tiles over
// the area: each with its number and name, its state word, a production badge, and a few rows of its screen. Arrows
// move, Enter or a click switches to the chosen session in place, and Esc goes back. It is never the default.
//
// Tiles come from snapshots, not live streams: one screen read per tile, taken again only when the session's activity
// seq moved, at most ovFastGap apart per tile, or ovSlowGap over a link measured to be slow. A session reading hidden
// input shows no content. Choosing a tile switches at once; its frame then grows to the whole area as decoration over
// the session (zoomFor), so no key waits for the motion.

// The overview's timing.
const (
	ovFastGap = 250 * time.Millisecond // at most 4 reads per second per tile
	ovSlowGap = time.Second            // over a slow link
	zoomFor   = 120 * time.Millisecond // the chosen tile's frame growing to the area
	// zOverview stacks the overview over the view's lines and under the menu.
	zOverview = 1250
)

// overview is the state of the overview and its zoom.
type overview struct {
	open  bool
	selID api.ID // the chosen tile's session
	top   int    // the first tile row shown
	tiles []ovTile
	snaps map[api.ID]*ovSnap
	next  time.Time // when a held-back read is due
	// read takes a session's screen; nil reads it from the service.
	read  func(ctx context.Context, id api.ID) (api.Screen, error)
	layer *compose.Layer

	zoom     anim
	zoomWant bool         // a zoom waits for its first picture, which starts it
	zoomFrom compose.Rect // the chosen tile's frame
	zoomNext time.Time    // when the zoom shows its next step; zero when none does
	edges    [4]*compose.Layer
}

// ovTile is a tile as the last picture laid it out.
type ovTile struct {
	info   api.SessionInfo
	member string // the member, in a group's view
	state  sessionstate.State
	rect   compose.Rect
}

// ovSnap is the last screen read of a session.
type ovSnap struct {
	seq     uint64 // the activity seq when the read was asked
	at      time.Time
	reading bool
	canvas  *compose.Canvas
	alt     bool
	masked  bool
}

// deadline returns when the overview has something to do: a held-back read or the zoom's next step.
func (o *overview) deadline() time.Time {
	d := o.zoomNext
	if o.open && !o.next.IsZero() && (d.IsZero() || o.next.Before(d)) {
		d = o.next
	}
	return d
}

// openOverview shows the overview with the session in front chosen.
func (v *view) openOverview() {
	v.ov.open, v.ov.top = true, 0
	v.ov.selID = v.members[v.front].ID
	if v.ov.snaps == nil {
		v.ov.snaps = map[api.ID]*ovSnap{}
	}
	v.wakeUp()
}

// closeOverview hides it; the snapshots stay for the next time.
func (v *view) closeOverview() {
	v.ov.open = false
	v.wakeUp()
}

// ovSessions returns what the tiles show, in order: the group's members by number, or the session in front and then
// the others by urgency.
func (v *view) ovSessions(now time.Time) []ovTile {
	ascii := v.o.Glyphs == "ascii"
	var out []ovTile
	if v.o.Group != "" {
		for m, in := range v.members {
			out = append(out, ovTile{info: in, member: m, state: sessionstate.Of(in, false, now, ascii)})
		}
		for i := 1; i < len(out); i++ {
			for j := i; j > 0 && out[j].info.Number < out[j-1].info.Number; j-- {
				out[j], out[j-1] = out[j-1], out[j]
			}
		}
		return out
	}
	front := v.members[v.front]
	out = append(out, ovTile{info: front, state: sessionstate.Of(front, false, now, ascii)})
	for _, o := range v.others {
		if o.info.ID != front.ID && !v.isMember(o.info.ID) {
			out = append(out, ovTile{info: o.info, state: o.state})
		}
	}
	return out
}

// ovGrid returns how many tiles go in a row, the tiles' size, and how many rows fit in r.
func ovGrid(n int, r compose.Rect) (perRow, w, h, rows int) {
	best := -1
	for c := 1; c <= max(n, 1); c++ {
		lines := (n + c - 1) / c
		tw, th := r.Cols/c, r.Rows/max(lines, 1)
		if tw < 22 && c > 1 {
			break
		}
		th = max(th, 6)
		if score := min(tw, th*3); score > best {
			best, perRow, w, h = score, c, tw, th
		}
	}
	return perRow, w, min(h, max(r.Rows, 1)), max(r.Rows/max(h, 1), 1)
}

// drawOverview paints the overview, or the zoom after it, and asks for the screen reads the tiles need.
func (v *view) drawOverview(now time.Time) {
	if v.ov.layer == nil {
		v.ov.layer = &compose.Layer{Own: true, Z: zOverview, Hidden: true}
		v.comp.Add(v.ov.layer)
	}
	v.drawZoom(now)
	v.ov.layer.Hidden = !v.ov.open || v.area.Empty()
	v.ov.next = time.Time{}
	if v.ov.layer.Hidden {
		return
	}
	th := v.theme
	a := v.area
	c := compose.NewCanvas(a.Cols, a.Rows)
	c.Fill(compose.Rect{Cols: a.Cols, Rows: a.Rows}, " ", th.Style(compose.TokSurface))
	tiles := v.ovSessions(now)
	head := "overview · " + strconv.Itoa(len(tiles)) + " sessions"
	if v.o.Group != "" {
		head = "overview · group " + v.o.Group
	}
	bold := th.Style(compose.TokSurface)
	bold.Bold = true
	x := c.TextFit(1, 0, a.Cols-2, head, bold)
	hint := "arrows move · Enter switch · Esc back"
	if hw := compose.TextWidth(hint); a.Cols-hw-1 > x+2 {
		c.Text(a.Cols-hw-1, 0, hint, th.Add(th.Style(compose.TokSurface), compose.TokMuted))
	}
	grid := compose.Rect{Y: 1, Cols: a.Cols, Rows: a.Rows - 1}
	perRow, w, h, rows := ovGrid(len(tiles), grid)
	sel := 0
	for i, t := range tiles {
		if t.info.ID == v.ov.selID {
			sel = i
		}
	}
	if len(tiles) > 0 {
		v.ov.selID = tiles[sel].info.ID
	}
	row := sel / perRow
	v.ov.top = min(max(v.ov.top, row-rows+1), row)
	v.ov.top = max(v.ov.top, 0)
	v.ov.tiles = v.ov.tiles[:0]
	for i := range tiles {
		ty := i/perRow - v.ov.top
		if ty < 0 || ty >= rows {
			continue
		}
		t := tiles[i]
		t.rect = compose.Rect{X: (i % perRow) * w, Y: grid.Y + ty*h, Cols: w, Rows: h}
		v.ovTileDraw(c, t, i == sel, now)
		t.rect.X, t.rect.Y = t.rect.X+a.X, t.rect.Y+a.Y
		v.ov.tiles = append(v.ov.tiles, t)
	}
	v.ov.layer.Source, v.ov.layer.Rect = c, a
}

// ovTileDraw paints one tile into c and asks for its screen when it is due.
func (v *view) ovTileDraw(c *compose.Canvas, t ovTile, chosen bool, now time.Time) {
	th := v.theme
	r := t.rect
	base := th.Style(compose.TokSurface)
	edge, frame := th.Add(base, compose.TokBorder), th.Frame(false)
	if chosen {
		edge, frame = th.Add(base, compose.TokAccent), th.Frame(true)
		edge.Bold = true
	}
	c.Border(r, frame, edge)
	in := t.info
	name := " #" + strconv.Itoa(in.Number)
	switch {
	case in.Name != "":
		name += " " + in.Name
	case t.member != "":
		name += " " + t.member
	}
	name += " "
	title := base
	title.Bold = true
	if chosen {
		title = th.Add(title, compose.TokAccent)
	}
	x := c.TextFit(r.X+1, r.Y, r.Cols-2, name, title)
	if v.prod(in) {
		badge := " " + strings.ToUpper(strings.TrimSpace(in.Meta["env"])) + " "
		if x+compose.TextWidth(badge) < r.X+r.Cols-1 {
			x = c.Text(x, r.Y, badge, th.Style(compose.TokPillErr))
		}
	}
	if word := t.state.Word; word != "" {
		st := th.Add(base, compose.TokMuted)
		switch t.state.Tone {
		case sessionstate.ToneError:
			st = th.Add(base, compose.TokError)
		case sessionstate.ToneAttention:
			st = th.Add(base, compose.TokAttention)
		}
		word = " " + word + " "
		if wx := r.X + r.Cols - 1 - compose.TextWidth(word); wx > x {
			c.Text(wx, r.Y, word, st)
		}
	}
	inner := compose.Rect{X: r.X + 1, Y: r.Y + 1, Cols: r.Cols - 2, Rows: r.Rows - 2}
	if inner.Empty() {
		return
	}
	muted := th.Add(base, compose.TokMuted)
	snap := v.ovSnapFor(in, now)
	switch {
	case maskedInput(in) || snap != nil && snap.masked:
		msg := th.Icon("masked") + " input masked"
		c.TextFit(inner.X+max((inner.Cols-compose.TextWidth(msg))/2, 0), inner.Y+inner.Rows/2, inner.Cols, msg,
			th.Add(base, compose.TokAttention))
	case snap == nil || snap.canvas == nil:
		c.TextFit(inner.X+1, inner.Y, inner.Cols-1, th.Icon("wait"), muted)
	default:
		sc, sr := snap.canvas.Size()
		start := 0
		if snap.alt {
			start = max((sr-inner.Rows)/2, 0)
		} else {
			last := lastTextRow(snap.canvas)
			start = max(last-inner.Rows+1, 0)
		}
		_ = c.Blit(snap.canvas, compose.Rect{Y: start, Cols: min(inner.Cols, sc), Rows: min(inner.Rows, sr-start)},
			compose.Point{X: inner.X, Y: inner.Y})
	}
}

// lastTextRow is the last row of c with text on it, 0 when none has.
func lastTextRow(c *compose.Canvas) int {
	_, rows := c.Size()
	for y := rows - 1; y > 0; y-- {
		for _, cell := range c.Row(y) {
			if cell.Text != "" && cell.Text != " " {
				return y
			}
		}
	}
	return 0
}

// ovSnapFor returns a session's last snapshot, and starts a new read when the session changed since and the last
// read is old enough; otherwise it notes when the read is due.
func (v *view) ovSnapFor(in api.SessionInfo, now time.Time) *ovSnap {
	var seq uint64
	if in.Activity != nil {
		seq = in.Activity.Seq
	}
	s := v.ov.snaps[in.ID]
	if s != nil && (s.seq == seq || s.reading) {
		return s
	}
	gap := ovFastGap
	if v.motion.slow() {
		gap = ovSlowGap
	}
	if s != nil && now.Sub(s.at) < gap {
		if due := s.at.Add(gap); v.ov.next.IsZero() || due.Before(v.ov.next) {
			v.ov.next = due
		}
		return s
	}
	if s == nil {
		s = &ovSnap{}
		v.ov.snaps[in.ID] = s
	}
	s.seq, s.at, s.reading = seq, now, true
	read := v.ov.read
	if read == nil {
		read = func(ctx context.Context, id api.ID) (api.Screen, error) {
			return v.svc.Session(id).Screen(ctx, api.ViewSpec{Format: api.FormatGrid})
		}
	}
	id := in.ID
	go func() {
		ctx, cancel := context.WithTimeout(v.ctx, inputTimeout)
		scr, err := read(ctx, id)
		cancel()
		select {
		case v.later <- func(v *view) {
			s.reading = false
			if err != nil {
				v.log.Debug("reading a tile's screen failed", "session", id, "err", err)
				return
			}
			s.masked = scr.HiddenInput != nil && *scr.HiddenInput
			s.alt = scr.AltScreen
			if c, err := compose.FromScreen(&scr); err == nil && !s.masked {
				s.canvas = c
			} else {
				s.canvas = nil
			}
			v.wakeUp()
		}:
		case <-v.ctx.Done():
		}
	}()
	return s
}

// ovKey handles input while the overview shows.
func (v *view) ovKey(ev event, now time.Time) {
	perRow := 1
	if len(v.ov.tiles) > 1 {
		perRow = 0
		for _, t := range v.ov.tiles {
			if t.rect.Y == v.ov.tiles[0].rect.Y {
				perRow++
			}
		}
	}
	switch ev.kind {
	case evMouse:
		m := ev.mouse
		switch {
		case m.release || m.motion:
		case m.button == 64 || m.button == 65:
			v.ovMove(map[int]int{64: -perRow, 65: perRow}[m.button], now)
		case m.button == 0:
			for _, t := range v.ov.tiles {
				if t.rect.Contains(compose.Point{X: m.x, Y: m.y}) {
					v.ov.selID = t.info.ID
					v.ovChoose(now)
					return
				}
			}
		}
		return
	case evKey:
	default:
		return
	}
	if ev.release {
		return
	}
	switch ev.key {
	case "Esc", "q", "Tab", v.detach:
		v.closeOverview()
	case "Left", "h":
		v.ovMove(-1, now)
	case "Right", "l":
		v.ovMove(1, now)
	case "Up", "k":
		v.ovMove(-perRow, now)
	case "Down", "j":
		v.ovMove(perRow, now)
	case "Enter":
		v.ovChoose(now)
	}
}

// ovMove moves the choice by d tiles.
func (v *view) ovMove(d int, now time.Time) {
	tiles := v.ovSessions(now)
	if len(tiles) == 0 {
		return
	}
	at := 0
	for i, t := range tiles {
		if t.info.ID == v.ov.selID {
			at = i
		}
	}
	v.ov.selID = tiles[min(max(at+d, 0), len(tiles)-1)].info.ID
	v.wakeUp()
}

// ovChoose switches to the chosen tile's session at once, and lets its frame grow over the area afterwards.
func (v *view) ovChoose(now time.Time) {
	var chosen *ovTile
	for i := range v.ov.tiles {
		if v.ov.tiles[i].info.ID == v.ov.selID {
			chosen = &v.ov.tiles[i]
		}
	}
	v.ov.open = false
	v.wakeUp()
	if chosen == nil {
		return
	}
	from, in, member := chosen.rect, chosen.info, chosen.member
	if v.motion.on() {
		v.startZoom(from)
	}
	switch {
	case in.ID == v.members[v.front].ID:
	case member != "" || v.o.Group != "":
		v.switchFront(member)
	default:
		v.switchTo(in)
		if v.result != nil {
			v.result.zoomFrom = &from
		}
	}
}

// startZoom lets a frame grow from r to the area, starting with the next picture.
func (v *view) startZoom(r compose.Rect) {
	v.ov.zoomWant, v.ov.zoomFrom, v.ov.zoom = true, r, anim{}
	v.wakeUp()
}

// drawZoom paints the growing frame's four edges as the view's own thin layers over the session, so nothing under
// the frame is hidden and no key waits for it.
func (v *view) drawZoom(now time.Time) {
	v.ov.zoomNext = time.Time{}
	p, active := 1.0, false
	if v.ov.zoomWant {
		v.ov.zoomWant = false
		if v.motion.on() {
			v.ov.zoom = anim{start: now, dur: zoomFor, steps: v.motion.steps()}
		}
	}
	if !v.ov.zoom.start.IsZero() {
		var next time.Time
		p, next = v.ov.zoom.at(now)
		if next.IsZero() {
			v.ov.zoom = anim{}
		} else {
			active, v.ov.zoomNext = true, next
		}
	}
	for i := range v.ov.edges {
		if v.ov.edges[i] == nil {
			v.ov.edges[i] = &compose.Layer{Own: true, Z: zOverview, Hidden: true}
			v.comp.Add(v.ov.edges[i])
		}
		v.ov.edges[i].Hidden = !active
	}
	if !active || v.area.Empty() {
		return
	}
	f, a := v.ov.zoomFrom, v.area
	lerp := func(x, y int) int { return x + int(float64(y-x)*p+0.5) }
	r := compose.Rect{X: lerp(f.X, a.X), Y: lerp(f.Y, a.Y), Cols: max(lerp(f.Cols, a.Cols), 2), Rows: max(lerp(f.Rows, a.Rows), 2)}
	r = r.Intersect(a)
	if r.Cols < 2 || r.Rows < 2 {
		return
	}
	th := v.theme
	st := th.Add(th.Style(compose.TokSurface), compose.TokAccent)
	st.Bold = true
	frame := compose.NewCanvas(r.Cols, r.Rows)
	frame.Border(compose.Rect{Cols: r.Cols, Rows: r.Rows}, th.Frame(true), st)
	parts := []compose.Rect{
		{Cols: r.Cols, Rows: 1}, {Y: r.Rows - 1, Cols: r.Cols, Rows: 1},
		{Y: 1, Cols: 1, Rows: r.Rows - 2}, {X: r.Cols - 1, Y: 1, Cols: 1, Rows: r.Rows - 2},
	}
	for i, part := range parts {
		l := v.ov.edges[i]
		if part.Empty() {
			l.Hidden = true
			continue
		}
		edge := compose.NewCanvas(part.Cols, part.Rows)
		_ = edge.Blit(frame, part, compose.Point{})
		l.Source, l.Rect = edge, compose.Rect{X: r.X + part.X, Y: r.Y + part.Y, Cols: part.Cols, Rows: part.Rows}
	}
}
