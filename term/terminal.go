package term

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// Defaults for Options fields left at zero.
const (
	DefaultHistoryTrack = 1024
	DefaultMaxCommands  = 50
	DefaultCommandHead  = 4096
	DefaultCommandTail  = 16384
	DefaultMaxHits      = 256
)

// syncMax bounds how long synchronized output (mode 2026) holds a settle back.
const syncMax = time.Second

// ErrClosed reports use of a closed Terminal.
var ErrClosed = errors.New("term: terminal is closed")

// Options configure a Terminal. The zero value is a terminal of api.DefaultCols by api.DefaultRows with the
// engine's default scrollback.
type Options struct {
	// Cols and Rows are the size; zero means api.DefaultCols and api.DefaultRows.
	Cols, Rows int
	// ScrollbackBytes limits the history in bytes; zero keeps the engine's default, vt.Unlimited removes the limit.
	ScrollbackBytes int64
	// ScrollbackLines limits the history to about this many lines; zero means no line limit.
	ScrollbackLines int64
	// MemoryCap is the engine's hard memory cap; zero means vt.DefaultMemoryCap.
	MemoryCap int64

	// Clipboard is the clipboard policy. Only api.ClipboardAllow delivers clipboard writes as Clipboard events;
	// anything else drops them and answers the program that the write was denied.
	Clipboard api.Clipboard
	// Alerts are watched from the start; see SetAlerts.
	Alerts []api.Alert
	// Limits bound views (MaxScreenBytes). The zero value means api.DefaultLimits.
	Limits api.Limits

	// StartSeq is the seq of the terminal's initial content; zero means 1. A restarted program in the same session
	// passes the session's seq so seqs keep growing.
	StartSeq uint64
	// StartOffset is the output offset the first Write starts at.
	StartOffset uint64

	// HistoryTrack is how many history rows keep their change seqs; zero means DefaultHistoryTrack.
	HistoryTrack int
	// MaxCommands is how many command records are kept; zero means DefaultMaxCommands.
	MaxCommands int
	// CommandHead and CommandTail cap the start and end of a command's output in its record; zero means
	// DefaultCommandHead and DefaultCommandTail.
	CommandHead, CommandTail int
	// MaxHits is how many alert hits are kept; zero means DefaultMaxHits.
	MaxHits int

	// Sink receives events; nil discards them.
	Sink Sink
	// Colors are the default foreground and background the terminal reports when the program asks (OSC 10 and 11;
	// OSC 12 reports the foreground as the cursor color); a zero color takes the one from DefaultColors. Views and
	// the session object report only the colors the program set itself, so a viewer keeps its own.
	Colors api.Colors
	// Reply receives the terminal's answers to the program's queries (device status, attributes, sizes), to be
	// written to the program's input. It is called after the call that caused them returned from the engine. Nil
	// discards them.
	Reply func(p []byte)
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Logger receives diagnostics; nil discards them.
	Logger *slog.Logger
}

