package replica

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/term"
)

// Defaults for Options fields left at zero.
const (
	DefaultMinBackoff = 100 * time.Millisecond
	DefaultMaxBackoff = 5 * time.Second
)

// closeTimeout bounds closing an attach stream that is no longer read.
const closeTimeout = 5 * time.Second

// ErrClosed reports use of a closed Replica.
var ErrClosed = errors.New("replica: closed")

// Options configure a replica. The zero value follows in the preview role with the defaults below.
type Options struct {
	// Role is api.RolePreview (the default), which does not count as a viewer, or api.RoleViewer, which does: a
	// replica standing in for a person watching the session counts as one.
	Role api.AttachRole
	// Label is shown in the session's client list.
	Label string
	// History is how many rows of the session's scrollback each reset brings along.
	History int
	// ScrollbackBytes limits the replica's history in bytes; zero keeps the engine's default.
	ScrollbackBytes int64
	// Limits bound views and waits on the replica; the zero value means api.DefaultLimits.
	Limits api.Limits
	// MinBackoff and MaxBackoff bound the pause before attaching again after the stream dropped; it doubles after
	// every failed attempt. Zero means DefaultMinBackoff and DefaultMaxBackoff.
	MinBackoff, MaxBackoff time.Duration
	// Logger receives diagnostics; nil discards them.
	Logger *slog.Logger
}

func (o *Options) fill() error {
	switch o.Role {
	case "":
		o.Role = api.RolePreview
	case api.RolePreview, api.RoleViewer:
	default:
		return api.Invalid("role", "a replica attaches as viewer or preview, not %q", o.Role)
	}
	if o.History < 0 {
		return api.Invalid("history", "must not be negative")
	}
	if o.Limits == (api.Limits{}) {
		o.Limits = api.DefaultLimits()
	}
	if o.MinBackoff <= 0 {
		o.MinBackoff = DefaultMinBackoff
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = DefaultMaxBackoff
	}
	o.MaxBackoff = max(o.MaxBackoff, o.MinBackoff)
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return nil
}

// Info describes a replica and the session it follows.
type Info struct {
	// Session is the session object from the latest ready frame, that is, as of the replica's latest attach.
	// Sections the attach stream does not update (attention, recording, shell, policy, clients, and the process
	// section apart from the end) keep those values. It shares memory with the replica: treat it as read-only.
	Session api.SessionInfo
	// Terminal is the terminal section of the replica's own picture: size, title, modes, and history.
	Terminal api.TerminalInfo
	// Mode is the picture's modes and line discipline, as a mode frame carries them.
	Mode api.Mode
	// Cursor is the picture's cursor. It can move without changing Seq.
	Cursor api.Cursor
	// Seq is the replica's seq; see the package documentation.
	Seq uint64
	// Offset is the session's output offset up to which the picture has applied the output.
	Offset uint64
	// Ended reports that the program ended; Exit says how, when the stream reported it.
	Ended bool
	Exit  *api.Exit
	// Gone reports that the session was removed.
	Gone bool
	// Resyncs counts pictures rebuilt because the replica fell behind; Reconnects counts attaches after the first.
	Resyncs, Reconnects int
	// Entered counts the rows that entered the picture's primary history (see term.Terminal.Entered); it starts
	// over when the picture is rebuilt.
	Entered int64
}

// Replica is a session's terminal mirrored in the host process. Its methods are safe for concurrent use.
type Replica struct {
	s    wisp.Session
	opts Options
	log  *slog.Logger

	cancel context.CancelFunc
	done   chan struct{}

	mu         sync.Mutex
	t          *term.Terminal // nil only before the first picture and after Close
	gen        uint64         // grows whenever t is replaced
	offset     uint64
	counted    bool // output without offsets was counted since the latest reset, so offset may lag the session's
	ready      api.Ready
	hidden     *bool    // latest hidden_input the stream reported
	tty        *api.TTY // latest line discipline the stream reported
	exit       *api.Exit
	ended      bool
	gone       bool
	resyncs    int
	reconnects int
	changed    chan struct{}
	tick       *time.Timer
	stopped    bool
	stopErr    error
	closed     bool
}

