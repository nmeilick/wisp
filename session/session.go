package session

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
	"github.com/nmeilick/wisp/stream"
	"github.com/nmeilick/wisp/term"
	"github.com/nmeilick/wisp/vtfilter"
)

var _ wisp.Session = (*Session)(nil)

// Session is one in-process session. It implements wisp.Session; every method is safe for concurrent use. A
// Session lives until Remove or Close, independent of the contexts of the calls that use it.
type Session struct {
	cfg    Config
	log    *slog.Logger
	clock  Clock
	id     api.ID
	limits api.Limits

	calls    chan func()         // run on the loop goroutine
	events   chan transportEvent // output, exits, and samples from the transport, in order
	wake     chan struct{}       // a timer of the loop fired
	quit     chan struct{}       // closed by Close
	loopDone chan struct{}

	inputSem  chan struct{} // the write lock: one batch or writer input at a time
	closeOnce sync.Once
	inbox     *inbox // input and resizes for a bridge's feed, kept across feed reconnects

	// Everything below belongs to the loop goroutine.
	term      *term.Terminal
	collect   []term.Event // events of the terminal call in progress
	spec      api.Spec
	name      string
	meta      map[string]string
	created   time.Time
	attention string
	seen      api.Seen
	alerts    []api.Alert

	state      api.State
	gen        int // transport generation; events of older transports are ignored
	tr         transport
	pid        int
	started    time.Time
	ended      time.Time
	exit       *api.Exit
	endReason  api.EndedBy
	endWaiters []chan struct{}
	removed    bool
	closed     bool

	ring      Ring
	attaches  map[api.ID]*attachment
	marks     [2]*filterMarks // where filters that remove queries [0] or only the clipboard [1] stand idle
	resizes   resizeLog       // size changes the ring's output may need to replay in order
	evlog     eventLog        // marks, command boundaries, and mode changes, for the same purpose
	timelineN uint64          // numbers resizes and events in the order they happened
	// inputAt is the output offset at the latest typed input or secret step (hadInput), which a resumed stream with
	// Input cannot replay.
	inputAt   uint64
	hadInput  bool
	respawned *uint64 // the output offset of the latest respawn, which resumes from before it cannot replay
	writer    *attachment
	writerOld *[2]int // the size before the writer resized, restored on release
	feed      *feed
	leases    map[api.ID]*lease
	leaseHeld bool
	everFed   bool
	feedTitle *string
	feedDir   *api.WorkDir

	waiters map[*waiter]struct{}

	// writerColors are the colors of the terminal a writer showed the session on (AcquireOptions.Colors).
	writerColors *api.Colors

	rec     *record.Recorder
	recWait *term.Waiter // the running recording's until conditions
	// snapRecorded reports that the last Snapshot saw a running recording: Freeze refuses one it did not see, since
	// the canary checked a state without it.
	snapRecorded bool
	recUntil     []api.Condition // those conditions, to start the check again after a timeout

	idleAt, lifetimeAt, leaseAt, graceAt time.Time
	timer                                Timer
	timerAt                              time.Time

	promptSeq   uint64 // the shell's prompt_seq last seen
	promptInput uint64 // input_seq when that prompt appeared
	inputAtSeq  uint64 // seq when the latest input was recorded
	sample      sampleState
	assist      assistState
	failed      bool   // a panic ended the session (internalError)
	boxed       bool   // a box is shown or starting over the session (SetBoxed)
	onShutdown  func() // a test hook run first in shutdown
}

// Timer is a timer of the session's Clock.
type Timer = stream.Timer

// sampleState is what the latest PTY sample found.
type sampleState struct {
	ok         bool
	hidden     *bool
	foreground int
}

// transportEvent is output, an exit, or a sample from a transport, tagged with its generation.
type transportEvent struct {
	gen    int
	output []byte
	exit   *api.Exit
	sample *ptySample
}

type waiter struct {
	w  *term.Waiter
	ch chan api.WaitResult
}

