package drawn

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/ext"
	lua "github.com/nmeilick/wisp/ext/lua"
)

// frame brings the terminal up to date: it lays out the window, refreshes the pictures that changed, lets the
// extensions draw what they marked, composes, and writes what changed, with the rows that left the session's screen
// and what its program sent for the terminal itself.
func (v *view) frame() error {
	now := time.Now()
	if v.dec.pending() && now.Sub(v.escAt) >= v.dec.wait() {
		for _, ev := range v.dec.flush() {
			v.handle(ev, now)
		}
	}
	v.boxes.tick(now)
	v.gate.tick(now)
	if v.o.launcher != nil {
		v.o.launcher.step(v)
	}
	if v.result != nil {
		return nil
	}
	v.checkPanes()
	if v.result != nil {
		return nil
	}
	v.mu.Lock()
	v.others = v.othersShared
	v.boxKeys = v.boxes.keyboard()
	want := v.wantFront
	v.wantFront = ""
	v.mu.Unlock()
	if want != "" && want != v.front {
		v.switchFront(want)
	}
	v.updateNative()
	v.advanceAnimations(now)
	v.mu.Lock()
	closed := v.closed
	v.closed = nil
	focus := v.focusLayer
	v.mu.Unlock()
	v.syncLayerFocus(focus, now)
	for _, s := range closed {
		v.comp.Remove(s.layer)
	}
	out, err := v.draw(now, false)
	if err != nil {
		return err
	}
	// Cursor reports: save the cursor, ask where a cell is, and put the cursor back where Screen left it. They go
	// with the picture, so the terminal answers once it shows it.
	ask := func(p compose.Point) {
		out = fmt.Appendf(out, "\x1b7\x1b[%d;%dH\x1b[6n\x1b8", p.Y+1, p.X+1)
		v.motion.noteAsk(now)
	}
	if p, ok := v.boxes.ask(); ok && v.unfoldNext.IsZero() {
		ask(p)
		v.boxes.asked(p, now)
	}
	if p, ok := v.gate.ask(v.cols, v.rows); ok {
		ask(p)
	}
	if len(out) > 0 {
		start := time.Now()
		if _, err := v.con.Write(out); err != nil {
			return err
		}
		v.motion.noteWrite(time.Since(start))
	}
	if x := v.boxes.open; x != nil {
		if x.phase >= phaseSettle && x.phase != phaseAside {
			v.showBox(x)
		}
		if x.phase == phaseKeys {
			v.boxKeysNow(x)
		}
	}
	return nil
}

func (v *view) syncLayerFocus(focus *surface, now time.Time) {
	if focus != v.gateLayer {
		if v.o.launcher == nil {
			v.gate.move(now.Sub(v.personAt) < personWindow, v.gateLayer != nil, focus != nil, now)
		}
		v.gateLayer = focus
	}
}

// draw lays out the window, composes, and returns what brings the terminal up to date, with the rows that left the
// session's screen and what its program sent for the terminal itself. The last picture keeps the layout, so that it
// resizes no session and calls no extension, and leaves out the boxes, which are the view's own drawing.
func (v *view) draw(now time.Time, last bool) ([]byte, error) {
	v.takeLines()
	if last {
		v.hideBoxes()
		v.copy.hide()
	} else {
		v.layout()
		v.drawSurfaces()
		v.drawBoxes(now)
		v.drawCopy()
	}
	v.drawLines(now)
	v.drawOverview(now)
	alt, why := v.wantAlt()
	v.altWhy = why
	out := v.setScreen(alt)
	out = append(out, v.syncModes()...)
	out = append(out, v.titleBytes()...)
	f, err := v.comp.Compose()
	if err != nil {
		return nil, err
	}
	v.lastFrame = f
	if v.normal {
		out = append(out, v.scr.DrawLines(f, &v.lines, v.lines.Len())...)
	} else {
		out = append(out, v.scr.Draw(f)...)
	}
	out = append(out, v.effectBytes()...)
	out = append(out, v.pending...)
	v.pending = v.pending[:0]
	return out, nil
}

