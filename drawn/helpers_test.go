package drawn

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/term"
)

// memTerm is a terminal in memory: what the view writes is replayed on a terminal engine, so tests read the screen
// the person would see, and cursor position requests are answered from that engine.
type memTerm struct {
	t *testing.T

	mu      sync.Mutex
	vt      *term.Terminal
	cols    int
	rows    int
	written bytes.Buffer
	in      chan []byte
	closed  chan struct{}
	once    sync.Once
	resized chan struct{}
	raw     bool
	noCPR   bool
}

func newMemTerm(t *testing.T, cols, rows int) *memTerm {
	t.Helper()
	vt, err := term.New(term.Options{Cols: cols, Rows: rows})
	if err != nil {
		t.Fatal(err)
	}
	m := &memTerm{t: t, vt: vt, cols: cols, rows: rows, in: make(chan []byte, 64), closed: make(chan struct{}),
		resized: make(chan struct{}, 1)}
	t.Cleanup(func() { m.close(); vt.Close() })
	return m
}

func (m *memTerm) Read(p []byte) (int, error) {
	select {
	case b := <-m.in:
		return copy(p, b), nil
	case <-m.closed:
		return 0, io.EOF
	}
}

func (m *memTerm) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.written.Write(p)
	rest := p
	for {
		i := bytes.Index(rest, []byte("\x1b[6n"))
		if i < 0 {
			break
		}
		if err := m.vt.Write(rest[:i]); err != nil {
			return 0, err
		}
		rest = rest[i+4:]
		if m.noCPR {
			continue
		}
		scr, err := m.vt.Screen(api.ViewSpec{})
		if err != nil {
			return 0, err
		}
		m.in <- fmt.Appendf(nil, "\x1b[%d;%dR", scr.Cursor.Row, scr.Cursor.Col)
	}
	if err := m.vt.Write(rest); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (m *memTerm) Size() (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cols, m.rows, nil
}

func (m *memTerm) Resized() <-chan struct{} { return m.resized }

func (m *memTerm) Raw() (func() error, error) {
	m.mu.Lock()
	m.raw = true
	m.mu.Unlock()
	return func() error {
		m.mu.Lock()
		m.raw = false
		m.mu.Unlock()
		return nil
	}, nil
}

func (m *memTerm) close() { m.once.Do(func() { close(m.closed) }) }

// typeKeys sends what the person types.
func (m *memTerm) typeKeys(s string) { m.in <- []byte(s) }

func (m *memTerm) resize(cols, rows int) {
	m.mu.Lock()
	m.cols, m.rows = cols, rows
	if err := m.vt.Resize(cols, rows); err != nil {
		m.t.Error(err)
	}
	m.mu.Unlock()
	m.resized <- struct{}{}
}

// cursor returns where the terminal's cursor is.
func (m *memTerm) cursor() api.Cursor {
	m.mu.Lock()
	defer m.mu.Unlock()
	scr, err := m.vt.Screen(api.ViewSpec{})
	if err != nil {
		m.t.Fatal(err)
	}
	return scr.Cursor
}

// screen returns the plain text the terminal shows.
func (m *memTerm) screen() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	scr, err := m.vt.Screen(api.ViewSpec{})
	if err != nil {
		m.t.Fatal(err)
	}
	return scr.Text
}

func (m *memTerm) output() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.written.String()
}

// waitScreen waits until the screen satisfies cond.
func (m *memTerm) waitScreen(what string, cond func(string) bool) string {
	m.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s := m.screen()
		if cond(s) {
			return s
		}
		if time.Now().After(deadline) {
			m.t.Fatalf("the screen never showed %s; it shows:\n%s", what, s)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (m *memTerm) waitText(text string) string {
	m.t.Helper()
	return m.waitScreen(fmt.Sprintf("%q", text), func(s string) bool { return strings.Contains(s, text) })
}

// fixture is a manager with bridge sessions, whose feeds the test drives.
type fixture struct {
	t   *testing.T
	svc *service.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	s, err := service.New(service.Config{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()
	t.Cleanup(func() {
		s.Close()
		<-done
	})
	return &fixture{t: t, svc: s}
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// bridge is a bridge session with its feed: output goes in with print, typed input comes out of typed.
type bridge struct {
	t     *testing.T
	sess  wisp.Session
	feed  wisp.Feed
	mu    sync.Mutex
	typed bytes.Buffer
	sizes []api.Resized
}

func (f *fixture) bridge(spec api.Spec) *bridge {
	f.t.Helper()
	spec.Transport = api.TransportBridge
	s, err := f.svc.Start(ctxT(f.t), spec)
	if err != nil {
		f.t.Fatal(err)
	}
	feed, err := s.Feed(ctxT(f.t), api.FeedOptions{})
	if err != nil {
		f.t.Fatal(err)
	}
	b := &bridge{t: f.t, sess: s, feed: feed}
	go func() {
		for {
			fr, err := feed.Recv(context.Background())
			if err != nil {
				return
			}
			b.mu.Lock()
			switch x := fr.(type) {
			case api.Input:
				b.typed.Write(x.Data)
			case api.Resized:
				b.sizes = append(b.sizes, x)
			}
			b.mu.Unlock()
		}
	}()
	return b
}

func (b *bridge) print(s string) {
	b.t.Helper()
	if err := b.feed.Send(ctxT(b.t), api.Output{Data: []byte(s)}); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bridge) exit(code int) {
	b.t.Helper()
	if err := b.feed.Send(ctxT(b.t), api.Exited{Exit: api.Exit{Code: &code}}); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bridge) waitTyped(want string) {
	b.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		b.mu.Lock()
		got := b.typed.String()
		b.mu.Unlock()
		if strings.Contains(got, want) {
			return
		}
		if time.Now().After(deadline) {
			b.t.Fatalf("the session never got %q; it got %q", want, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (b *bridge) typedNow() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.typed.String()
}

// attach runs a drawn view in the background and returns its result channel.
func attach(t *testing.T, svc wisp.Service, m *memTerm, o Options) <-chan Result {
	t.Helper()
	return attachOn(t, svc, m, o)
}

// attachOn is attach on any terminal.
func attachOn(t *testing.T, svc wisp.Service, m Terminal, o Options) <-chan Result {
	t.Helper()
	if o.Bar == "" && !o.NoBar {
		// Most tests count on the bar's row; those of BarAuto ask for it.
		o.Bar = BarAlways
	}
	out := make(chan Result, 1)
	go func() {
		res, err := Attach(ctxT(t), svc, m, o)
		if err != nil {
			t.Errorf("Attach: %v", err)
		}
		out <- res
	}()
	return out
}

func waitResult(t *testing.T, ch <-chan Result) Result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("the view did not end")
	}
	return Result{}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s never happened", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
