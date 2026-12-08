package session

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/pty"
)

// transport carries a session's bytes: a program on a PTY, or a bridge's feed. Its methods are called on the loop
// goroutine except write, which runs under the session's write lock.
type transport interface {
	// write writes input to the program, checking g right before each chunk where the transport can.
	write(ctx context.Context, p []byte, g pty.Guard) error
	// reply writes the terminal's answers to the program's queries without blocking.
	reply(p []byte)
	resize(cols, rows int)
	// sample reads the PTY's foreground process and line discipline; false when there is no PTY.
	sample() (ptySample, bool)
	// kick asks for a sample soon, after output or input.
	kick()
	// stop starts ending the program; the exit arrives as a transport event.
	stop(grace time.Duration, kill bool, reason api.EndedBy)
	close()
}

// ptySample is what one PTY sample found.
type ptySample struct {
	state sampleState
	tty   *api.TTY
	fg    *api.Foreground
}

func (a ptySample) equal(b ptySample) bool {
	return a.state.ok == b.state.ok && boolPtrEqual(a.state.hidden, b.state.hidden) &&
		a.state.foreground == b.state.foreground && ptrEqual(a.tty, b.tty) && ptrEqual(a.fg, b.fg)
}

func boolPtrEqual(a, b *bool) bool { return ptrEqual(a, b) }

