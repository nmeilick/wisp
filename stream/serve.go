package stream

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nmeilick/wisp/api"
)

// Backend is the server side of one stream that [Serve] connects to a Conn: wisp.Attachment, wisp.Feed, wisp.Lease,
// wisp.TopicStream, and wisp.EventStream all satisfy it. Recv yields the frames for the client, ending with api.End.
//
// A backend that also has Send (every wisp.Stream) receives each validated client frame, including api.Ping, which
// it answers with api.Pong in order with its output, and api.Close, which it answers by ending with api.End. A
// backend that also has Ready() api.Ready supplies the ready frame.
type Backend interface {
	Recv(ctx context.Context) (api.Frame, error)
	Close(ctx context.Context) error
}

type sender interface {
	Send(ctx context.Context, f api.Frame) error
}

type readier interface {
	Ready() api.Ready
}

// ServeOptions configure [Serve].
type ServeOptions struct {
	// Limits validate client frames; zero means api.DefaultLimits().
	Limits api.Limits
	// Ready is the ready frame for backends that have no Ready method (events streams).
	Ready api.Ready
	// WriteTimeout bounds each write to the client; a client that accepts nothing for this long counts as gone.
	// Zero means one minute.
	WriteTimeout time.Duration
	// EndTimeout bounds writing the end frame when Serve's context is canceled; zero means five seconds.
	EndTimeout time.Duration
	Clock      Clock
	Logger     *slog.Logger
}

// Serve connects a server-side stream to a Conn until the stream ends: it sends the ready frame, forwards every frame
// the backend yields, validates every client frame with api.ValidateFrame for kind, and answers invalid ones with an
// error frame while the stream stays open. After the end frame it closes c. The caller has already opened the
// backend; if that failed, answer with [Refuse] instead.
//
// Closing follows docs/api.md: a close frame from the client goes to the backend, whose end frame Serve forwards
// before closing c. Backends without Send are ended by Serve itself, which then sends end{closed}; Serve also answers
// their pings, after the frames it has already written.
//
// End-on-close streams are those whose ready frame carries heartbeat_ms. For them every client frame counts as a
// heartbeat; after HeartbeatMisses intervals without one Serve closes the backend (which stops the session) and the
// end frame says heartbeat. A dropped connection alone does not end a lease or end-on-close attach: the backend stays
// open until the heartbeat deadline passes or it ends on its own. Feeds are different (docs/api.md section 7.5): a
// dropped connection or missed heartbeats end the feed abruptly, by canceling the backend's Recv, and the backend
// keeps the bridge for its grace window. Streams that are not end-on-close also end abruptly when the connection
// drops. Serve never calls Close on an end-on-close backend it cut off.
//
// Canceling ctx (a server shutdown) cancels the backend's calls, sends end{shutdown} within EndTimeout, and closes c.
// Serve returns nil after it wrote the backend's own end frame or the end frame of a close, ctx's error after a
// shutdown, and the transport error when the connection failed.
func Serve(ctx context.Context, c Conn, kind api.StreamKind, b Backend, o ServeOptions) error {
	s := &server{
		conn:   c,
		kind:   kind,
		b:      b,
		limits: limitsOr(o.Limits),
		ready:  o.Ready,
		wto:    o.WriteTimeout,
		eto:    o.EndTimeout,
		log:    loggerOr(o.Logger),
		dead:   make(chan struct{}),
	}
	if s.wto <= 0 {
		s.wto = time.Minute
	}
	if s.eto <= 0 {
		s.eto = 5 * time.Second
	}
	if r, ok := b.(readier); ok {
		s.ready = r.Ready()
	}
	s.send, _ = b.(sender)
	s.bctx, s.bcancel = context.WithCancel(ctx)
	defer s.bcancel()
	// Writes outlive ctx by EndTimeout, so a shutdown still delivers end{shutdown} but never waits for a full
	// WriteTimeout.
	var wcancel context.CancelFunc
	s.wctx, wcancel = context.WithCancel(context.WithoutCancel(ctx))
	defer wcancel()
	stopWrites := context.AfterFunc(ctx, func() { time.AfterFunc(s.eto, wcancel) })
	defer stopWrites()

	s.endOnClose = s.ready.Heartbeat > 0
	s.dropEnds = kind == api.StreamFeed
	if err := s.write(s.ready); err != nil {
		s.lost(err)
	}
	if s.endOnClose {
		s.wd = NewWatchdog(o.Clock, HeartbeatMisses*s.ready.Heartbeat.Std(), s.heartbeatMissed)
		defer s.wd.Stop()
	}
	// Reads are not tied to ctx: canceling a read would close the transport before the end frame is written.
	// Closing c ends the read loop instead.
	inbound := make(chan struct{})
	go func() {
		defer close(inbound)
		s.readLoop(context.WithoutCancel(ctx))
	}()
	err := s.writeLoop(ctx)
	s.done.Store(true)
	s.bcancel() // a backend Send blocking the read loop must not hold Serve open
	_ = c.Close()
	<-inbound
	return err
}

