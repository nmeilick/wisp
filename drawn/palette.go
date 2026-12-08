package drawn

import (
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	lua "github.com/nmeilick/wisp/ext/lua"
	"github.com/nmeilick/wisp/internal/fuzzy"
	"github.com/nmeilick/wisp/internal/sessionstate"
)

// The detach key opens the which-key card: the menu's keys in columns above the bar (Session, Boxes, Group or
// Sessions, View), each acting at once, exactly as on the strip. Space, or a character that is no menu key, starts
// a search: typing filters the view's actions, the extensions' palette actions (wisp.action with a palette label), the
// group's members, and the other sessions; Up and Down choose, and Enter runs the choice or switches to the session.
// Where the card does not fit, the menu falls back to the one-row strip. The launcher opens the same search over a
// list of its own (Launcher.Pick), such as its start menu.

// palette is the search the card starts, or the launcher's list.
type palette struct {
	search bool // typing filters
	query  string
	sel    int
	top    int
	hits   []palHit
	pick   *lua.PickRequest // the launcher's list while it shows; nil for the menu's search
}

// searching reports whether keys go to the search.
func (p *palette) searching() bool { return p.search || p.pick != nil }

// palEntry is one thing the search finds.
type palEntry struct {
	kind  string // the column of a menu key, "extension", "member", or "session"
	label string
	key   string // the menu key that does the same, shown as a key cap
	hint  string // at the right, such as a session's state
	tone  string // a sessionstate tone
	run   func(v *view, now time.Time)
}

// palHit is an entry that matches the query, with the byte offsets of the matched characters in its label.
type palHit struct {
	e   palEntry
	pos []int
}

// maxPalHits bounds what one search lists.
const maxPalHits = 200

// searchStarts reports whether a key typed in the card starts a search with it: one printable character.
func searchStarts(key string) bool {
	r, n := utf8.DecodeRuneInString(key)
	return n == len(key) && n > 0 && unicode.IsPrint(r) && r != ' '
}

// startSearch turns the card into the search, with the query typed so far.
func (v *view) startSearch(query string) {
	v.pal.search, v.pal.query, v.pal.sel, v.pal.top = true, cleanQuery(query), 0, 0
	v.refreshHits()
	v.wakeUp()
}