// New starts a session from cfg.Spec: for a PTY session, its program runs when New returns; a bridge waits for its
// feed. The session lives on after ctx ends; ctx bounds only the start.
func New(ctx context.Context, cfg Config) (*Session, error) {
	cfg.fill()
	spec := cfg.Spec
	if err := spec.Validate(cfg.Limits); err != nil {
		return nil, err
	}
	switch {
	case spec.Lock != nil:
		return nil, api.Errorf(api.CodeUnsupported, "locked sessions need a service")
	case spec.Over != nil:
		return nil, api.Errorf(api.CodeUnsupported, "boxes need a service")
	}
	if spec.Transport == "" {
		spec.Transport = api.TransportPTY
	}
	if spec.Cols == 0 {
		spec.Cols = api.DefaultCols
	}
	if spec.Rows == 0 {
		spec.Rows = api.DefaultRows
	}
	if spec.Scrollback == 0 {
		spec.Scrollback = cfg.Scrollback
	}
	id := cfg.ID
	if id == "" {
		var err error
		if id, err = api.NewID(api.KindSession, nil); err != nil {
			return nil, err
		}
	}
	s := newSession(cfg, spec, id)
	s.name = spec.Name
	if spec.Group != "" {
		s.name = api.MemberName(spec.Group, spec.Member)
	}
	s.created = cfg.Created
	if s.created.IsZero() {
		s.created = s.clock.Now()
	}
	t, err := term.New(s.termOptions())
	if err != nil {
		return nil, err
	}
	s.term = t
	s.state = api.StatePending
	s.rec = s.newRecorder()
	go s.loop()

	var startErr error
	err = s.do(ctx, func() {
		if spec.Record != nil {
			// The recording starts before the program's first byte.
			if _, startErr = s.startRecording(*spec.Record); startErr != nil {
				return
			}
		}
		if spec.Transport == api.TransportBridge {
			s.tr = &bridge{s: s}
			s.started = s.clock.Now()
			s.armLimits()
			s.updateState()
			return
		}
		startErr = s.startPTY(ctx, spec.Program)
	})
	if err == nil {
		err = startErr
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// newSession builds a session's parts; New and Restore fill in its state.
func newSession(cfg Config, spec api.Spec, id api.ID) *Session {
	s := &Session{
		cfg: cfg, log: cfg.Logger.With("session", id), clock: cfg.Clock, id: id, limits: cfg.Limits,
		calls: make(chan func()), events: make(chan transportEvent, 64), wake: make(chan struct{}, 1),
		quit: make(chan struct{}), loopDone: make(chan struct{}), inputSem: make(chan struct{}, 1),
		spec: spec, meta: maps.Clone(spec.Meta), alerts: slices.Clone(spec.Alerts),
		attaches: map[api.ID]*attachment{}, leases: map[api.ID]*lease{}, waiters: map[*waiter]struct{}{},
		ring: cfg.Ring,
	}
	s.inbox = newInbox()
	if s.ring == nil {
		s.ring = NewRing(cfg.RingBytes, 0)
	}
	s.marks = [2]*filterMarks{newFilterMarks(vtfilter.Options{Queries: true}), newFilterMarks(vtfilter.Options{Clipboard: true})}
	for _, m := range s.marks {
		m.start(s.ring)
	}
	return s
}

// filterMarks returns the marks for attach stream filters that remove queries, or else only the clipboard.
func (s *Session) filterMarks(queries bool) *filterMarks {
	if queries {
		return s.marks[0]
	}
	return s.marks[1]
}

// termOptions configures the session's terminal at its spec's size.
func (s *Session) termOptions() term.Options {
	return term.Options{
		Cols: s.spec.Cols, Rows: s.spec.Rows, ScrollbackBytes: s.spec.Scrollback, Clipboard: s.clipboard(),
		Alerts: s.alerts, Limits: s.cfg.Limits, Sink: term.SinkFunc(func(e term.Event) { s.collect = append(s.collect, e) }),
		Reply: s.reply, Now: s.clock.Now, Logger: s.log, MemoryCap: cmp.Or(s.spec.Limits.Memory, s.cfg.MemoryCap),
		Colors: s.reportedColors(),
	}
}

// reportedColors returns the default colors the session reports to its program: the spec's, else those of the
// terminal the latest writer brought, else the server's.
func (s *Session) reportedColors() api.Colors {
	switch {
	case s.spec.Colors != nil:
		return *s.spec.Colors
	case s.writerColors != nil:
		return *s.writerColors
	}
	return s.cfg.Colors
}

// takeColors makes the colors of a writer's terminal the ones the session reports, unless the spec chose colors.
// It runs on the loop.
func (s *Session) takeColors(c *api.Colors) {
	if c == nil || s.spec.Colors != nil || s.writerColors != nil && *s.writerColors == *c {
		return
	}
	cc := *c
	s.writerColors = &cc
	if err := s.term.SetColors(cc); err != nil {
		s.log.Warn("setting the terminal's colors failed", "err", err)
	}
}

func (s *Session) clipboard() api.Clipboard {
	if s.spec.Policy.Clipboard != "" {
		return s.spec.Policy.Clipboard
	}
	return s.cfg.Clipboard
}

// ID returns the session's ID.
func (s *Session) ID() api.ID { return s.id }

// errGone is the error of calls on a removed or closed session.
func (s *Session) errGone() error {
	return api.Errorf(api.CodeNoSession, "session %s does not exist", s.id)
}

// do runs f on the loop goroutine and waits for it. It fails when ctx ends before f started, or when the session
// is closed.
func (s *Session) do(ctx context.Context, f func()) error {
	done := make(chan struct{})
	select {
	case s.calls <- func() { defer close(done); f() }:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.loopDone:
		return s.errGone()
	}
	<-done
	return nil
}

// call runs f on the loop unless the session is removed, returning f's error.
func (s *Session) call(ctx context.Context, f func() error) error {
	var err error
	if e := s.do(ctx, func() {
		if s.removed || s.closed {
			err = s.errGone()
			return
		}
		// Stays the answer when f panics; the loop recovers and ends the session.
		err = errorf(api.CodeInternal, "the session failed")
		err = f()
	}); e != nil {
		return e
	}
	return err
}

func (s *Session) loop() {
	defer close(s.loopDone)
	for !s.turn() {
	}
}

// turn runs one turn of the loop and reports whether the session shut down. A panic in it ends this session
// (internalError) instead of the process that hosts it and its other sessions.
func (s *Session) turn() (quit bool) {
	defer func() {
		if r := recover(); r != nil {
			s.internalError(r, debug.Stack())
		}
	}()
	select {
	case f := <-s.calls:
		f()
	case ev := <-s.events:
		s.handleTransport(ev)
	case <-s.wake:
	case <-s.quit:
		// Set first: a panic in shutdown must not bring the loop back to it.
		quit = true
		s.shutdown()
		return true
	}
	s.settle()
	return false
}

// internalError ends the session after a panic in its own code: the program is killed, its exit reports ended_by
// internal_error, and every stream that follows the program ends. What the panicked turn left behind is not
// trusted, so each step is guarded on its own. It runs on the loop.
func (s *Session) internalError(r any, stack []byte) {
	if s.failed {
		s.log.Debug("the failed session failed again", "panic", fmt.Sprint(r))
		return
	}
	s.log.Error("the session failed; ending it", "panic", fmt.Sprint(r), "stack", string(stack))
	s.failed = true
	guard := func(step func()) {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("ending the failed session failed too", "panic", fmt.Sprint(r))
			}
		}()
		step()
	}
	tr := s.tr
	if !s.running() {
		guard(func() { s.endStreams(api.EndError, api.Errorf(api.CodeInternal, "the session failed"), false) })
		return
	}
	s.endReason = api.EndedByInternal
	if tr != nil {
		guard(func() { tr.stop(0, true, api.EndedByInternal) })
	}
	guard(func() { s.handleExit(api.Exit{EndedBy: api.EndedByInternal}) })
	if s.running() {
		// handleExit itself failed: end the program's state by hand.
		s.exit = &api.Exit{EndedBy: api.EndedByInternal}
		s.state, s.ended = api.StateEnded, s.clock.Now()
		guard(func() { s.endStreams(api.EndExited, nil, true) })
	}
	// Events of the killed program's transport are ignored from here on.
	s.gen++
	if tr != nil {
		guard(tr.close)
	}
}

