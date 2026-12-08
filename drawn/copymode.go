package drawn

import (
	"context"
	"encoding/base64"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
)

// Copy mode ('/' in the menu) shows the history and screen of the session in front as they were when it opened, in
// place of the live picture, and searches them: typing builds a query, every match is highlighted, n and N step
// through them, and y copies the current match's line (or the rows shown) with OSC 52. The session runs on, and no
// key reaches it until copy mode ends with Esc, which shows the live picture again at once.
//
// The history is read once, bounded by copyMaxBytes, and kept as the grid's lines; only the rows on the screen are
// turned into cells, so a long history costs its text, not a canvas. Searching scans the rows' text on each keystroke,
// stopping at copyMaxMatches.

const (
	// copyMaxBytes bounds the history copy mode reads.
	copyMaxBytes = 4 << 20
	// copyMaxMatches bounds the matches one search marks.
	copyMaxMatches = 10000
	// copyWheel is how many rows a wheel turn scrolls.
	copyWheel = 3
)

// copyMode is copy mode's state; on is false while it is closed.
type copyMode struct {
	on      bool
	id      api.ID // the session it shows
	loaded  bool
	err     string
	grid    *api.Grid      // the styles and colors of the snapshot
	lines   []api.GridLine // every row, oldest first, Row as read
	lower   []string       // each row's text, lower-cased
	cols    int            // the session's width when it was read
	top     int            // the first row shown
	height  int            // the rows shown, from the last frame
	query   string         // the search
	editing bool           // keys build the query
	matches []copyMatch    // top to bottom
	cur     int            // the current match
	capped  bool           // the search stopped at copyMaxMatches
	msg     string         // what the prompt says until the next key, such as after y
	layer   *compose.Layer // the snapshot, over the session's picture
	prompt  *compose.Layer // the prompt row
	follow  bool           // scroll to the current match at the next frame
}

// copyMatch is a match: its row and its runes in the row's text.
type copyMatch struct{ row, r0, r1 int }

// openCopy enters copy mode for the session in front and reads its history in the background.
func (v *view) openCopy() {
	p := v.frontPane()
	if p == nil {
		return
	}
	c := &v.copy
	*c = copyMode{on: true, id: p.id, editing: true, layer: c.layer, prompt: c.prompt}
	c.addLayers(v.comp)
	sess, id := p.sess, p.id
	go func() {
		ctx, cancel := context.WithTimeout(v.ctx, inputTimeout)
		defer cancel()
		scr, err := sess.Screen(ctx, api.ViewSpec{Format: api.FormatGrid, Scrollback: true, MaxBytes: copyMaxBytes})
		select {
		case v.later <- func(v *view) { v.copyLoaded(id, &scr, err) }:
		case <-v.ctx.Done():
		}
	}()
	v.wakeUp()
}

// copyLoaded takes the history copy mode read.
func (v *view) copyLoaded(id api.ID, scr *api.Screen, err error) {
	c := &v.copy
	if !c.on || c.id != id || c.loaded {
		return
	}
	c.loaded = true
	if err != nil || scr.Grid == nil {
		if err == nil {
			err = api.Errorf(api.CodeInternal, "the server sent no grid")
		}
		c.err = "no history: " + errText(err)
		v.wakeUp()
		return
	}
	c.setSnapshot(scr)
	// The bottom shows first; searchCopy picks the current match from what shows, for a query typed while reading.
	c.top = max(len(c.lines)-c.height, 0)
	v.searchCopy()
	v.wakeUp()
}

// setSnapshot keeps the grid's rows densely, oldest first.
func (c *copyMode) setSnapshot(scr *api.Screen) {
	g := scr.Grid
	minRow := int64(1)
	for _, l := range g.Lines {
		minRow = min(minRow, l.Row)
	}
	n := int(int64(scr.Rows)-minRow) + 1
	c.lines = make([]api.GridLine, max(n, 0))
	for _, l := range g.Lines {
		if i := int(l.Row - minRow); i >= 0 && i < n {
			c.lines[i] = l
		}
	}
	c.lower = make([]string, len(c.lines))
	for i, l := range c.lines {
		c.lower[i] = strings.ToLower(rowText(l))
	}
	c.grid = &api.Grid{Styles: g.Styles, Colors: g.Colors, Reverse: g.Reverse}
	c.cols = scr.Cols
}