// drawLast draws the session's last picture once more after the view ended, so that what its program wrote just
// before is on the normal screen the view leaves, as are the rows that left its screen meanwhile, and no box is. A
// view that always draws on the alternate screen leaves nothing on it to bring up to date. It is best effort: the
// reset that follows reports a terminal that went away.
func (v *view) drawLast(res Result) {
	if !v.screenSet || v.o.AltScreen || v.o.launcher != nil || v.frontPane() == nil {
		return
	}
	if p := v.panes[res.Session]; p != nil && (res.How == HowExited || res.How == HowEnded) {
		// The events stream may tell of the end before the session's own stream brought the last output.
		p.waitEnded(lastOutputWait)
	}
	for _, p := range v.panes {
		p.refresh()
	}
	// The menu's "d" ends the view with the menu open; it is not drawn again only to be erased.
	v.menu = menuClosed
	v.ov.open, v.ov.zoom, v.ov.zoomWant = false, anim{}, false
	if alt, _ := v.wantAlt(); alt && v.normal {
		// Going to the alternate screen only to leave it at once would flash it.
		return
	}
	if out, err := v.draw(time.Now(), true); err == nil && len(out) > 0 {
		_, _ = v.con.Write(out)
	}
}

// effectBytes is what the shown sessions' programs sent for the terminal since the last frame.
func (v *view) effectBytes() []byte {
	var out []byte
	from := func(id api.ID) string {
		for _, in := range v.members {
			if in.ID == id {
				s := "wisp #" + strconv.Itoa(in.Number)
				if in.Name != "" {
					s += " " + in.Name
				} else if in.Member != "" {
					s += " " + in.Member
				}
				return s
			}
		}
		if x := v.boxes.get(id); x != nil {
			return "wisp box " + x.title
		}
		return "wisp"
	}
	take := func(p *pane) {
		for _, e := range p.takeEffects() {
			out = append(out, e.bytes(from(p.id), v.o.Withhold)...)
		}
	}
	// Only the session in front and its boxes reach the terminal, as the person sees them.
	if p := v.frontPane(); p != nil {
		take(p)
	}
	for _, p := range v.panes {
		p.takeEffects()
	}
	for _, x := range v.boxes.list {
		take(x.pane)
	}
	return out
}

// titleBytes sets the window title to the session in front when it changed, with Options.Title.
func (v *view) titleBytes() []byte {
	if !v.o.Title || v.o.launcher != nil {
		return nil
	}
	in := v.members[v.front]
	t := string(windowTitle(in.Number, in.Name))
	if t == v.title {
		return nil
	}
	v.title = t
	return []byte(t)
}

// checkPanes refreshes the panes' pictures and ends the view when the session it shows ended or went away.
func (v *view) checkPanes() {
	for _, p := range v.panes {
		p.refresh()
		if p.info.Gone && v.members[v.front].ID == p.id && v.o.Group == "" {
			v.end(HowRemoved, p.id, nil)
			return
		}
		if p.info.Ended {
			v.sessionEnded(p.id, p.info.Exit)
			if v.result != nil {
				return
			}
		}
	}
	for _, b := range v.boxes.list {
		b.pane.refresh()
	}
}

