package term

import (
	"regexp"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// Waiter follows one wait (api.Until) on a terminal. Create it with Wait when the wait starts, call Check after
// every call that changed the terminal (Write, Tick, Resize, setters, Input) and at Deadline, until Check reports
// the wait done. A Waiter belongs to its terminal and is used under the same serialization.
type Waiter struct {
	t     *Terminal
	until api.Until

	start       time.Time
	startSeq    uint64
	startPrompt uint64
	startCmds   uint64
	startHit    uint64
	timeout     time.Time
	// from is the first absolute history row the wait has not scanned yet.
	from int64

	leaves [][]leafState // per condition in Any, per leaf
	lost   uint64
	done   bool
}

// leafState is what one leaf found in earlier checks.
type leafState struct {
	cond api.Condition
	re   *regexp.Regexp
	// changed: settled saw a change after its start point. seen: gone saw its text. latched: text or changed held
	// on a history row, which later checks do not scan again.
	changed, seen, latched bool
}

// Wait starts a wait. The wait's start is now: changed and settled conditions without since or after_input count
// from here, and history rows that scroll in from here on are checked too.
func (t *Terminal) Wait(u api.Until) (*Waiter, error) {
	if err := u.Validate(t.opts.Limits); err != nil {
		return nil, err
	}
	timeout := u.Timeout.Std()
	if timeout <= 0 {
		timeout = t.opts.Limits.MaxWait.Std()
	}
	now := t.now()
	w := &Waiter{
		t: t, until: u, start: now, startSeq: t.seq, startPrompt: t.marks.promptSeq, startCmds: t.marks.count,
		startHit: t.alerts.n, timeout: now.Add(timeout), from: t.tr.top,
	}
	for _, c := range u.Any {
		leaves := c.All
		if len(leaves) == 0 {
			leaves = []api.Condition{c}
		}
		states := make([]leafState, len(leaves))
		for i, l := range leaves {
			re, err := l.Pattern()
			if err != nil {
				return nil, api.Invalid("any", "%v", err)
			}
			states[i] = leafState{cond: l, re: re}
		}
		w.leaves = append(w.leaves, states)
	}
	return w, nil
}

// scan is the text a check looks at, collected once per check.
type scan struct {
	screen  []line
	history []line
	lost    uint64
	ok      bool
}

func (w *Waiter) collect(sc *scan) {
	if sc.ok {
		return
	}
	sc.ok = true
	t := w.t
	sc.screen = t.screenLines()
	if h, lost, err := t.historyLines(w.from); err == nil {
		sc.history, sc.lost = h, lost
	}
}

// all returns history lines then screen lines.
func (sc *scan) all() []line {
	if len(sc.history) == 0 {
		return sc.screen
	}
	return append(append([]line(nil), sc.history...), sc.screen...)
}

// Check evaluates the wait. It returns the result and true when the wait is over: a condition held (outcome met or
// failed), the program ended (outcome ended, after one last check), or the timeout passed (outcome timeout). After
// it reported done, Check returns the same kind of result again.
func (w *Waiter) Check() (api.WaitResult, bool) {
	t := w.t
	if t.closed {
		w.done = true
		return w.result(api.OutcomeGone), true
	}
	now := t.now()
	var sc scan
	for i, c := range w.until.Any {
		var r found
		if w.holds(w.leaves[i], &sc, now, &r) {
			res := w.result(api.OutcomeMet)
			if c.Fail {
				res.Outcome = api.OutcomeFailed
			}
			idx := i
			res.Met = &idx
			res.Command, res.Hits, res.Missed = r.command, r.hits, r.missed
			res.Lost = w.lost + sc.lost
			w.done = true
			return res, true
		}
	}
	w.lost += sc.lost
	if sc.ok && t.tr.screen == vt.ScreenPrimary {
		w.from = t.tr.top
	}
	switch {
	case t.ended:
		w.done = true
		return w.result(api.OutcomeEnded), true
	case !now.Before(w.timeout):
		w.done = true
		return w.result(api.OutcomeTimeout), true
	}
	return api.WaitResult{}, false
}

// Deadline returns when the wait needs a check even without a change: the timeout, or when an idle or settled
// condition comes to hold.
func (w *Waiter) Deadline() time.Time {
	t := w.t
	d := w.timeout
	for _, leaves := range w.leaves {
		for _, l := range leaves {
			var at time.Time
			switch {
			case l.cond.Idle != 0:
				at = w.idleFrom(l.cond).Add(l.cond.Idle.Std())
			case l.cond.Settled != 0:
				at = laterOf(t.lastText, w.start).Add(l.cond.Settled.Std())
			default:
				continue
			}
			if at.After(t.now()) && at.Before(d) {
				d = at
			}
		}
	}
	if hd := t.Deadline(); !hd.IsZero() && hd.Before(d) {
		d = hd
	}
	return d
}

func (w *Waiter) result(o api.Outcome) api.WaitResult {
	t := w.t
	res := api.WaitResult{Outcome: o, Seq: t.seq, InputSeq: t.input.seq, Lost: w.lost}
	if w.until.View != nil && !t.closed {
		if s, err := t.Screen(*w.until.View); err == nil {
			res.Screen = &s
		}
	}
	return res
}

// found carries what the leaves that held contribute to the result.
type found struct {
	command *api.Command
	hits    []api.AlertHit
	missed  uint64
}

// holds reports whether every leaf holds. Every leaf is evaluated, because some remember what they saw (gone, and
// text in history rows, which a later check no longer scans).
func (w *Waiter) holds(leaves []leafState, sc *scan, now time.Time, r *found) bool {
	all := true
	var got found
	for i := range leaves {
		if !w.leaf(&leaves[i], sc, now, &got) {
			all = false
		}
	}
	if all {
		*r = got
	}
	return all
}

// after returns the seq a leaf's since or after_input names, and whether it names one.
func (w *Waiter) after(c api.Condition) (uint64, bool) {
	if c.Since != 0 {
		return c.Since, true
	}
	if !c.AfterInput.IsZero() {
		seq, _ := w.t.seqAtInput(w.inputOf(c))
		return seq, true
	}
	return 0, false
}

func (w *Waiter) inputOf(c api.Condition) uint64 {
	if c.AfterInput.Latest {
		return w.t.input.seq
	}
	return c.AfterInput.Seq
}

// changeFrom returns the seq after which changes count: since, the input, or the wait's start.
func (w *Waiter) changeFrom(c api.Condition) uint64 {
	if seq, ok := w.after(c); ok {
		return seq
	}
	return w.startSeq
}

func (w *Waiter) idleFrom(c api.Condition) time.Time {
	if c.Since != 0 || !c.AfterInput.IsZero() {
		return laterOf(w.t.lastText, w.start)
	}
	return w.t.lastText
}

func (w *Waiter) leaf(l *leafState, sc *scan, now time.Time, r *found) bool {
	t := w.t
	c := l.cond
	switch c.Kind() {
	case api.CondAlert:
		return w.alertHolds(c, r)
	case api.CondHiddenInput:
		if t.hidden == nil || !*t.hidden {
			return false
		}
		seq, ok := w.after(c)
		return !ok || t.hiddenSeq > seq
	case api.CondAltScreen:
		return t.AltScreen() == *c.AltScreen
	case api.CondForeground:
		return t.fg != nil && t.fg.Name == c.Foreground
	case api.CondPrompt:
		m := &t.marks
		if seq, ok := w.after(c); ok {
			return m.promptSeq > 0 && m.promptAtSeq > seq
		}
		return m.shell == api.ShellPrompt || m.promptSeq > w.startPrompt
	case api.CondCommandEnded:
		m := &t.marks
		met := false
		if seq, ok := w.after(c); ok {
			met = m.count > 0 && m.endedAtSeq > seq
		} else {
			met = m.count > w.startCmds
		}
		if met && len(m.commands) > 0 && m.commands[len(m.commands)-1].N == m.count {
			cmd := m.commands[len(m.commands)-1]
			r.command = &cmd
		}
		return met
	case api.CondEnded:
		if !t.ended {
			return false
		}
		seq, ok := w.after(c)
		return !ok || t.endSeq > seq
	case api.CondIdle:
		return !now.Before(w.idleFrom(c).Add(c.Idle.Std()))
	case api.CondSettled:
		return w.settled(l, sc, now)
	case api.CondChanged:
		if l.latched {
			return true
		}
		w.collect(sc)
		after := w.changeFrom(c)
		for _, ln := range sc.all() {
			if ln.textSeq > after {
				l.latched = ln.history
				return true
			}
		}
		return false
	case api.CondGone:
		return w.gone(l, sc)
	case api.CondText:
		return w.findText(l, sc)
	}
	return false
}

func (w *Waiter) settled(l *leafState, sc *scan, now time.Time) bool {
	t := w.t
	c := l.cond
	if !l.changed {
		w.collect(sc)
		after := w.changeFrom(c)
		var inputRow *int64
		if c.PastInputLine {
			if n := w.inputOf(c); n == t.input.snap.input && t.input.snap.screen == t.tr.screen {
				inputRow = &t.input.snap.cursorRow
			}
		}
		for _, ln := range sc.all() {
			if inputRow != nil && ln.holds(*inputRow) {
				continue
			}
			seq := ln.changeSeq
			if c.PastInputLine {
				seq = ln.textSeq
			}
			if seq > after {
				l.changed = true
				break
			}
		}
		if !l.changed {
			return false
		}
	}
	if t.unsettle {
		return false
	}
	return !now.Before(laterOf(t.lastText, w.start).Add(c.Settled.Std()))
}

func (w *Waiter) gone(l *leafState, sc *scan) bool {
	w.collect(sc)
	for _, ln := range sc.screen {
		if lineMatches(l.re, ln, "", false) > 0 {
			l.seen = true
			return false
		}
	}
	if !l.seen {
		for _, ln := range sc.history {
			if l.re.MatchString(ln.text) {
				l.seen = true
				break
			}
		}
	}
	return l.seen
}

// findText looks for the leaf's text on the lines that count: with since, lines whose text changed after it; with
// after_input, text the screen did not show at the input (or, without the input's snapshot, lines changed after
// it); otherwise any line.
func (w *Waiter) findText(l *leafState, sc *scan) bool {
	t := w.t
	c := l.cond
	if l.latched {
		return true
	}
	w.collect(sc)
	afterInput := !c.AfterInput.IsZero()
	input := w.inputOf(c)
	snap := &t.input.snap
	compare := afterInput && snap.input == input && input != 0 && snap.screen == t.tr.screen
	var changedAfter uint64
	useChanged := false
	switch {
	case c.Since != 0:
		changedAfter, useChanged = c.Since, true
	case afterInput && !compare:
		changedAfter, _ = t.seqAtInput(input)
		useChanged = true
	}
	inputSeqAt, _ := t.seqAtInput(input)
	typed := ""
	echoAll := false
	if afterInput {
		typed = c.Typed
		echoAll = typed != "" && c.Text != "" && containsFold(typed, c.Text, c.ICase)
	}
	for _, ln := range sc.all() {
		echo := echoAll
		if typed != "" && !echo {
			if compare {
				echo = ln.holds(snap.cursorRow)
			} else {
				echo = ln.textSeq > inputSeqAt
			}
		}
		n := lineMatches(l.re, ln, typed, echo)
		if n == 0 {
			continue
		}
		switch {
		case useChanged:
			if ln.textSeq > changedAfter {
				l.latched = ln.history
				return true
			}
		case compare:
			shown := 0
			for _, s := range snap.lines {
				if s.top < ln.top+int64(ln.rows) && ln.top < s.top+int64(s.rows) {
					e := echoAll || (typed != "" && s.holds(snap.cursorRow))
					shown += lineMatches(l.re, s, typed, e)
				}
			}
			if n > shown {
				l.latched = ln.history
				return true
			}
		default:
			l.latched = ln.history
			return true
		}
	}
	return false
}

// lineMatches counts the matches on a line: on its text, or with the spaces the program wrote at its end when that
// finds more, so '$ ' matches a bare prompt while '^Password:$' still matches "Password: ".
func lineMatches(re *regexp.Regexp, ln line, typed string, echo bool) int {
	n := countMatches(re, ln.text, typed, echo)
	if ln.tail > 0 {
		n = max(n, countMatches(re, ln.text+strings.Repeat(" ", ln.tail), typed, echo))
	}
	return n
}

// countMatches counts non-overlapping matches of re in text; with echo, matches that overlap a copy of typed are
// left out.
func countMatches(re *regexp.Regexp, text, typed string, echo bool) int {
	ms := re.FindAllStringIndex(text, -1)
	if !echo || typed == "" {
		return len(ms)
	}
	var copies [][2]int
	for i := 0; ; {
		j := strings.Index(text[i:], typed)
		if j < 0 {
			break
		}
		copies = append(copies, [2]int{i + j, i + j + len(typed)})
		i += j + 1
	}
	n := 0
	for _, m := range ms {
		inside := false
		for _, cp := range copies {
			if m[0] < cp[1] && cp[0] < m[1] {
				inside = true
				break
			}
		}
		if !inside {
			n++
		}
	}
	return n
}

func containsFold(s, sub string, fold bool) bool {
	if fold {
		return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
	}
	return strings.Contains(s, sub)
}

func (w *Waiter) alertHolds(c api.Condition, r *found) bool {
	t := w.t
	a := &t.alerts
	var after func(h api.AlertHit) bool
	switch seq, ok := w.after(c); {
	case c.AfterHit != 0:
		after = func(h api.AlertHit) bool { return h.N > c.AfterHit }
		if len(a.hits) > 0 && a.hits[0].N > c.AfterHit+1 {
			r.missed = a.hits[0].N - c.AfterHit - 1
		} else if len(a.hits) == 0 && a.n > c.AfterHit {
			r.missed = a.n - c.AfterHit
		}
	case ok:
		after = func(h api.AlertHit) bool { return h.Seq > seq }
	default:
		after = func(h api.AlertHit) bool { return h.N > w.startHit }
	}
	var hits []api.AlertHit
	for _, h := range a.hits {
		if !after(h) {
			continue
		}
		for _, name := range h.Alerts {
			if c.Alert == "*" || name == c.Alert {
				hits = append(hits, h)
				break
			}
		}
	}
	if len(hits) == 0 {
		return false
	}
	r.hits = append(r.hits, hits...)
	return true
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