// Follow attaches to s and returns once the replica holds the session's picture. The replica then follows the
// session in the background until the session ends, following fails for good, or Close is called; ctx bounds only
// the attach and the first picture.
func Follow(ctx context.Context, s wisp.Session, o Options) (*Replica, error) {
	if err := o.fill(); err != nil {
		return nil, err
	}
	r := &Replica{
		s: s, opts: o, log: o.Logger.With("session", s.ID()), done: make(chan struct{}),
		changed: make(chan struct{}),
	}
	att, err := s.Attach(ctx, r.attachOptions(nil))
	if err != nil {
		return nil, err
	}
	r.setReady(att.Ready())
	f := &follower{r: r, att: att}
	for !f.installed {
		fr, err := att.Recv(ctx)
		if err == nil {
			if end, ok := fr.(api.End); ok {
				err = endError(end, "the attach stream ended before the first picture")
			} else {
				err = f.apply(ctx, fr)
			}
		}
		if err != nil {
			f.discard()
			closeAttachment(att)
			r.mu.Lock()
			if r.t != nil {
				r.t.Close()
				r.t = nil
			}
			r.mu.Unlock()
			return nil, err
		}
	}
	bg, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.cancel = cancel
	go r.follow(bg, f)
	return r, nil
}

// attachOptions returns the options of an attach that resumes at from, or starts with a reset when from is nil.
// Queries stay in the output: the replica must apply exactly what the session's engine applied, and its replies are
// discarded anyway.
func (r *Replica) attachOptions(from *uint64) api.AttachOptions {
	return api.AttachOptions{
		Role: r.opts.Role, Label: r.opts.Label, History: r.opts.History, From: from, OnSlow: api.OnSlowResync,
		Respawn: true,
	}
}

// setReady records a ready frame: its session object, and the line discipline it reports.
func (r *Replica) setReady(rd api.Ready) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ready = rd
	if si := rd.Session; si != nil {
		if si.Terminal != nil {
			r.hidden = si.Terminal.HiddenInput
		}
		if si.Process != nil {
			r.tty = si.Process.TTY
		}
	}
	if r.t != nil {
		r.t.SetHiddenInput(r.hidden)
		r.t.SetTTY(r.tty)
		if r.ended && rd.Session != nil && rd.Session.Process != nil && rd.Session.Process.State == api.StateRunning {
			// The program started again while the replica was away; the resumed output follows.
			r.restartedLocked()
		}
		r.notifyLocked()
	}
}

// restartedLocked records that the program started again in the same session.
func (r *Replica) restartedLocked() {
	if r.gone {
		return
	}
	r.ended, r.exit = false, nil
	if r.t != nil {
		r.t.Restarted()
	}
}

// newTerminal creates an engine for a reset's picture. Its seqs continue above the current picture's, so seqs of one
// replica keep growing across rebuilds.
func (r *Replica) newTerminal(rs api.Reset) (*term.Terminal, error) {
	start := rs.Seq
	r.mu.Lock()
	if r.t != nil {
		start = max(start, r.t.Seq()+1)
	}
	r.mu.Unlock()
	return term.New(term.Options{
		Cols: rs.Cols, Rows: rs.Rows, ScrollbackBytes: r.opts.ScrollbackBytes, Limits: r.opts.Limits,
		StartSeq: max(start, 1), Logger: r.log,
	})
}

// install makes t the picture, at the reset's output offset.
func (r *Replica) install(t *term.Terminal, rs api.Reset) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		t.Close()
		return
	}
	if r.t != nil {
		r.t.Close()
	}
	r.t = t
	r.gen++
	r.offset, r.counted = rs.Offset, false
	if rs.Resync {
		r.resyncs++
	}
	t.SetHiddenInput(r.hidden)
	t.SetTTY(r.tty)
	if r.ended {
		t.SetEnded()
	}
	r.scheduleTickLocked()
	r.notifyLocked()
}