// layout places the bar, the bands, the panes, the layers, and the boxes for the window.
func (v *view) layout() {
	v.mu.Lock()
	defer v.mu.Unlock()
	area := compose.Rect{Cols: v.cols, Rows: v.rows}
	if n := v.barRows(time.Now()); n > 0 && !v.barBandLocked() && area.Rows > n {
		area.Rows -= n
		if v.o.BarPosition == BarTop {
			area.Y += n
		}
	}
	bands := slices.Clone(v.surfaces)
	slices.SortStableFunc(bands, func(a, b *surface) int { return a.order - b.order })
	for _, s := range bands {
		if !s.band {
			continue
		}
		n := s.bspec.Size
		var r compose.Rect
		switch s.bspec.Edge {
		case "top":
			n = min(n, area.Rows)
			r = compose.Rect{X: area.X, Y: area.Y, Cols: area.Cols, Rows: n}
			area.Y, area.Rows = area.Y+n, area.Rows-n
		case "bottom":
			n = min(n, area.Rows)
			r = compose.Rect{X: area.X, Y: area.Y + area.Rows - n, Cols: area.Cols, Rows: n}
			area.Rows -= n
		case "left":
			n = min(n, area.Cols)
			r = compose.Rect{X: area.X, Y: area.Y, Cols: n, Rows: area.Rows}
			area.X, area.Cols = area.X+n, area.Cols-n
		case "right":
			n = min(n, area.Cols)
			r = compose.Rect{X: area.X + area.Cols - n, Y: area.Y, Cols: n, Rows: area.Rows}
			area.Cols -= n
		}
		v.placeSurface(s, r, zBand)
	}
	moved := area != v.area
	if moved {
		v.layoutDirty = true
		if v.framedPanes() > 0 {
			// The layout places the framed panes again for the new area; until it does, they keep their size.
			v.replaceDue = time.Now().Add(replaceWait)
		}
	}
	v.area = area
	v.areaShared = area
	for _, s := range v.surfaces {
		if !s.band {
			v.placeSurface(s, layerRect(s.lspec, area), zLayer+s.lspec.Z)
		}
	}
	dirty := v.layoutDirty
	v.layoutDirty = false
	hold := time.Now().Before(v.replaceDue)
	places := maps.Clone(v.places)
	if v.o.launcher != nil {
		for m := range places {
			if _, ok := v.members[m]; !ok {
				v.members[m] = api.SessionInfo{ID: v.memberIDs[m]}
			}
		}
		for m := range v.members {
			if _, ok := places[m]; !ok {
				delete(v.members, m)
			}
		}
	}
	v.mu.Unlock()
	if moved {
		for _, x := range v.exts {
			x.rt.AreaMoved()
		}
	}
	if !v.placePanes(places, dirty, hold) {
		v.mu.Lock()
		v.layoutDirty = true // resize the framed panes once the layout placed them again
		return
	}
	v.mu.Lock()
}

// placeSurface puts a surface's layer at r, marking it for drawing when its size changed.
func (v *view) placeSurface(s *surface, r compose.Rect, z int) {
	if s.layer.Rect != r || s.canvas == nil {
		s.dirty = true
	}
	s.layer.Rect, s.layer.Z, s.rect = r, z, r
	// Mouse routing follows the last painted frame until this layout takes effect.
	s.layer.Transparency = s.transparency
	if !slices.Contains(v.comp.Layers(), s.layer) {
		v.comp.Add(s.layer)
	}
}

// layerRect resolves a layer's place in the area.
func layerRect(l ext.LayerSpec, area compose.Rect) compose.Rect {
	cols, rows := extent(l.Cols, area.Cols, area.Cols), extent(l.Rows, area.Rows, area.Rows)
	cols, rows = min(cols, area.Cols), min(rows, area.Rows)
	x, y := extent(l.Col, area.Cols, 1)-1, extent(l.Row, area.Rows, 1)-1
	switch l.Anchor {
	case "":
	case "center":
		x, y = (area.Cols-cols)/2, (area.Rows-rows)/2
	default:
		x, y = (area.Cols-cols)/2, (area.Rows-rows)/2
		for _, part := range []string{"top", "bottom", "left", "right"} {
			if !containsWord(l.Anchor, part) {
				continue
			}
			switch part {
			case "top":
				y = 0
			case "bottom":
				y = area.Rows - rows
			case "left":
				x = 0
			case "right":
				x = area.Cols - cols
			}
		}
	}
	return compose.Rect{X: area.X + max(x, 0), Y: area.Y + max(y, 0), Cols: cols, Rows: rows}
}

func containsWord(s, w string) bool {
	for i := 0; i+len(w) <= len(s); i++ {
		if s[i:i+len(w)] == w && (i == 0 || s[i-1] == '-') && (i+len(w) == len(s) || s[i+len(w)] == '-') {
			return true
		}
	}
	return false
}

// extent resolves a coordinate or size against a whole; zero takes def.
func extent(e ext.Extent, whole, def int) int {
	switch {
	case e.N == 0:
		return def
	case e.Percent:
		return max(whole*e.N/100, 1)
	}
	return e.N
}

// paneRect returns where a member's terminal shows: its placement (inside its frame, when it has one), or the whole
// area for the member in front.
func (v *view) paneRect(member string, pl ext.Placement, placed bool) compose.Rect {
	r := v.placedRect(pl, placed)
	if placed && pl.Frame {
		r, _ = inset(r)
	}
	return r
}

// placedRect returns the rectangle of a placement in the area, or the whole area.
func (v *view) placedRect(pl ext.Placement, placed bool) compose.Rect {
	a := v.area
	if !placed {
		return a
	}
	cols, rows := extent(pl.Cols, a.Cols, a.Cols), extent(pl.Rows, a.Rows, a.Rows)
	x, y := extent(pl.Col, a.Cols, 1)-1, extent(pl.Row, a.Rows, 1)-1
	r := compose.Rect{X: a.X + x, Y: a.Y + y, Cols: cols, Rows: rows}
	return r.Intersect(a)
}

