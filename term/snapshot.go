package term

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// Snapshot format: the magic "WTRM", a version byte, the engine snapshot's length as a uvarint, the engine
// snapshot, and the derived state as JSON. A newer version may add JSON members; an older reader ignores them.
const (
	snapshotMagic   = "WTRM"
	snapshotVersion = 2 // 2: history truncation and lost seqs replace version 1's dropped flag
)

// ErrSnapshot reports a snapshot this package cannot read.
var ErrSnapshot = errors.New("term: bad snapshot")

type savedRow struct {
	Text      string `json:"text,omitempty"`
	TextSeq   uint64 `json:"text_seq,omitempty"`
	ChangeSeq uint64 `json:"change_seq,omitempty"`
	Wrapped   bool   `json:"wrapped,omitempty"`
}

type savedHist struct {
	TextSeq   uint64 `json:"t,omitempty"`
	ChangeSeq uint64 `json:"c,omitempty"`
	EnterSeq  uint64 `json:"e,omitempty"`
	// WrapKnown and Wrapped are what older versions guessed of a row's wrap. They are accepted and ignored; a restored
	// terminal asks the engine for the wrap of its history rows.
	WrapKnown bool `json:"k,omitempty"`
	Wrapped   bool `json:"w,omitempty"`
}

type savedPoint struct {
	X     uint16 `json:"x"`
	Y     uint32 `json:"y"`
	After bool   `json:"after,omitempty"`
}

// savedState is the derived state a snapshot carries next to the engine's.
type savedState struct {
	Seq        uint64    `json:"seq"`
	StartSeq   uint64    `json:"start_seq"`
	ResizeSeq  uint64    `json:"resize_seq"`
	Offset     uint64    `json:"offset"`
	LastOutput time.Time `json:"last_output"`
	LastText   time.Time `json:"last_text"`
	LastChange time.Time `json:"last_change"`
	LastInput  time.Time `json:"last_input"`

	InputSeq   uint64      `json:"input_seq"`
	InputMarks [][2]uint64 `json:"input_marks,omitempty"`

	Title         string            `json:"title,omitempty"`
	Dir           *api.WorkDir      `json:"dir,omitempty"`
	Bells         uint64            `json:"bells"`
	Notifications uint64            `json:"notifications"`
	Notification  *api.Notification `json:"notification,omitempty"`
	Hidden        *bool             `json:"hidden,omitempty"`
	HiddenSeq     uint64            `json:"hidden_seq,omitempty"`
	HiddenAt      time.Time         `json:"hidden_at"`
	TTY           *api.TTY          `json:"tty,omitempty"`
	Foreground    *api.Foreground   `json:"foreground,omitempty"`
	Ended         bool              `json:"ended,omitempty"`
	EndSeq        uint64            `json:"end_seq,omitempty"`

	Shell       api.ShellState `json:"shell"`
	PromptSeq   uint64         `json:"prompt_seq"`
	PromptAtSeq uint64         `json:"prompt_at_seq"`
	PromptAt    time.Time      `json:"prompt_at"`
	PromptInput uint64         `json:"prompt_input"`
	Primary     bool           `json:"primary"`
	LastExit    *int           `json:"last_exit,omitempty"`
	InputAt     *savedPoint    `json:"input_at,omitempty"`
	OutputAt    *savedPoint    `json:"output_at,omitempty"`
	Line        string         `json:"line,omitempty"`
	Started     time.Time      `json:"started"`
	CmdStartSeq uint64         `json:"cmd_start_seq"`
	CmdDir      string         `json:"cmd_dir,omitempty"`
	Count       uint64         `json:"count"`
	EndedAtSeq  uint64         `json:"ended_at_seq"`
	EndedAt     time.Time      `json:"ended_at"`
	EndedInput  uint64         `json:"ended_input"`
	CmdBy       string         `json:"cmd_by,omitempty"`
	CmdAssist   bool           `json:"cmd_assistant,omitempty"`
	InputBy     string         `json:"input_by,omitempty"`
	InputAssist bool           `json:"input_assistant,omitempty"`
	Commands    []api.Command  `json:"commands,omitempty"`

	Alerts     []api.Alert         `json:"alerts,omitempty"`
	AlertsHeld []bool              `json:"alerts_held,omitempty"`
	Hits       []api.AlertHit      `json:"hits,omitempty"`
	HitN       uint64              `json:"hit_n"`
	Shows      [2]map[int64]uint64 `json:"shows"`
	Prompts    uint64              `json:"prompts"`
	Cmds       uint64              `json:"cmds"`

	Screen    int         `json:"screen"`
	Rows      []savedRow  `json:"rows,omitempty"`
	Saved     []savedRow  `json:"saved,omitempty"`
	Top       int64       `json:"top"`
	Hist      []savedHist `json:"hist,omitempty"`
	HistFirst int64       `json:"hist_first"`
	SB        int         `json:"sb"`
	Truncated bool        `json:"truncated,omitempty"`
	Dropped   bool        `json:"dropped,omitempty"` // version 1 only
	LostSeq   uint64      `json:"lost_seq,omitempty"`
	Lost      uint64      `json:"lost,omitempty"`
}

