package term

import (
	"regexp"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// Alerts are named persistent conditions. A text alert hits once for each line that comes to show its text; other
// alerts hit on each edge from not holding to holding. Prompt and command_ended leaves hold at the check right after
// a prompt or command end, so every prompt and every command end is an edge.

// hitRate is the most hits one alert records per second; more are folded into the next recorded hit.
const hitRate = 10

// maxHitLine caps a hit's line.
const maxHitLine = 512

type alertDef struct {
	name    string
	leaves  []api.Condition
	pats    []*regexp.Regexp // per leaf; nil for leaves without text
	textual bool
	// mixed: a text alert with other leaves (idle, hidden_input, ...), which can come to hold on a line without
	// the line changing; it is checked against every visible line whenever the state is checked.
	mixed   bool
	held    bool        // non-text alerts: the condition held at the last check
	state   uint64      // mixed alerts: which non-text leaves held at the last check, bit per leaf
	stateOK bool        // state was computed
	recent  []time.Time // hits in the last second
	folded  uint64      // hits suppressed since the last recorded one
}

type alerts struct {
	defs    []alertDef
	hits    []api.AlertHit
	n       uint64
	maxHits int
	// shows maps a line, by screen and absolute first row, to the text alerts it shows (bit i is defs[i]).
	shows   [2]map[int64]uint64
	prompts uint64 // the prompt count at the last check
	cmds    uint64 // the command count at the last check
	// For the mixed alerts of the current check: the seq of lines whose text changed in it (0: none), and whether
	// every line must be checked (the screen switched).
	changedSeq uint64
	allLines   bool
}

// set replaces the alert list.
func (a *alerts) set(list []api.Alert, l api.Limits) error {
	if len(list) > 0 {
		if err := api.ValidateAlerts(list, "alerts", l); err != nil {
			return err
		}
	}
	if len(list) > 64 {
		return api.Invalid("alerts", "takes at most 64 alerts")
	}
	defs := make([]alertDef, 0, len(list))
	for _, al := range list {
		d := alertDef{name: al.Name, leaves: al.When.All}
		if len(d.leaves) == 0 {
			d.leaves = []api.Condition{al.When}
		}
		d.pats = make([]*regexp.Regexp, len(d.leaves))
		for i, c := range d.leaves {
			re, err := c.Pattern()
			if err != nil {
				return api.Invalid("alerts", "alert %q: %v", al.Name, err)
			}
			d.pats[i] = re
			if re != nil {
				d.textual = true
			} else {
				d.mixed = true
			}
		}
		d.mixed = d.mixed && d.textual
		defs = append(defs, d)
	}
	a.defs = defs
	a.shows = [2]map[int64]uint64{{}, {}}
	return nil
}

// SetAlerts replaces the session's alerts. Lines that already show an alert's text do not hit; the hit log stays.
func (t *Terminal) SetAlerts(list []api.Alert) error {
	if err := t.alerts.set(list, t.opts.Limits); err != nil {
		return err
	}
	a := &t.alerts
	a.maxHits = t.opts.MaxHits
	a.prompts, a.cmds = t.marks.promptSeq, t.marks.count
	now := t.now()
	shows := a.shows[t.screenIndex()]
	for _, l := range t.screenLines() {
		for i := range a.defs {
			if a.defs[i].textual && t.alertMatches(&a.defs[i], l.text, now) {
				shows[l.top] |= 1 << i
			}
		}
	}
	for i := range a.defs {
		d := &a.defs[i]
		if !d.textual {
			d.held = t.alertState(d, now)
		}
	}
	t.stateCall(func() { t.sections.add(api.SectionAttention) })
	return nil
}

// Alerts returns the names of the configured alerts.
func (t *Terminal) Alerts() []string {
	var names []string
	for _, d := range t.alerts.defs {
		names = append(names, d.name)
	}
	return names
}

// Hits returns the kept alert hits numbered above after, oldest first.
func (t *Terminal) Hits(after uint64) []api.AlertHit {
	var out []api.AlertHit
	for _, h := range t.alerts.hits {
		if h.N > after {
			out = append(out, h)
		}
	}
	return out
}

func (t *Terminal) screenIndex() int {
	if t.tr.screen == vt.ScreenAlternate {
		return 1
	}
	return 0
}

// alertMatches reports whether a text alert holds for a line with this text.
func (t *Terminal) alertMatches(d *alertDef, text string, now time.Time) bool {
	for i, c := range d.leaves {
		if re := d.pats[i]; re != nil {
			if !re.MatchString(text) {
				return false
			}
		} else if !t.alertLeaf(c, now) {
			return false
		}
	}
	return true
}

// alertState reports whether a non-text alert holds now.
func (t *Terminal) alertState(d *alertDef, now time.Time) bool {
	for _, c := range d.leaves {
		if !t.alertLeaf(c, now) {
			return false
		}
	}
	return true
}

// alertLeaf evaluates a leaf without text for an alert.
func (t *Terminal) alertLeaf(c api.Condition, now time.Time) bool {
	switch c.Kind() {
	case api.CondIdle:
		return now.Sub(t.lastText) >= c.Idle.Std()
	case api.CondHiddenInput:
		return t.hidden != nil && *t.hidden
	case api.CondPrompt:
		return t.marks.promptSeq > t.alerts.prompts
	case api.CondCommandEnded:
		return t.marks.count > t.alerts.cmds
	case api.CondAltScreen:
		return t.AltScreen() == *c.AltScreen
	case api.CondForeground:
		return t.fg != nil && t.fg.Name == c.Foreground
	case api.CondEnded:
		return t.ended
	}
	return true
}

// checkAlerts matches text alerts against the lines the latest settle changed (stamped with seq, the seq the call
// takes), then checks the other alerts.
func (t *Terminal) checkAlerts(res settleResult, now time.Time, seq uint64) {
	a := &t.alerts
	if len(a.defs) == 0 {
		return
	}
	if res.screen && t.tr.screen == vt.ScreenAlternate {
		a.shows[1] = map[int64]uint64{}
	}
	t.moveShows()
	textual := false
	for i := range a.defs {
		textual = textual || a.defs[i].textual
	}
	if textual && res.text {
		shows := a.shows[t.screenIndex()]
		top := t.screenTop()
		// Every line that scrolled into the history at this settle is matched, also beyond the tracked history
		// ring; the shows map keeps a line that already hit from hitting again.
		var lines []line
		if t.tr.screen == vt.ScreenPrimary && t.tr.entered > 0 {
			if hl, _, err := t.historyLines(t.tr.enteredFrom); err == nil {
				lines = hl
			}
		}
		entered := len(lines)
		lines = append(lines, t.screenLines()...)
		for k, l := range lines {
			if l.textSeq != seq && k >= entered {
				continue
			}
			var names []string
			mask := shows[l.top] & a.mixedMask()
			for i := range a.defs {
				d := &a.defs[i]
				if !d.textual || d.mixed || !t.alertMatches(d, l.text, now) {
					continue
				}
				mask |= 1 << i
				if shows[l.top]&(1<<i) == 0 && t.admitHit(d, now) {
					names = append(names, d.name)
				}
			}
			if mask != 0 {
				shows[l.top] = mask
			} else {
				delete(shows, l.top)
			}
			if names != nil {
				region, row := api.HitVisible, l.top-top+1
				if l.history {
					region = api.HitScrollback
				}
				t.recordHit(api.AlertHit{Alerts: names, At: now, Line: cutStart(l.text, maxHitLine), Region: region, Row: row}, a.foldedFor(names))
			}
		}
		// Forget lines that left the tracked history.
		if len(shows) > 4*len(t.tr.rows)+2*t.tr.histCap {
			low := top - int64(t.tr.histCap)
			for k := range shows {
				if k < low {
					delete(shows, k)
				}
			}
		}
	}
	if res.text {
		a.changedSeq = seq
	}
	a.allLines = res.screen
	t.checkStateAlerts(now)
	a.changedSeq, a.allLines = 0, false
}

// checkTimeAlerts checks the alerts whose state depends on time.
// Every line is checked, so a mixed alert whose deadline is due (Deadline asks mixedWouldHit over every line)
// cannot stay due without hitting.
func (t *Terminal) checkTimeAlerts(now time.Time) {
	t.alerts.allLines = true
	t.checkStateAlerts(now)
	t.alerts.allLines = false
}

// checkStateAlerts checks the alerts without text for edges.
func (t *Terminal) checkStateAlerts(now time.Time) {
	a := &t.alerts
	if len(a.defs) == 0 {
		return
	}
	var names []string
	for i := range a.defs {
		d := &a.defs[i]
		if d.textual {
			continue
		}
		holds := t.alertState(d, now)
		if holds && !d.held && t.admitHit(d, now) {
			names = append(names, d.name)
		}
		d.held = holds
	}
	t.checkMixedAlerts(now)
	a.prompts, a.cmds = t.marks.promptSeq, t.marks.count
	if names != nil {
		t.recordHit(api.AlertHit{Alerts: names, At: now}, a.foldedFor(names))
	}
}

// mixedMask returns the bits of the mixed alerts.
func (a *alerts) mixedMask() uint64 {
	var m uint64
	for i := range a.defs {
		if a.defs[i].mixed {
			m |= 1 << i
		}
	}
	return m
}

// checkMixedAlerts checks text alerts with other leaves against every visible line: a line hits when the whole
// condition comes to hold on it.
func (t *Terminal) checkMixedAlerts(now time.Time) {
	a := &t.alerts
	mixed := a.mixedMask()
	if mixed == 0 {
		return
	}
	// A line's verdict changes only when its text changed or a non-text leaf changed state.
	all := a.allLines
	for i := range a.defs {
		d := &a.defs[i]
		if !d.mixed {
			continue
		}
		var state uint64
		for k, c := range d.leaves {
			if d.pats[k] == nil && t.alertLeaf(c, now) {
				state |= 1 << k
			}
		}
		if !d.stateOK || state != d.state {
			all = true
		}
		d.state, d.stateOK = state, true
	}
	if !all && a.changedSeq == 0 {
		return
	}
	shows := a.shows[t.screenIndex()]
	top := t.screenTop()
	for _, l := range t.screenLines() {
		if !all && l.textSeq != a.changedSeq {
			continue
		}
		var names []string
		mask := shows[l.top] &^ mixed
		for i := range a.defs {
			d := &a.defs[i]
			if !d.mixed || !t.alertMatches(d, l.text, now) {
				continue
			}
			mask |= 1 << i
			if shows[l.top]&(1<<i) == 0 && t.admitHit(d, now) {
				names = append(names, d.name)
			}
		}
		if mask != 0 {
			shows[l.top] = mask
		} else {
			delete(shows, l.top)
		}
		if names != nil {
			t.recordHit(api.AlertHit{Alerts: names, At: now, Line: cutStart(l.text, maxHitLine), Region: api.HitVisible,
				Row: l.top - top + 1}, a.foldedFor(names))
		}
	}
}

// mixedWouldHit reports whether a mixed alert would hit on some visible line now.
func (t *Terminal) mixedWouldHit(d *alertDef, i int) bool {
	shows := t.alerts.shows[t.screenIndex()]
	now := t.now()
	for _, l := range t.screenLines() {
		if shows[l.top]&(1<<i) == 0 && t.alertMatches(d, l.text, now) {
			return true
		}
	}
	return false
}

// admitHit applies the rate limit: it reports whether a hit of d may be recorded now.
func (t *Terminal) admitHit(d *alertDef, now time.Time) bool {
	keep := d.recent[:0]
	for _, at := range d.recent {
		if now.Sub(at) < time.Second {
			keep = append(keep, at)
		}
	}
	d.recent = keep
	if len(d.recent) >= hitRate {
		d.folded++
		return false
	}
	d.recent = append(d.recent, now)
	return true
}

// foldedFor takes the suppressed counts of the named alerts.
func (a *alerts) foldedFor(names []string) uint64 {
	var n uint64
	for i := range a.defs {
		for _, name := range names {
			if a.defs[i].name == name {
				n += a.defs[i].folded
				a.defs[i].folded = 0
			}
		}
	}
	return n
}

func (t *Terminal) recordHit(h api.AlertHit, folded uint64) {
	a := &t.alerts
	a.n++
	h.N = a.n
	// A hit is a change of state: the call takes the next seq, and the hit carries it.
	h.Seq = t.seq + 1
	t.bump = true
	h.Suppressed = folded
	a.hits = append(a.hits, h)
	if max := t.opts.MaxHits; len(a.hits) > max {
		a.hits = append(a.hits[:0:0], a.hits[len(a.hits)-max:]...)
	}
	t.sections.add(api.SectionAttention)
	t.emit(AlertHit{Hit: h})
}

// alertDeadline returns when an idle alert that does not hold yet would come to hold.
func (t *Terminal) alertDeadline() time.Time {
	var d time.Time
	for i := range t.alerts.defs {
		def := &t.alerts.defs[i]
		if (def.textual && !def.mixed) || def.held {
			continue
		}
		for _, c := range def.leaves {
			if c.Kind() != api.CondIdle {
				continue
			}
			at := t.lastText.Add(c.Idle.Std())
			if !at.After(t.now()) {
				// Past: due only if the alert would hit now; otherwise it waits for its other leaves, which change
				// only with calls.
				due := false
				if def.mixed {
					due = t.mixedWouldHit(def, i)
				} else {
					due = t.alertState(def, t.now())
				}
				if !due {
					continue
				}
			}
			if d.IsZero() || at.Before(d) {
				d = at
			}
		}
	}
	return d
}

// moveShows makes the alert bits of each visible line follow it when rows rotate in place (scroll regions, the
// alternate screen), and drops the bits of lines that left the screen in place, so a line that moved neither hits
// again nor hides a hit of the line that took its place.
func (t *Terminal) moveShows() {
	moved, vanished := t.rowMoves(t.tr.prevLen)
	if len(moved) == 0 && len(vanished) == 0 {
		return
	}
	shows := t.alerts.shows[t.screenIndex()]
	carry := make(map[int64]uint64, len(moved))
	for o, n := range moved {
		if b, ok := shows[o]; ok {
			carry[n] = b
		}
	}
	for o := range moved {
		delete(shows, o)
	}
	for _, o := range vanished {
		delete(shows, o)
	}
	for n, b := range carry {
		shows[n] = b
	}
}