// rowText is a row's text, one rune for each blank cell before a run.
func rowText(l api.GridLine) string {
	var b strings.Builder
	x := 1
	for _, r := range l.Runs {
		for ; x < r.Col; x++ {
			b.WriteByte(' ')
		}
		b.WriteString(r.Text)
		if r.Cells > 0 {
			x += r.Cells
		} else {
			x += utf8.RuneCountInString(r.Text)
		}
	}
	return b.String()
}

// runeCells returns, for each rune of rowText(l), the cell it shows in (from 0).
func runeCells(l api.GridLine) []int {
	var out []int
	x := 1
	for _, r := range l.Runs {
		for ; x < r.Col; x++ {
			out = append(out, x-1)
		}
		if r.Cells > 0 {
			for range r.Text {
				out = append(out, x-1)
			}
			x += r.Cells
			continue
		}
		for range r.Text {
			out = append(out, x-1)
			x++
		}
	}
	return out
}

// searchCopy finds the query in every row, and makes the match nearest above the bottom of what shows the current one.
func (v *view) searchCopy() {
	c := &v.copy
	c.matches, c.capped, c.cur = c.matches[:0], false, 0
	q := strings.ToLower(c.query)
	if q == "" || !c.loaded {
		return
	}
	qn := utf8.RuneCountInString(q)
	for row, text := range c.lower {
		for off := 0; ; {
			i := strings.Index(text[off:], q)
			if i < 0 {
				break
			}
			if len(c.matches) == copyMaxMatches {
				c.capped = true
				break
			}
			r0 := utf8.RuneCountInString(text[:off+i])
			c.matches = append(c.matches, copyMatch{row: row, r0: r0, r1: r0 + qn})
			off += i + len(q)
		}
		if c.capped {
			break
		}
	}
	bottom := c.top + max(c.height, 1) - 1
	c.cur = len(c.matches) - 1
	for i := len(c.matches) - 1; i > 0 && c.matches[i].row > bottom; i-- {
		c.cur = i - 1
	}
	c.follow = len(c.matches) > 0
}

// copyKey handles input while copy mode is on; nothing reaches the session.
func (v *view) copyKey(ev event) {
	c := &v.copy
	defer v.wakeUp()
	switch ev.kind {
	case evMouse:
		if m := ev.mouse; m.wheel() && !m.release {
			switch m.button {
			case 64:
				v.scrollCopy(-copyWheel)
			case 65:
				v.scrollCopy(copyWheel)
			}
		}
		return
	case evPaste:
		if c.editing {
			c.query = cleanQuery(c.query + ev.paste)
			v.searchCopy()
		}
		return
	case evKey:
	default:
		return
	}
	if ev.release {
		return
	}
	c.msg = ""
	page := max(c.height-1, 1)
	switch ev.key {
	case "Up":
		v.scrollCopy(-1)
		return
	case "Down":
		v.scrollCopy(1)
		return
	case "PgUp", "Ctrl-B":
		v.scrollCopy(-page)
		return
	case "PgDn", "Ctrl-F":
		v.scrollCopy(page)
		return
	case "Home":
		v.scrollCopy(-len(c.lines))
		return
	case "End":
		v.scrollCopy(len(c.lines))
		return
	case v.detach:
		v.closeCopy()
		return
	case "Esc":
		if c.editing && c.query != "" {
			c.query = ""
			v.searchCopy()
			return
		}
		v.closeCopy()
		return
	}
	if c.editing {
		switch ev.key {
		case "Enter":
			c.editing = false
		case "Backspace":
			if c.query != "" {
				_, n := utf8.DecodeLastRuneInString(c.query)
				c.query = c.query[:len(c.query)-n]
				v.searchCopy()
			}
		case "Ctrl-U":
			c.query = ""
			v.searchCopy()
		case "Space":
			c.query += " "
			v.searchCopy()
		default:
			if r, n := utf8.DecodeRuneInString(ev.key); n == len(ev.key) && n > 0 && unicode.IsPrint(r) {
				c.query += ev.key
				v.searchCopy()
			}
		}
		return
	}
	switch ev.key {
	case "/":
		c.editing = true
	case "n":
		v.stepCopy(-1)
	case "N":
		v.stepCopy(1)
	case "k":
		v.scrollCopy(-1)
	case "j":
		v.scrollCopy(1)
	case "g":
		v.scrollCopy(-len(c.lines))
	case "G":
		v.scrollCopy(len(c.lines))
	case "y":
		v.yankCopy()
	case "q":
		v.closeCopy()
	}
}