// Snapshot returns the complete terminal: the engine's snapshot and the derived state (seqs, change tracking,
// shell marks and command records, alerts and hits, counters). Restore rebuilds it, also in a newer version of
// this package, as long as the engine accepts the engine snapshot.
func (t *Terminal) Snapshot() ([]byte, error) {
	if err := t.usable(); err != nil {
		return nil, err
	}
	if err := t.settleHeld(); err != nil {
		return nil, err
	}
	engine, err := t.vt.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("term: engine snapshot: %w", err)
	}
	state, err := json.Marshal(t.saveState())
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteString(snapshotMagic)
	b.WriteByte(snapshotVersion)
	b.Write(binary.AppendUvarint(nil, uint64(len(engine))))
	b.Write(engine)
	b.Write(state)
	return b.Bytes(), nil
}

func (t *Terminal) saveState() savedState {
	m := &t.marks
	s := savedState{
		Seq: t.seq, StartSeq: t.startSeq, ResizeSeq: t.resizeSeq, Offset: t.offset,
		LastOutput: t.lastOutput, LastText: t.lastText, LastChange: t.lastChange, LastInput: t.lastInput,
		InputSeq: t.input.seq,
		Title:    t.title, Dir: t.dir, Bells: t.bells, Notifications: t.notifications, Notification: t.notification,
		Hidden: t.hidden, HiddenSeq: t.hiddenSeq, HiddenAt: t.hiddenAt, TTY: t.tty, Foreground: t.fg,
		Ended: t.ended, EndSeq: t.endSeq,
		Shell: m.shell, PromptSeq: m.promptSeq, PromptAtSeq: m.promptAtSeq, PromptAt: m.promptAt,
		PromptInput: m.promptInput, Primary: m.primary, LastExit: m.lastExit, Line: m.line, Started: m.started,
		CmdStartSeq: m.startSeq, CmdDir: m.dir, Count: m.count, EndedAtSeq: m.endedAtSeq, EndedAt: m.endedAt,
		EndedInput: m.endedInput, Commands: m.commands, CmdBy: m.by, CmdAssist: m.assistant,
		InputBy: t.input.by, InputAssist: t.input.assistant,
		Hits: t.alerts.hits, HitN: t.alerts.n, Shows: t.alerts.shows, Prompts: t.alerts.prompts, Cmds: t.alerts.cmds,
		Screen: int(t.tr.screen), Top: t.tr.top, HistFirst: t.tr.histFirst, SB: t.tr.sb, Truncated: t.tr.truncated,
		LostSeq: t.tr.lostSeq,
		Lost:    t.tr.lost,
	}
	for _, im := range t.input.seqs {
		s.InputMarks = append(s.InputMarks, [2]uint64{im.input, im.seq})
	}
	s.InputAt = savePoint(m.inputAt, m.inputAfter)
	s.OutputAt = savePoint(m.outputAt, m.outputAfter)
	for _, d := range t.alerts.defs {
		when := api.Condition{All: d.leaves}
		if len(d.leaves) == 1 {
			when = d.leaves[0]
		}
		s.Alerts = append(s.Alerts, api.Alert{Name: d.name, When: when})
		s.AlertsHeld = append(s.AlertsHeld, d.held)
	}
	save := func(rows []rowState) []savedRow {
		out := make([]savedRow, len(rows))
		for i, r := range rows {
			out[i] = savedRow{Text: r.text, TextSeq: r.textSeq, ChangeSeq: r.changeSeq, Wrapped: r.wrapped}
		}
		return out
	}
	s.Rows, s.Saved = save(t.tr.rows), save(t.tr.saved)
	for _, h := range t.tr.hist {
		s.Hist = append(s.Hist, savedHist{TextSeq: h.textSeq, ChangeSeq: h.changeSeq, EnterSeq: h.enterSeq})
	}
	return s
}

