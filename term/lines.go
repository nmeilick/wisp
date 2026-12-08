package term

import (
	"math"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// Logical lines: rows joined across soft wraps. Conditions, alerts, and since views work on them.

// maxScanRows bounds the history rows one scan reads; rows past it go unchecked and count as lost.
const maxScanRows = 10000

// line is one logical line.
type line struct {
	top       int64 // absolute number of its first row
	rows      int
	text      string
	tail      int    // spaces the program wrote after text, such as a prompt's (see rowPlain); 0 in the history
	textSeq   uint64 // newest text change among its rows
	changeSeq uint64 // newest visible change among its rows
	unknown   bool   // some row's seqs are not known
	history   bool
}

// holds reports whether the line covers absolute row abs.
func (l line) holds(abs int64) bool { return abs >= l.top && abs < l.top+int64(l.rows) }

// screenTop returns the absolute number of the active screen's top row. The alternate screen has no history, and
// its rows count from 0.
func (t *Terminal) screenTop() int64 {
	if t.tr.screen == vt.ScreenAlternate {
		return 0
	}
	return t.tr.top
}

// screenLines returns the visible screen as logical lines.
func (t *Terminal) screenLines() []line {
	top := t.screenTop()
	var out []line
	var cur *line
	for i, r := range t.tr.rows {
		if cur == nil {
			out = append(out, line{top: top + int64(i)})
			cur = &out[len(out)-1]
		}
		cur.rows++
		cur.text += r.text
		cur.textSeq = max(cur.textSeq, r.textSeq)
		cur.changeSeq = max(cur.changeSeq, r.changeSeq)
		if !r.wrapped {
			cur.tail = r.tail
			cur = nil
		}
	}
	return out
}

// historyLines returns the primary history rows numbered from from on as logical lines, and how many of the rows
// asked for are gone from the history or past the scan limit.
func (t *Terminal) historyLines(from int64) ([]line, uint64, error) {
	tr := &t.tr
	if tr.screen != vt.ScreenPrimary || from >= tr.top {
		return nil, 0, nil
	}
	oldest := tr.top - int64(tr.sb)
	var lost uint64
	if from < oldest {
		lost = uint64(oldest - from)
		from = oldest
	}
	if n := tr.top - from; n > maxScanRows {
		lost += uint64(n - maxScanRows)
		from = tr.top - maxScanRows
	}
	n := int(tr.top - from)
	if n <= 0 {
		return nil, lost, nil
	}
	y := tr.sb - n
	texts, err := t.historyText(y, n)
	if err != nil {
		return nil, lost, err
	}
	var out []line
	var cur *line
	for i := range n {
		abs := from + int64(i)
		h, known := tr.histRowAt(abs)
		wrapped, _ := t.historyWrapped(abs, y+i)
		if cur == nil {
			out = append(out, line{top: abs, history: true})
			cur = &out[len(out)-1]
		}
		cur.rows++
		txt := texts[i]
		if wrapped {
			txt = padRight(txt, int(t.opts.Cols))
		}
		cur.text += txt
		cur.textSeq = max(cur.textSeq, h.textSeq)
		cur.changeSeq = max(cur.changeSeq, h.changeSeq)
		if !known {
			cur.unknown = true
		}
		if !wrapped {
			cur = nil
		}
	}
	return out, lost, nil
}

func padRight(s string, n int) string {
	w := 0
	for range s {
		w++
	}
	if w >= n {
		return s
	}
	return s + strings.Repeat(" ", n-w)
}

// lastLine returns the last non-blank line of the screen.
func (t *Terminal) lastLine() string {
	rows := t.tr.rows
	for i := len(rows) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(rows[i].text); s != "" {
			return cleanText(s, 256)
		}
	}
	return ""
}

// inputState follows inputs: their numbers, the seq at each, and the screen at the latest.
type inputState struct {
	seq  uint64
	seqs []inputMark // the newest inputs, oldest first
	snap inputSnap
	// by and assistant say who sent the latest input; the command records it starts carry them.
	by        string
	assistant bool
}

type inputMark struct{ input, seq uint64 }

// maxInputMarks is how many inputs remember the seq they happened at.
const maxInputMarks = 64

// inputSnap is the screen's text at the latest input, so waits can tell text that was there from text that is new.
type inputSnap struct {
	input     uint64
	screen    vt.Screen
	lines     []line
	cursorRow int64
	at        time.Time
}