// notifyLocked wakes everyone waiting for a change.
func (r *Replica) notifyLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// scheduleTickLocked arranges for the engine's Tick at its deadline: output that synchronized output (mode 2026)
// holds back is settled there.
func (r *Replica) scheduleTickLocked() {
	var d time.Time
	if r.t != nil && r.t.Err() == nil {
		d = r.t.Deadline()
	}
	if d.IsZero() {
		if r.tick != nil {
			r.tick.Stop()
		}
		return
	}
	wait := max(time.Until(d), 0)
	if r.tick == nil {
		r.tick = time.AfterFunc(wait, r.onTick)
		return
	}
	r.tick.Reset(wait)
}

func (r *Replica) onTick() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.t == nil {
		return
	}
	seq := r.t.Seq()
	if err := r.t.Tick(); err != nil {
		r.log.Warn("replica engine tick failed", "err", err)
	}
	if r.t.Seq() != seq {
		r.notifyLocked()
	}
	r.scheduleTickLocked()
}

// stop records that following stopped, and why.
func (r *Replica) stop(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	r.stopped, r.stopErr = true, err
	if err != nil && !r.closed {
		r.log.Warn("replica stopped following the session", "err", err)
	}
	r.notifyLocked()
}

// Close stops following and releases the engine. Reads after Close fail with ErrClosed. Close is idempotent.
func (r *Replica) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.mu.Unlock()
	r.cancel()
	<-r.done
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tick != nil {
		r.tick.Stop()
	}
	if r.t != nil {
		r.t.Close()
		r.t = nil
	}
	r.notifyLocked()
	return nil
}

// Done returns a channel that is closed when following stops: the session was removed, following failed for good
// (see Err), or Close was called. The program's end does not stop following, since the session may start it again;
// wait for it with an ended condition or watch Info.Ended.
func (r *Replica) Done() <-chan struct{} { return r.done }

// Err returns the error that stopped following for good. It is nil while the replica follows, after Close, and when
// following stopped because the session was removed (or, on a server that ends attach streams with the program,
// because the program ended).
func (r *Replica) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopErr
}

// Changed returns a channel that is closed at the next change of the picture or of the replica's state after the
// call (output, size, modes, a rebuild, the end, Close). Call it again for the change after that.
func (r *Replica) Changed() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}

// locked runs fn with the lock held and the picture usable.
func (r *Replica) locked(fn func(t *term.Terminal) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.t == nil {
		return ErrClosed
	}
	return fn(r.t)
}

// Screen renders the replica's picture as the view asks. AfterInput is refused with code unsupported.
func (r *Replica) Screen(v api.ViewSpec) (api.Screen, error) {
	if err := checkView(v, ""); err != nil {
		return api.Screen{}, err
	}
	var s api.Screen
	err := r.locked(func(t *term.Terminal) error {
		var err error
		s, err = t.Screen(v)
		return err
	})
	return s, err
}

// Info returns the replica's state and the session object it last received.
func (r *Replica) Info() (Info, error) {
	var in Info
	err := r.locked(func(t *term.Terminal) error {
		ti := t.Info()
		in = Info{
			Terminal: ti.Terminal, Mode: t.Mode(), Cursor: t.Cursor(), Seq: t.Seq(), Offset: r.offset,
			Ended: r.ended, Exit: r.exit, Gone: r.gone, Resyncs: r.resyncs, Reconnects: r.reconnects,
			Entered: t.Entered(),
		}
		if r.ready.Session != nil {
			in.Session = *r.ready.Session
		}
		return nil
	})
	return in, err
}

// Mode returns the picture's modes and line discipline.
func (r *Replica) Mode() (api.Mode, error) {
	var m api.Mode
	err := r.locked(func(t *term.Terminal) error { m = t.Mode(); return nil })
	return m, err
}

// Seq returns the replica's seq (see the package documentation); zero after Close.
func (r *Replica) Seq() uint64 {
	var seq uint64
	_ = r.locked(func(t *term.Terminal) error { seq = t.Seq(); return nil })
	return seq
}