func savePoint(r *vt.Ref, after bool) *savedPoint {
	if r == nil || !r.Valid() {
		return nil
	}
	p, ok := r.Point(vt.SpaceScreen)
	if !ok {
		return nil
	}
	return &savedPoint{X: p.X, Y: p.Y, After: after}
}

// splitSnapshot returns the engine snapshot, the derived state, and the version of a snapshot.
func splitSnapshot(data []byte) ([]byte, []byte, byte, error) {
	if len(data) < len(snapshotMagic)+1 || string(data[:len(snapshotMagic)]) != snapshotMagic {
		return nil, nil, 0, fmt.Errorf("%w: no snapshot header", ErrSnapshot)
	}
	if v := data[len(snapshotMagic)]; v == 0 || v > snapshotVersion {
		return nil, nil, 0, fmt.Errorf("%w: version %d is newer than %d", ErrSnapshot, v, snapshotVersion)
	}
	rest := data[len(snapshotMagic)+1:]
	n, k := binary.Uvarint(rest)
	if k <= 0 || n > uint64(len(rest)-k) {
		return nil, nil, 0, fmt.Errorf("%w: bad engine snapshot length", ErrSnapshot)
	}
	return rest[k : k+int(n)], rest[k+int(n):], data[len(snapshotMagic)], nil
}

// Restore creates a terminal from a Snapshot. Options supply the parts a snapshot does not carry (sink, reply,
// clock, logger, limits, policy, and caps); the size, alerts, and seqs come from the snapshot.
func Restore(data []byte, opts Options) (*Terminal, error) {
	engineSnap, stateJSON, version, err := splitSnapshot(data)
	if err != nil {
		return nil, err
	}
	var s savedState
	if err := json.Unmarshal(stateJSON, &s); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSnapshot, err)
	}
	if version == 1 {
		// Version 1 knew only that the history had dropped rows, not which seqs it lost or when rows entered it:
		// assume the worst, which keeps history_dropped set where it may apply.
		// Snapshots written late in version 1 already carry the newer members; keep them where present.
		s.Truncated = s.Truncated || s.Dropped
		if s.Dropped {
			s.LostSeq = max(s.LostSeq, s.Seq)
		}
		for i := range s.Hist {
			if s.Hist[i].EnterSeq == 0 {
				s.Hist[i].EnterSeq = s.Seq
			}
		}
	}
	opts.Alerts = s.Alerts
	opts.StartSeq = s.StartSeq
	opts.fill()
	t := &Terminal{opts: opts, log: opts.Logger, now: opts.Now}
	t.tr = newTracker(opts.HistoryTrack)
	t.fx = &effects{t: t}
	t.marks.init(opts)
	if err := t.alerts.set(s.Alerts, opts.Limits); err != nil {
		return nil, err
	}
	ro := vt.RestoreOptions{Options: t.engineOptions()}
	engine, err := vt.Restore(bytes.NewReader(engineSnap), ro)
	if err != nil {
		return nil, fmt.Errorf("term: restore engine: %w", err)
	}
	if err := t.attach(engine); err != nil {
		engine.Close()
		return nil, err
	}
	c, r := engine.Size()
	t.opts.Cols, t.opts.Rows = int(c), int(r)
	if err := t.loadState(s); err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