// cleanQuery keeps a query to one line of printable text of at most fuzzy.MaxQuery runes.
func cleanQuery(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == fuzzy.MaxQuery {
			break
		}
		if !unicode.IsPrint(r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// openPick shows the launcher's list in the palette; the choice runs its action in the launcher's script.
func (v *view) openPick(p lua.PickRequest) {
	v.pal = palette{pick: &p}
	v.refreshHits()
	v.wakeUp()
}

// palEntries returns what the search looks through now.
func (v *view) palEntries() []palEntry {
	var out []palEntry
	if p := v.pal.pick; p != nil {
		action := p.Action
		for _, it := range p.Items {
			id := it.ID
			out = append(out, palEntry{label: it.Label, hint: it.Hint, run: func(v *view, _ time.Time) {
				if len(v.exts) == 0 {
					return
				}
				if _, err := v.exts[0].rt.RunAction(v.ctx, action, id); err != nil {
					v.log.Debug("the launcher's pick action failed", "err", err)
				}
			}})
		}
		return out
	}
	for _, it := range v.menuItems() {
		if it.key == "Esc" {
			continue
		}
		key := it.key
		out = append(out, palEntry{kind: it.group, label: it.what, key: key,
			run: func(v *view, now time.Time) { v.menuAction(key, now) }})
	}
	v.mu.Lock()
	exts := slices.Clone(v.exts)
	v.mu.Unlock()
	for _, x := range exts {
		for _, a := range x.rt.PaletteActions() {
			if v.menuRuns(x.name, a.ID) {
				continue
			}
			id := a.ID
			out = append(out, palEntry{kind: "extension", label: a.Label, run: func(v *view, _ time.Time) {
				v.closeMenu()
				if _, err := x.rt.RunAction(v.ctx, id, ""); err != nil {
					v.log.Debug("an extension's palette action failed", "extension", x.name, "err", err)
				}
			}})
		}
	}
	if v.o.Group != "" {
		names := make([]string, 0, len(v.members))
		for m := range v.members {
			names = append(names, m)
		}
		slices.SortFunc(names, func(a, b string) int { return v.members[a].Number - v.members[b].Number })
		now := time.Now()
		for _, m := range names {
			in, member := v.members[m], m
			st := sessionstate.Of(in, false, now, v.o.Glyphs == "ascii")
			out = append(out, palEntry{kind: "member", label: m + " #" + strconv.Itoa(in.Number), hint: st.Word,
				tone: st.Tone, run: func(v *view, _ time.Time) {
					v.closeMenu()
					v.switchFront(member)
				}})
		}
	}
	for _, o := range v.listed() {
		in := o.info
		label := "#" + strconv.Itoa(in.Number)
		if in.Name != "" {
			label += " " + in.Name
		}
		if v.prod(in) {
			label += " " + strings.ToUpper(strings.TrimSpace(in.Meta["env"]))
		}
		out = append(out, palEntry{kind: "session", label: label, hint: o.state.Word, tone: o.state.Tone,
			run: func(v *view, _ time.Time) {
				v.closeMenu()
				v.switchTo(in)
			}})
	}
	return out
}

// refreshHits ranks the entries against the query.
func (v *view) refreshHits() {
	entries := v.palEntries()
	texts := make([]string, len(entries))
	for i, e := range entries {
		texts[i] = e.label
		if e.kind != "" {
			texts[i] += "  " + e.kind
		}
	}
	ranked := fuzzy.Rank(v.pal.query, texts)
	v.pal.hits = v.pal.hits[:0]
	for _, h := range ranked[:min(len(ranked), maxPalHits)] {
		e := entries[h.Index]
		var pos []int
		for _, p := range h.Pos {
			if p < len(e.label) {
				pos = append(pos, p)
			}
		}
		v.pal.hits = append(v.pal.hits, palHit{e: e, pos: pos})
	}
	v.pal.sel = min(max(v.pal.sel, 0), max(len(v.pal.hits)-1, 0))
}

// palKey handles input while the search or the launcher's list shows.
func (v *view) palKey(ev event, now time.Time) {
	switch ev.kind {
	case evPaste:
		v.pal.query = cleanQuery(v.pal.query + ev.paste)
		v.pal.sel = 0
		v.refreshHits()
		v.wakeUp()
		return
	case evMouse:
		m := ev.mouse
		switch {
		case m.release || m.motion:
		case m.button == 64 || m.button == 65:
			v.movePal(map[int]int{64: -1, 65: 1}[m.button])
		case m.button == 0:
			for _, h := range v.menuHits {
				if h.hit > 0 && m.y == h.y && m.x >= h.x0 && m.x < h.x1 {
					v.pal.sel = h.hit - 1
					v.runPal(now)
					return
				}
			}
			if !v.menuLayer.Rect.Contains(compose.Point{X: m.x, Y: m.y}) {
				v.leavePal()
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
	case "Esc":
		if v.pal.query != "" && v.pal.pick == nil {
			v.pal.query, v.pal.sel = "", 0
			v.refreshHits()
		} else {
			v.leavePal()
		}
	case v.detach:
		v.closeMenu()
	case "Enter":
		v.runPal(now)
		return
	case "Up", "Ctrl-P", "Ctrl-K", "S-Tab":
		v.movePal(-1)
	case "Down", "Ctrl-N", "Tab":
		v.movePal(1)
	case "PgUp":
		v.movePal(-v.palRows())
	case "PgDn":
		v.movePal(v.palRows())
	case "Backspace":
		if v.pal.query == "" {
			v.leavePal()
			break
		}
		_, n := utf8.DecodeLastRuneInString(v.pal.query)
		v.pal.query, v.pal.sel = v.pal.query[:len(v.pal.query)-n], 0
		v.refreshHits()
	case "Ctrl-U":
		v.pal.query, v.pal.sel = "", 0
		v.refreshHits()
	case "Space":
		v.pal.query, v.pal.sel = cleanQuery(v.pal.query+" "), 0
		v.refreshHits()
	default:
		if searchStarts(ev.key) {
			v.pal.query, v.pal.sel = cleanQuery(v.pal.query+ev.key), 0
			v.refreshHits()
		}
	}
	v.wakeUp()
}

// leavePal goes from the search back to the card, or closes the launcher's list.
func (v *view) leavePal() {
	if v.pal.pick != nil {
		v.pal = palette{}
	} else {
		v.pal.search, v.pal.query = false, ""
	}
	v.wakeUp()
}

func (v *view) movePal(d int) {
	v.pal.sel = min(max(v.pal.sel+d, 0), max(len(v.pal.hits)-1, 0))
	v.wakeUp()
}

// runPal runs the chosen hit, after closing the menu, so what it opens shows.
func (v *view) runPal(now time.Time) {
	v.refreshHits()
	if v.pal.sel >= len(v.pal.hits) {
		return
	}
	h := v.pal.hits[v.pal.sel]
	if v.pal.pick != nil {
		v.pal = palette{}
		v.wakeUp()
	} else {
		v.pal = palette{}
		v.menu = menuStrip // a menu key's action closes the menu itself, as from the card
	}
	h.e.run(v, now)
	v.wakeUp()
}

// palRows is how many hits the search shows at once.
func (v *view) palRows() int {
	if r := v.menuLayer.Rect; r.Rows > 3 {
		return r.Rows - 3
	}
	return 1
}

// menuRoom returns the rows above the bar the menu may take: the window less the bar's row at the bottom.
func (v *view) menuRoom(now time.Time) int {
	if v.o.BarPosition == BarTop {
		return v.rows
	}
	return v.rows - v.barRows(now)
}

// drawMenu paints what the detach key opened: the card, the search, or the launcher's list, or the strip where the
// card does not fit.
func (v *view) drawMenu(now time.Time) {
	v.menuHits = v.menuHits[:0]
	show := v.menu == menuStrip || v.pal.pick != nil
	v.menuLayer.Hidden = !show
	if !show {
		return
	}
	room := v.menuRoom(now)
	var c *compose.Canvas
	var r compose.Rect
	switch {
	case v.pal.pick != nil:
		w, h := min(v.cols-2, 64), min(room-2, len(v.pal.hits)+3)
		h = max(h, min(room, 5))
		if w >= 24 && h >= 4 {
			r = compose.Rect{X: (v.cols - w) / 2, Y: max((room-h)/2, 0), Cols: w, Rows: h}
			c = v.searchCanvas(r, v.pal.pick.Title)
		}
	default:
		cols, w, h, ok := v.cardLayout(room)
		switch {
		case ok && v.pal.search:
			h = max(h, min(room, 12))
			r = compose.Rect{X: (v.cols - w) / 2, Y: room - h, Cols: w, Rows: h}
			c = v.searchCanvas(r, v.o.DetachKeyName())
		case ok:
			r = compose.Rect{X: (v.cols - w) / 2, Y: room - h, Cols: w, Rows: h}
			c = v.cardCanvas(r, cols)
		case v.pal.search && room >= 4 && v.cols >= 24:
			w, h = min(v.cols, 60), min(room, 10)
			r = compose.Rect{X: (v.cols - w) / 2, Y: room - h, Cols: w, Rows: h}
			c = v.searchCanvas(r, v.o.DetachKeyName())
		}
	}
	if c == nil {
		if v.pal.pick != nil {
			v.menuLayer.Hidden = true
			return
		}
		v.pal.search = false
		v.drawStrip()
		return
	}
	v.menuLayer.Source, v.menuLayer.Rect = c, r
}

// cardColumn is one column of the card: its heading and entries, or several groups stacked.
type cardColumn struct {
	rows []cardRow
	keyW int
	w    int
}

// cardRow is a heading (key empty) or an entry of the card.
type cardRow struct {
	head      string
	key, what string
	menuKey   string
}

// cardLayout lays the menu's keys out in columns, one per group when the window is wide enough, else two with the
// groups stacked; it reports false when the card does not fit into room rows.
func (v *view) cardLayout(room int) ([]cardColumn, int, int, bool) {
	order := []string{grpSession, grpBoxes, grpGroup, grpOthers, grpView}
	byGroup := map[string][]cardRow{}
	for _, it := range v.menuItems() {
		if it.noCard || it.key == "Esc" {
			continue
		}
		key := it.key
		if key == "n" {
			key = "n/N"
		}
		byGroup[it.group] = append(byGroup[it.group], cardRow{key: key, what: it.what, menuKey: it.key})
	}
	var groups [][]cardRow
	for _, g := range order {
		if rows := byGroup[g]; len(rows) > 0 {
			groups = append(groups, append([]cardRow{{head: g}}, rows...))
		}
	}
	column := func(parts ...[]cardRow) cardColumn {
		var c cardColumn
		for i, rows := range parts {
			if i > 0 {
				c.rows = append(c.rows, cardRow{})
			}
			c.rows = append(c.rows, rows...)
		}
		for _, r := range c.rows {
			c.keyW = max(c.keyW, compose.TextWidth(r.key))
		}
		for _, r := range c.rows {
			if r.key != "" {
				c.w = max(c.w, c.keyW+2+compose.TextWidth(r.what))
			} else {
				c.w = max(c.w, compose.TextWidth(r.head))
			}
		}
		return c
	}
	fits := func(cols []cardColumn) (int, int, bool) {
		w, h := 4+3*(len(cols)-1), 0
		for _, c := range cols {
			w += c.w
			h = max(h, len(c.rows))
		}
		w = max(w, compose.TextWidth(v.cardHint())+4)
		h += 3 // the frame and the hint line
		return w, h, w <= v.cols && h <= room
	}
	one := make([]cardColumn, len(groups))
	for i, g := range groups {
		one[i] = column(g)
	}
	if w, h, ok := fits(one); ok {
		return one, w, h, true
	}
	half := (len(groups) + 1) / 2
	two := []cardColumn{column(groups[:half]...), column(groups[half:]...)}
	if w, h, ok := fits(two); ok {
		return two, w, h, true
	}
	return nil, 0, 0, false
}

// cardHint is the card's last line.
func (v *view) cardHint() string { return "Space search · ? all keys · Esc close" }

// cardCanvas paints the which-key card in r.
func (v *view) cardCanvas(r compose.Rect, cols []cardColumn) *compose.Canvas {
	th := v.theme
	c := v.panelCanvas(r.Cols, r.Rows, v.o.DetachKeyName(), "")
	panel := th.Style(compose.TokPanel)
	keySt := th.Add(panel, compose.TokAccent)
	keySt.Bold = true
	head := th.Add(panel, compose.TokMuted)
	head.Bold = true
	x := 2
	for _, col := range cols {
		for i, row := range col.rows {
			y := 1 + i
			if y >= r.Rows-2 {
				break
			}
			if row.key == "" {
				c.TextFit(x, y, col.w, row.head, head)
				continue
			}
			end := c.TextFit(x, y, col.keyW, row.key, keySt)
			c.TextFit(x+col.keyW+2, y, col.w-col.keyW-2, row.what, panel)
			v.menuHits = append(v.menuHits, menuHit{x0: r.X + x, x1: r.X + max(end, x+col.w), y: r.Y + y, key: row.menuKey})
		}
		x += col.w + 3
	}
	v.hintLine(c, r, v.cardHint())
	return c
}

// hintLine paints a line of "key what · key what" on the panel's last inner row, keys in the accent.
func (v *view) hintLine(c *compose.Canvas, r compose.Rect, hint string) {
	th := v.theme
	panel := th.Style(compose.TokPanel)
	keySt := th.Add(panel, compose.TokAccent)
	muted := th.Add(panel, compose.TokMuted)
	x, y := 2, r.Rows-2
	for i, part := range strings.Split(hint, " · ") {
		if i > 0 {
			x = c.TextFit(x, y, r.Cols-2-x, " · ", muted)
		}
		key, what, _ := strings.Cut(part, " ")
		x = c.TextFit(x, y, r.Cols-2-x, key, keySt)
		x = c.TextFit(x, y, r.Cols-2-x, " "+what, muted)
	}
}

// searchCanvas paints the search in r: the query on the first row, then the hits, the chosen one tinted.
func (v *view) searchCanvas(r compose.Rect, title string) *compose.Canvas {
	th := v.theme
	c := v.panelCanvas(r.Cols, r.Rows, title, "")
	panel := th.Style(compose.TokPanel)
	accent := th.Add(panel, compose.TokAccent)
	muted := th.Add(panel, compose.TokMuted)
	inner := r.Cols - 4
	x := c.TextFit(2, 1, inner, th.Icon("prompt")+" ", accent)
	x = c.TextFit(x, 1, 2+inner-x, v.pal.query, panel)
	caret := panel
	caret.Inverse = true
	c.TextFit(x, 1, 2+inner-x, " ", caret)
	count := strconv.Itoa(len(v.pal.hits))
	if len(v.pal.hits) == maxPalHits {
		count += "+"
	}
	if cw := compose.TextWidth(count); x+2+cw <= 2+inner {
		c.Text(2+inner-cw, 1, count, muted)
	}
	rows := r.Rows - 3
	if len(v.pal.hits) == 0 {
		msg := "nothing matches"
		if v.pal.query == "" {
			msg = "nothing to choose"
		}
		if rows > 0 {
			c.TextFit(2, 2, inner, msg, muted)
		}
		return c
	}
	v.pal.top = min(max(v.pal.top, v.pal.sel-rows+1), v.pal.sel)
	v.pal.top = max(min(v.pal.top, len(v.pal.hits)-rows), 0)
	for i := v.pal.top; i < len(v.pal.hits) && i-v.pal.top < rows; i++ {
		v.drawHit(c, r, 2+i-v.pal.top, i)
	}
	return c
}

// drawHit paints hit i on row y of the search.
func (v *view) drawHit(c *compose.Canvas, r compose.Rect, y, i int) {
	th := v.theme
	h := v.pal.hits[i]
	st := th.Style(compose.TokPanel)
	if i == v.pal.sel {
		st = th.Add(st, compose.TokSelection)
		c.Fill(compose.Rect{X: 1, Y: y, Cols: r.Cols - 2, Rows: 1}, " ", st)
		c.Text(1, y, th.Icon("edge"), th.Add(st, compose.TokAccent))
	}
	muted := th.Add(st, compose.TokMuted)
	right := r.Cols - 2
	if h.e.key != "" {
		kw := compose.TextWidth(h.e.key)
		if right-kw-1 > 12 {
			keySt := th.Add(st, compose.TokAccent)
			keySt.Bold = true
			c.Text(right-kw-1, y, h.e.key, keySt)
			right -= kw + 2
		}
	}
	side := h.e.hint
	sideSt := muted
	switch h.e.tone {
	case sessionstate.ToneError:
		sideSt = th.Add(st, compose.TokError)
	case sessionstate.ToneAttention:
		sideSt = th.Add(st, compose.TokAttention)
	}
	if side == "" {
		side = strings.ToLower(h.e.kind)
	}
	if sw := compose.TextWidth(side); side != "" && right-sw-1 > 14 {
		c.Text(right-sw-1, y, side, sideSt)
		right -= sw + 2
	}
	// The label, its matched characters in the accent.
	hl := th.Add(st, compose.TokAccent)
	hl.Bold, hl.Underline = true, api.UnderlineSingle
	x := 3
	for bi, ch := range h.e.label {
		if x >= right {
			break
		}
		s := st
		if slices.Contains(h.pos, bi) {
			s = hl
		}
		x = c.TextFit(x, y, right-x, string(ch), s)
	}
	v.menuHits = append(v.menuHits, menuHit{x0: r.X + 1, x1: r.X + r.Cols - 1, y: r.Y + y, hit: i + 1})
}
