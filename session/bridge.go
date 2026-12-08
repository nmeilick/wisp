package session

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/pty"
)

// bridge is the transport of a session whose bytes come from its feed stream. Input and resizes wait in the
// session's inbox until the feed reads them, so a feed that reconnects within its grace window loses nothing.
// Replies to the program's queries are not sent: the terminal behind the feed answers them.
type bridge struct {
	s *Session
}

func (b *bridge) write(ctx context.Context, p []byte, _ pty.Guard) error {
	return b.s.inbox.push(ctx, p, b.s.clock, b.s.cfg.StallTimeout)
}

func (b *bridge) reply([]byte) {}

func (b *bridge) resize(cols, rows int) {
	if !b.s.spec.ReadOnly {
		b.s.inbox.setResize(api.Resized{Cols: cols, Rows: rows, Seq: b.s.term.Seq()})
	}
}

func (b *bridge) sample() (ptySample, bool) { return ptySample{}, false }

func (b *bridge) kick() {}

// stop asks the feed's program to end: a stop frame with the reason, after the grace period one with force, and
// after another grace period the bridge ends by itself. Without a feed, or when the feed itself is gone, it ends at
// once.
func (b *bridge) stop(grace time.Duration, kill bool, reason api.EndedBy) {
	s := b.s
	f := s.feed
	if f == nil || kill || reason == api.EndedByFeedClose {
		if f != nil && kill {
			f.ctl.push(api.Stop{Reason: reason, Force: true})
		}
		s.handleExit(api.Exit{})
		return
	}
	f.ctl.push(api.Stop{Reason: reason})
	force := func() {
		_ = s.do(context.Background(), func() {
			if s.feed != nil {
				s.feed.ctl.push(api.Stop{Reason: reason, Force: true})
			}
		})
	}
	ended := make(chan struct{})
	s.endWaiters = append(s.endWaiters, ended)
	go func() {
		for i := range 2 {
			wait := make(chan struct{})
			t := s.clock.AfterFunc(grace, func() { close(wait) })
			select {
			case <-ended:
				t.Stop()
				return
			case <-wait:
			}
			if i == 0 {
				force()
			}
		}
		_ = s.do(context.Background(), func() { s.handleExit(api.Exit{}) })
	}()
}

func (b *bridge) close() {}

// inbox holds what goes to a bridge's feed in order: input, the latest resize, and pongs. Input and resizes are
// for whichever feed reads them; a pong belongs to the feed whose ping it answers.
type inbox struct {
	mu    sync.Mutex
	items []inboxItem
	bytes int           // queued input bytes
	wake  chan struct{} // something to read
	space chan struct{} // input was read
}

type inboxItem struct {
	f     api.Frame
	owner *feed // nil: for any feed
}

// inboxBytes is how much input waits for the feed before writes block.
const inboxBytes = 256 << 10