type server struct {
	conn   Conn
	kind   api.StreamKind
	b      Backend
	send   sender
	limits api.Limits
	ready  api.Ready
	wto    time.Duration
	eto    time.Duration
	log    *slog.Logger

	bctx    context.Context
	bcancel context.CancelFunc
	wctx    context.Context // parent of writes: canceled EndTimeout after a shutdown
	done    atomic.Bool     // the backend ended or Serve returned; client frames no longer reach it

	endOnClose bool
	dropEnds   bool // a dropped connection or missed heartbeats end the backend abruptly (feeds, which have a grace)
	wd         *Watchdog

	deadOnce sync.Once
	dead     chan struct{}
	deadErr  error

	// wmu serializes writes to the client; ended is set once the end frame was written, after which nothing is.
	wmu   sync.Mutex
	ended bool

	// smu serializes calls of the backend's Send (the read loop and a heartbeat close).
	smu sync.Mutex

	mu          sync.Mutex
	closing     api.EndReason // set once a close was started: closed or heartbeat
	aborted     bool          // the backend's calls were canceled to end it
	closeFailed bool          // the close frame could not reach an end-on-close backend; Close it instead
}

// writeLoop forwards the backend's frames until its end frame and writes the end frame.
func (s *server) writeLoop(ctx context.Context) error {
	for {
		f, err := s.b.Recv(s.bctx)
		if err != nil {
			return s.finish(ctx, s.endAfter(ctx, err), false)
		}
		if end, ok := f.(api.End); ok {
			s.mu.Lock()
			if s.closing == api.EndHeartbeat && end.Reason == api.EndClosed {
				end.Reason = api.EndHeartbeat
			}
			s.mu.Unlock()
			return s.finish(ctx, &end, true)
		}
		if s.isDead() {
			continue // keep draining until the backend ends
		}
		if err := s.write(f); err != nil {
			s.lost(err)
		}
	}
}

// endAfter chooses the end frame after the backend's Recv failed, or nil when there is nobody to tell.
func (s *server) endAfter(ctx context.Context, err error) *api.End {
	s.mu.Lock()
	closing, aborted := s.closing, s.aborted
	s.mu.Unlock()
	switch {
	case ctx.Err() != nil:
		return &api.End{Reason: api.EndShutdown}
	case closing != "" && aborted:
		return &api.End{Reason: closing}
	case s.isDead():
		return nil
	case errors.Is(err, io.EOF):
		return &api.End{Reason: api.EndClosed}
	default:
		return &api.End{Reason: api.EndError, Error: api.AsError(err)}
	}
}

// finish writes end (unless nil or the connection is gone) and releases a backend that ended without its own end
// frame.
func (s *server) finish(ctx context.Context, end *api.End, backendEnded bool) error {
	s.mu.Lock()
	closeFailed := s.closeFailed
	s.mu.Unlock()
	s.done.Store(true)
	if !backendEnded && (!s.endOnClose || closeFailed) {
		s.bcancel() // no Send of the read loop may still run when Close does
		// The backend was cut off; Close releases it. End-on-close backends are left alone, since their Close would
		// stop the session, unless a close the client asked for could not reach them.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.eto)
		_ = s.b.Close(cctx)
		cancel()
	}
	if end == nil || s.isDead() {
		s.markEnded()
		if ctx.Err() != nil && !backendEnded {
			return ctx.Err()
		}
		return s.deadErr
	}
	if err := s.writeEnd(*end); err != nil {
		return err
	}
	if ctx.Err() != nil && !backendEnded {
		return ctx.Err()
	}
	return nil
}