// lastRowsTop returns the first of the n rows of c that end with its last row holding text or the cursor.
func lastRowsTop(c *compose.Canvas, n int) int {
	if c == nil {
		return 0
	}
	_, rows := c.Size()
	bottom := 0
	if cur := c.Cursor(); cur.Visible {
		bottom = min(cur.Y+1, rows)
	}
	for y := rows - 1; y >= bottom; y-- {
		if slices.ContainsFunc(c.Row(y), func(cell compose.Cell) bool { return cell.Text != "" }) {
			bottom = y + 1
			break
		}
	}
	return max(bottom-n, 0)
}

// placePanes shows the placed members, or the member in front alone, and fits their sessions to their rectangles.
// With hold, framed panes keep their sessions' sizes; it reports false when it held one back.
func (v *view) placePanes(places map[string]ext.Placement, dirty, hold bool) bool {
	shown := map[api.ID]bool{}
	framed := map[string]compose.Rect{}
	held := false
	frontID := v.members[v.front].ID
	show := func(member string, pl ext.Placement, placed bool) {
		in, ok := v.members[member]
		if !ok {
			return
		}
		p, err := v.paneFor(in.ID, member)
		if err != nil {
			v.log.Debug("following a member failed", "member", member, "err", err)
			return
		}
		shown[in.ID] = true
		r := v.paneRect(member, pl, placed)
		p.mirror = placed && pl.LastRows > 0
		p.layer.Offset = compose.Point{}
		if p.mirror {
			r.Rows = min(r.Rows, pl.LastRows)
			p.layer.Offset.Y = lastRowsTop(p.canvas, r.Rows)
		}
		if placed && pl.Frame && v.o.launcher == nil {
			outer := v.placedRect(pl, true)
			if p.mirror {
				outer.Rows = min(outer.Rows, r.Rows+2) // the frame fits the rows shown
			}
			if outer != r {
				framed[member] = outer
			}
		}
		p.layer.Rect, p.layer.Z, p.layer.Hidden = r, zPane, false
		if !slices.Contains(v.comp.Layers(), p.layer) {
			v.comp.Add(p.layer)
		}
		if v.o.launcher != nil {
			return // a preview: neither shown to the session as a viewer nor resized
		}
		if member != v.front && running(in) {
			if err := p.attach(v.ctx, v.label, v.notes); err != nil {
				v.log.Debug("attaching to a member failed", "member", member, "err", err)
			}
		}
		if !dirty || v.o.NoResize || placed && pl.Resize == "keep" || p.mirror || r.Empty() || !running(in) {
			return
		}
		if hold && placed && pl.Frame {
			held = true
			return
		}
		if c, rw := p.size(); c == r.Cols && rw == r.Rows {
			return
		}
		if last, ok := v.asked[in.ID]; ok && last == [2]int{r.Cols, r.Rows} {
			return
		}
		v.asked[in.ID] = [2]int{r.Cols, r.Rows}
		if p.isWriter() {
			p.resize(v.ctx, r.Cols, r.Rows)
		} else if member != v.front {
			go func() {
				_ = v.svc.Session(in.ID).Resize(v.ctx, r.Cols, r.Rows)
			}()
		}
	}
	// Choose the screen from this frame's layout. An extension may already be placing the next one.
	// Explicitly placing one member across the whole area keeps its continuous scrollback.
	pl, front := places[v.front]
	v.customLayout = len(places) > 0 && (len(places) != 1 || !front || pl.Frame || pl.LastRows > 0 || pl.Resize == "keep" ||
		v.placedRect(pl, true) != v.area)
	if len(places) == 0 {
		show(v.front, ext.Placement{}, false)
	} else {
		for m, pl := range places {
			show(m, pl, true)
		}
	}
	for id, p := range v.panes {
		switch {
		case shown[id]:
		case v.o.launcher != nil:
			// The launcher previews one session at a time; one it no longer shows is not followed any more.
			v.comp.Remove(p.layer)
			p.close(v.ctx)
			delete(v.panes, id)
		default:
			p.layer.Hidden = true
		}
	}
	if p := v.panes[frontID]; p != nil && shown[frontID] {
		v.comp.Focus = p.layer
	} else {
		v.comp.Focus = nil
	}
	v.syncFrames(framed)
	return !held
}