// guardGoroutine is deferred first in each of the session's own goroutines: a panic there ends the session on the
// loop as one in the loop does, instead of the process.
func (s *Session) guardGoroutine() {
	if r := recover(); r != nil {
		stack := debug.Stack()
		go func() { _ = s.do(context.Background(), func() { s.internalError(r, stack) }) }()
	}
}

// settle runs after everything the loop did: limits and terminal timers that are due, waits, and the next timer.
func (s *Session) settle() {
	if s.closed {
		return
	}
	now := s.clock.Now()
	if s.running() {
		switch {
		case due(s.leaseAt, now):
			s.leaseAt = time.Time{}
			s.endBy(api.EndedByLease)
		case due(s.graceAt, now):
			s.graceAt = time.Time{}
			s.endBy(api.EndedByFeedClose)
		case due(s.lifetimeAt, now):
			s.lifetimeAt = time.Time{}
			s.endBy(api.EndedByLifetime)
		case due(s.idleAt, now):
			s.idleAt = time.Time{}
			s.endBy(api.EndedByIdle)
		}
	}
	if d := s.term.Deadline(); due(d, now) {
		_ = s.term.Tick()
		s.dispatch(s.takeEvents())
	}
	s.checkWaiters()
	s.armTimer(now)
}

func due(t, now time.Time) bool { return !t.IsZero() && !now.Before(t) }