func ptrEqual[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// writeChunk bounds each guarded write, so the guard is checked again between chunks and a stall is noticed per
// chunk.
const writeChunk = 4096

// minSampleGap is the shortest time between two samples a kick causes.
const minSampleGap = 20 * time.Millisecond

// drainWait is how long output may keep flowing after the program ended, from children that still hold the
// terminal, before the PTY is closed.
const drainWait = time.Second

type ptyTransport struct {
	s       *Session
	gen     int
	proc    *pty.Process
	replies chan []byte
	kicks   chan struct{}
	done    chan struct{}
	once    sync.Once

	// readEnded is closed when the reader stopped reading; Freeze waits for it or for a parked Read.
	readEnded chan struct{}
}

// startPTY starts prog on a new PTY of the terminal's size and makes it the session's transport. It runs on the
// loop.
func (s *Session) startPTY(ctx context.Context, prog api.Program) error {
	cols, rows := s.term.Size()
	proc, err := pty.Start(ctx, pty.Spec{
		Argv: prog.Argv, Env: programEnv(s.cfg.Env, prog, s.id), Dir: prog.Dir,
		Size: pty.Size{Cols: uint16(cols), Rows: uint16(rows)},
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return api.Invalid("program.argv", "cannot start %q: %v", prog.Argv[0], err)
		}
		return errorf(api.CodeInternal, "cannot start %q: %v", prog.Argv[0], err)
	}
	s.usePTY(proc)
	s.pid = proc.Pid()
	s.started = s.clock.Now()
	s.ended, s.exit, s.endReason = time.Time{}, nil, ""
	s.state = api.StatePending
	s.sample = sampleState{}
	s.armLimits()
	s.updateState()
	s.changed(api.SectionProcess)
	return nil
}

// usePTY makes a program on a PTY the session's transport and starts reading it. It runs on the loop.
func (s *Session) usePTY(proc *pty.Process) *ptyTransport {
	s.gen++
	t := &ptyTransport{s: s, gen: s.gen, proc: proc, replies: make(chan []byte, 64), kicks: make(chan struct{}, 1),
		done: make(chan struct{}), readEnded: make(chan struct{})}
	s.tr = t
	go t.read()
	go t.writeReplies()
	go t.sampleLoop()
	return t
}

// park waits until the paused reader waits in Read again, with all it read before delivered, or has stopped reading.
func (t *ptyTransport) park(ctx context.Context) error {
	deadline := time.Now().Add(5 * time.Second)
	for !t.proc.Parked() {
		select {
		case <-t.readEnded:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if time.Now().After(deadline) {
			return errorf(api.CodeInternal, "the PTY reader did not settle")
		}
		time.Sleep(time.Millisecond)
	}
	return nil
}

func (t *ptyTransport) send(ev transportEvent) bool {
	select {
	case t.s.events <- ev:
		return true
	case <-t.s.quit:
		return false
	}
}

func (t *ptyTransport) read() {
	defer t.s.guardGoroutine()
	readDone := make(chan struct{})
	go func() {
		// A program's children may hold the terminal after it ended; give their output a moment, then close.
		select {
		case <-t.proc.Done():
		case <-t.done:
			return
		}
		select {
		case <-readDone:
		case <-time.After(drainWait):
			t.proc.Close()
		case <-t.done:
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := t.proc.Read(buf)
		if n > 0 && !t.send(transportEvent{gen: t.gen, output: append([]byte(nil), buf[:n]...)}) {
			close(t.readEnded)
			close(readDone)
			return
		}
		if err != nil {
			break
		}
	}
	// Before Wait, which a paused PTY holds up.
	close(t.readEnded)
	close(readDone)
	st, err := t.proc.Wait()
	exit := exitOf(st)
	if err != nil {
		t.s.log.Warn("collecting the program's status failed", "err", err)
	}
	t.send(transportEvent{gen: t.gen, exit: &exit})
}

// exitOf converts a PTY exit status.
func exitOf(st pty.ExitStatus) api.Exit {
	if st.Signal != 0 {
		return api.Exit{Signal: signalName(st.Signal)}
	}
	code := st.Code
	return api.Exit{Code: &code}
}

func (t *ptyTransport) writeReplies() {
	defer t.s.guardGoroutine()
	for {
		select {
		case p := <-t.replies:
			if _, err := t.proc.Write(p); err != nil {
				return
			}
		case <-t.done:
			return
		}
	}
}

func (t *ptyTransport) reply(p []byte) {
	select {
	case t.replies <- p:
	default:
		t.s.log.Warn("dropped a reply to the program: it does not read its input")
	}
}

// sampleLoop samples the PTY on a fixed cadence and soon after kicks. It polls the operating system, so it runs on
// real time rather than the session's clock.
func (t *ptyTransport) sampleLoop() {
	defer t.s.guardGoroutine()
	tick := time.NewTicker(t.s.cfg.SampleInterval)
	defer tick.Stop()
	var last ptySample
	var lastAt time.Time
	for {
		select {
		case <-tick.C:
		case <-t.kicks:
			if gap := time.Since(lastAt); gap < minSampleGap {
				select {
				case <-time.After(minSampleGap - gap):
				case <-t.done:
					return
				}
			}
		case <-t.done:
			return
		}
		lastAt = time.Now()
		p, ok := t.sample()
		if !ok || p.equal(last) {
			continue
		}
		last = p
		if !t.send(transportEvent{gen: t.gen, sample: &p}) {
			return
		}
	}
}

func (t *ptyTransport) sample() (ptySample, bool) {
	st, err := t.proc.Sample()
	if err != nil {
		return ptySample{}, false
	}
	p := ptySample{state: sampleState{ok: true}}
	if st.Fields&pty.FieldModes != 0 {
		h := st.Hidden()
		p.state.hidden = &h
		p.tty = &api.TTY{Canonical: st.Canonical, Echo: st.Echo}
	}
	if st.Fields&pty.FieldForeground != 0 {
		p.state.foreground = st.Foreground
		p.fg = &api.Foreground{Pgid: st.Foreground}
		if st.Fields&pty.FieldName != 0 {
			p.fg.Name = st.Name
		}
	}
	return p, true
}

func (t *ptyTransport) kick() {
	select {
	case t.kicks <- struct{}{}:
	default:
	}
}

func (t *ptyTransport) write(ctx context.Context, p []byte, g pty.Guard) error {
	for len(p) > 0 {
		chunk := p[:min(len(p), writeChunk)]
		wctx, cancel := context.WithCancel(ctx)
		var stalled atomic.Bool
		timer := t.s.clock.AfterFunc(t.s.cfg.StallTimeout, func() { stalled.Store(true); cancel() })
		n, err := t.proc.WriteGuarded(wctx, chunk, g)
		timer.Stop()
		cancel()
		p = p[n:]
		if err == nil {
			continue
		}
		var ge *pty.GuardError
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case stalled.Load():
			return errorf(api.CodeStalled, "the program did not read its input for %v", t.s.cfg.StallTimeout)
		case errors.As(err, &ge):
			name := "foreground_pgid"
			if ge.Guard.EchoOff && (ge.Sample.Fields&pty.FieldModes == 0 || ge.Sample.Echo) {
				name = "hidden_input"
			}
			return guardError(name, "%s", ge.Reason)
		case errors.Is(err, errors.ErrUnsupported):
			return errorf(api.CodeUnsupported, "%v", err)
		default:
			return errorf(api.CodeEnded, "writing to the program failed: %v", err)
		}
	}
	return nil
}

func (t *ptyTransport) resize(cols, rows int) {
	if err := t.proc.Resize(pty.Size{Cols: uint16(cols), Rows: uint16(rows)}); err != nil {
		t.s.log.Debug("resizing the PTY failed", "err", err)
	}
}

func (t *ptyTransport) stop(grace time.Duration, kill bool, _ api.EndedBy) {
	go func() {
		if kill {
			_ = t.proc.Kill()
			return
		}
		_, _ = t.proc.Stop(context.Background(), grace)
	}()
}

func (t *ptyTransport) close() {
	t.once.Do(func() {
		close(t.done)
		select {
		case <-t.proc.Done():
		default:
			_ = t.proc.Kill()
		}
		_ = t.proc.Close()
	})
}

// guardError is the error of a Require guard that refused.
func guardError(guard, format string, args ...any) *api.Error {
	e := errorf(api.CodeGuard, format, args...)
	e.Guard = guard
	return e
}
