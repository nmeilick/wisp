package record

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

// fakeClock moves only when told: Advance fires due timers. After records each wait and, unless manual is set, moves
// the clock by it at once.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	manual bool
	timers []*fakeTimer
	waits  []time.Duration
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	f       func()
	ch      chan time.Time
	stopped bool
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waits = append(c.waits, d)
	ch := make(chan time.Time, 1)
	if c.manual {
		c.timers = append(c.timers, &fakeTimer{c: c, at: c.now.Add(d), ch: ch})
		return ch
	}
	c.now = c.now.Add(d)
	ch <- c.now
	return ch
}

// newWait reports the newest After wait when there were more than n waits and its timer has not fired yet, with the
// number of waits so far. A caller that stopped listening to an After timer leaves it pending, so counting waits
// tells a wait the caller has just asked for from an abandoned one.
func (c *fakeClock) newWait(n int) (time.Duration, int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.waits) <= n {
		return 0, 0, false
	}
	for i := len(c.timers) - 1; i >= 0; i-- {
		if t := c.timers[i]; t.ch != nil {
			return c.waits[len(c.waits)-1], len(c.waits), !t.stopped
		}
	}
	return 0, 0, false
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) Stopper {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakeTimer
	for _, t := range c.timers {
		if !t.stopped && !t.at.After(c.now) {
			t.stopped = true
			due = append(due, t)
		}
	}
	now := c.now
	c.mu.Unlock()
	for _, t := range due {
		if t.ch != nil {
			t.ch <- now
		} else {
			t.f()
		}
	}
}

func readCast(t *testing.T, path string) (Header, []CastEvent) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := NewCastReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var evs []CastEvent
	for {
		ev, err := r.Next()
		if err == io.EOF {
			return r.Header(), evs
		}
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
}

func summary(evs []CastEvent) string {
	var s []string
	for _, ev := range evs {
		s = append(s, ev.Time.String()+" "+ev.Code+" "+ev.Data)
	}
	return strings.Join(s, "\n")
}

func TestRecorderCastFile(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	var ended []api.Recording
	r := New(Config{Dir: dir, Clock: clk, OnEnd: func(rec api.Recording) { ended = append(ended, rec) }})
	if _, err := r.Stop(api.RecordRequest); !errors.Is(err, api.CodeNoRecording) {
		t.Fatalf("stop without a recording: %v", err)
	}
	st, err := r.Start(api.RecordingSpec{Input: true}, StartOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "record-1.cast"); st.Path != want || !st.Active || st.Format != api.RecordCast {
		t.Fatalf("status = %+v, want path %s", st, want)
	}
	if _, err := r.Start(api.RecordingSpec{}, StartOptions{Cols: 80, Rows: 24}); !errors.Is(err, api.CodeBusy) {
		t.Fatalf("second start: %v", err)
	}
	hidden, shown := true, false
	t0 := clk.Now()
	r.Feed(api.Redraw{Data: []byte("$ "), Time: t0})
	// A line typed at a prompt is recorded once its echo shows it was not hidden.
	r.Feed(api.Input{Data: []byte("sudo ls"), Time: t0.Add(time.Second)})
	r.Feed(api.Output{Data: []byte("sudo ls"), Time: t0.Add(time.Second)})
	r.Feed(api.Input{Data: []byte("\r"), Time: t0.Add(time.Second)})
	r.Feed(api.Mode{HiddenInput: &hidden})
	r.Feed(api.Input{Data: []byte("hunter2\r"), Time: t0.Add(2 * time.Second)})
	r.Feed(api.Mode{HiddenInput: &shown})
	r.Feed(api.Output{Data: []byte("ok\r\n"), Time: t0.Add(3 * time.Second)})
	r.Feed(api.Marked{Label: "done", At: t0.Add(4 * time.Second), Source: api.MarkProgram})
	r.Feed(api.CommandMark{Phase: api.CommandEnd, N: 1, At: t0.Add(4 * time.Second)})
	clk.Advance(5 * time.Second)
	r.Feed(api.Resized{Cols: 100, Rows: 30})
	code := 0
	r.Feed(api.Exited{Exit: api.Exit{Code: &code}})
	r.Feed(api.Output{Data: []byte("after the end")})

	if len(ended) != 1 || ended[0].Reason != api.RecordEnded || ended[0].Active || len(ended[0].Segments) != 1 {
		t.Fatalf("OnEnd got %+v", ended)
	}
	h, evs := readCast(t, st.Path)
	if h.Width != 80 || h.Height != 24 || h.Env["TERM"] != "xterm-256color" || !h.Timestamp.Equal(t0) {
		t.Fatalf("header = %+v", h)
	}
	want := "0s o $ \n1s o sudo ls\n1s i sudo ls\n1s i \r\n2s m secret: $ sudo ls\n2s i hunter2\r\n3s o ok\r\n\n4s m done\n5s r 100x30"
	if got := summary(evs); got != want {
		t.Fatalf("events:\n%s\nwant:\n%s", got, want)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(st.Path)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, %v", fi.Mode(), err)
		}
	}
	seg := r.Status().Segments[0]
	if fi, _ := os.Stat(st.Path); seg.Path != st.Path || seg.Bytes != fi.Size() || seg.Reason != api.RecordEnded {
		t.Fatalf("segment = %+v", seg)
	}
}