func (t *Terminal) loadState(s savedState) error {
	t.seq, t.startSeq, t.resizeSeq, t.offset = s.Seq, s.StartSeq, s.ResizeSeq, s.Offset
	t.lastOutput, t.lastText, t.lastChange, t.lastInput = s.LastOutput, s.LastText, s.LastChange, s.LastInput
	t.input.seq, t.input.by, t.input.assistant = s.InputSeq, s.InputBy, s.InputAssist
	for _, im := range s.InputMarks {
		t.input.seqs = append(t.input.seqs, inputMark{input: im[0], seq: im[1]})
	}
	t.title, t.dir, t.bells, t.notifications, t.notification = s.Title, s.Dir, s.Bells, s.Notifications, s.Notification
	t.hidden, t.hiddenSeq, t.hiddenAt, t.tty, t.fg = s.Hidden, s.HiddenSeq, s.HiddenAt, s.TTY, s.Foreground
	t.ended, t.endSeq = s.Ended, s.EndSeq
	m := &t.marks
	m.shell, m.promptSeq, m.promptAtSeq, m.promptAt = s.Shell, s.PromptSeq, s.PromptAtSeq, s.PromptAt
	m.promptInput, m.primary, m.lastExit, m.line, m.started = s.PromptInput, s.Primary, s.LastExit, s.Line, s.Started
	m.startSeq, m.dir, m.count, m.endedAtSeq, m.endedAt = s.CmdStartSeq, s.CmdDir, s.Count, s.EndedAtSeq, s.EndedAt
	m.endedInput, m.commands, m.by, m.assistant = s.EndedInput, s.Commands, s.CmdBy, s.CmdAssist
	m.inputAt, m.inputAfter = t.loadPoint(s.InputAt)
	m.outputAt, m.outputAfter = t.loadPoint(s.OutputAt)
	a := &t.alerts
	a.hits, a.n, a.prompts, a.cmds = s.Hits, s.HitN, s.Prompts, s.Cmds
	for i := range a.shows {
		if s.Shows[i] != nil {
			a.shows[i] = s.Shows[i]
		}
	}
	for i := range a.defs {
		if i < len(s.AlertsHeld) {
			a.defs[i].held = s.AlertsHeld[i]
		}
	}
	tr := &t.tr
	tr.top, tr.histFirst, tr.truncated, tr.lostSeq, tr.lost = s.Top, s.HistFirst, s.Truncated, s.LostSeq, s.Lost
	for _, h := range s.Hist {
		tr.hist = append(tr.hist, histRow{textSeq: h.TextSeq, changeSeq: h.ChangeSeq, enterSeq: h.EnterSeq})
	}
	saved := s.Rows
	if vt.Screen(s.Screen) == vt.ScreenAlternate {
		saved = s.Saved // the primary screen's rows, which the retrack below does not see
	}
	keep := map[string]seqPair{}
	for _, rows := range [][]savedRow{s.Saved, s.Rows} {
		for _, r := range rows {
			if r.Text != "" {
				keep[r.Text] = seqPair{r.TextSeq, r.ChangeSeq}
			}
		}
	}
	hist, first := tr.hist, tr.histFirst
	if err := t.retrack(keep); err != nil {
		return err
	}
	if tr.sb == s.SB {
		tr.hist, tr.histFirst = hist, first
	}
	if tr.screen == vt.ScreenAlternate {
		for _, r := range saved {
			tr.saved = append(tr.saved, rowState{text: r.Text, textSeq: r.TextSeq, changeSeq: r.ChangeSeq, wrapped: r.Wrapped})
		}
	}
	t.modes = t.currentMode()
	return nil
}

