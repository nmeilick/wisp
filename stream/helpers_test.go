package stream

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

// fakeClock runs timers only when Advance moves the time past them.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c      *fakeClock
	at     time.Time
	f      func()
	active bool
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_800_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f, active: true}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.active
	t.active = false
	return was
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.active
	t.at, t.active = t.c.now.Add(d), true
	return was
}

// Advance moves the time forward and runs every timer that comes due, in this goroutine.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var due *fakeTimer
		for _, t := range c.timers {
			if t.active && !t.at.After(c.now) {
				due = t
				break
			}
		}
		if due != nil {
			due.active = false
		}
		c.mu.Unlock()
		if due == nil {
			return
		}
		due.f()
	}
}

// backend is a scripted server-side stream: frames put into out reach the client; frames the client sends arrive
// in in. A close frame makes it end with end{closed}.
type backend struct {
	ready  api.Ready
	out    chan api.Frame
	in     chan api.Frame
	closed chan struct{}
	once   sync.Once
	ended  chan error // Recv's error when its context ended it
}

func newBackend(ready api.Ready) *backend {
	return &backend{ready: ready, out: make(chan api.Frame, 64), in: make(chan api.Frame, 64),
		closed: make(chan struct{}), ended: make(chan error, 1)}
}

func (b *backend) Ready() api.Ready { return b.ready }

func (b *backend) Recv(ctx context.Context) (api.Frame, error) {
	select {
	case f := <-b.out:
		return f, nil
	case <-ctx.Done():
		b.ended <- ctx.Err()
		return nil, ctx.Err()
	}
}

func (b *backend) Send(ctx context.Context, f api.Frame) error {
	b.in <- f
	switch f := f.(type) {
	case api.Close:
		b.out <- api.End{Reason: api.EndClosed}
	case api.Ping:
		b.out <- api.Pong(f)
	}
	return nil
}

func (b *backend) Close(ctx context.Context) error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// eventsBackend has no Send and no Ready, like wisp.EventStream.
type eventsBackend struct{ b *backend }

func (e eventsBackend) Recv(ctx context.Context) (api.Frame, error) { return e.b.Recv(ctx) }
func (e eventsBackend) Close(ctx context.Context) error             { return e.b.Close(ctx) }

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func recvFrame[T api.Frame](t *testing.T, ctx context.Context, c Conn) T {
	t.Helper()
	f, err := Recv(ctx, c, api.ToServer)
	if err != nil {
		t.Fatalf("reading a frame: %v", err)
	}
	v, ok := f.(T)
	if !ok {
		t.Fatalf("got %T %+v, want %T", f, f, *new(T))
	}
	return v
}

func want[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %T", *new(T))
		panic("unreachable")
	}
}

// logSignal is a slog handler that signals each record whose message contains match.
type logSignal struct {
	match string
	ch    chan struct{}
}

func (h logSignal) Enabled(context.Context, slog.Level) bool { return true }
func (h logSignal) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.match) {
		select {
		case h.ch <- struct{}{}:
		default:
		}
	}
	return nil
}
func (h logSignal) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h logSignal) WithGroup(string) slog.Handler      { return h }

// rwc adapts a reader to an io.ReadWriteCloser for decoding tests.
type rwc struct {
	io.Reader
	io.Writer
}

func (rwc) Close() error { return nil }