// drawSurfaces lets the extensions draw the bands and layers they marked. It calls into the extensions without the
// view's lock, since their draw functions may ask the view for its size.
func (v *view) drawSurfaces() {
	v.mu.Lock()
	var todo []*surface
	for _, s := range v.surfaces {
		if s.dirty && !s.rect.Empty() {
			todo = append(todo, s)
			s.dirty = false
		}
	}
	v.mu.Unlock()
	for _, s := range todo {
		c := compose.NewCanvas(s.rect.Cols, s.rect.Rows)
		lc := &extCanvas{c: c, tones: v.tones()}
		_, lc.tones.rgb = s.ext.rt.(*nativeExtension)
		if err := s.ext.rt.Draw(v.ctx, s.id, lc); err != nil {
			v.log.Debug("an extension's draw failed", "extension", s.ext.name, "err", err)
		}
		v.mu.Lock()
		s.canvas, s.spans = c, lc.spans
		s.layer.Source = c
		v.mu.Unlock()
	}
}

// drawBoxes paints the boxes over the session in front: the open one with its frame and backdrop, and the boxes
// with grab never at the area's top right.
func (v *view) drawBoxes(now time.Time) {
	v.unfoldNext = time.Time{}
	v.hideBoxes()
	// The layers of boxes that went leave the picture.
	live := map[*compose.Layer]bool{}
	for _, x := range v.boxes.list {
		live[x.pane.layer], live[x.shadow] = true, true
	}
	for _, l := range v.comp.Layers() {
		if (l.Z == zBox || l.Z == zShadow) && !live[l] {
			v.comp.Remove(l)
		}
	}
	shown := []*clientBox{}
	if x := v.boxes.open; x != nil && x.phase != phaseArrived {
		shown = append(shown, x)
	}
	for _, x := range v.boxes.list {
		if !x.takesKeys() {
			shown = append(shown, x)
		}
	}
	nevers := 0
	for _, x := range shown {
		bc, br := x.pane.size()
		if bc <= 0 || br <= 0 {
			continue
		}
		fc, fr := min(bc+2, v.area.Cols), min(br+2, v.area.Rows)
		var r compose.Rect
		if x.takesKeys() {
			r = compose.Rect{X: v.area.X + (v.area.Cols-fc)/2, Y: v.area.Y + (v.area.Rows-fr)/2, Cols: fc, Rows: fr}
			if x.backdrop == api.BackdropFrozen {
				if x.frozen == nil {
					if f, err := v.comp.Compose(); err == nil {
						x.frozen, x.frozenAt = f.Clone(), time.Now()
						x.frozen.SetCursor(compose.Cursor{})
					}
				}
				v.dropLayer.Source, v.dropLayer.Rect, v.dropLayer.Hidden = x.frozen, compose.Rect{Cols: v.cols, Rows: v.rows}, false
			}
		} else {
			r = compose.Rect{X: v.area.X + v.area.Cols - fc, Y: v.area.Y + nevers, Cols: fc, Rows: fr}
			nevers += fr
		}
		if r != x.rect {
			x.rect = r
			if x == v.boxes.open {
				v.boxes.reopen()
			}
		}
		frame := compose.NewCanvas(fc, fr)
		v.drawFrame(x, frame)
		if err := frame.Blit(x.pane.canvas, compose.Rect{Cols: fc - 2, Rows: fr - 2}, compose.Point{X: 1, Y: 1}); err != nil {
			v.log.Debug("painting a box failed", "err", err)
		}
		if cur := x.pane.canvas.Cursor(); cur.Placed {
			cur.X, cur.Y = cur.X+1, cur.Y+1
			frame.SetCursor(cur)
		}
		var src compose.Source = frame
		shown := r
		if x.takesKeys() {
			if p, ok := v.unfolding(x, now); ok {
				// The box grows out of the note that announced it, else from its middle; only its frame shows
				// until it is whole.
				from := x.unfoldFrom
				if from.Empty() {
					from = compose.Rect{Cols: min(fc, 4), Rows: min(fr, 2)}
					from.X, from.Y = r.X+(fc-from.Cols)/2, r.Y+(fr-from.Rows)/2
				}
				shown = lerpRect(from, r, p)
				shown.Cols, shown.Rows = max(shown.Cols, min(fc, 4)), max(shown.Rows, min(fr, 2))
				grow := compose.NewCanvas(shown.Cols, shown.Rows)
				panel := v.theme.Style(compose.TokPanel)
				grow.Fill(compose.Rect{Cols: shown.Cols, Rows: shown.Rows}, " ", panel)
				grow.Border(compose.Rect{Cols: shown.Cols, Rows: shown.Rows}, v.theme.Frame(false),
					v.theme.Add(panel, compose.TokPanelEdge))
				src = grow
			}
			v.drawShadow(x, shown)
		}
		l := x.pane.layer
		l.Source, l.Rect, l.Z, l.Hidden, l.Own = src, shown, zBox, false, false
		if !slices.Contains(v.comp.Layers(), l) {
			v.comp.Add(l)
		}
		if x == v.boxes.open && x.phase == phaseKeys {
			v.comp.Focus = l
		}
	}
}