func newInbox() *inbox {
	return &inbox{wake: make(chan struct{}, 1), space: make(chan struct{}, 1)}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// push queues input, waiting while the inbox is full; it fails with stalled when nothing was read for stall.
func (b *inbox) push(ctx context.Context, p []byte, clock Clock, stall time.Duration) error {
	var stalled chan struct{}
	var timer Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		b.mu.Lock()
		if b.bytes == 0 || b.bytes+len(p) <= inboxBytes {
			b.items = append(b.items, inboxItem{f: api.Input{Data: append([]byte(nil), p...)}})
			b.bytes += len(p)
			b.mu.Unlock()
			signal(b.wake)
			return nil
		}
		b.mu.Unlock()
		if timer == nil {
			stalled = make(chan struct{})
			timer = clock.AfterFunc(stall, func() { close(stalled) })
		}
		select {
		case <-b.space:
			timer.Reset(stall)
		case <-stalled:
			return errorf(api.CodeStalled, "the bridge did not read its input for %v", stall)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// setResize queues a resize, replacing one that is still queued.
func (b *inbox) setResize(r api.Resized) {
	b.mu.Lock()
	replaced := false
	for i, it := range b.items {
		if _, ok := it.f.(api.Resized); ok {
			b.items[i].f = r
			replaced = true
		}
	}
	if !replaced {
		b.items = append(b.items, inboxItem{f: r})
	}
	b.mu.Unlock()
	signal(b.wake)
}

// pushFor queues a frame for one feed, behind everything queued before it.
func (b *inbox) pushFor(f *feed, fr api.Frame) {
	b.mu.Lock()
	b.items = append(b.items, inboxItem{f: fr, owner: f})
	b.mu.Unlock()
	signal(b.wake)
}

// pop takes the next frame for feed f, dropping frames that belonged to earlier feeds.
func (b *inbox) pop(f *feed) (api.Frame, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(b.items) > 0 {
		it := b.items[0]
		b.items[0] = inboxItem{}
		b.items = b.items[1:]
		if it.owner != nil && it.owner != f {
			continue
		}
		if in, ok := it.f.(api.Input); ok {
			b.bytes -= len(in.Data)
			signal(b.space)
		}
		return it.f, true
	}
	return nil, false
}

// ctlq is the unbounded queue of control frames of a feed or lease stream. Its frames are few and small: pongs,
// stops, errors, and the end.
type ctlq struct {
	mu     sync.Mutex
	frames []api.Frame
	ended  bool // the end frame is queued; nothing follows it
	wake   chan struct{}
}

func newCtlq() *ctlq { return &ctlq{wake: make(chan struct{}, 1)} }

func (q *ctlq) push(f api.Frame) {
	q.mu.Lock()
	if q.ended {
		q.mu.Unlock()
		return
	}
	if _, ok := f.(api.End); ok {
		q.ended = true
	}
	q.frames = append(q.frames, f)
	q.mu.Unlock()
	signal(q.wake)
}

func (q *ctlq) pop() (api.Frame, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == 0 {
		return nil, false
	}
	f := q.frames[0]
	q.frames = q.frames[1:]
	return f, true
}

// close ends the queue without an end frame: the stream was cut off.
func (q *ctlq) close() {
	q.mu.Lock()
	q.ended = true
	q.mu.Unlock()
	signal(q.wake)
}

func (q *ctlq) isEnded() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.ended
}

// feed is the feed stream of a bridge session.
type feed struct {
	s       *Session
	id      api.ID
	opts    api.FeedOptions
	ready   api.Ready
	since   time.Time
	release func()
	ctl     *ctlq
	cons    *consumer
	eof     bool // consumer side: the end frame was returned
}

var _ wisp.Feed = (*feed)(nil)

// Feed opens the feed stream of a bridge session; one feed is connected at a time, others fail with busy.
func (s *Session) Feed(ctx context.Context, o api.FeedOptions) (wisp.Feed, error) {
	if err := o.Validate(s.limits); err != nil {
		return nil, err
	}
	release, err := s.admit(api.StreamFeed, "")
	if err != nil {
		return nil, err
	}
	id, err := api.NewID(api.KindClient, nil)
	if err != nil {
		release()
		return nil, err
	}
	f := &feed{s: s, id: id, opts: o, release: release, ctl: newCtlq(), cons: newConsumer()}
	err = s.call(ctx, func() error {
		switch {
		case s.spec.Transport != api.TransportBridge:
			return errorf(api.CodeUnsupported, "only bridge sessions have a feed")
		case !s.running():
			return errorf(api.CodeEnded, "%s", fmtEnded(s.id))
		case s.feed != nil:
			return errorf(api.CodeBusy, "another feed is connected")
		}
		s.feed = f
		s.everFed = true
		s.graceAt = time.Time{}
		f.since = s.clock.Now()
		s.updateState()
		s.changed(api.SectionClients)
		hb := o.Heartbeat
		if hb == 0 {
			hb = api.Duration(api.DefaultHeartbeat)
		}
		info := s.info()
		f.ready = api.Ready{Client: id, Session: &info, Heartbeat: hb}
		return nil
	})
	if err != nil {
		release()
		return nil, err
	}
	signal(s.inbox.wake)
	return f, nil
}

// Ready returns the feed's ready frame.
func (f *feed) Ready() api.Ready { return f.ready }

// Recv returns the next frame for the bridge client: input, resizes, stop requests, pongs, errors, and the end.
// Canceling ctx counts as a dropped feed: the bridge ends after its grace window unless a new feed connects.
func (f *feed) Recv(ctx context.Context) (api.Frame, error) {
	return f.cons.recv(ctx, f.recv)
}

func (f *feed) recv(ctx context.Context) (api.Frame, error) {
	for {
		if ctx.Err() != nil && !f.eof {
			f.eof = true
			f.s.feedDropped(f)
			return nil, ctx.Err()
		}
		if fr, ok := f.ctl.pop(); ok {
			if _, end := fr.(api.End); end {
				f.eof = true
			}
			return fr, nil
		}
		if f.eof {
			return nil, io.EOF
		}
		if f.ctl.isEnded() {
			// Cut off or ended: only its own queued frames remain, and the inbox is for the next feed.
			f.eof = true
			return nil, io.EOF
		}
		if fr, ok := f.s.inbox.pop(f); ok {
			return fr, nil
		}
		select {
		case <-f.ctl.wake:
		case <-f.s.inbox.wake:
		case <-ctx.Done():
		}
	}
}

// Send takes a frame from the bridge client: output, state, exit, marks, pings, and close.
func (f *feed) Send(ctx context.Context, fr api.Frame) error {
	s := f.s
	if err := api.ValidateFrame(api.StreamFeed, fr, s.limits); err != nil {
		f.ctl.push(api.ErrorFrame{Error: api.AsError(err)})
		return nil
	}
	var err error
	switch fr := fr.(type) {
	case api.Output:
		if f.ctl.isEnded() {
			return errorf(api.CodeEnded, "the feed has ended")
		}
		data := append([]byte(nil), fr.Data...)
		err = s.call(ctx, func() error {
			if s.feed != f {
				return errorf(api.CodeEnded, "the feed has ended")
			}
			s.handleOutput(data)
			return nil
		})
	case api.FeedState:
		err = s.call(ctx, func() error { return s.applyFeedState(f, fr) })
	case api.Exited:
		err = s.call(ctx, func() error {
			if s.feed != f {
				return errorf(api.CodeEnded, "the feed has ended")
			}
			e := fr.Exit
			e.EndedBy = ""
			s.handleExit(e)
			return nil
		})
	case api.Mark:
		err = s.call(ctx, func() error { s.clientMark(fr.Label); return nil })
	case api.Ping:
		s.inbox.pushFor(f, api.Pong(fr))
	case api.Close:
		err = s.do(ctx, func() {
			if s.feed != f {
				return
			}
			s.endFeed(api.End{Reason: api.EndClosed})
			s.endBy(api.EndedByFeedClose)
		})
		f.ctl.push(api.End{Reason: api.EndClosed})
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		f.ctl.push(api.ErrorFrame{Error: api.AsError(err)})
	}
	return nil
}

// Close ends the feed with a close frame, which ends the bridge (ended_by feed_close).
func (f *feed) Close(ctx context.Context) error {
	return closeStream(ctx, f.cons, func() bool { return f.eof }, f.Send, f.recv)
}

// consumer serializes the receiving side of a stream: Recv, and the draining in Close, which may run while another
// goroutine waits in Recv.
type consumer struct {
	ch  chan struct{} // holds a token while one side receives
	end *api.Error    // the error of the end frame the receiving side returned
}

func newConsumer() *consumer { return &consumer{ch: make(chan struct{}, 1)} }

// recv runs one Recv through the receiving side.
func (c *consumer) recv(ctx context.Context, recv func(context.Context) (api.Frame, error)) (api.Frame, error) {
	if err := c.lock(ctx); err != nil {
		return nil, err
	}
	defer c.unlock()
	return c.note(recv(ctx))
}

// note keeps the error of an end frame. It runs with the receiving side taken.
func (c *consumer) note(f api.Frame, err error) (api.Frame, error) {
	if e, ok := f.(api.End); ok {
		c.end = e.Error
	}
	return f, err
}

// lock takes the receiving side; it prefers a free side over a canceled ctx, so a Recv with a canceled ctx still
// cuts the stream off.
func (c *consumer) lock(ctx context.Context) error {
	select {
	case c.ch <- struct{}{}:
		return nil
	default:
	}
	select {
	case c.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *consumer) tryLock() bool {
	select {
	case c.ch <- struct{}{}:
		return true
	default:
		return false
	}
}

func (c *consumer) unlock() { <-c.ch }

// closeStream sends close and reads until the end frame, returning its error. When another goroutine waits in Recv,
// that goroutine gets the end frame, and closeStream returns its error once it has. ended reports, on the receiving
// side, whether the end frame was already returned.
func closeStream(ctx context.Context, c *consumer, ended func() bool, send func(context.Context, api.Frame) error,
	recv func(context.Context) (api.Frame, error)) error {
	if c.tryLock() {
		done := ended()
		c.unlock()
		if done {
			return nil
		}
	}
	if err := send(ctx, api.Close{}); err != nil {
		return err
	}
	if err := c.lock(ctx); err != nil {
		return err
	}
	defer c.unlock()
	err := drain(ctx, func(ctx context.Context) (api.Frame, error) { return c.note(recv(ctx)) })
	if err == nil && c.end != nil {
		return c.end
	}
	return err
}

// drain reads frames until the end frame and returns its error.
func drain(ctx context.Context, recv func(context.Context) (api.Frame, error)) error {
	for {
		fr, err := recv(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if e, ok := fr.(api.End); ok {
			if e.Error != nil {
				return e.Error
			}
			return nil
		}
	}
}

// feedDropped handles a feed whose connection dropped: after its grace window the bridge ends.
func (s *Session) feedDropped(f *feed) {
	_ = s.do(context.Background(), func() {
		if s.feed != f {
			return
		}
		s.feed = nil
		f.ctl.close()
		f.release()
		s.changed(api.SectionClients)
		if !s.running() {
			return
		}
		if f.opts.Grace == 0 {
			s.endBy(api.EndedByFeedClose)
			return
		}
		s.graceAt = s.clock.Now().Add(f.opts.Grace.Std())
	})
}

// endFeed ends the connected feed with e. It runs on the loop.
func (s *Session) endFeed(e api.End) {
	f := s.feed
	if f == nil {
		return
	}
	s.feed = nil
	f.ctl.push(e)
	f.release()
	s.changed(api.SectionClients)
}

// applyFeedState records the terminal state a bridge client reported.
func (s *Session) applyFeedState(f *feed, st api.FeedState) error {
	if s.feed != f {
		return errorf(api.CodeEnded, "the feed has ended")
	}
	if st.TTY != nil {
		s.term.SetTTY(st.TTY)
		hidden := st.TTY.Canonical && !st.TTY.Echo
		s.term.SetHiddenInput(&hidden)
		s.sample = sampleState{ok: true, hidden: &hidden, foreground: s.sample.foreground}
	}
	if st.Foreground != nil {
		s.term.SetForeground(st.Foreground)
		s.sample.foreground = st.Foreground.Pgid
	}
	if st.Title != nil {
		s.feedTitle = st.Title
		s.changed(api.SectionTerminal)
	}
	if st.Dir != nil {
		s.feedDir = st.Dir
		s.changed(api.SectionTerminal)
	}
	s.dispatch(s.takeEvents())
	return nil
}

// lease is a lease stream: heartbeats only, and its end stops the session.
type lease struct {
	s       *Session
	id      api.ID
	label   string
	hb      time.Duration
	ready   api.Ready
	since   time.Time
	release func()
	ctl     *ctlq
	cons    *consumer
	eof     bool
}

var _ wisp.Lease = (*lease)(nil)

// Lease opens a lease stream, which holds a leased session; its end stops the session (ended_by lease).
func (s *Session) Lease(ctx context.Context, o api.LeaseOptions) (wisp.Lease, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	release, err := s.admit(api.StreamLease, "")
	if err != nil {
		return nil, err
	}
	id, err := api.NewID(api.KindClient, nil)
	if err != nil {
		release()
		return nil, err
	}
	hb := o.Heartbeat
	if hb == 0 {
		hb = api.Duration(api.DefaultHeartbeat)
	}
	l := &lease{s: s, id: id, label: o.Label, hb: hb.Std(), release: release, ctl: newCtlq(),
		cons: newConsumer()}
	err = s.call(ctx, func() error {
		if !s.running() {
			return errorf(api.CodeEnded, "%s", fmtEnded(s.id))
		}
		s.leases[id] = l
		l.since = s.clock.Now()
		s.holdLease()
		s.changed(api.SectionClients)
		info := s.info()
		l.ready = api.Ready{Client: id, Session: &info, Heartbeat: hb}
		return nil
	})
	if err != nil {
		release()
		return nil, err
	}
	return l, nil
}

// Ready returns the lease's ready frame.
func (l *lease) Ready() api.Ready { return l.ready }

// Recv returns pongs and, last, the end frame. Canceling ctx cuts the stream off: the session ends after three
// heartbeat intervals, as for a client that stopped sending heartbeats.
func (l *lease) Recv(ctx context.Context) (api.Frame, error) {
	return l.cons.recv(ctx, l.recv)
}

func (l *lease) recv(ctx context.Context) (api.Frame, error) {
	for {
		if fr, ok := l.ctl.pop(); ok {
			if _, end := fr.(api.End); end {
				l.eof = true
			}
			return fr, nil
		}
		if l.eof {
			return nil, io.EOF
		}
		select {
		case <-l.ctl.wake:
		case <-ctx.Done():
			l.eof = true
			l.s.cutOff(func() { l.s.dropLease(l, nil) }, l.hb)
			return nil, ctx.Err()
		}
	}
}

// Send takes pings and close.
func (l *lease) Send(ctx context.Context, fr api.Frame) error {
	if err := api.ValidateFrame(api.StreamLease, fr, l.s.limits); err != nil {
		l.ctl.push(api.ErrorFrame{Error: api.AsError(err)})
		return nil
	}
	switch fr := fr.(type) {
	case api.Ping:
		l.ctl.push(api.Pong(fr))
	case api.Close:
		_ = l.s.do(ctx, func() { l.s.dropLease(l, &api.End{Reason: api.EndClosed}) })
		l.ctl.push(api.End{Reason: api.EndClosed})
	}
	return nil
}

// Close ends the lease, which stops the session.
func (l *lease) Close(ctx context.Context) error {
	return closeStream(ctx, l.cons, func() bool { return l.eof }, l.Send, l.recv)
}

// dropLease ends a lease stream and stops the session. It runs on the loop.
func (s *Session) dropLease(l *lease, e *api.End) {
	if _, ok := s.leases[l.id]; !ok {
		return
	}
	delete(s.leases, l.id)
	if e != nil {
		l.ctl.push(*e)
	}
	l.release()
	s.changed(api.SectionClients)
	s.endBy(api.EndedByLease)
}

// holdLease records that an end-on-close stream holds the session.
func (s *Session) holdLease() {
	s.leaseHeld = true
	s.leaseAt = time.Time{}
	s.updateState()
}

// cutOff handles an end-on-close stream that was cut off without a close: after three heartbeat intervals, as
// heartbeats would decide, drop runs on the loop.
func (s *Session) cutOff(drop func(), hb time.Duration) {
	s.clock.AfterFunc(3*hb, func() { _ = s.do(context.Background(), drop) })
}

// admit asks the configured admission hook for a stream slot.
func (s *Session) admit(kind api.StreamKind, role api.AttachRole) (func(), error) {
	if s.cfg.Admit == nil {
		return func() {}, nil
	}
	release, err := s.cfg.Admit(kind, role)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(release) }, nil
}