// armTimer sets the loop's one timer to the earliest deadline.
func (s *Session) armTimer(now time.Time) {
	var next time.Time
	earliest := func(t time.Time) {
		if !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	if s.running() {
		earliest(s.leaseAt)
		earliest(s.graceAt)
		earliest(s.lifetimeAt)
		earliest(s.idleAt)
	}
	earliest(s.term.Deadline())
	for w := range s.waiters {
		earliest(w.w.Deadline())
	}
	if s.recWait != nil {
		earliest(s.recWait.Deadline())
	}
	if next.Equal(s.timerAt) && s.timer != nil {
		return
	}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.timerAt = next
	if next.IsZero() {
		return
	}
	s.timer = s.clock.AfterFunc(next.Sub(now), s.poke)
}

func (s *Session) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Session) running() bool { return s.state == api.StateRunning || s.state == api.StatePending }

// takeEvents returns the terminal events collected since the last call.
func (s *Session) takeEvents() []term.Event {
	ev := s.collect
	s.collect = nil
	return ev
}

// reply writes the terminal's answers to the program's queries. It never blocks the loop.
func (s *Session) reply(p []byte) {
	if s.tr != nil && s.running() {
		s.tr.reply(p)
	}
}

func (s *Session) checkWaiters() {
	s.checkRecordingUntil()
	for w := range s.waiters {
		if res, done := w.w.Check(); done {
			w.ch <- res
			delete(s.waiters, w)
		}
	}
}

// emit sends a session event to the sink.
func (s *Session) emit(e Event) {
	if s.cfg.Sink == nil {
		return
	}
	e.ID = s.id
	if e.Seq == 0 {
		e.Seq = s.term.Seq()
	}
	s.cfg.Sink(e)
}

// changed reports changed sections to the sink.
func (s *Session) changed(secs ...api.Section) { s.emit(Event{Sections: secs}) }

// dispatch delivers terminal events that carry no output position: to the sink and, for modes and marks, to the
// attach streams.
func (s *Session) dispatch(events []term.Event) {
	for _, e := range events {
		s.dispatchOne(e)
	}
}

func (s *Session) dispatchOne(e term.Event) {
	now := s.clock.Now()
	switch e := e.(type) {
	case term.Changed:
		s.notePrompt()
		s.emit(Event{Sections: e.Sections, Seq: e.Seq})
	case term.Bell:
		s.emit(Event{Happened: &api.Happened{ID: s.id, Kind: api.EventBell, At: e.At}})
	case term.Notified:
		n := e.Notification
		s.emit(Event{Happened: &api.Happened{ID: s.id, Kind: api.EventNotification, At: n.At, Notification: &n}})
	case term.AlertHit:
		h := e.Hit
		s.emit(Event{Happened: &api.Happened{ID: s.id, Kind: api.EventAlert, At: h.At, Hit: &h}})
	case term.CommandEnded:
		c := e.Command
		if c.Paused {
			s.assist.unseen++
			s.changed(api.SectionAttention)
		}
		s.emit(Event{Happened: &api.Happened{ID: s.id, Kind: api.EventCommand, At: now, Command: &c}})
	case term.ModeChanged:
		s.logEvent(e.Mode, e.Offset)
		s.broadcast(e.Mode)
	case term.Marked:
		s.logEvent(e.Mark, e.Mark.Offset)
		s.broadcast(e.Mark)
	case term.CommandBoundary:
		s.logEvent(e.Mark, e.Mark.Offset)
		s.rec.Feed(e.Mark)
		for _, a := range s.attaches {
			if a.opts.Timestamps || a.opts.WantsFrame(api.TypeCommand) {
				a.push(e.Mark)
			}
		}
	}
}

// notePrompt remembers the input_seq at each new primary prompt, for the prompt guard.
func (s *Session) notePrompt() {
	if ps := s.term.Info().Shell.PromptSeq; ps != s.promptSeq {
		s.promptSeq = ps
		s.promptInput = s.term.InputSeq()
	}
}