func (t *Terminal) loadPoint(p *savedPoint) (*vt.Ref, bool) {
	if p == nil {
		return nil, false
	}
	ref, err := t.vt.Track(vt.Point{Space: vt.SpaceScreen, X: p.X, Y: p.Y})
	if err != nil {
		return nil, false
	}
	return ref, p.After
}

// swapEngine replaces the engine, keeping the derived state, and tracks the new engine's rows.
func (t *Terminal) swapEngine(engine *vt.Terminal) error {
	keep := t.textSeqs()
	inputAt, outputAt := savePoint(t.marks.inputAt, t.marks.inputAfter), savePoint(t.marks.outputAt, t.marks.outputAfter)
	guessAt := savePoint(t.marks.guess.at, t.marks.guess.after)
	hist, first, sb := t.tr.hist, t.tr.histFirst, t.tr.sb
	t.detach()
	if err := t.attach(engine); err != nil {
		engine.Close()
		t.err = err
		return err
	}
	if err := engine.SetEffects(t.fx); err != nil {
		t.err = err
		return err
	}
	t.err = nil
	if err := t.retrack(keep); err != nil {
		return t.fail(err)
	}
	if t.tr.sb == sb {
		// A rebuild replays the output into the new engine, whose rows may wrap differently: ask it again.
		for i := range hist {
			hist[i].wrap = wrapUnknown
		}
		t.tr.hist, t.tr.histFirst = hist, first
	}
	t.marks.inputAt, t.marks.inputAfter = t.loadPoint(inputAt)
	t.marks.outputAt, t.marks.outputAfter = t.loadPoint(outputAt)
	t.marks.guess.at, t.marks.guess.after = t.loadPoint(guessAt)
	if t.marks.guess.at == nil {
		t.guessIdle()
	}
	t.modes = t.currentMode()
	return nil
}

// Compact rebuilds the engine from its own snapshot, which returns memory after the content shrank (scrollback
// cleared or its limit lowered). Seqs and derived state stay.
func (t *Terminal) Compact() error {
	if err := t.usable(); err != nil {
		return err
	}
	if err := t.settleHeld(); err != nil {
		return err
	}
	snap, err := t.vt.Snapshot()
	if err != nil {
		return fmt.Errorf("term: compact: %w", err)
	}
	engine, err := vt.Restore(bytes.NewReader(snap), vt.RestoreOptions{Options: t.engineOptions()})
	if err != nil {
		return fmt.Errorf("term: compact: %w", err)
	}
	return t.swapEngine(engine)
}

// Rebuild replaces the engine with a fresh one fed raw, the program's recent output, for when the engine failed
// (Err) or its snapshot cannot be restored. The replay produces no events and no replies; derived state (seqs,
// records, hits, counters) stays, and rows whose text was visible before keep their seqs. Full-screen programs
// redraw after the session layer nudges them with a resize.
func (t *Terminal) Rebuild(raw []byte) error {
	if t.closed {
		return ErrClosed
	}
	opts := t.engineOptions()
	opts.Effects = nil
	engine, err := vt.New(opts)
	if err != nil {
		return fmt.Errorf("term: rebuild: %w", err)
	}
	if _, err := engine.Write(raw); err != nil {
		engine.Close()
		return fmt.Errorf("term: rebuild: %w", err)
	}
	t.begin()
	if err := t.swapEngine(engine); err != nil {
		t.inCall = false
		return err
	}
	t.bump = true
	t.sections.add(api.SectionTerminal)
	return t.finish(false)
}