func TestRecorderLeavesInputOutOfCastsUnlessAsked(t *testing.T) {
	r := New(Config{Dir: t.TempDir(), Clock: newFakeClock()})
	st, err := r.Start(api.RecordingSpec{}, StartOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	r.Feed(api.Input{Data: []byte("x")})
	r.Feed(Secret{})
	r.Feed(api.Output{Data: []byte("y")})
	if _, err := r.Stop(api.RecordRequest); err != nil {
		t.Fatal(err)
	}
	if _, evs := readCast(t, st.Path); summary(evs) != "0s o y" {
		t.Fatalf("events: %s", summary(evs))
	}
}

func TestRecorderRotation(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	var segs []api.Segment
	r := New(Config{Dir: dir, Clock: clk, OnSegment: func(s api.Segment) { segs = append(segs, s) }})
	// A file left from an earlier recording keeps its name: numbering skips it.
	if err := os.WriteFile(filepath.Join(dir, "record-1.cast"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := r.Start(api.RecordingSpec{RotateBytes: 150}, StartOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(st.Path) != "record-2.cast" {
		t.Fatalf("first path %s", st.Path)
	}
	for range 3 {
		clk.Advance(time.Second)
		r.Feed(api.Output{Data: []byte(strings.Repeat("a", 60) + "\xe2\x82")}) // the euro sign completes in the next file
		r.Feed(api.Output{Data: []byte("\xac")})
	}
	rot, err := r.Rotate()
	if err != nil {
		t.Fatal(err)
	}
	if rot.Previous == nil || rot.Previous.Reason != api.RecordRotate || rot.SealError != "" {
		t.Fatalf("rotate answer = %+v", rot)
	}
	final, err := r.Stop(api.RecordRequest)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var text strings.Builder
	for _, s := range final.Segments {
		names = append(names, filepath.Base(s.Path)+":"+string(s.Reason))
		h, evs := readCast(t, s.Path)
		if h.Width != 80 {
			t.Fatalf("%s header %+v", s.Path, h)
		}
		for _, ev := range evs {
			text.WriteString(ev.Data)
		}
	}
	// Each 60-byte line pushes a file past 150 bytes, and the explicit rotation adds one more segment.
	want := []string{"record-2.cast:rotate", "record-3.cast:rotate", "record-4.cast:rotate", "record-5.cast:rotate", "record-6.cast:request"}
	if !slices.Equal(names, want) {
		t.Fatalf("segments %v, want %v", names, want)
	}
	if text.String() != strings.Repeat(strings.Repeat("a", 60)+"€", 3) {
		t.Fatalf("text %q", text.String())
	}
	if len(segs) != 5 {
		t.Fatalf("OnSegment calls %d", len(segs))
	}
}

func TestRecorderTimeLimits(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	ended := make(chan api.Recording, 1)
	r := New(Config{Dir: dir, Clock: clk, OnEnd: func(rec api.Recording) { ended <- rec }})
	spec := api.RecordingSpec{Max: api.Duration(25 * time.Second)}
	if _, err := r.Start(spec, StartOptions{Cols: 80, Rows: 24, RotateEvery: 10 * time.Second}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		clk.Advance(10 * time.Second)
	}
	rec := <-ended
	var reasons []string
	for _, s := range rec.Segments {
		reasons = append(reasons, filepath.Base(s.Path)+":"+string(s.Reason))
	}
	want := []string{"record-1.cast:rotate", "record-2.cast:rotate", "record-3.cast:max"}
	if rec.Reason != api.RecordMax || !slices.Equal(reasons, want) {
		t.Fatalf("ended %s with %v, want max with %v", rec.Reason, reasons, want)
	}
}

// TestRecorderSizeCap checks that a recording ends at the size cap with reason limit and a mark.
func TestRecorderSizeCap(t *testing.T) {
	ended := make(chan api.Recording, 1)
	r := New(Config{Dir: t.TempDir(), Clock: newFakeClock(), MaxBytes: 200, OnEnd: func(rec api.Recording) { ended <- rec }})
	if _, err := r.Start(api.RecordingSpec{}, StartOptions{Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	for r.Active() {
		r.Feed(api.Output{Data: []byte("0123456789")})
	}
	rec := <-ended
	if rec.Reason != api.RecordLimit || rec.Segments[0].Bytes < 200 {
		t.Fatalf("ended %+v", rec)
	}
	if data, err := os.ReadFile(rec.Segments[0].Path); err != nil || !strings.Contains(string(data), LimitMarkLabel) {
		t.Fatalf("the recording does not end with the limit's mark: %v\n%s", err, data)
	}
}

func TestRecorderPathPolicy(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	r := New(Config{Dir: dir, Clock: newFakeClock()})
	opts := StartOptions{Cols: 80, Rows: 24}
	start := func(path string, allow bool) (api.Recording, error) {
		o := opts
		o.AllowOutside = allow
		st, err := r.Start(api.RecordingSpec{Path: path}, o)
		if err == nil {
			_, _ = r.Stop(api.RecordRequest)
		}
		return st, err
	}
	if _, err := start(filepath.Join(outside, "x.cast"), false); !errors.Is(err, api.CodeForbidden) {
		t.Fatalf("outside without permission: %v", err)
	}
	if _, err := start(filepath.Join(dir, "..", filepath.Base(outside), "x.cast"), false); !errors.Is(err, api.CodeForbidden) {
		t.Fatalf("dot-dot escape: %v", err)
	}
	if _, err := start("relative.cast", true); !errors.Is(err, api.CodeBadRequest) {
		t.Fatalf("relative path: %v", err)
	}
	if st, err := start(filepath.Join(dir, "mine.cast"), false); err != nil || st.Path != filepath.Join(dir, "mine.cast") {
		t.Fatalf("inside: %+v, %v", st, err)
	}
	// Inside the recording directory, which needs no record.file, an existing recording is never emptied.
	for _, allow := range []bool{false, true} {
		if _, err := start(filepath.Join(dir, "mine.cast"), allow); !errors.Is(err, api.CodeExists) {
			t.Fatalf("an existing file inside (allow outside %v): %v", allow, err)
		}
	}
	if st, err := start(filepath.Join(outside, "x.cast"), true); err != nil || st.Path != filepath.Join(outside, "x.cast") {
		t.Fatalf("outside with permission: %+v, %v", st, err)
	}
	// An existing file of the user's is replaced.
	if _, err := start(filepath.Join(outside, "x.cast"), true); err != nil {
		t.Fatalf("replacing: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "sub", "out")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if _, err := start(filepath.Join(dir, "sub", "out", "y.cast"), false); err == nil {
		t.Fatal("a symbolic link led a recording out of the recording directory")
	}
	if _, err := os.Stat(filepath.Join(outside, "y.cast")); err == nil {
		t.Fatal("the file was created outside")
	}
	if err := os.Symlink(filepath.Join(dir, "mine.cast"), filepath.Join(dir, "link.cast")); err != nil {
		t.Fatal(err)
	}
	if _, err := start(filepath.Join(dir, "link.cast"), false); !errors.Is(err, api.CodeExists) {
		t.Fatalf("existing symbolic link: %v", err)
	}
}

func TestRecorderTraceFile(t *testing.T) {
	clk := newFakeClock()
	r := New(Config{Dir: t.TempDir(), Clock: clk})
	hidden := true
	r.Feed(api.Mode{HiddenInput: &hidden}) // before the start: ignored
	st, err := r.Start(api.RecordingSpec{Format: api.RecordTrace}, StartOptions{Cols: 80, Rows: 24, Name: "build"})
	if err != nil {
		t.Fatal(err)
	}
	t0 := clk.Now()
	r.Feed(api.Input{Data: []byte("make"), Time: t0.Add(time.Millisecond)})
	r.Feed(api.Output{Data: []byte("\x1b[1mmake\x1b[m"), Time: t0.Add(time.Millisecond)})
	r.Feed(api.Input{Data: []byte("\r"), Time: t0.Add(time.Millisecond)})
	// A command line cut mid-character must not fail the recording.
	r.Feed(api.CommandMark{Phase: api.CommandStart, N: 1, Line: "make \xe2\x82", Offset: 5, At: t0.Add(2 * time.Millisecond)})
	r.Feed(api.Mode{HiddenInput: &hidden})
	r.Feed(api.Input{Data: []byte("secret\r"), Time: t0.Add(3 * time.Millisecond)})
	code := 2
	clk.Advance(time.Second)
	r.Feed(api.Exited{Exit: api.Exit{Code: &code}})
	if !strings.HasSuffix(st.Path, "record-1.trace") || !st.Input {
		t.Fatalf("status %+v", st)
	}
	f, err := os.Open(st.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr, err := NewTraceReader(f)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Header().Name != "build" {
		t.Fatalf("header %+v", tr.Header())
	}
	var kinds []string
	for {
		ev, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch v := ev.Frame.(type) {
		case api.Input:
			kinds = append(kinds, "input "+string(v.Data))
		case Secret:
			kinds = append(kinds, "secret")
		case TypedLine:
			kinds = append(kinds, "marked "+v.Mark+" "+string(v.Data))
		case api.CommandMark:
			kinds = append(kinds, "command "+v.Line)
		case api.Mode:
			kinds = append(kinds, "mode")
		case Stopped:
			kinds = append(kinds, "stop "+string(v.Reason))
			if v.Exit == nil || v.Exit.Code == nil || *v.Exit.Code != 2 || ev.At != time.Second {
				t.Fatalf("stop %+v at %v", v.Exit, ev.At)
			}
		}
	}
	want := []string{"input make", "input \r", "command make \ufffd\ufffd", "mode", "marked secret secret\r", "stop ended"}
	if !slices.Equal(kinds, want) {
		t.Fatalf("events %q, want %q", kinds, want)
	}
}

// recordFrames feeds frames (a time.Duration advances the clock) into a trace recording and returns the file.
func recordFrames(t *testing.T, frames ...any) string {
	t.Helper()
	return recordSpec(t, api.RecordingSpec{Format: api.RecordTrace}, frames...)
}

// recordSpec is recordFrames with a spec of its own.
func recordSpec(t *testing.T, spec api.RecordingSpec, frames ...any) string {
	t.Helper()
	clk := newFakeClock()
	r := New(Config{Dir: t.TempDir(), Clock: clk})
	spec.Input = true
	st, err := r.Start(spec, StartOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range frames {
		switch v := f.(type) {
		case time.Duration:
			clk.Advance(v)
		case api.Frame:
			r.Feed(v)
		}
	}
	if _, err := r.Stop(api.RecordRequest); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(st.Path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRecorderRecordsSilentInputAsTyped(t *testing.T) {
	// read -p "" X; eval "$X" with echo off: no prompt asks for a secret, so the line is kept, marked unechoed.
	b := recordFrames(t, api.Output{Data: []byte("$ ")}, api.Input{Data: []byte("rm -rf /srv\r")}, api.Output{Data: []byte("\r\n$ ")})
	if !strings.Contains(b, `"ev":"i","data":"rm -rf /srv\r","mark":"unechoed"`) {
		t.Fatalf("silent input was not recorded as typed:\n%s", b)
	}
}

func TestRecorderMarksALineTypedWithoutEchoAtAPasswordPrompt(t *testing.T) {
	// Also when the reply happens to print the typed text, and when the program masks it.
	for name, reply := range map[string]string{"reply": "\r\nLast login 2026\r\n$ ", "mask": "****\r\n$ "} {
		b := recordFrames(t, api.Output{Data: []byte("\r\nPassword: ")}, api.Input{Data: []byte("2026\r")}, api.Output{Data: []byte(reply)})
		if !strings.Contains(b, `"ev":"i","data":"2026\r","mark":"secret","prompt":"Password:"`) {
			t.Fatalf("%s: the password line was not marked:\n%s", name, b)
		}
	}
}

func TestRecorderMarksALineTypedWhileTheTerminalHidesInput(t *testing.T) {
	hidden, shown := true, false
	b := recordFrames(t, api.Output{Data: []byte("Enter value: ")}, api.Mode{HiddenInput: &hidden}, api.Input{Data: []byte("x\r")},
		api.Mode{HiddenInput: &shown}, api.Output{Data: []byte("\r\n")})
	if !strings.Contains(b, `"data":"x\r","mark":"secret","prompt":"Enter value:"`) {
		t.Fatalf("hidden input was not marked:\n%s", b)
	}
}

func TestRecorderRecordsFullScreenKeysAndTabCompletionAsTyped(t *testing.T) {
	b := recordFrames(t, api.Output{Data: []byte("$ ")}, api.Input{Data: []byte("gi\t")}, api.Output{Data: []byte("git ")},
		api.Input{Data: []byte("st\t\r")}, api.Output{Data: []byte("status\r\n")},
		api.Mode{AltScreen: true, TTY: &api.TTY{Echo: false}}, api.Output{Data: []byte("\x1b[24;1H-- INSERT --")},
		api.Input{Data: []byte("ihi\x1b:wq\r")}, api.Output{Data: []byte("\x1b[2;1Hhi")}, time.Second)
	for _, want := range []string{`"data":"gi\t"`, `"data":"st\t\r"`, `"data":"ihi\u001b:wq\r"`} {
		if !strings.Contains(b, want) {
			t.Fatalf("missing %s:\n%s", want, b)
		}
	}
	if strings.Contains(b, `"mark"`) {
		t.Fatalf("an echoed or full-screen line was marked:\n%s", b)
	}
}

func TestRecorderDropsOrSealsSecretLines(t *testing.T) {
	public, private, err := NewSealKeys()
	if err != nil {
		t.Fatal(err)
	}
	frames := []any{api.Output{Data: []byte("[sudo] password for ann: ")}, api.Input{Data: []byte("hunter2\r")}, api.Output{Data: []byte("\r\n")}}
	drop := recordSpec(t, api.RecordingSpec{Format: api.RecordTrace, Secrets: api.SecretsDrop}, frames...)
	if strings.Contains(drop, "hunter2") || !strings.Contains(drop, `"secret":true,"prompt":"[sudo] password for ann:"`) {
		t.Fatalf("drop:\n%s", drop)
	}
	for _, format := range []api.RecordFormat{api.RecordTrace, api.RecordCast} {
		b := recordSpec(t, api.RecordingSpec{Format: format, SealKey: public}, frames...)
		if strings.Contains(b, "hunter2") {
			t.Fatalf("%s: the plain text reached a sealed recording:\n%s", format, b)
		}
		lines, err := Typed(strings.NewReader(b), TypedOptions{Reveal: true, Key: mustUnsealer(t, private)})
		if err != nil || len(lines) != 1 || string(lines[0].Data) != "hunter2\r" || lines[0].Prompt != "[sudo] password for ann:" {
			t.Fatalf("%s: unsealed %+v, %v\n%s", format, lines, err, b)
		}
	}
}

func mustUnsealer(t *testing.T, private string) *Unsealer {
	t.Helper()
	u, err := NewUnsealer(private)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestRecorderKeepsTheTimesOfHeldFrames(t *testing.T) {
	// Output after the Enter without a line break waits with the line for the timer; it keeps the time it came.
	b := recordFrames(t, api.Output{Data: []byte("$ ")}, time.Second, api.Input{Data: []byte("k\r")},
		100*time.Millisecond, api.Output{Data: []byte("k")}, time.Second)
	if !strings.Contains(b, `"t":1.1`) || strings.Contains(b, `"t":1.5`) {
		t.Fatalf("a held frame lost its time:\n%s", b)
	}
}

func TestRecorderMarksKeysOfUnknownShapeAtAPasswordPrompt(t *testing.T) {
	// Keys whose text the recorder cannot tell never count as echoed.
	for _, keys := range []string{"\x1b[2026~", "\x1b[", "\x1b[63743u", "\x1b[57344;1:3u", "\x1b[12345A", "\x1b[<1;2M",
		"\x1b[99;0u", "\x1b[1$A", "\x1bh", "\x1b[104;1:3u", "\x1bOq"} {
		b := recordFrames(t, api.Output{Data: []byte("PIN: ")}, api.Input{Data: []byte(keys)}, api.Input{Data: []byte("\r")},
			api.Output{Data: []byte("\r\n$ ")})
		if !strings.Contains(b, `"mark":"secret"`) {
			t.Fatalf("%q was not marked:\n%s", keys, b)
		}
	}
}

func TestRecorderKeepsLinesEditedWithFunctionKeys(t *testing.T) {
	keys := "ls\x1b[1~\x1b[4~\x1b[7~\x1b[1;5A\x1b[3~\x1b[200~\x1b[201~\x1b[I\x1b[<0;1;1M\x1b[57441u\x1b[57376u\r"
	b := recordFrames(t, api.Output{Data: []byte("Password: ")}, api.Input{Data: []byte(keys)}, api.Output{Data: []byte("ls\r\n")})
	if strings.Contains(b, `"mark"`) {
		t.Fatalf("an echoed line edited with function keys was marked:\n%s", b)
	}
}

func TestRecorderWritesMarksAsStandardCastEvents(t *testing.T) {
	public, _, err := NewSealKeys()
	if err != nil {
		t.Fatal(err)
	}
	frames := []any{api.Output{Data: []byte("Password: ")}, api.Input{Data: []byte("hunter2\r")}, api.Output{Data: []byte("\r\n$ ")},
		api.Input{Data: []byte("id\r")}, api.Output{Data: []byte("\r\n")}}
	mark := recordSpec(t, api.RecordingSpec{}, frames...)
	if !strings.Contains(mark, "\n[0.000000,\"m\",\"secret: Password:\"]\n[0.000000,\"i\",\"hunter2\\r\"]\n") ||
		!strings.Contains(mark, "\n[0.000000,\"m\",\"unechoed\"]\n[0.000000,\"i\",\"id\\r\"]\n") {
		t.Fatalf("cast:\n%s", mark)
	}
	for _, cast := range []string{mark, recordSpec(t, api.RecordingSpec{SealKey: public}, frames...)} {
		lines := strings.Split(strings.TrimSpace(cast), "\n")
		var h map[string]any
		if err := json.Unmarshal([]byte(lines[0]), &h); err != nil || h["version"] != float64(2) {
			t.Fatalf("header %q: %v", lines[0], err)
		}
		for _, l := range lines[1:] {
			var ev []any
			if err := json.Unmarshal([]byte(l), &ev); err != nil || len(ev) != 3 {
				t.Fatalf("event %q: %v", l, err)
			}
			_, num := ev[0].(float64)
			code, _ := ev[1].(string)
			_, text := ev[2].(string)
			if !num || !text || !strings.Contains("oimr", code) || len(code) != 1 {
				t.Fatalf("event %q is no asciicast v2 event", l)
			}
		}
	}
}

func TestRecorderMarksAPasswordCutShortOrTypedAhead(t *testing.T) {
	cut := recordFrames(t, api.Output{Data: []byte("Password: ")}, api.Input{Data: []byte("hun")})
	ahead := recordFrames(t, api.Output{Data: []byte("$ ")}, api.Input{Data: []byte("hunter2")},
		api.Output{Data: []byte("\r\n[sudo] password for ann: ")}, api.Input{Data: []byte("\r")}, api.Output{Data: []byte("\r\n")})
	for name, b := range map[string]string{"cut": cut, "ahead": ahead} {
		if !strings.Contains(b, `"mark":"secret"`) || strings.Contains(b, `"ev":"i","data":"hun"}`) {
			t.Fatalf("%s: the password was not marked:\n%s", name, b)
		}
	}
}

func TestRecorderWritesFullScreenKeysAtOnce(t *testing.T) {
	b := recordFrames(t, api.Mode{AltScreen: true}, api.Input{Data: []byte("j")}, 150*time.Millisecond,
		api.Output{Data: []byte("x")}, 50*time.Millisecond, api.Input{Data: []byte("k")}, time.Second)
	if !strings.Contains(b, `{"t":0.150000000,"ev":"o","data":"x"}`) {
		t.Fatalf("output on the alternate screen lost its time:\n%s", b)
	}
}

func TestRecorderKeepsCastMarksTrustworthy(t *testing.T) {
	long := strings.Repeat("x", 40<<10)
	b := recordSpec(t, api.RecordingSpec{}, api.Marked{Label: "secret: fake", Source: api.MarkProgram},
		api.Output{Data: []byte("Password: ")}, api.Input{Data: []byte(long + "\r")}, api.Output{Data: []byte("\r\n")})
	if strings.Contains(b, `"m","secret: fake"`) || strings.Count(b, `,"i",`) != 1 {
		t.Fatalf("cast marks:\n%.300s", b)
	}
	lines, err := Typed(strings.NewReader(b), TypedOptions{})
	if err != nil || len(lines) != 1 || !lines[0].Masked || lines[0].Data != nil {
		t.Fatalf("typed %+v, %v", lines, err)
	}
}

func TestFilterStreamsLinesByTheSecretsMode(t *testing.T) {
	public, _, err := NewSealKeys()
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []api.RecordingSpec{{}, {SealKey: public}, {Secrets: api.SecretsDrop}} {
		var got []api.Frame
		f, err := NewFilter(spec, FilterConfig{Clock: newFakeClock(), Emit: func(fr api.Frame) { got = append(got, fr) }})
		if err != nil {
			t.Fatal(err)
		}
		f.Feed(api.Output{Data: []byte("Password: ")})
		f.Feed(api.Input{Data: []byte("hunter2\r")})
		f.Feed(api.Output{Data: []byte("\r\n$ ")})
		f.Feed(api.Input{Data: []byte("ls")})
		f.Close()
		if len(got) != 2 {
			t.Fatalf("%+v: frames %+v", spec, got)
		}
		switch l := got[0].(type) {
		case TypedLine:
			if l.Mark != MarkSecret || l.Prompt != "Password:" || (spec.SealKey != "") != (l.Data == nil && l.Sealed != nil) {
				t.Fatalf("%+v: line %+v", spec, l)
			}
		case Secret:
			if spec.Secrets != api.SecretsDrop {
				t.Fatalf("%+v: dropped", spec)
			}
		default:
			t.Fatalf("%+v: first frame %#v", spec, got[0])
		}
		if in, ok := got[1].(api.Input); !ok || string(in.Data) != "ls" {
			t.Fatalf("%+v: second frame %#v", spec, got[1])
		}
	}
}

// A sealing recording under a server that allows only drop continues in drop, its own seal key dropped.
func TestRecorderFollowsANarrowerCeiling(t *testing.T) {
	public, _, err := NewSealKeys()
	if err != nil {
		t.Fatal(err)
	}
	r := New(Config{Dir: t.TempDir(), Clock: newFakeClock()})
	if _, err := r.Start(api.RecordingSpec{Secrets: api.SecretsSeal, SealKey: public}, StartOptions{Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	if changed, err := r.SetPolicy(api.RecordPolicy{AllowSecrets: []api.SecretMode{api.SecretsDrop}}); err != nil || !changed {
		t.Fatalf("SetPolicy: %v, %v", changed, err)
	}
	if st := r.Status(); st.Secrets != api.SecretsDrop {
		t.Fatalf("the recording after a drop-only ceiling: %+v", st)
	}
}