// scrollCopy moves what shows by d rows.
func (v *view) scrollCopy(d int) {
	c := &v.copy
	c.top = min(max(c.top+d, 0), max(len(c.lines)-c.height, 0))
}

// stepCopy makes the match d away the current one, n (older, up) or N (newer, down), and shows it.
func (v *view) stepCopy(d int) {
	c := &v.copy
	if len(c.matches) == 0 {
		c.msg = "no match"
		return
	}
	next := c.cur + d
	switch {
	case next < 0:
		next, c.msg = len(c.matches)-1, "from the bottom"
	case next >= len(c.matches):
		next, c.msg = 0, "from the top"
	}
	c.cur, c.follow = next, true
}

// yankCopy copies the current match's row, or the rows shown when there is none, with OSC 52.
func (v *view) yankCopy() {
	c := &v.copy
	if v.o.Withhold&PassClipboard != 0 {
		c.msg = "copying to the clipboard is withheld here"
		return
	}
	if !c.loaded || len(c.lines) == 0 {
		return
	}
	var text string
	if c.cur < len(c.matches) {
		text = strings.TrimRight(rowText(c.lines[c.matches[c.cur].row]), " ") + "\n"
		c.msg = "copied the line"
	} else {
		var b strings.Builder
		for i := c.top; i < min(c.top+c.height, len(c.lines)); i++ {
			b.WriteString(strings.TrimRight(rowText(c.lines[i]), " "))
			b.WriteByte('\n')
		}
		text = b.String()
		c.msg = "copied the rows shown"
	}
	v.pending = append(v.pending, "\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(text))+"\x1b\\"...)
}

// closeCopy leaves copy mode; the live picture shows at the next frame.
func (v *view) closeCopy() {
	c := &v.copy
	*c = copyMode{layer: c.layer, prompt: c.prompt}
	c.hide()
	v.wakeUp()
}

// addLayers puts copy mode's layers into the compositor the first time.
func (c *copyMode) addLayers(comp *compose.Compositor) {
	if c.layer != nil {
		return
	}
	c.layer = &compose.Layer{Z: zPane + 1}
	c.prompt = &compose.Layer{Z: zLine, Own: true}
	comp.Add(c.layer)
	comp.Add(c.prompt)
}

// hide takes copy mode's layers off the picture.
func (c *copyMode) hide() {
	if c.layer != nil {
		c.layer.Hidden, c.prompt.Hidden = true, true
	}
}

// drawCopy paints copy mode over the session in front: the rows it shows with the matches highlighted, and the prompt
// on its last row. It ends copy mode when the session in front changed or a box takes the keys.
func (v *view) drawCopy() {
	c := &v.copy
	if !c.on {
		c.hide()
		return
	}
	p := v.frontPane()
	if p == nil || p.id != c.id || v.boxes.open != nil {
		v.closeCopy()
		return
	}
	r := p.layer.Rect
	if r.Empty() {
		r = v.area
	}
	v.drawCopyIn(r)
}

// drawCopyIn paints copy mode in r, the rectangle of the session's picture.
func (v *view) drawCopyIn(r compose.Rect) {
	c := &v.copy
	if r.Rows < 2 {
		c.hide()
		return
	}
	c.height = r.Rows - 1
	if c.follow && c.cur < len(c.matches) {
		row := c.matches[c.cur].row
		if row < c.top || row >= c.top+c.height {
			c.top = row - c.height/2
		}
		c.follow = false
	}
	c.top = min(max(c.top, 0), max(len(c.lines)-c.height, 0))
	if c.loaded && c.err == "" {
		c.layer.Source = v.copyWindow()
		c.layer.Rect, c.layer.Hidden = compose.Rect{X: r.X, Y: r.Y, Cols: r.Cols, Rows: c.height}, false
	} else {
		c.layer.Hidden = true
	}
	pc := compose.NewCanvas(r.Cols, 1)
	v.copyPrompt(pc)
	c.prompt.Source, c.prompt.Rect, c.prompt.Hidden = pc, compose.Rect{X: r.X, Y: r.Y + r.Rows - 1, Cols: r.Cols, Rows: 1}, false
}

// copyWindow turns the rows shown into cells, the matches among them highlighted.
func (v *view) copyWindow() *compose.Canvas {
	c := &v.copy
	end := min(c.top+c.height, len(c.lines))
	sub := *c.grid
	sub.Lines = make([]api.GridLine, 0, end-c.top)
	for i := c.top; i < end; i++ {
		l := c.lines[i]
		l.Row = int64(i - c.top + 1)
		sub.Lines = append(sub.Lines, l)
	}
	w := compose.FromGrid(&sub, c.cols, c.height)
	th := v.theme
	cells := map[int][]int{}
	for i, m := range c.matches {
		if m.row < c.top || m.row >= end {
			continue
		}
		xs, ok := cells[m.row]
		if !ok {
			xs = runeCells(c.lines[m.row])
			cells[m.row] = xs
		}
		y := m.row - c.top
		last := -1
		for ri := m.r0; ri < m.r1 && ri < len(xs); ri++ {
			x := xs[ri]
			if x == last {
				continue
			}
			last = x
			cell := w.At(x, y)
			if cell.Width == compose.Tail {
				continue
			}
			if i == c.cur {
				cell.Style = th.Style(compose.TokPillWarn)
				cell.Style.Bold = true
			} else {
				cell.Style = th.Add(cell.Style, compose.TokSelection)
			}
			w.Set(x, y, cell)
		}
	}
	return w
}

// copyPrompt paints the prompt: the mode, the query, where the current match is, and the keys, which go first as
// the row narrows.
func (v *view) copyPrompt(pc *compose.Canvas) {
	c := &v.copy
	th := v.theme
	bar := th.Style(compose.TokBar)
	cols, _ := pc.Size()
	pc.Fill(compose.Rect{Cols: cols, Rows: 1}, " ", bar)
	x := pc.Text(1, 0, " COPY ", th.Style(compose.TokKey))
	x = pc.Text(x+1, 0, "/", th.Add(bar, compose.TokAccent))
	x = pc.Text(x, 0, c.query, bar)
	if c.editing {
		caret := bar
		caret.Inverse = true
		x = pc.Text(x, 0, " ", caret)
	}
	var status string
	switch {
	case c.err != "":
		status = c.err
	case !c.loaded:
		status = "reading the history…"
	case c.msg != "":
		status = c.msg
	case c.query == "":
	case len(c.matches) == 0:
		status = "no match"
	default:
		of := strconv.Itoa(len(c.matches))
		if c.capped {
			of += "+"
		}
		status = strconv.Itoa(c.cur+1) + " of " + of
	}
	if status != "" {
		x = pc.Text(x+2, 0, status, th.Add(bar, compose.TokAttention))
	}
	hint := "Enter keep · Esc leave"
	if !c.editing {
		hint = "n/N older/newer · y copy · / search · Esc leave"
	}
	if hw := compose.TextWidth(hint); x+2+hw < cols {
		pc.Text(cols-hw-1, 0, hint, th.Add(bar, compose.TokMuted))
	}
}
