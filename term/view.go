package term

import (
	"bytes"
	"strings"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// span is a run of rows rendered together, in screen coordinates (history and visible rows, top to bottom), with
// the API row number of its first row.
type span struct {
	y0, y1 int   // first and last screen row
	row    int64 // API row of y0: 1 for the top visible row, 0 and below for history
}

// Screen renders a view of the terminal. Everything in the result reflects one moment: the text, size, cursor,
// alternate screen, hidden input, and seq.
func (t *Terminal) Screen(v api.ViewSpec) (api.Screen, error) {
	if err := t.usable(); err != nil {
		return api.Screen{}, err
	}
	if err := v.Validate(t.opts.Limits); err != nil {
		return api.Screen{}, err
	}
	if v.Format == "" {
		v.Format = api.FormatPlain
	}
	maxBytes := t.opts.Limits.MaxScreenBytes
	if v.MaxBytes > 0 && v.MaxBytes < maxBytes {
		maxBytes = v.MaxBytes
	}
	cols, rows := t.Size()
	s := api.Screen{
		Format: v.Format, Cols: cols, Rows: rows, Cursor: t.cursor(), AltScreen: t.AltScreen(), Seq: t.seq,
		HiddenInput: clonePtr(t.hidden),
	}
	var spans []span
	perLine := false
	rect := false
	switch {
	case v.Region != nil:
		r := *v.Region
		if r.Row > rows || r.Col > cols {
			return s, nil
		}
		base := t.screenBase()
		spans = []span{{y0: base + r.Row - 1, y1: base + min(rows, r.Row+r.Rows-1) - 1, row: int64(r.Row)}}
		rect = true
	case v.Since != 0 || !v.AfterInput.IsZero():
		since := v.Since
		if !v.AfterInput.IsZero() {
			n := v.AfterInput.Seq
			if v.AfterInput.Latest {
				n = t.input.seq
			}
			since, _ = t.seqAtInput(n)
		}
		var err error
		if spans, err = t.changedSpans(since, v.Unwrap); err != nil {
			return s, err
		}
		perLine = true
		s.HistoryDropped = t.sinceIncomplete(since)
	default:
		var err error
		if spans, err = t.wholeSpan(v.Scrollback, v.Tail, v.Unwrap); err != nil {
			return s, err
		}
		s.HistoryDropped = v.Scrollback && !t.AltScreen() && t.tr.truncated
	}
	if v.Format == api.FormatGrid {
		g, cut, err := t.grid(spans, v, rect, maxBytes)
		if err != nil {
			return s, err
		}
		s.Grid, s.Cut = g, cut
		if perLine {
			for _, l := range g.Lines {
				s.LineRows = append(s.LineRows, l.Row)
			}
		}
		return s, nil
	}
	if perLine {
		text, lineRows, cut, err := t.renderLines(spans, v, maxBytes)
		if err != nil {
			return s, err
		}
		s.Text, s.LineRows, s.Cut = text, lineRows, cut
		return s, nil
	}
	if len(spans) == 0 {
		return s, nil
	}
	sp := spans[0]
	for {
		out, err := t.formatSpan(sp, v, rect)
		if err != nil {
			return s, err
		}
		if int64(len(out)) <= maxBytes || sp.y0 >= sp.y1 {
			if int64(len(out)) > maxBytes {
				out = cutTextEnd(out, maxBytes)
				s.Cut = true
			}
			s.Text = string(out)
			s.LineRows, err = t.wholeLineRows(sp, v.Unwrap && !rect, s.Text)
			return s, err
		}
		// Keep the end: drop rows from the start in proportion to the excess, then check again.
		n := sp.y1 - sp.y0 + 1
		drop := max(1, int(float64(n)*(1-float64(maxBytes)/float64(len(out))))+1)
		if drop >= n {
			drop = n - 1
		}
		sp.y0 += drop
		sp.row += int64(drop)
		s.Cut = true
	}
}

// wholeLineRows returns the row of each line of a view's text whose rows are sp. The text alone does not say it: the
// formatter leaves out the blank rows at the end, so after a clear the top visible row is not the last lines, and
// tail, region, and max_bytes start the text at some row. VT and HTML text separate rows with "\n" too.
func (t *Terminal) wholeLineRows(sp span, unwrap bool, text string) ([]int64, error) {
	if text == "" {
		return nil, nil
	}
	lines := strings.Count(strings.TrimSuffix(text, "\n"), "\n") + 1
	base := t.screenBase()
	rows := make([]int64, 0, lines)
	for y := sp.y0; y <= sp.y1 && len(rows) < lines; y++ {
		rows = append(rows, sp.row+int64(y-sp.y0))
		for unwrap && y < sp.y1 {
			wrapped, err := t.wrappedAt(y, base)
			if err != nil {
				return nil, err
			}
			if !wrapped {
				break
			}
			y++
		}
	}
	return rows, nil
}

// sinceIncomplete reports whether rows that changed after since may be missing from a since view: the history lost
// them (to its limit or an erase), or they lie beyond the history rows whose seqs are kept.
func (t *Terminal) sinceIncomplete(since uint64) bool {
	tr := &t.tr
	if tr.screen != vt.ScreenPrimary {
		return false
	}
	if tr.lostSeq > since {
		return true
	}
	if tr.top-int64(tr.sb) < tr.histFirst {
		bound := t.seq
		if len(tr.hist) > 0 {
			bound = tr.hist[0].enterSeq
		}
		return bound > since
	}
	return false
}

// screenBase returns the screen row of the top visible row.
func (t *Terminal) screenBase() int {
	if t.tr.screen == vt.ScreenAlternate {
		return 0
	}
	return t.tr.sb
}

// wholeSpan returns the rows of a whole view: the screen, with scrollback its history too, and with tail only the
// rows of the last N lines that contain text.
func (t *Terminal) wholeSpan(scrollback bool, tail int, unwrap bool) ([]span, error) {
	base := t.screenBase()
	first := base
	if scrollback {
		first = 0
	}
	last := base + len(t.tr.rows) - 1
	if tail <= 0 {
		return []span{{y0: first, y1: last, row: int64(first - base + 1)}}, nil
	}
	// Walk up from the last row with text, counting lines.
	end := -1
	for i := len(t.tr.rows) - 1; i >= 0; i-- {
		if strings.TrimSpace(t.tr.rows[i].text) != "" {
			end = base + i
			break
		}
	}
	if end < 0 && scrollback && base > 0 {
		texts, err := t.historyText(0, base)
		if err != nil {
			return nil, err
		}
		for i := len(texts) - 1; i >= 0; i-- {
			if strings.TrimSpace(texts[i]) != "" {
				end = i
				break
			}
		}
	}
	if end < 0 {
		return nil, nil
	}
	start := end
	lines := 1
	for start > first {
		prevWrapped, err := t.wrappedAt(start-1, base)
		if err != nil {
			return nil, err
		}
		if !(unwrap && prevWrapped) {
			if lines == tail {
				break
			}
			lines++
		}
		start--
	}
	return []span{{y0: start, y1: end, row: int64(start - base + 1)}}, nil
}

// wrappedAt reports whether screen row y is soft-wrapped into the next.
func (t *Terminal) wrappedAt(y, base int) (bool, error) {
	if y >= base {
		if i := y - base; i < len(t.tr.rows) {
			return t.tr.rows[i].wrapped, nil
		}
		return false, nil
	}
	return t.historyWrapped(t.tr.top-int64(base-y), y)
}

// historyWrapped reports whether primary history row abs, screen row y, is soft-wrapped into the next. It asks the
// engine once per tracked row and keeps the answer, but keeps none while output is parsed and not settled
// (synchronized output holds it): y may then name another row, or the alternate screen's.
func (t *Terminal) historyWrapped(abs int64, y int) (bool, error) {
	tr := &t.tr
	i := abs - tr.histFirst
	tracked := i >= 0 && i < int64(len(tr.hist))
	if tracked && tr.hist[i].wrap != wrapUnknown {
		return tr.hist[i].wrap == wrapYes, nil
	}
	r, err := t.vt.RowAt(vt.Point{Space: vt.SpaceScreen, Y: uint32(y)})
	if err != nil {
		return false, err
	}
	if tracked && !t.unsettle {
		tr.hist[i].wrap = wrapOf(r.Wrapped)
	}
	return r.Wrapped, nil
}

// changedSpans returns one span per line (a row, or with unwrap a logical line) that changed after since, among
// the visible rows and the history rows whose seqs are kept.
func (t *Terminal) changedSpans(since uint64, unwrap bool) ([]span, error) {
	base := t.screenBase()
	type rowInfo struct {
		y       int
		seq     uint64
		wrapped bool
	}
	var rows []rowInfo
	if t.tr.screen == vt.ScreenPrimary {
		for abs := max(t.tr.histFirst, t.tr.top-int64(t.tr.sb)); abs < t.tr.top; abs++ {
			h, _ := t.tr.histRowAt(abs)
			y := base - int(t.tr.top-abs)
			wrapped := false
			if unwrap {
				wrapped, _ = t.historyWrapped(abs, y)
			}
			rows = append(rows, rowInfo{y: y, seq: h.changeSeq, wrapped: wrapped})
		}
	}
	for i, r := range t.tr.rows {
		rows = append(rows, rowInfo{y: base + i, seq: r.changeSeq, wrapped: r.wrapped})
	}
	var spans []span
	for i := 0; i < len(rows); {
		j := i
		if unwrap {
			for j < len(rows)-1 && rows[j].wrapped {
				j++
			}
		}
		changed := false
		for k := i; k <= j; k++ {
			changed = changed || rows[k].seq > since
		}
		if changed {
			spans = append(spans, span{y0: rows[i].y, y1: rows[j].y, row: int64(rows[i].y - base + 1)})
		}
		i = j + 1
	}
	return spans, nil
}

// formatSpan renders rows in a text format.
func (t *Terminal) formatSpan(sp span, v api.ViewSpec, rect bool) ([]byte, error) {
	cols, _ := t.vt.Size()
	opts := vt.FormatOptions{Format: vtFormat(v.Format), Unwrap: v.Unwrap && !rect}
	sel := vt.Selection{Start: vt.Point{Space: vt.SpaceScreen, Y: uint32(sp.y0)}, End: vt.Point{Space: vt.SpaceScreen, X: cols - 1, Y: uint32(sp.y1)}}
	if rect {
		r := v.Region
		sel.Start.X = uint16(r.Col - 1)
		sel.End.X = uint16(min(int(cols), r.Col+r.Cols-1) - 1)
		sel.Rectangle = true
	}
	opts.Selection = &sel
	return t.vt.Format(opts)
}

func vtFormat(f api.Format) vt.Format {
	switch f {
	case api.FormatVT:
		return vt.FormatVT
	case api.FormatHTML:
		return vt.FormatHTML
	}
	return vt.FormatPlain
}

// renderLines renders each span as one line, keeping the newest lines that fit maxBytes.
func (t *Terminal) renderLines(spans []span, v api.ViewSpec, maxBytes int64) (string, []int64, bool, error) {
	texts := make([][]byte, len(spans))
	for i, sp := range spans {
		out, err := t.formatSpan(sp, v, false)
		if err != nil {
			return "", nil, false, err
		}
		texts[i] = bytes.TrimRight(out, "\n")
	}
	first, size := len(texts), int64(0)
	for first > 0 {
		n := int64(len(texts[first-1]))
		if first < len(texts) {
			n++
		}
		if size+n > maxBytes {
			break
		}
		size += n
		first--
	}
	var b strings.Builder
	var rows []int64
	for i := first; i < len(texts); i++ {
		if i > first {
			b.WriteByte('\n')
		}
		b.Write(texts[i])
		rows = append(rows, spans[i].row)
	}
	return b.String(), rows, first > 0, nil
}

// cutTextEnd keeps the end of text that fits n bytes, starting at a line start when one is close.
func cutTextEnd(text []byte, n int64) []byte {
	if int64(len(text)) <= n {
		return text
	}
	out := text[int64(len(text))-n:]
	if i := bytes.IndexByte(out, '\n'); i >= 0 {
		return out[i+1:]
	}
	for len(out) > 0 && out[0]&0xc0 == 0x80 {
		out = out[1:]
	}
	return out
}

// Redraw returns VT output that recreates the terminal on a blank terminal of the same size: up to history rows
// of the scrollback, the screen, the cursor, modes, colors, and other state. Attach streams send it in reset frames.
func (t *Terminal) Redraw(history int) ([]byte, error) {
	if err := t.usable(); err != nil {
		return nil, err
	}
	cols, _ := t.vt.Size()
	base := t.screenBase()
	first := max(0, base-max(history, 0))
	last := base + len(t.tr.rows) - 1
	sel := vt.Selection{Start: vt.Point{Space: vt.SpaceScreen, Y: uint32(first)}, End: vt.Point{Space: vt.SpaceScreen, X: cols - 1, Y: uint32(last)}}
	return t.vt.Format(vt.FormatOptions{Format: vt.FormatVT, KeepTrailingSpace: true, Extras: vt.ExtrasAll, Selection: &sel})
}