// Input records an input about to be written to the program and returns its input_seq. Text that conditions with
// after_input see as new is text the screen did not show at this moment. by names who sends it and assistant says
// whether it is an assistant's; command records started by the input carry both (api.Command.By and Assistant).
func (t *Terminal) Input(by string, assistant bool) uint64 {
	t.stateCall(func() {
		in := &t.input
		in.seq++
		in.by, in.assistant = by, assistant
		in.seqs = append(in.seqs, inputMark{input: in.seq, seq: t.seq})
		if len(in.seqs) > maxInputMarks {
			in.seqs = append(in.seqs[:0:0], in.seqs[len(in.seqs)-maxInputMarks:]...)
		}
		now := t.now()
		c := t.vt.Cursor()
		in.snap = inputSnap{input: in.seq, screen: t.tr.screen, lines: t.screenLines(),
			cursorRow: t.screenTop() + int64(c.Y), at: now}
		t.lastInput = now
		t.sections.add(api.SectionActivity)
	})
	return t.input.seq
}

// InputSeq returns the latest input_seq, 0 before any input.
func (t *Terminal) InputSeq() uint64 { return t.input.seq }

// seqAtInput returns the seq when input n was written, and whether it is still known.
func (t *Terminal) seqAtInput(n uint64) (uint64, bool) {
	if n == 0 {
		return 0, true
	}
	if n > t.input.seq {
		// An input that has not happened yet: nothing happened after it.
		return math.MaxUint64, false
	}
	for _, m := range t.input.seqs {
		if m.input == n {
			return m.seq, true
		}
	}
	return 0, false
}

// seqPair is a row's text and change seqs.
type seqPair struct{ text, change uint64 }

// textSeqs maps the text of every visible row to its seqs, so rows a reflow or rebuild recreated keep them.
func (t *Terminal) textSeqs() map[string]seqPair {
	m := map[string]seqPair{}
	for _, rows := range [][]rowState{t.tr.saved, t.tr.rows} {
		for _, r := range rows {
			if r.text != "" {
				m[r.text] = seqPair{r.textSeq, r.changeSeq}
			}
		}
	}
	return m
}

// retrack tracks the screen anew after the engine's rows got new identities (a resize, restore, or rebuild).
// Rows whose text was visible before keep its seqs; others count as unchanged, since none of these operations
// changes text. History seqs are forgotten because history rows no longer have their numbers.
func (t *Terminal) retrack(keep map[string]seqPair) error {
	tr := &t.tr
	primary := tr.saved
	if tr.screen == vt.ScreenPrimary {
		primary = tr.rows
	}
	tr.rows, tr.saved = nil, nil
	tr.screen = t.vt.ActiveScreen()
	if tr.screen == vt.ScreenAlternate {
		// The primary screen's rows come back when the program leaves the alternate screen; without identities
		// they match by position.
		for _, r := range primary {
			r.id = vt.RowID{}
			tr.saved = append(tr.saved, r)
		}
	}
	tr.resetHist()
	tr.sb = t.vt.ScrollbackRows()
	if err := t.placeTail(); err != nil {
		return err
	}
	if err := t.rs.Update(); err != nil {
		return err
	}
	it, err := t.rs.Rows(false)
	if err != nil {
		return err
	}
	for it.Next() {
		row := it.Row()
		if row.Y < 0 {
			continue
		}
		if t.cells, err = it.Cells(t.cells); err != nil {
			return err
		}
		r := rowState{id: row.ID, wrapped: row.Wrapped}
		r.text, r.tail, r.look = rowText(t.cells, row.Wrapped)
		if p, ok := keep[r.text]; ok {
			r.textSeq, r.changeSeq = p.text, p.change
		}
		tr.rows = append(tr.rows, r)
	}
	if err := it.Err(); err != nil {
		return err
	}
	return t.rs.Clean()
}

// CursorLine returns the settled text of the cursor's screen line left of the cursor, trailing blanks removed: the
// prompt input typed now answers.
func (t *Terminal) CursorLine() string {
	if t.usable() != nil {
		return ""
	}
	c := t.vt.Cursor()
	if int(c.Y) >= len(t.tr.rows) {
		return ""
	}
	text := t.tr.rows[c.Y].text
	if x := int(c.X); !c.PendingWrap && t.vt.StringWidth(text) > x {
		// Only what stands left of the cursor: a split pane or right-aligned text on the row is no part of it.
		runes := []rune(text)
		lo, hi := 0, len(runes) // the longest prefix no wider than x is runes[:lo]
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if t.vt.StringWidth(string(runes[:mid])) <= x {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		text = string(runes[:lo])
	}
	return strings.TrimRight(text, " ")
}