// handleTransport processes one event of the transport.
func (s *Session) handleTransport(ev transportEvent) {
	if ev.gen != s.gen || s.closed {
		return
	}
	switch {
	case ev.output != nil:
		s.handleOutput(ev.output)
	case ev.sample != nil:
		s.applySample(*ev.sample)
	case ev.exit != nil:
		s.handleExit(*ev.exit)
	}
}

// handleOutput feeds output to the terminal and the attach streams, with the events the output caused placed at
// their positions in it.
func (s *Session) handleOutput(p []byte) {
	start := s.term.Offset()
	s.ring.Append(p)
	for _, m := range s.marks {
		m.feed(p, s.ring.End(), s.ring.Oldest())
	}
	if err := s.term.Write(p); err != nil {
		s.log.Error("terminal write failed", "err", err)
		s.rebuild()
	}
	end := start + uint64(len(p))
	pos := start
	for _, e := range s.takeEvents() {
		if off, ok := eventOffset(e); ok && off > pos && off <= end {
			s.broadcastOutput(p[pos-start:off-start], off)
			pos = off
		}
		s.dispatchOne(e)
	}
	if pos < end {
		s.broadcastOutput(p[pos-start:], end)
	}
	if s.recWait != nil {
		s.checkRecordingUntil()
	}
	if s.tr != nil {
		s.tr.kick()
	}
}

// rebuild replaces a failed engine with one fed the raw output the ring still holds, then nudges the program with a
// resize so full-screen programs redraw.
func (s *Session) rebuild() {
	if s.term.Err() == nil {
		return
	}
	raw, _ := s.ring.Since(s.ring.Oldest())
	if err := s.term.Rebuild(raw); err != nil {
		s.log.Error("rebuilding the terminal failed", "err", err)
		return
	}
	s.takeEvents()
	if s.tr != nil && s.running() {
		cols, rows := s.term.Size()
		nudge := rows + 1
		if rows >= api.MaxRows {
			nudge = rows - 1
		}
		s.tr.resize(cols, nudge)
		s.tr.resize(cols, rows)
	}
}

func eventOffset(e term.Event) (uint64, bool) {
	switch e := e.(type) {
	case term.Bell:
		return e.Offset, true
	case term.TitleChanged:
		return e.Offset, true
	case term.DirChanged:
		return e.Offset, true
	case term.Notified:
		return e.Offset, true
	case term.Progress:
		return e.Offset, true
	case term.Clipboard:
		return e.Offset, true
	case term.ModeChanged:
		return e.Offset, true
	case term.Marked:
		return e.Mark.Offset, true
	case term.CommandBoundary:
		return e.Mark.Offset, true
	}
	return 0, false
}

// applySample records what a PTY sample found.
func (s *Session) applySample(p ptySample) {
	if !s.running() {
		return
	}
	s.sample = p.state
	s.wakeAssistants()
	s.term.SetHiddenInput(p.state.hidden)
	s.term.SetTTY(p.tty)
	s.term.SetForeground(p.fg)
	s.dispatch(s.takeEvents())
}

// updateState moves between pending and running as the lease and the feed say.
func (s *Session) updateState() {
	if !s.running() {
		return
	}
	want := api.StateRunning
	if (s.spec.Lease && !s.leaseHeld) || (s.spec.Transport == api.TransportBridge && !s.everFed) {
		want = api.StatePending
	}
	if want != s.state {
		s.state = want
		s.changed(api.SectionProcess)
	}
}

// armLimits sets the lifetime, idle, and lease deadlines at a program's start.
func (s *Session) armLimits() {
	now := s.clock.Now()
	s.lifetimeAt = time.Time{}
	if l := s.spec.Limits.Lifetime; l > 0 {
		s.lifetimeAt = now.Add(l.Std())
	}
	s.idleAt = time.Time{}
	s.updateIdle()
	if s.spec.Lease && !s.leaseHeld {
		s.leaseAt = now.Add(s.cfg.LeaseWait)
	}
}

// updateIdle arms the idle limit while no viewer or writer is attached and disarms it otherwise.
func (s *Session) updateIdle() {
	idle := s.spec.Limits.Idle
	if idle <= 0 || !s.running() {
		return
	}
	if s.watchers() > 0 {
		s.idleAt = time.Time{}
	} else if s.idleAt.IsZero() {
		s.idleAt = s.clock.Now().Add(idle.Std())
	}
}