// readLoop reads client frames until the connection fails. Every message read counts as a heartbeat, also while
// the backend pushes back.
func (s *server) readLoop(ctx context.Context) {
	for {
		m, err := s.conn.ReadFrame(ctx)
		if err != nil {
			s.lost(err)
			return
		}
		if s.wd != nil {
			s.wd.Kick()
		}
		s.mu.Lock()
		closing := s.closing != ""
		s.mu.Unlock()
		if closing {
			continue
		}
		f, err := Decode(m, api.ToServer)
		if err == nil {
			err = api.ValidateFrame(s.kind, f, s.limits)
		}
		if err != nil {
			s.reject(f, err)
			continue
		}
		switch f := f.(type) {
		case api.Close:
			s.beginClose(api.EndClosed)
			continue
		case api.Ping:
			if s.send == nil {
				if err := s.writeHeld(api.Pong(f)); err != nil {
					s.lost(err)
					return
				}
				continue
			}
		}
		if s.send == nil || s.done.Load() {
			continue
		}
		if err := s.sendBackend(f); err != nil {
			if e, ok := errors.AsType[*api.Error](err); ok {
				s.reject(f, e)
				continue
			}
			if s.bctx.Err() != nil || s.done.Load() {
				return
			}
			s.log.Warn("stream backend refused a frame; ending the stream", "stream", s.kind, "err", err)
			s.abort()
			return
		}
	}
}

// sendBackend passes a frame to the backend. While the backend pushes back, the heartbeat deadline is held: the
// client is not at fault.
func (s *server) sendBackend(f api.Frame) error {
	s.smu.Lock()
	defer s.smu.Unlock()
	if s.wd != nil {
		s.wd.Pause()
		defer s.wd.Resume()
	}
	return s.send.Send(s.bctx, f)
}

func (s *server) reject(f api.Frame, err error) {
	if werr := s.writeHeld(api.ErrorFrame{ID: frameID(f), Error: api.AsError(err)}); werr != nil {
		s.lost(werr)
	}
}

// beginClose ends the backend cleanly: through a close frame when it takes frames, else by canceling it.
func (s *server) beginClose(reason api.EndReason) {
	s.mu.Lock()
	if s.closing != "" {
		s.mu.Unlock()
		return
	}
	s.closing = reason
	s.mu.Unlock()
	if s.send != nil {
		err := s.sendBackend(api.Close{})
		if err == nil || s.bctx.Err() != nil {
			return
		}
		s.mu.Lock()
		s.closeFailed = true
		s.mu.Unlock()
	}
	s.abort()
}

// heartbeatMissed ends an end-on-close stream whose client stopped sending frames: a lease or end-on-close attach
// closes (stopping the session), a feed drops, so the bridge's grace applies.
func (s *server) heartbeatMissed() {
	if s.done.Load() {
		return
	}
	if !s.dropEnds {
		s.beginClose(api.EndHeartbeat)
		return
	}
	s.mu.Lock()
	if s.closing == "" {
		s.closing = api.EndHeartbeat
	}
	s.mu.Unlock()
	s.abort()
}

func (s *server) abort() {
	s.mu.Lock()
	s.aborted = true
	s.mu.Unlock()
	s.bcancel()
}

// lost records that the client connection failed. Streams that are not end-on-close end at once, and so do feeds,
// whose backend applies the bridge's grace; other end-on-close streams wait for their heartbeat deadline.
func (s *server) lost(err error) {
	first := false
	s.deadOnce.Do(func() {
		first = true
		s.deadErr = err
		close(s.dead)
		if !s.endOnClose || s.dropEnds {
			s.abort()
		}
	})
	if first {
		s.log.Debug("stream connection lost", "stream", s.kind, "err", err)
		_ = s.conn.Close()
	}
}

func (s *server) isDead() bool {
	select {
	case <-s.dead:
		return true
	default:
		return false
	}
}

// write sends one frame to the client unless the end frame was already written. Writes are not tied to Serve's
// context, which would close the transport; the write timeout bounds them.
func (s *server) write(f api.Frame) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.ended {
		return nil
	}
	return s.writeLocked(f, s.wto)
}

// writeHeld is write for the read loop: waiting behind the write loop's writes to a slow client does not count
// against the client's heartbeats.
func (s *server) writeHeld(f api.Frame) error {
	if s.wd != nil {
		s.wd.Pause()
		defer s.wd.Resume()
	}
	return s.write(f)
}

func (s *server) writeEnd(end api.End) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.ended {
		return nil
	}
	s.ended = true
	return s.writeLocked(end, s.eto)
}

func (s *server) markEnded() {
	s.wmu.Lock()
	s.ended = true
	s.wmu.Unlock()
}

func (s *server) writeLocked(f api.Frame, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(s.wctx, timeout)
	defer cancel()
	return Send(ctx, s.conn, f)
}

// frameID returns the ID a client frame carries for correlating its error frame, or 0.
func frameID(f api.Frame) uint64 {
	switch f := f.(type) {
	case api.Acquire:
		return f.ID
	case api.Release:
		return f.ID
	case api.Mark:
		return f.ID
	case api.Ping:
		return f.ID
	case api.Call:
		return f.ID
	}
	return 0
}