func (o *Options) fill() {
	if o.Cols <= 0 {
		o.Cols = api.DefaultCols
	}
	if o.Rows <= 0 {
		o.Rows = api.DefaultRows
	}
	if o.Limits == (api.Limits{}) {
		o.Limits = api.DefaultLimits()
	}
	if o.StartSeq == 0 {
		o.StartSeq = 1
	}
	if o.HistoryTrack <= 0 {
		o.HistoryTrack = DefaultHistoryTrack
	}
	if o.MaxCommands <= 0 {
		o.MaxCommands = DefaultMaxCommands
	}
	if o.CommandHead <= 0 {
		o.CommandHead = DefaultCommandHead
	}
	if o.CommandTail <= 0 {
		o.CommandTail = DefaultCommandTail
	}
	if o.MaxHits <= 0 {
		o.MaxHits = DefaultMaxHits
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
}

// Terminal is one session's terminal: the engine plus everything derived from its output (change tracking, shell
// marks and command records, alerts, attention counters, modes).
//
// A Terminal is owned by one goroutine at a time and is not safe for concurrent use: the session layer serializes
// every call (writes, reads, views, waits, setters). Events reach the Sink synchronously from inside the call that
// caused them, after the engine call returned, so a Sink may read the terminal (views, Info, Commands, Hits) but
// must not change it: no Write, Resize, Reset, Snapshot, Rebuild, Compact, Input, setters, or Close.
type Terminal struct {
	opts Options
	log  *slog.Logger
	now  func() time.Time

	vt    *vt.Terminal
	rs    *vt.RenderState
	cells []vt.RenderCell
	fx    *effects
	tr    tracker

	seq, startSeq, resizeSeq uint64
	offset                   uint64
	lastOutput, lastText     time.Time
	lastChange, lastInput    time.Time

	input inputState

	title         string
	dir           *api.WorkDir
	bells         uint64
	notifications uint64
	notification  *api.Notification

	hidden    *bool
	hiddenSeq uint64
	hiddenAt  time.Time
	tty       *api.TTY
	fg        *api.Foreground
	ended     bool
	endSeq    uint64

	modes    api.Mode // the modes last reported
	held     bool     // synchronized output holds settles back
	heldAt   time.Time
	unsettle bool // output was parsed but not settled

	marks  marks
	alerts alerts

	// Per call: events in order, the sections that changed, replies, and whether derived state changed so the
	// call takes a seq even without a visible change.
	inCall   bool
	events   []Event
	segStart int
	sections sectionSet
	replies  []byte
	bump     bool

	closed bool
	err    error
}

// New creates a terminal.
func New(opts Options) (*Terminal, error) {
	opts.fill()
	t := &Terminal{opts: opts, log: opts.Logger, now: opts.Now}
	t.seq, t.startSeq = opts.StartSeq, opts.StartSeq
	t.offset = opts.StartOffset
	t.tr = newTracker(opts.HistoryTrack)
	t.fx = &effects{t: t}
	t.marks.init(opts)
	if err := t.alerts.set(opts.Alerts, opts.Limits); err != nil {
		return nil, err
	}
	engine, err := vt.New(t.engineOptions())
	if err != nil {
		return nil, fmt.Errorf("term: create engine: %w", err)
	}
	if err := t.attach(engine); err != nil {
		engine.Close()
		return nil, err
	}
	now := t.now()
	t.lastText, t.lastChange = now, now
	if _, err := t.settle(t.seq); err != nil {
		t.Close()
		return nil, err
	}
	t.modes = t.currentMode()
	return t, nil
}

func (t *Terminal) engineOptions() vt.Options {
	return vt.Options{
		Cols:                 uint16(t.opts.Cols),
		Rows:                 uint16(t.opts.Rows),
		ScrollbackBytes:      t.opts.ScrollbackBytes,
		ScrollbackLines:      t.opts.ScrollbackLines,
		ContinuationMaxBytes: 4096,
		MemoryCap:            t.opts.MemoryCap,
		Logger:               t.log,
		Effects:              t.fx,
	}
}

// attach makes engine the terminal's engine and prepares its render state.
func (t *Terminal) attach(engine *vt.Terminal) error {
	rs, err := engine.NewRenderState()
	if err != nil {
		return fmt.Errorf("term: render state: %w", err)
	}
	t.vt, t.rs = engine, rs
	return t.applyColors()
}

// DefaultColors returns the colors a terminal reports for those Options.Colors leaves out: light text on a dark
// background (#dcd7ba on #1f1f28), so programs that choose a theme by the background choose a dark one.
func DefaultColors() api.Colors {
	return api.Colors{Fg: api.RGB(0xdc, 0xd7, 0xba), Bg: api.RGB(0x1f, 0x1f, 0x28)}
}

// SetColors changes the default colors the terminal reports to the program, as Options.Colors does. Colors the
// program set itself (OSC 10, 11, 12) stay in force until it resets them.
func (t *Terminal) SetColors(c api.Colors) error {
	if err := t.usable(); err != nil {
		return err
	}
	t.opts.Colors = c
	if err := t.applyColors(); err != nil {
		return t.fail(err)
	}
	return nil
}

// reported returns the default colors the terminal reports: Options.Colors, with DefaultColors for what it leaves out.
func (t *Terminal) reported() (fg, bg vt.RGB) {
	def := DefaultColors()
	pick := func(c, d api.Color) vt.RGB {
		r, g, b, ok := c.RGB()
		if !ok {
			r, g, b, _ = d.RGB()
		}
		return vt.RGB{R: r, G: g, B: b}
	}
	return pick(t.opts.Colors.Fg, def.Fg), pick(t.opts.Colors.Bg, def.Bg)
}

// applyColors makes the engine's default colors the reported ones, with the foreground as the cursor color.
func (t *Terminal) applyColors() error {
	fg, bg := t.reported()
	if err := t.vt.SetForeground(&fg); err != nil {
		return err
	}
	if err := t.vt.SetBackground(&bg); err != nil {
		return err
	}
	return t.vt.SetCursorColor(&fg)
}

// detach releases the engine, keeping the derived state.
func (t *Terminal) detach() {
	if t.tr.tail != nil {
		t.tr.tail.Close()
		t.tr.tail = nil
	}
	t.marks.unplace()
	if t.rs != nil {
		t.rs.Close()
		t.rs = nil
	}
	if t.vt != nil {
		t.vt.Close()
		t.vt = nil
	}
}

// Close releases the engine at once. Further calls fail with ErrClosed.
func (t *Terminal) Close() error {
	if t.closed {
		return nil
	}
	t.closed = true
	t.detach()
	return nil
}

// Err returns the error that made the terminal unusable: an engine trap, after which the session layer rebuilds
// the engine (Rebuild or Restore). Nil while the terminal works.
func (t *Terminal) Err() error {
	if t.closed {
		return ErrClosed
	}
	return t.err
}

func (t *Terminal) usable() error {
	if t.closed {
		return ErrClosed
	}
	return t.err
}

// fail records an engine error that leaves the terminal unusable.
func (t *Terminal) fail(err error) error {
	var trap *vt.TrapError
	if errors.As(err, &trap) || errors.Is(err, vt.ErrClosed) {
		t.err = err
		t.log.Error("terminal engine failed", "err", err)
	}
	return err
}

// begin starts a call that may change state.
func (t *Terminal) begin() {
	t.inCall = true
	t.events = t.events[:0]
	t.segStart = 0
	t.sections = 0
	t.replies = t.replies[:0]
	t.bump = false
}

// emit queues an event of the current call.
func (t *Terminal) emit(e Event) { t.events = append(t.events, e) }

// finish settles what the call changed (unless synchronized output holds it back), reports mode changes, takes a
// seq if anything changed, and delivers events and replies.
func (t *Terminal) finish(settleNow bool) error {
	defer func() { t.inCall = false }()
	var err error
	if settleNow {
		err = t.settleAndStamp()
	} else if t.bump {
		t.seq++
		t.bump = false
		t.sections.add(api.SectionActivity)
	}
	if m := t.currentMode(); !modeEqual(m, t.modes) {
		t.modes = m
		t.sections.add(api.SectionTerminal)
		t.emit(ModeChanged{Mode: m, Offset: t.offset})
	}
	if len(t.replies) > 0 && t.opts.Reply != nil {
		t.opts.Reply(append([]byte(nil), t.replies...))
	}
	if t.sections != 0 {
		t.emit(Changed{Sections: t.sections.list(), Seq: t.seq})
	}
	if t.opts.Sink != nil {
		events := append([]Event(nil), t.events...)
		for _, e := range events {
			t.opts.Sink.Event(e)
		}
	}
	return err
}

// settleAndStamp settles the screen and takes the next seq when anything changed.
func (t *Terminal) settleAndStamp() error {
	next := t.seq + 1
	res, err := t.settle(next)
	if err != nil {
		return t.fail(err)
	}
	t.unsettle = false
	now := t.now()
	if res.text {
		t.lastText = now
	}
	t.checkAlerts(res, now, next)
	if res.text || res.look || res.screen {
		t.lastChange = now
		t.sections.add(api.SectionTerminal)
	}
	if res.text || res.look || res.screen || t.bump {
		t.seq = next
		t.bump = false
		t.sections.add(api.SectionActivity)
	}
	if res.text || res.screen {
		t.sections.add(api.SectionShell) // last_line
		t.guessOutput()
	}
	return nil
}

// Write feeds program output to the terminal and settles it. Replies to the program's queries go to
// Options.Reply, events to Options.Sink.
func (t *Terminal) Write(p []byte) error {
	if err := t.usable(); err != nil {
		return err
	}
	t.begin()
	now := t.now()
	if len(p) > 0 {
		t.lastOutput = now
		t.sections.add(api.SectionActivity)
	}
	for len(p) > 0 {
		stop, err := t.vt.WriteUntil(p, vt.BoundaryOSCEnd)
		if err == nil && stop.Reached&vt.BoundaryOSCEnd != 0 && stop.End == vt.StringEndSTESC &&
			stop.Consumed < len(p) && p[stop.Consumed] == '\\' {
			// The sequence ended at the ESC of ESC \; its events belong after the backslash too.
			var more vt.WriteStop
			more, err = t.vt.WriteUntil(p[stop.Consumed:stop.Consumed+1], vt.BoundaryOSCEnd)
			stop.Consumed += more.Consumed
		}
		t.offset += uint64(stop.Consumed)
		t.stampSegment()
		if err != nil {
			t.inCall = false
			return t.fail(err)
		}
		if stop.Consumed == 0 {
			break
		}
		p = p[stop.Consumed:]
		t.unsettle = true
	}
	settleNow := !t.held || now.Sub(t.heldAt) >= syncMax
	return t.finish(settleNow)
}

// stampSegment gives the events of the write segment that just ended the segment's end offset.
func (t *Terminal) stampSegment() {
	for i := t.segStart; i < len(t.events); i++ {
		switch e := t.events[i].(type) {
		case Bell:
			e.Offset = t.offset
			t.events[i] = e
		case TitleChanged:
			e.Offset = t.offset
			t.events[i] = e
		case DirChanged:
			e.Offset = t.offset
			t.events[i] = e
		case Notified:
			e.Offset = t.offset
			t.events[i] = e
		case Progress:
			e.Offset = t.offset
			t.events[i] = e
		case Clipboard:
			e.Offset = t.offset
			t.events[i] = e
		case Marked:
			e.Mark.Offset = t.offset
			t.events[i] = e
		case CommandBoundary:
			e.Mark.Offset = t.offset
			t.events[i] = e
		}
	}
	t.segStart = len(t.events)
}

// Tick settles output that synchronized output held back past its limit, and records hits of alerts that depend on
// time (idle). Call it at Deadline.
func (t *Terminal) Tick() error {
	if err := t.usable(); err != nil {
		return err
	}
	t.begin()
	now := t.now()
	if t.unsettle && (!t.held || now.Sub(t.heldAt) >= syncMax) {
		return t.finish(true)
	}
	t.checkTimeAlerts(now)
	return t.finish(false)
}

// Deadline returns when Tick has work: held-back output to settle or a time-based alert to check. The zero time
// means none.
func (t *Terminal) Deadline() time.Time {
	var d time.Time
	if t.unsettle && t.held {
		d = t.heldAt.Add(syncMax)
	}
	if a := t.alertDeadline(); !a.IsZero() && (d.IsZero() || a.Before(d)) {
		d = a
	}
	return d
}

// settleHeld settles output that synchronized output holds back, before an operation that tracks the rows anew.
func (t *Terminal) settleHeld() error {
	if !t.unsettle {
		return nil
	}
	t.begin()
	return t.finish(true)
}

// Pending reports output that was parsed but not settled yet, because synchronized output holds it back.
func (t *Terminal) Pending() bool { return t.unsettle }

// Resize changes the size. The primary screen reflows; rows whose text the reflow kept keep their seqs.
func (t *Terminal) Resize(cols, rows int) error {
	if err := t.usable(); err != nil {
		return err
	}
	if cols < 1 || rows < 1 || cols > api.MaxCols || rows > api.MaxRows {
		return api.Invalid("cols", "size %dx%d is out of range", cols, rows)
	}
	c, r := t.vt.Size()
	if int(c) == cols && int(r) == rows {
		return nil
	}
	if err := t.settleHeld(); err != nil {
		return err
	}
	t.begin()
	keep := t.textSeqs()
	if err := t.vt.Resize(uint16(cols), uint16(rows), 0, 0); err != nil {
		t.inCall = false
		return t.fail(err)
	}
	t.opts.Cols, t.opts.Rows = cols, rows
	if err := t.retrack(keep); err != nil {
		t.inCall = false
		return t.fail(err)
	}
	t.bump = true
	t.resizeSeq = t.seq + 1
	t.lastChange = t.now()
	t.sections.add(api.SectionTerminal)
	return t.finish(false)
}

// Reset performs a full reset (RIS), as if the program printed ESC c.
func (t *Terminal) Reset() error {
	if err := t.usable(); err != nil {
		return err
	}
	t.begin()
	if err := t.vt.Reset(); err != nil {
		t.inCall = false
		return t.fail(err)
	}
	t.fx.FullReset()
	t.unsettle = true
	return t.finish(true)
}

// Size returns the size in cells.
func (t *Terminal) Size() (cols, rows int) {
	if t.vt == nil {
		return t.opts.Cols, t.opts.Rows
	}
	c, r := t.vt.Size()
	return int(c), int(r)
}

// Entered returns how many rows have entered the primary screen's history since the terminal started, counting rows
// the history dropped since; a resize that reflows the screen moves it. Clients that copy rows as they leave the
// screen take the difference between two looks.
func (t *Terminal) Entered() int64 { return t.tr.top }

// Seq returns the session's seq: it grows with every change of the screen, size, or derived state.
func (t *Terminal) Seq() uint64 { return t.seq }

// Offset returns the count of raw output bytes written since the session started.
func (t *Terminal) Offset() uint64 { return t.offset }

// AltScreen reports whether the alternate screen shows.
func (t *Terminal) AltScreen() bool { return t.tr.screen == vt.ScreenAlternate }

// SetScrollbackBytes changes the history limit in bytes (see Options.ScrollbackBytes). The limit holds for the
// engines that Compact and Rebuild create later too.
func (t *Terminal) SetScrollbackBytes(n int64) error {
	if err := t.usable(); err != nil {
		return err
	}
	if err := t.vt.SetScrollbackBytes(n); err != nil {
		return t.fail(err)
	}
	t.opts.ScrollbackBytes = n
	return nil
}

// Engine returns the engine, for callers that read it directly (key and mouse encoders follow its modes). The
// caller must not write to it, resize it, or close it, and must not keep it across Rebuild, Restore, or Compact.
func (t *Terminal) Engine() *vt.Terminal { return t.vt }

// stateCall runs fn as a call that changes derived state without output.
func (t *Terminal) stateCall(fn func()) {
	t.begin()
	fn()
	_ = t.finish(false)
}

// SetHiddenInput records whether the terminal reads input without echo, as the session's PTY sampling found it;
// nil means the platform cannot tell. A change takes a seq; the start of hidden input is what hidden_input
// conditions with since or after_input compare against.
func (t *Terminal) SetHiddenInput(hidden *bool) {
	if boolPtrEqual(t.hidden, hidden) {
		return
	}
	t.stateCall(func() {
		was := t.hidden != nil && *t.hidden
		t.hidden = clonePtr(hidden)
		if !was && hidden != nil && *hidden {
			t.hiddenSeq = t.seq + 1
			t.hiddenAt = t.now()
		}
		t.bump = true
		t.sections.add(api.SectionTerminal)
		t.checkStateAlerts(t.now())
	})
}

// SetTTY records the terminal's line discipline flags; nil means the platform cannot tell.
func (t *Terminal) SetTTY(tty *api.TTY) {
	if (t.tty == nil) == (tty == nil) && (tty == nil || *t.tty == *tty) {
		return
	}
	t.stateCall(func() {
		t.tty = clonePtr(tty)
		t.sections.add(api.SectionProcess)
	})
}

// SetForeground records the terminal's foreground process group; nil when unknown.
func (t *Terminal) SetForeground(fg *api.Foreground) {
	if (t.fg == nil) == (fg == nil) && (fg == nil || *t.fg == *fg) {
		return
	}
	t.stateCall(func() {
		t.fg = clonePtr(fg)
		t.bump = true
		t.sections.add(api.SectionProcess)
		t.checkStateAlerts(t.now())
	})
}

// SetEnded records that the program ended. Waits answer once more and then end.
func (t *Terminal) SetEnded() {
	if t.ended {
		return
	}
	t.stateCall(func() {
		t.ended = true
		t.endSeq = t.seq + 1
		t.bump = true
		t.sections.add(api.SectionProcess)
		t.checkStateAlerts(t.now())
	})
}

// Restarted records that the program started again in the same session (respawn): the end is forgotten and
// start_seq moves to the current seq.
func (t *Terminal) Restarted() {
	t.stateCall(func() {
		t.ended = false
		t.endSeq = 0
		t.bump = true
		t.startSeq = t.seq + 1
		t.sections.add(api.SectionProcess, api.SectionActivity)
	})
}

// Ended reports whether SetEnded was called.
func (t *Terminal) Ended() bool { return t.ended }

// SetClipboard changes the clipboard policy.
func (t *Terminal) SetClipboard(c api.Clipboard) { t.opts.Clipboard = c }

func boolPtrEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
