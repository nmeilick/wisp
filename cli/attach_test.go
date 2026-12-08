package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	wterm "github.com/nmeilick/wisp/term"
	"github.com/nmeilick/wisp/wisptest"
)

// fakeTerm is a terminal whose keys come from a pipe and whose screen is a buffer.
type fakeTerm struct {
	keys    *io.PipeReader
	type_   *io.PipeWriter
	mu      sync.Mutex
	screen  bytes.Buffer
	raw     int
	restore int
}

func newFakeTerm() *fakeTerm {
	r, w := io.Pipe()
	return &fakeTerm{keys: r, type_: w}
}

func (f *fakeTerm) Read(p []byte) (int, error) { return f.keys.Read(p) }
func (f *fakeTerm) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.screen.Write(p)
}
func (f *fakeTerm) MakeRaw() (func(), error) {
	f.mu.Lock()
	f.raw++
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		f.restore++
		f.mu.Unlock()
	}, nil
}
func (f *fakeTerm) Size() (int, int, error) { return 90, 30, nil }
func (f *fakeTerm) Resized() (<-chan struct{}, func()) {
	return make(chan struct{}), func() {}
}
func (f *fakeTerm) Name() string { return "fake" }
func (f *fakeTerm) shown() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.screen.String()
}

func TestAttachTypesAndDetaches(t *testing.T) {
	h := newHarness(t)
	sc := h.start("a")
	sc.Print("hello")
	term := newFakeTerm()
	term.screen.WriteString("shell 1\r\nshell 2\r\n")
	h.term = term
	done := make(chan out, 1)
	go func() { done <- h.run("attach", "a", "--raw", "-k", "^B") }()
	eventually(t, "the redraw", func() bool { return strings.Contains(term.shown(), "hello") })
	if info := sc.Info(); info.Terminal.Cols != 90 || info.Terminal.Rows != 30 {
		t.Fatalf("the writer did not size the session: %dx%d", info.Terminal.Cols, info.Terminal.Rows)
	}
	_, _ = term.type_.Write([]byte("ls\r"))
	eventually(t, "the typed keys", func() bool { return string(sc.Typed()) == "ls\r" })
	sc.Print(" world")
	eventually(t, "live output", func() bool { return strings.Contains(term.shown(), " world") })
	_, _ = term.type_.Write([]byte{0x02})
	r := <-done
	if r.code != 0 || !strings.Contains(r.stderr, "detached") {
		t.Fatalf("detach: %+v", r)
	}
	if term.raw != 1 || term.restore != 1 {
		t.Fatalf("raw mode %d, restored %d", term.raw, term.restore)
	}
	if !strings.Contains(term.shown(), "\x1b[<99u\x1b[=0;1u") {
		t.Fatalf("the reset does not clear the whole kitty keyboard stack: %q", term.shown())
	}
	// What the terminal showed, down to the cursor, went into its scrollback above the session.
	vt, err := wterm.New(wterm.Options{Cols: 90, Rows: 30})
	if err != nil {
		t.Fatal(err)
	}
	defer vt.Close()
	if err := vt.Write([]byte(term.shown())); err != nil {
		t.Fatal(err)
	}
	scr, err := vt.Screen(api.ViewSpec{Scrollback: true})
	if err != nil || !strings.HasPrefix(scr.Text, "shell 1\nshell 2\n\nhello") {
		t.Fatalf("the shell's rows are not in the scrollback (%v):\n%s", err, scr.Text)
	}
}

func TestDrawnAttachTypesAndDetaches(t *testing.T) {
	h := newHarness(t)
	sc := h.start("a")
	sc.Print("hello")
	term := newFakeTerm()
	h.term = term
	done := make(chan out, 1)
	go func() { done <- h.run("attach", "a", "--menu", "off") }()
	eventually(t, "the drawn screen", func() bool { return strings.Contains(term.shown(), "hello") })
	eventually(t, "the writer", func() bool { c := sc.Info().Clients; return c != nil && c.Writer != nil })
	_, _ = term.type_.Write([]byte("ls\r"))
	eventually(t, "the typed keys", func() bool { return string(sc.Typed()) == "ls\r" })
	_, _ = term.type_.Write([]byte{0x11})
	if r := <-done; r.code != 0 {
		t.Fatalf("detach: %+v", r)
	}
	go func() { done <- h.run("attach", "a") }()
	eventually(t, "the writer again", func() bool { c := sc.Info().Clients; return c != nil && c.Writer != nil })
	sc.Exit(3)
	if r := <-done; r.code != 3 {
		t.Fatalf("a drawn attach ends with the program's code: %+v", r)
	}
}