// unfolding reports how far the open box has unfolded while it still does: it starts when the box is first painted,
// with motion on, and ends before the view asks the terminal to confirm the box.
func (v *view) unfolding(x *clientBox, now time.Time) (float64, bool) {
	if x != v.boxes.open || x.phase != phaseOpening {
		return 1, false
	}
	if x.unfold.start.IsZero() {
		if !v.motion.on() {
			return 1, false
		}
		x.unfold = anim{start: now, dur: unfoldFor, steps: v.motion.steps()}
		x.unfoldFrom = v.noteAt
	}
	p, next := x.unfold.at(now)
	if next.IsZero() {
		return 1, false
	}
	v.unfoldNext = next
	return p, true
}

// drawShadow paints the one-cell shadow below and right of a box, in themes that have one.
func (v *view) drawShadow(x *clientBox, r compose.Rect) {
	st := v.theme.Style(compose.TokShadow)
	if st.Bg.IsZero() {
		return
	}
	if x.shadow == nil {
		x.shadow = &compose.Layer{Z: zShadow, Own: true}
	}
	sr := compose.Rect{X: r.X + 1, Y: r.Y + 1, Cols: r.Cols, Rows: r.Rows}.Intersect(v.area)
	if sr.Empty() {
		return
	}
	c := compose.NewCanvas(sr.Cols, sr.Rows)
	c.Fill(compose.Rect{Cols: sr.Cols, Rows: sr.Rows}, " ", st)
	x.shadow.Source, x.shadow.Rect, x.shadow.Hidden = c, sr, false
	if !slices.Contains(v.comp.Layers(), x.shadow) {
		v.comp.Add(x.shadow)
	}
}

// hideBoxes takes the boxes, their shadows, and the open box's backdrop off the picture.
func (v *view) hideBoxes() {
	for _, x := range v.boxes.list {
		if x.pane.layer != nil {
			x.pane.layer.Hidden = true
		}
		if x.shadow != nil {
			x.shadow.Hidden = true
		}
	}
	v.dropLayer.Hidden = true
}