// watchers counts the attach streams that keep a session from going idle: every role but preview.
func (s *Session) watchers() int {
	n := 0
	for _, a := range s.attaches {
		if !a.preview {
			n++
		}
	}
	return n
}

// info builds the full session object.
func (s *Session) info() api.SessionInfo {
	ti := s.term.Info()
	in := api.SessionInfo{
		ID: s.id, Number: s.cfg.Number, Name: s.name, Group: s.spec.Group, Member: s.spec.Member,
		Meta: maps.Clone(s.meta), Created: s.created,
	}
	argv := slices.Clone(s.spec.Program.Argv)
	if argv == nil {
		argv = []string{}
	}
	in.Process = &api.ProcessInfo{
		State: s.state, Transport: s.spec.Transport, PID: s.pid, Argv: argv, Dir: s.spec.Program.Dir,
		Started: s.started, Ended: s.ended, Exit: clonePtr(s.exit), Foreground: ti.Foreground, TTY: ti.TTY,
	}
	terminal := ti.Terminal
	if s.feedTitle != nil {
		terminal.Title = *s.feedTitle
	}
	if s.feedDir != nil {
		terminal.Dir = clonePtr(s.feedDir)
	}
	in.Terminal = &terminal
	activity := ti.Activity
	in.Activity = &activity
	attention := ti.Attention
	attention.Flag, attention.Seen = s.attention, s.seen
	attention.Assistant = s.assistantInfo()
	in.Attention = &attention
	in.Recording = s.recordingInfo()
	shell := ti.Shell
	in.Shell = &shell
	in.Policy = &api.PolicyInfo{
		ReadOnly: s.spec.ReadOnly, Clipboard: s.clipboard() == api.ClipboardAllow,
		SelfMeta: slices.Clone(s.spec.Policy.SelfMeta), Limits: s.spec.Limits, Expires: s.expires(),
		Assistant: s.spec.Policy.Assistant,
	}
	in.Clients = s.clientsInfo()
	in.Over = &api.OverInfo{}
	return in
}

func (s *Session) expires() time.Time {
	var e time.Time
	for _, t := range []time.Time{s.idleAt, s.lifetimeAt} {
		if !t.IsZero() && (e.IsZero() || t.Before(e)) {
			e = t
		}
	}
	if !s.running() {
		return time.Time{}
	}
	return e
}

func (s *Session) clientsInfo() *api.ClientsInfo {
	c := &api.ClientsInfo{Leases: len(s.leases)}
	for _, a := range s.attaches {
		if a.preview {
			c.Previews++
		} else {
			c.Viewers++
		}
		if a.opts.EndOnClose {
			c.Leases++
		}
	}
	if s.feed != nil {
		c.Feeds = 1
	}
	if s.writer != nil {
		c.Writer = &api.ClientRef{ID: s.writer.id, Label: s.writer.label}
	}
	return c
}

func (s *Session) recordingInfo() *api.RecordingInfo {
	r := s.rec.Status()
	return &api.RecordingInfo{Active: r.Active, Path: r.Path, Format: r.Format, Started: r.Started, Segments: len(r.Segments)}
}

// shutdown releases everything when the session is closed.
func (s *Session) shutdown() {
	if s.onShutdown != nil {
		s.onShutdown()
	}
	s.closed = true
	reason := api.EndShutdown
	if s.removed {
		reason = api.EndRemoved
	}
	s.endStreams(reason, nil, false)
	if s.tr != nil {
		s.tr.close()
	}
	for w := range s.waiters {
		w.ch <- api.WaitResult{Outcome: api.OutcomeGone, Seq: s.term.Seq(), InputSeq: s.term.InputSeq()}
		delete(s.waiters, w)
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	for _, ch := range s.endWaiters {
		close(ch)
	}
	s.endWaiters = nil
	s.recWait = nil
	s.term.Close()
}

// Close stops the program at once, ends every stream, and releases the terminal. Calls after Close fail with
// no_session.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		close(s.quit)
		<-s.loopDone
		if s.rec.Active() {
			_, _ = s.rec.Stop(api.RecordEnded)
		}
	})
	return nil
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func errorf(code api.Code, format string, args ...any) *api.Error {
	return api.Errorf(code, format, args...)
}

// fmtEnded is the message of calls that need a running program.
func fmtEnded(id api.ID) string { return fmt.Sprintf("the program of session %s has ended", id) }
