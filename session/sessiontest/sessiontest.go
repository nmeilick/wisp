// Package sessiontest drives in-process sessions in tests: a manual clock, and a fake program that runs behind a
// bridge session's feed, so tests need no PTY and run on every platform.
package sessiontest

import (
	"bytes"
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session"
	"github.com/nmeilick/wisp/stream"
)

// Clock is a session.Clock that moves only when Advance is called. Timers whose time has come run in their own
// goroutines, as with time.AfterFunc.
type Clock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*timer
}

// NewClock returns a clock that starts at start.
func NewClock(start time.Time) *Clock { return &Clock{now: start} }

// Now returns the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// AfterFunc calls f once the clock has advanced by d; a d of zero or less calls it at once.
func (c *Clock) AfterFunc(d time.Duration, f func()) stream.Timer {
	c.mu.Lock()
	t := &timer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	if d <= 0 {
		c.Advance(0)
	}
	return t
}

// Advance moves the clock forward and runs the timers that are due.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*timer
	kept := c.timers[:0]
	for _, t := range c.timers {
		if !t.at.After(c.now) {
			due = append(due, t)
		} else {
			kept = append(kept, t)
		}
	}
	c.timers = kept
	c.mu.Unlock()
	sort.Slice(due, func(i, j int) bool { return due[i].at.Before(due[j].at) })
	for _, t := range due {
		go t.f()
	}
}

type timer struct {
	c  *Clock
	at time.Time
	f  func()
}

func (t *timer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	for i, x := range t.c.timers {
		if x == t {
			t.c.timers = append(t.c.timers[:i], t.c.timers[i+1:]...)
			return true
		}
	}
	return false
}

func (t *timer) Reset(d time.Duration) bool {
	active := t.Stop()
	t.c.mu.Lock()
	t.at = t.c.now.Add(d)
	t.c.timers = append(t.c.timers, t)
	t.c.mu.Unlock()
	if d <= 0 {
		t.c.Advance(0)
	}
	return active
}

// Program is a fake program behind a bridge session: what it writes is the session's output, and it reads the
// session's input from the feed.
type Program struct {
	// Session is the bridge session.
	Session *session.Session
	// Feed is the program's feed stream.
	Feed wisp.Feed

	t      testing.TB
	mu     sync.Mutex
	input  bytes.Buffer
	stops  []api.Stop
	sizes  []api.Resized
	end    *api.End
	wake   chan struct{}
	done   chan struct{}
	cancel context.CancelFunc // cuts the current feed's reader off
}

// Start starts a bridge session from cfg (its transport is forced to bridge) and connects a fake program to its
// feed. The session is closed when the test ends.
func Start(t testing.TB, cfg session.Config, o api.FeedOptions) *Program {
	t.Helper()
	cfg.Spec.Transport = api.TransportBridge
	ctx := context.Background()
	s, err := session.New(ctx, cfg)
	if err != nil {
		t.Fatalf("starting the session: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	p := &Program{Session: s, t: t, wake: make(chan struct{}, 1)}
	p.Connect(o)
	return p
}

// Connect opens a new feed, as a program that reconnects after its feed dropped.
func (p *Program) Connect(o api.FeedOptions) {
	p.t.Helper()
	f, err := p.Session.Feed(context.Background(), o)
	if err != nil {
		p.t.Fatalf("opening the feed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.t.Cleanup(cancel)
	p.mu.Lock()
	p.Feed, p.end, p.done, p.cancel = f, nil, make(chan struct{}), cancel
	done := p.done
	p.mu.Unlock()
	go p.read(ctx, f, done)
}

func (p *Program) read(ctx context.Context, f wisp.Feed, done chan struct{}) {
	defer close(done)
	for {
		fr, err := f.Recv(ctx)
		if err != nil {
			return
		}
		p.mu.Lock()
		switch fr := fr.(type) {
		case api.Input:
			p.input.Write(fr.Data)
		case api.Stop:
			p.stops = append(p.stops, fr)
		case api.Resized:
			p.sizes = append(p.sizes, fr)
		case api.End:
			p.end = &fr
		}
		p.mu.Unlock()
		select {
		case p.wake <- struct{}{}:
		default:
		}
		if _, ok := fr.(api.End); ok {
			return
		}
	}
}

// Write sends output, as the program printing it.
func (p *Program) Write(s string) {
	p.t.Helper()
	if err := p.Feed.Send(context.Background(), api.Output{Data: []byte(s)}); err != nil {
		p.t.Fatalf("writing output: %v", err)
	}
}

// SetTTY reports the program's line discipline; echo off with canonical mode on is hidden input.
func (p *Program) SetTTY(tty api.TTY) {
	p.t.Helper()
	if err := p.Feed.Send(context.Background(), api.FeedState{TTY: &tty}); err != nil {
		p.t.Fatalf("sending state: %v", err)
	}
}

// Exit ends the program with code.
func (p *Program) Exit(code int) {
	p.t.Helper()
	if err := p.Feed.Send(context.Background(), api.Exited{Exit: api.Exit{Code: &code}}); err != nil {
		p.t.Fatalf("sending the exit: %v", err)
	}
}

// Drop cuts the feed off without a close frame, as a lost connection does, and returns once the session has seen
// the drop.
func (p *Program) Drop() {
	p.t.Helper()
	p.mu.Lock()
	cancel, done := p.cancel, p.done
	p.mu.Unlock()
	cancel()
	<-done
	WaitFor(p.t, 10*time.Second, "the feed to drop", func() bool {
		c, err := p.Session.Clients(context.Background())
		if err != nil {
			return true
		}
		for _, ci := range c {
			if ci.Stream == api.StreamFeed {
				return false
			}
		}
		return true
	})
}

// Input returns everything the program has read so far.
func (p *Program) Input() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.input.String()
}

// Stops returns the stop requests the program received.
func (p *Program) Stops() []api.Stop {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]api.Stop(nil), p.stops...)
}

// Ended returns the feed's end frame once it arrived.
func (p *Program) Ended() *api.End {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.end
}

// WaitFor polls until cond holds, failing the test after timeout.
func WaitFor(t testing.TB, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// WaitInput waits until the program has read text containing want.
func (p *Program) WaitInput(want string) {
	p.t.Helper()
	WaitFor(p.t, 10*time.Second, "input "+want, func() bool { return bytes.Contains([]byte(p.Input()), []byte(want)) })
}

// WaitState waits until the session reaches state.
func WaitState(t testing.TB, s wisp.Session, state api.State) api.SessionInfo {
	t.Helper()
	var in api.SessionInfo
	WaitFor(t, 10*time.Second, "state "+string(state), func() bool {
		var err error
		in, err = s.Status(context.Background())
		return err == nil && in.Process.State == state
	})
	return in
}