// drawFrame paints a box's frame with the extension that draws box frames, else with the built-in script.
func (v *view) drawFrame(x *clientBox, c *compose.Canvas) {
	info := ext.BoxInfo{Title: x.title, Grab: string(x.grab), Phase: x.phase.String()}
	cols, rows := c.Size()
	info.Cols, info.Rows = cols-2, rows-2
	state := "accent"
	if x == v.boxes.open && x.phase != phaseAsleep {
		if x.phase == phaseKeys && !v.o.KeepBoxOnEsc {
			info.AsideKeys = append(info.AsideKeys, "Esc")
		}
		info.AsideKeys = append(info.AsideKeys, v.o.DetachKeyName())
	}
	if x.takesKeys() {
		switch x.phase {
		case phaseKeys:
			info.State, state = "keys here", "accent"
			keys := info.AsideKeys
			if len(keys) == 0 {
				keys = []string{v.o.DetachKeyName()}
			}
			info.Hint = strings.Join(keys, " or ") + " later"
			info.ShortHint = strings.Join(keys, "/") + " later"
		case phaseAsleep:
			info.State, state = "asleep: any key wakes", "dim"
		default:
			info.State, state = "wait…", "attention"
		}
		if x.backdrop == api.BackdropFrozen && !x.frozenAt.IsZero() {
			info.Behind = "behind: " + x.frozenAt.Format("15:04") + ", still runs"
		}
		if at, of := v.boxes.position(); of > 1 {
			info.Count = strconv.Itoa(at) + " of " + strconv.Itoa(of)
		}
	}
	lc := &extCanvas{c: c, tones: v.tones(), state: state}
	var drawer *extension
	v.mu.Lock()
	for _, e := range v.exts {
		if e.frames {
			drawer = e
		}
	}
	v.mu.Unlock()
	if drawer != nil {
		_, lc.tones.rgb = drawer.rt.(*nativeExtension)
		if ok, err := drawer.rt.DrawBoxFrame(v.ctx, lc, info); ok && err == nil {
			return
		}
	}
	lc.tones.rgb = false
	if v.boxExt == nil {
		builtin, err := v.newExtension("box", []lua.Module{{Name: "box", Source: lua.BoxSource()}}, true)
		if err != nil {
			v.log.Warn("the built-in box frame script failed", "err", err)
		}
		v.boxExt = builtin
	}
	if v.boxExt != nil {
		if ok, err := v.boxExt.rt.DrawBoxFrame(v.ctx, lc, info); ok && err == nil {
			return
		}
	}
	c.Border(compose.Rect{Cols: cols, Rows: rows}, v.theme.Frame(false), v.theme.Style(compose.TokPanelEdge))
	c.TextFit(2, 0, cols-4, " "+x.title+" ", api.Style{Bold: true})
}

// DetachKeyName returns the detach key as people read it.
func (o Options) DetachKeyName() string {
	if o.DetachKey == "" {
		return DefaultDetachKey
	}
	return o.DetachKey
}

// syncModes returns what sets the person's terminal's input modes for what has the keys: cursor keys, focus reports,
// and the kitty keyboard protocol as the program in front (or the box with the keys) asked for them, and mouse reports
// while it or an extension's surface takes them. While the menu or an extension's layer has the keys, the program's
// keyboard protocol is off.
func (v *view) syncModes() []byte {
	var out []byte
	var ck, fe, mouse bool
	kitty := 0
	if p := v.frontPane(); p != nil && p.info.Terminal.Cols > 0 {
		m := p.info.Terminal.Modes
		ck, fe, mouse, kitty = m.CursorKeys, m.FocusEvents, m.Mouse != "", m.KittyKeyboard
	}
	if x := v.boxes.open; x != nil && x.phase == phaseKeys {
		m := x.pane.info.Terminal.Modes
		ck, fe, mouse, kitty = m.CursorKeys, m.FocusEvents, m.Mouse != "", m.KittyKeyboard
	}
	v.mu.Lock()
	if len(v.surfaces) > 0 || v.o.launcher != nil || v.ov.open || v.framedPanes() > 1 || v.copy.on ||
		v.menu != menuClosed {
		// Clicks and the wheel reach the view's own surfaces, the launcher, the overview, copy mode, the menu, and
		// panes in frames, which a click focuses.
		mouse = true
	}
	if v.focusLayer != nil || v.o.launcher != nil {
		kitty = 0
	}
	v.mu.Unlock()
	if v.menu != menuClosed {
		kitty = 0
	}
	if ck != v.cursorKeys || v.firstFrame {
		out = append(out, map[bool]string{true: "\x1b[?1h", false: "\x1b[?1l"}[ck]...)
		v.cursorKeys = ck
	}
	if fe != v.focusEv || v.firstFrame {
		out = append(out, map[bool]string{true: "\x1b[?1004h", false: "\x1b[?1004l"}[fe]...)
		v.focusEv = fe
	}
	if mouse != v.mouse || v.firstFrame {
		out = append(out, map[bool]string{true: mouseOn, false: mouseOff}[mouse]...)
		v.mouse = mouse
	}
	if kitty != v.kitty {
		out = append(out, v.popKeys()...)
		if kitty > 0 {
			out = fmt.Appendf(out, "\x1b[>%du", kitty&31)
			v.kitty = kitty
		}
	}
	v.firstFrame = false
	return out
}

// popKeys returns what takes the kitty keyboard flags the view pushed off the terminal's stack.
func (v *view) popKeys() []byte {
	if v.kitty == 0 {
		return nil
	}
	v.kitty = 0
	return []byte("\x1b[<u")
}