func TestDrawnAttachKeepsLogLinesOffTheTerminal(t *testing.T) {
	h := newHarness(t)
	sc := h.start("a")
	// The assistant extension's events stream fails, which its runtime logs as a warning.
	h.wrap = &failingEvents{Service: h.svc}
	term := newFakeTerm()
	h.term = term
	done := make(chan out, 1)
	go func() { done <- h.run("attach", "a", "-vv") }()
	eventually(t, "the writer", func() bool { c := sc.Info().Clients; return c != nil && c.Writer != nil })
	sc.Exit(3)
	r := <-done
	if r.code != 3 {
		t.Fatalf("exit: %+v", r)
	}
	// The line about connecting comes before the view takes the terminal.
	logged := strings.Count(r.stderr, "level=") - strings.Count(r.stderr, "msg=connecting")
	if logged > 0 || strings.Contains(term.shown(), "level=") {
		t.Fatalf("a log line reached the terminal:\nstderr %q\nterminal %q", r.stderr, term.shown())
	}
}

func TestAttachEndsWithProgramExitCode(t *testing.T) {
	h := newHarness(t)
	sc := h.start("a")
	term := newFakeTerm()
	h.term = term
	done := make(chan out, 1)
	go func() { done <- h.run("attach", "a", "--raw") }()
	eventually(t, "the writer", func() bool { c := sc.Info().Clients; return c != nil && c.Writer != nil })
	sc.Exit(3)
	if r := <-done; r.code != 3 {
		t.Fatalf("exit: %+v", r)
	}
}

func TestAttachWithoutTerminal(t *testing.T) {
	h := newHarness(t)
	sc := h.start("a")
	sc.Print("seen")
	if r := h.run("attach", "a"); r.code != exitUsage {
		t.Fatalf("a writer outside a terminal: %+v", r)
	}
	done := make(chan out, 1)
	go func() { done <- h.run("attach", "a", "-r") }()
	eventually(t, "the viewer", func() bool { c := sc.Info().Clients; return c != nil && c.Viewers == 1 })
	sc.Print(" more")
	sc.Exit(6)
	if r := <-done; r.code != 6 || !strings.Contains(r.stdout, "seen more") {
		t.Fatalf("viewer: %+v", r)
	}
}

func TestDetacher(t *testing.T) {
	for _, tc := range []struct {
		key    byte
		in     []string
		fwd    string
		detach bool
	}{
		{0x11, []string{"ab\x11c"}, "ab", true},
		{0x11, []string{"a\x1b[113;5u"}, "a", true},
		{0x11, []string{"\x1b[113;69:1u"}, "", true},
		{0x1d, []string{"\x1b[27;5;93~"}, "", true},
		{0x11, []string{"a\x1b[113;", "5u"}, "a", true},
		{0x11, []string{"\x1b[113;5:3u\x1b[113;7u\x1b[A"}, "\x1b[113;7u\x1b[A", false},
		{0x11, []string{"\x1b[200~x\x11y\x1b[201~"}, "\x1b[200~x\x11y\x1b[201~", false},
		{'q', []string{"\x1b[113;5u"}, "\x1b[113;5u", false},
		{0x11, []string{"\x1b[200~x\x1b[2", "01~\x11"}, "\x1b[200~x\x1b[201~", true},
		{'q', []string{"\x1b[20", "0~q\x1b[201~"}, "\x1b[200~q\x1b[201~", false},
		{0x11, []string{"\x1b["}, "\x1b[", false},
		{0x11, []string{"\x1b"}, "\x1b", false},
	} {
		d := detacher{key: tc.key}
		var fwd string
		var hit bool
		for _, in := range tc.in {
			f, h := d.feed([]byte(in))
			fwd += string(f)
			if hit = h; hit {
				break
			}
		}
		if fwd != tc.fwd || hit != tc.detach {
			t.Errorf("%q with key %#x: forwarded %q detach %v, want %q %v", tc.in, tc.key, fwd, hit, tc.fwd, tc.detach)
		}
	}
}

func TestCancelledPromptLeavesKeysForTheNextReader(t *testing.T) {
	term := newFakeTerm()
	a := newApp(Config{Terminal: term})
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.promptLine(gone, "first: ", true); err == nil {
		t.Fatal("a cancelled prompt answered")
	}
	got := make(chan string, 1)
	go func() {
		line, _ := a.promptLine(context.Background(), "second: ", true)
		got <- line
	}()
	_, _ = term.type_.Write([]byte("ab\r"))
	select {
	case line := <-got:
		if line != "ab" {
			t.Fatalf("the second prompt read %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled prompt's read took the keys")
	}
}

// failingEvents fails every events stream after the first, the drawn view's own.
type failingEvents struct {
	*wisptest.Service
	mu    sync.Mutex
	calls int
}

func (f *failingEvents) Events(ctx context.Context, filter api.EventFilter) (wisp.EventStream, error) {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	if n > 1 {
		return nil, api.Errorf(api.CodeUnavailable, "the events stream is down")
	}
	return f.Service.Events(ctx, filter)
}