// Offset returns the session's output offset up to which the picture has applied the output.
func (r *Replica) Offset() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.offset
}

// Wait blocks until a condition holds on the replica's picture, the timeout passes, the program ends without any
// condition able to hold, or the session is removed; each of these is a result, as for wisp.Session.Wait. It returns
// an error when the wait cannot start (invalid or unsupported conditions, a closed replica), when ctx is canceled,
// when the replica is closed during the wait, and when following stopped for good (see Err).
//
// The result's seqs are the replica's own, and its view of the session lags by the stream's latency; see the package
// documentation.
func (r *Replica) Wait(ctx context.Context, u api.Until) (api.WaitResult, error) {
	if err := checkUntil(u); err != nil {
		return api.WaitResult{}, err
	}
	timeout := u.Timeout.Std()
	if timeout <= 0 {
		timeout = r.opts.Limits.MaxWait.Std()
	}
	deadline := time.Now().Add(timeout)

	r.mu.Lock()
	if r.closed || r.t == nil {
		r.mu.Unlock()
		return api.WaitResult{}, ErrClosed
	}
	w, err := r.t.Wait(u)
	if err != nil {
		r.mu.Unlock()
		return api.WaitResult{}, err
	}
	gen := r.gen
	for {
		if r.gen != gen {
			// The picture was rebuilt: continue on the new one with the time that remains.
			nu := u
			nu.Timeout = api.Duration(max(time.Until(deadline), time.Millisecond))
			if w, err = r.t.Wait(nu); err != nil {
				r.mu.Unlock()
				return api.WaitResult{}, err
			}
			gen = r.gen
		}
		if res, done := w.Check(); done {
			if r.gone && res.Outcome == api.OutcomeEnded {
				// A removal also ends the replica's program; as on the session, the wait reports the removal.
				res.Outcome = api.OutcomeGone
			}
			r.mu.Unlock()
			return res, nil
		}
		if r.stopErr != nil {
			err := r.stopErr
			r.mu.Unlock()
			return api.WaitResult{}, fmt.Errorf("replica: following stopped: %w", err)
		}
		changed, next := r.changed, w.Deadline()
		if r.t.Err() != nil {
			// A failed engine has nothing to settle; only a new picture or the timeout moves the wait on.
			next = deadline
		}
		r.mu.Unlock()

		timer := time.NewTimer(max(time.Until(next), 0))
		select {
		case <-ctx.Done():
			timer.Stop()
			return api.WaitResult{}, ctx.Err()
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()

		r.mu.Lock()
		if r.closed || r.t == nil {
			r.mu.Unlock()
			return api.WaitResult{}, ErrClosed
		}
	}
}

func unsupported(field, format string, args ...any) error {
	e := api.Errorf(api.CodeUnsupported, format, args...)
	e.Field = field
	return e
}

// checkView refuses views the replica cannot render.
func checkView(v api.ViewSpec, prefix string) error {
	if !v.AfterInput.IsZero() {
		return unsupported(prefix+"after_input", "a replica does not see input; use since with a replica seq")
	}
	return nil
}

// checkUntil refuses conditions the replica cannot evaluate.
func checkUntil(u api.Until) error {
	for i, c := range u.Any {
		leaves := c.All
		if len(leaves) == 0 {
			leaves = []api.Condition{c}
		}
		for j, l := range leaves {
			field := fmt.Sprintf("any[%d]", i)
			if len(c.All) > 0 {
				field += fmt.Sprintf(".all[%d]", j)
			}
			switch {
			case !l.AfterInput.IsZero():
				return unsupported(field+".after_input", "a replica does not see input; wait on the session")
			case l.Alert != "":
				return unsupported(field+".alert", "alerts are kept by the session; wait on the session")
			case l.Foreground != "":
				return unsupported(field+".foreground", "the attach stream does not report the foreground process")
			}
		}
	}
	if u.View != nil {
		return checkView(*u.View, "view.")
	}
	return nil
}
